// Package wasmhost runs hardness.wasm, the WebAssembly build of the shell,
// inside a Go program. Each Instance is one module with a memory of its own:
// a script that takes all of it crashes that instance and no other, which a
// session of package api, sharing the memory of its process, cannot promise.
//
// An Instance speaks the JSON protocol of package api, as web/hardness.js
// does in a browser.
package wasmhost

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/hostcmd"
	"github.com/tetratelabs/wazero"
	wasm "github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// DefaultMemoryBytes is the memory an instance may have when
// EngineOptions.MemoryBytes is zero. The module itself is built with a cap of
// 512 MiB, which a larger value does not raise.
const DefaultMemoryBytes = 256 << 20

// deadlineGrace is how long after its own timeout a script is given before
// the instance is closed under it.
const deadlineGrace = 5 * time.Second

const pageSize = 65536

// EngineOptions configures an Engine.
type EngineOptions struct {
	// MemoryBytes bounds the memory of one instance. Zero means
	// DefaultMemoryBytes.
	MemoryBytes int64
	// CacheDir keeps the module compiled to machine code from one start to
	// the next, which saves seconds. The code there runs outside the
	// sandbox: whoever can write to the directory runs code with the rights
	// of the process, so NewEngine refuses one that others can write to.
	// Empty compiles at each start.
	CacheDir string
	// Modules are added to the shell of every instance as commands. A
	// script also runs the modules it holds as executable files, unless the
	// policy denies the command "wasm".
	Modules []Module
	// ModuleMemoryBytes bounds the memory of a module a script runs. Zero
	// means DefaultModuleMemoryBytes.
	ModuleMemoryBytes int64
	// Base lists tar archives, gzipped or not, unpacked into the base of
	// every instance: files its shell reads and cannot change, outside
	// snapshots, changes and quotas, such as the standard library of a
	// language a module needs. They count in MemoryBytes.
	Base []BaseArchive
}

// BaseArchive is a tar archive unpacked below Path in the base.
type BaseArchive struct {
	Path    string
	Archive []byte
}

// Engine holds the compiled module, shared by its instances.
type Engine struct {
	runtime  wazero.Runtime
	compiled wazero.CompiledModule
	guests   *guests
	// base holds the archives of EngineOptions.Base, gunzipped.
	base []BaseArchive
}

type instanceKey struct{}

// NewEngine compiles module, the content of hardness.wasm.
func NewEngine(ctx context.Context, module []byte, opts EngineOptions) (*Engine, error) {
	if opts.MemoryBytes <= 0 {
		opts.MemoryBytes = DefaultMemoryBytes
	}
	pages := (opts.MemoryBytes + pageSize - 1) / pageSize
	if pages > 65536 {
		pages = 65536
	}
	config := wazero.NewRuntimeConfig()
	if opts.CacheDir != "" {
		if err := privateDir(opts.CacheDir); err != nil {
			return nil, err
		}
		cache, err := wazero.NewCompilationCacheWithDir(opts.CacheDir)
		if err != nil {
			return nil, fmt.Errorf("wasmhost: compilation cache: %w", err)
		}
		config = config.WithCompilationCache(cache)
	}
	runtime := wazero.NewRuntimeWithConfig(ctx, config.
		WithMemoryLimitPages(uint32(pages)).
		// A call whose context ends closes the module under it: the last
		// resort against a script that does not stop at its timeout.
		WithCloseOnContextDone(true))
	fail := func(err error) (*Engine, error) {
		_ = runtime.Close(ctx)
		return nil, err
	}
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, runtime); err != nil {
		return fail(fmt.Errorf("wasmhost: WASI: %w", err))
	}
	_, err := runtime.NewHostModuleBuilder("hardness").
		NewFunctionBuilder().WithFunc(hostCall).Export("host_call").
		NewFunctionBuilder().WithFunc(hostRead).Export("host_read").
		NewFunctionBuilder().WithFunc(moduleRun).Export("module_run").
		NewFunctionBuilder().WithFunc(guestRead).Export("guest_read").
		NewFunctionBuilder().WithFunc(guestWrite).Export("guest_write").
		NewFunctionBuilder().WithFunc(output).Export("output").
		Instantiate(ctx)
	if err != nil {
		return fail(fmt.Errorf("wasmhost: host functions: %w", err))
	}
	compiled, err := runtime.CompileModule(ctx, module)
	if err != nil {
		return fail(fmt.Errorf("wasmhost: compile: %w", err))
	}
	base := make([]BaseArchive, 0, len(opts.Base))
	for _, b := range opts.Base {
		archive, err := gunzip(b.Archive)
		if err != nil {
			return fail(fmt.Errorf("wasmhost: base %s: %w", b.Path, err))
		}
		base = append(base, BaseArchive{Path: b.Path, Archive: archive})
	}
	guests, err := newGuests(ctx, opts.Modules, opts.ModuleMemoryBytes)
	if err != nil {
		return fail(err)
	}
	return &Engine{runtime: runtime, compiled: compiled, guests: guests, base: base}, nil
}

// gunzip returns data uncompressed when it is gzipped, as is otherwise.
func gunzip(data []byte) ([]byte, error) {
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		return data, nil
	}
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// privateDir creates dir for this user only, or checks that no one else can
// write to it or to the directories it is in, up to one owned by root.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("wasmhost: compilation cache: %w", err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for p := abs; ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("wasmhost: compilation cache: %w", err)
		}
		// A sticky directory such as /tmp lets others create entries, not
		// replace ours.
		sticky := info.Mode()&os.ModeSticky != 0
		if info.Mode().Perm()&0o022 != 0 && (!sticky || p == abs) {
			return fmt.Errorf("wasmhost: compilation cache %s: %s can be written by other users, and the cache holds code that runs outside the sandbox", abs, p)
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

// Close releases the engine and every instance made from it.
func (e *Engine) Close(ctx context.Context) error {
	return errors.Join(e.runtime.Close(ctx), e.guests.close(ctx))
}

// Command is a command the host adds to the shell of an instance. Its
// arguments and its input are chosen by whoever writes the scripts: it must
// treat them as untrusted.
type Command struct {
	hostcmd.Info
	Run hostcmd.Func
}

// InstanceOptions configures an Instance.
type InstanceOptions struct {
	// Config holds the limits and the policy of the session.
	Config api.Config
	// Commands are added to the shell.
	Commands []Command
	// ForgetFiles tells not to keep a copy of the files outside the module.
	// The copy costs their size in memory a second time; without it, an
	// instance that crashed starts again empty.
	ForgetFiles bool
}

// CrashError is the error of a request during which the module crashed or was
// closed. The instance has started again by the time it is returned: with
// its files as they were after the last request that completed if FilesKept,
// empty otherwise. Variables and functions of the shell are lost either way.
type CrashError struct {
	Reason    string
	FilesKept bool
	// Restart is the error of the restart, if it failed: the instance then
	// tries again at the next request.
	Restart error
}

func (e *CrashError) Error() string {
	text := "the shell crashed: " + e.Reason
	switch {
	case e.Restart != nil:
		text += "; it could not start again: " + e.Restart.Error()
	case e.FilesKept:
		text += "; it started again with the files as they were before this call, without its variables and functions"
	default:
		text += "; it started again empty"
	}
	return text
}

// Instance is one module: a shell and its files. Its methods can be called
// from several goroutines; requests run one after the other.
type Instance struct {
	engine *Engine
	opts   InstanceOptions

	mu  sync.Mutex
	mod wasm.Module
	// said holds the last lines the module printed: the reason of a crash.
	said tail
	// hostResult is the result of the host command being run, until the
	// module has read it.
	hostResult []byte
	commands   map[string]hostcmd.Func
	// runs holds the modules running for the script, by run number.
	runs map[uint32]*guestRun
	// request and payload are buffers of the module kept from one request
	// to the next: each call of an exported function starts a goroutine in
	// the module, whose stack it allocates and clears.
	request, payload moduleBuffer

	// The copy of the files, unless ForgetFiles.
	entries    map[string]api.SnapshotEntry
	contents   api.Contents
	dir        string
	generation uint64
	closed     bool
}

// NewInstance starts a module.
func (e *Engine) NewInstance(ctx context.Context, opts InstanceOptions) (*Instance, error) {
	in := &Instance{engine: e, opts: opts, entries: map[string]api.SnapshotEntry{}, contents: api.Contents{}, commands: map[string]hostcmd.Func{}, runs: map[uint32]*guestRun{}}
	for _, command := range opts.Commands {
		in.commands[command.Name] = command.Run
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if err := in.start(ctx); err != nil {
		return nil, err
	}
	return in, nil
}

// start instantiates the module, configures it and brings the files back.
func (in *Instance) start(ctx context.Context) error {
	in.said.reset()
	mod, err := in.engine.runtime.InstantiateModule(ctx, in.engine.compiled, wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions("_initialize").
		WithStdout(&in.said).WithStderr(&in.said).
		WithSysWalltime().WithSysNanotime().WithSysNanosleep().
		WithRandSource(rand.Reader))
	if err != nil {
		return fmt.Errorf("wasmhost: instantiate: %w", err)
	}
	in.mod = mod
	fail := func(err error) error {
		in.drop(ctx)
		return err
	}
	version, err := mod.ExportedFunction("hardness_version").Call(ctx)
	if err != nil || len(version) != 1 || version[0] != api.ProtocolVersion {
		return fail(fmt.Errorf("wasmhost: the module speaks version %v of the protocol and this host version %d (%v)", version, api.ProtocolVersion, err))
	}
	if _, err := in.send(ctx, api.Request{Op: "configure", Config: &in.opts.Config}); err != nil {
		return fail(fmt.Errorf("wasmhost: configure: %w", err))
	}
	if len(in.opts.Commands) > 0 {
		infos := make([]hostcmd.Info, 0, len(in.opts.Commands))
		for _, command := range in.opts.Commands {
			infos = append(infos, command.Info)
		}
		if _, err := in.send(ctx, api.Request{Op: "register_commands", Commands: infos}); err != nil {
			return fail(fmt.Errorf("wasmhost: register commands: %w", err))
		}
	}
	if infos := in.engine.guests.infos; len(infos) > 0 {
		if _, err := in.send(ctx, api.Request{Op: "register_modules", Modules: infos}); err != nil {
			return fail(fmt.Errorf("wasmhost: register modules: %w", err))
		}
	}
	for _, b := range in.engine.base {
		if _, err := in.send(ctx, api.Request{Op: "add_base", Path: b.Path, Payload: b.Archive}); err != nil {
			return fail(fmt.Errorf("wasmhost: base %s: %w", b.Path, err))
		}
	}
	if len(in.engine.base) > 0 && in.payload.ptr != 0 {
		// The buffer that held the archives would stay as large as the
		// largest of them: give it back to the module.
		if _, err := in.mod.ExportedFunction("hardness_free").Call(ctx, uint64(in.payload.ptr)); err != nil {
			return fail(err)
		}
		in.payload = moduleBuffer{}
	}
	if len(in.entries) > 0 || in.dir != "" {
		res, err := api.Restore(in.caller(ctx), in.snapshot(), in.contents)
		if err != nil {
			return fail(fmt.Errorf("wasmhost: restore: %w", err))
		}
		in.generation = res.Generation
	} else {
		in.generation = 0
	}
	return nil
}

func (in *Instance) drop(ctx context.Context) {
	in.request, in.payload = moduleBuffer{}, moduleBuffer{}
	clear(in.runs)
	if in.mod != nil {
		_ = in.mod.Close(ctx)
		in.mod = nil
	}
}

// snapshot returns the copy of the files, a directory before what it holds.
func (in *Instance) snapshot() *api.Snapshot {
	snapshot := &api.Snapshot{Dir: in.dir, Entries: make([]api.SnapshotEntry, 0, len(in.entries))}
	for _, entry := range in.entries {
		snapshot.Entries = append(snapshot.Entries, entry)
	}
	sort.Slice(snapshot.Entries, func(i, j int) bool { return snapshot.Entries[i].Path < snapshot.Entries[j].Path })
	return snapshot
}

// caller sends requests to the module for the client functions of api.
func (in *Instance) caller(ctx context.Context) api.Caller {
	return func(req api.Request) (api.Response, error) {
		res, err := in.send(ctx, req)
		var refused api.RequestError
		if errors.As(err, &refused) {
			return res, nil
		}
		return res, err
	}
}

// send passes one request to the module. Its error is one of the protocol or
// of the module itself; the error of a request the module refused is an
// api.RequestError.
func (in *Instance) send(ctx context.Context, req api.Request) (api.Response, error) {
	var res api.Response
	req.Version = api.ProtocolVersion
	data, err := json.Marshal(req)
	if err != nil {
		return res, err
	}
	ctx = context.WithValue(ctx, instanceKey{}, in)
	ptr, err := in.put(ctx, &in.request, data)
	if err != nil {
		return res, err
	}
	var payloadPtr uint32
	if len(req.Payload) > 0 {
		if payloadPtr, err = in.put(ctx, &in.payload, req.Payload); err != nil {
			return res, err
		}
	}
	located, err := in.mod.ExportedFunction("hardness_call").Call(ctx, uint64(ptr), uint64(len(data)), uint64(payloadPtr), uint64(len(req.Payload)))
	if err != nil {
		return res, err
	}
	out, ok := in.mod.Memory().Read(uint32(located[0]>>32), uint32(located[0]))
	if !ok {
		return res, errors.New("the module gave a response outside its memory")
	}
	// out is a view of the memory of the module: decoding copies what it needs.
	if err := json.Unmarshal(out, &res); err != nil {
		return res, fmt.Errorf("the module gave a response that is not JSON: %w", err)
	}
	// Only read_chunk answers with a payload.
	if req.Op != "read_chunk" {
		located = []uint64{0}
	} else if located, err = in.mod.ExportedFunction("hardness_payload").Call(ctx); err != nil {
		return res, err
	}
	if located[0] != 0 {
		view, ok := in.mod.Memory().Read(uint32(located[0]>>32), uint32(located[0]))
		if !ok {
			return res, errors.New("the module gave a payload outside its memory")
		}
		res.Payload = bytes.Clone(view)
	}
	if !res.OK {
		return res, api.RequestError(res.Error)
	}
	return res, nil
}

// moduleBuffer is a buffer of hardness_alloc that the host keeps.
type moduleBuffer struct{ ptr, size uint32 }

// put copies data into buf, which it replaces by a larger buffer of the
// module when needed, and returns its address.
func (in *Instance) put(ctx context.Context, buf *moduleBuffer, data []byte) (uint32, error) {
	if uint64(len(data)) > uint64(buf.size) {
		if buf.ptr != 0 {
			if _, err := in.mod.ExportedFunction("hardness_free").Call(ctx, uint64(buf.ptr)); err != nil {
				return 0, err
			}
			*buf = moduleBuffer{}
		}
		// Room to grow, so that most requests reuse it.
		size := max(uint32(len(data)), 4<<10)
		if size < 1<<20 {
			size = max(size, uint32(len(data))*2)
		}
		located, err := in.mod.ExportedFunction("hardness_alloc").Call(ctx, uint64(size))
		if err != nil {
			return 0, err
		}
		*buf = moduleBuffer{ptr: uint32(located[0]), size: size}
	}
	if !in.mod.Memory().Write(buf.ptr, data) {
		return 0, errors.New("the module gave a buffer outside its memory")
	}
	return buf.ptr, nil
}

// Do runs one request and returns its response. A request the session
// refuses comes back with OK false and no error. The error is a *CrashError
// when the module crashed, or the reason the instance cannot run.
func (in *Instance) Do(ctx context.Context, req api.Request) (api.Response, error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.closed {
		return api.Response{}, errors.New("wasmhost: the instance is closed")
	}
	// set_policy too: the policy is the operator's, and the restart that
	// follows a crash would bring back the one of the options.
	if req.Op == "configure" || req.Op == "set_policy" || req.Op == "register_commands" || req.Op == "register_modules" || req.Op == "add_base" {
		return api.Response{}, fmt.Errorf("wasmhost: %s is set with the options of the engine and the instance", req.Op)
	}
	if in.mod == nil {
		// The restart that followed a crash failed.
		if err := in.start(ctx); err != nil {
			return api.Response{}, err
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, in.deadline(req))
	defer cancel()
	res, err := in.send(callCtx, req)
	var refused api.RequestError
	switch {
	case err == nil, errors.As(err, &refused):
		if !in.opts.ForgetFiles && res.Generation != in.generation {
			if err := in.sync(ctx); err != nil {
				return in.crashed(ctx, "could not read the changes to the files: "+err.Error())
			}
		}
		in.dir = res.Dir
		return res, nil
	}
	reason := in.said.last()
	switch {
	case callCtx.Err() != nil && ctx.Err() == nil:
		reason = "the script did not stop at its deadline"
	case ctx.Err() != nil:
		reason = "the call was cancelled"
	case reason == "":
		reason = err.Error()
	}
	return in.crashed(ctx, reason)
}

// deadline is how long the module is given for a request before it is closed.
func (in *Instance) deadline(req api.Request) time.Duration {
	timeout := time.Duration(in.opts.Config.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 10 * time.Second // shell.DefaultTimeout
	}
	return timeout + deadlineGrace
}

// crashed replaces the module and returns the error of the request that
// took it down.
func (in *Instance) crashed(ctx context.Context, reason string) (api.Response, error) {
	in.drop(ctx)
	if in.opts.ForgetFiles {
		in.dir = ""
	}
	crash := &CrashError{Reason: reason, FilesKept: !in.opts.ForgetFiles}
	// The caller may be gone, the instance is still to be left usable.
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	crash.Restart = in.start(startCtx)
	return api.Response{}, crash
}

// sync brings the copy of the files up to date.
func (in *Instance) sync(ctx context.Context) error {
	changes, contents, err := api.ReadChanges(in.caller(ctx), in.generation)
	if err != nil {
		return err
	}
	for _, removed := range changes.Removed {
		for p := range in.entries {
			if p == removed || strings.HasPrefix(p, removed+"/") {
				delete(in.entries, p)
				delete(in.contents, p)
			}
		}
	}
	for _, entry := range changes.Upserts {
		in.entries[entry.Path] = entry
		delete(in.contents, entry.Path)
		if data, ok := contents[entry.Path]; ok {
			in.contents[entry.Path] = data
		}
	}
	in.generation = changes.Generation
	return nil
}

// Close stops the module. The instance cannot be used afterwards.
func (in *Instance) Close(ctx context.Context) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.closed = true
	in.drop(ctx)
	in.entries, in.contents = nil, nil
	return nil
}

// hostCall is the host_call import of the module: it runs the host command
// described by the JSON at ptr and returns the size of its JSON result.
func hostCall(ctx context.Context, m wasm.Module, ptr, size uint32) uint32 {
	in, _ := ctx.Value(instanceKey{}).(*Instance)
	if in == nil {
		return 0
	}
	var result hostcmd.Result
	var call hostcmd.Call
	data, ok := m.Memory().Read(ptr, size)
	switch {
	case !ok:
		result = hostcmd.Failed("the call is outside the memory of the module")
	case json.Unmarshal(data, &call) != nil:
		result = hostcmd.Failed("the call is not JSON")
	case in.commands[call.Name] == nil:
		result = hostcmd.Failed("the host has no command " + call.Name)
	default:
		result = runCommand(ctx, in.commands[call.Name], call)
	}
	out, err := json.Marshal(result)
	if err != nil {
		out = []byte(`{"exit_code":1,"error":"could not encode the result"}`)
	}
	in.hostResult = out
	return uint32(len(out))
}

// runCommand runs a host command, whose panic is its own failure.
func runCommand(ctx context.Context, run hostcmd.Func, call hostcmd.Call) (result hostcmd.Result) {
	defer func() {
		if p := recover(); p != nil {
			result = hostcmd.Failed(fmt.Sprintf("the command panicked: %v", p))
		}
	}()
	return run(ctx, call)
}

// hostRead is the host_read import: it copies the result hostCall announced.
func hostRead(ctx context.Context, m wasm.Module, ptr uint32) {
	if in, _ := ctx.Value(instanceKey{}).(*Instance); in != nil {
		m.Memory().Write(ptr, in.hostResult)
		in.hostResult = nil
	}
}

// output receives what a script prints while it runs, for an exec request
// with stream set. The server answers with the whole result: it drops it.
func output(context.Context, wasm.Module, uint32, uint32, uint32) {}

// tail keeps the end of what the module printed.
type tail struct {
	mu  sync.Mutex
	buf bytes.Buffer
	// line is the line being printed, reason the first reason of a crash
	// printed, which the stacks printed after it would push out of buf.
	line   []byte
	reason string
}

const tailBytes = 4096

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(p)
	if extra := t.buf.Len() - tailBytes; extra > 0 {
		t.buf.Next(extra)
	}
	t.line = append(t.line, p...)
	for {
		end := bytes.IndexByte(t.line, '\n')
		if end < 0 {
			break
		}
		if t.reason == "" {
			t.reason = crashReason(string(t.line[:end]))
		}
		t.line = t.line[end+1:]
	}
	if len(t.line) > tailBytes {
		t.line = t.line[len(t.line)-tailBytes:]
	}
	return len(p), nil
}

// crashReason returns the reason of a crash when line gives one, as in
// "fatal error: out of memory", or "".
func crashReason(line string) string {
	line = strings.TrimSpace(line)
	for _, prefix := range []string{"fatal error: ", "panic: "} {
		if reason, ok := strings.CutPrefix(line, prefix); ok {
			return reason
		}
	}
	return ""
}

func (t *tail) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Reset()
	t.line, t.reason = nil, ""
}

// last returns the reason of a crash: the first one printed, as in
// "fatal error: out of memory" without its prefix, or else the last line
// printed that is not empty.
func (t *tail) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reason != "" {
		return t.reason
	}
	if reason := crashReason(string(t.line)); reason != "" {
		return reason
	}
	lines := strings.Split(strings.TrimSpace(t.buf.String()), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
