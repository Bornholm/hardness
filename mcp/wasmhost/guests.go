package wasmhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/wasi"
	"github.com/tetratelabs/wazero"
	wasm "github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/sys"
)

// Module is a WebAssembly module built for WASI preview 1 that the host adds
// to the shell of every instance, as a command. It sees the files of the
// shell and nothing else: no network, no file of the host.
type Module struct {
	Name        string
	Description string
	Code        []byte
}

// DefaultModuleMemoryBytes is the memory a module run by a script may have
// when EngineOptions.ModuleMemoryBytes is zero.
const DefaultModuleMemoryBytes = 128 << 20

// compiledFiles bounds the modules compiled from the files of the shells and
// kept for their next run.
const compiledFiles = 16

// compiledLibraries bounds the libraries that modules loaded with dlopen,
// compiled and kept for their next load: numpy and pandas are some sixty.
const compiledLibraries = 160

// The status of a run, as module_run returns it to hardness.wasm.
const (
	runEnded   = 0
	runRefused = 1
	runTrapped = 2
	runStopped = 3
)

// stopFlag, in a result of hardness_wasi, tells to stop the module.
const stopFlag = 1 << 16

// guests runs the modules of the scripts, in a runtime of their own: their
// memory limit is theirs, and closing one leaves hardness.wasm running.
type guests struct {
	runtime wazero.Runtime
	named   map[string]wazero.CompiledModule
	infos   []api.ModuleInfo
	// grower grows the table of a module that loads libraries.
	grower wazero.CompiledModule

	files     compiledCache
	libraries compiledCache
}

// compiledCache keeps modules compiled, the least recently used going first.
type compiledCache struct {
	limit   int
	mu      sync.Mutex
	entries map[[32]byte]*compiledFile
	order   [][32]byte // least recently used first
}

type compiledFile struct {
	module  wazero.CompiledModule
	library *libInfo
	users   int
	evicted bool
}

// newGuests makes the runtime of the modules. It keeps no compilation cache on
// disk: a script can write as many modules and libraries as it likes, and
// their machine code would fill the disk.
func newGuests(ctx context.Context, modules []Module, memoryBytes int64) (*guests, error) {
	if memoryBytes <= 0 {
		memoryBytes = DefaultModuleMemoryBytes
	}
	pages := min((memoryBytes+pageSize-1)/pageSize, 65536)
	config := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(uint32(pages)).
		WithCloseOnContextDone(true).
		// The libraries are position independent: their data segments start
		// at __memory_base plus an offset. C++ throws wasm exceptions.
		WithCoreFeatures(wasm.CoreFeaturesV2 | experimental.CoreFeaturesExtendedConst | experimental.CoreFeaturesExceptionHandling)
	runtime := wazero.NewRuntimeWithConfig(ctx, config)
	g := &guests{runtime: runtime, named: map[string]wazero.CompiledModule{},
		files:     compiledCache{limit: compiledFiles, entries: map[[32]byte]*compiledFile{}},
		libraries: compiledCache{limit: compiledLibraries, entries: map[[32]byte]*compiledFile{}}}
	fail := func(err error) (*guests, error) {
		_ = runtime.Close(ctx)
		return nil, err
	}
	builder := runtime.NewHostModuleBuilder("wasi_snapshot_preview1")
	for fn, f := range wasi.Functions {
		params := make([]wasm.ValueType, len(f.Params))
		for i, p := range f.Params {
			params[i] = wasm.ValueTypeI32
			if p == wasi.I64 {
				params[i] = wasm.ValueTypeI64
			}
		}
		var results []wasm.ValueType
		if len(f.Results) > 0 {
			results = []wasm.ValueType{wasm.ValueTypeI32}
		}
		builder.NewFunctionBuilder().
			WithGoModuleFunction(wasiTrampoline(uint32(fn), len(params), len(results) > 0), params, results).
			Export(f.Name)
	}
	if _, err := builder.Instantiate(ctx); err != nil {
		return fail(fmt.Errorf("wasmhost: WASI for modules: %w", err))
	}
	_, err := runtime.NewHostModuleBuilder(dlModule).
		NewFunctionBuilder().WithFunc(dlNeeded).Export("needed").
		NewFunctionBuilder().WithFunc(dlLoad).Export("load").
		NewFunctionBuilder().WithFunc(dlSym).Export("sym").
		NewFunctionBuilder().WithFunc(dlError).Export("error").
		Instantiate(ctx)
	if err != nil {
		return fail(fmt.Errorf("wasmhost: dlopen for modules: %w", err))
	}
	if g.grower, err = runtime.CompileModule(ctx, growerCode); err != nil {
		return fail(fmt.Errorf("wasmhost: dlopen for modules: %w", err))
	}
	// Names given the same code share one compilation, as the commands of
	// hardness-tools.wasm do.
	byCode := map[[32]byte]wazero.CompiledModule{}
	for _, m := range modules {
		if _, dup := g.named[m.Name]; dup {
			return fail(fmt.Errorf("wasmhost: module %s is given twice", m.Name))
		}
		hash := sha256.Sum256(m.Code)
		compiled, ok := byCode[hash]
		if !ok {
			var err error
			compiled, err = runtime.CompileModule(ctx, m.Code)
			if err != nil {
				return fail(fmt.Errorf("wasmhost: module %s: %w", m.Name, err))
			}
			byCode[hash] = compiled
		}
		g.named[m.Name] = compiled
		g.infos = append(g.infos, api.ModuleInfo{Name: m.Name, Description: m.Description})
	}
	return g, nil
}

func (g *guests) close(ctx context.Context) error { return g.runtime.Close(ctx) }

// file returns the compiled module of code, compiling it if it is not kept,
// and the function to call once its run is over.
func (g *guests) file(ctx context.Context, code []byte) (wazero.CompiledModule, func(), error) {
	f, release, err := g.files.get(ctx, sha256.Sum256(code), func() (*compiledFile, error) {
		compiled, err := g.runtime.CompileModule(ctx, code)
		return &compiledFile{module: compiled}, err
	})
	if err != nil {
		return nil, nil, err
	}
	return f.module, release, nil
}

// library returns the compiled library of code, its imports renamed, and the
// function to call once the run that loads it is over.
func (g *guests) library(ctx context.Context, code []byte) (wazero.CompiledModule, *libInfo, func(), error) {
	f, release, err := g.libraries.get(ctx, sha256.Sum256(code), func() (*compiledFile, error) {
		info, renamed, err := readLibrary(code)
		if err != nil {
			return nil, err
		}
		compiled, err := g.runtime.CompileModule(ctx, renamed)
		if err != nil {
			return nil, firstLineError(err)
		}
		return &compiledFile{module: compiled, library: info}, nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return f.module, f.library, release, nil
}

// get returns the entry of hash, made by compile if it is not kept, and the
// function to call once it is no longer used.
func (c *compiledCache) get(ctx context.Context, hash [32]byte, compile func() (*compiledFile, error)) (*compiledFile, func(), error) {
	c.mu.Lock()
	f := c.entries[hash]
	if f != nil {
		c.touch(hash)
		f.users++
		c.mu.Unlock()
		return f, func() { c.release(ctx, f) }, nil
	}
	c.mu.Unlock()
	f, err := compile()
	if err != nil {
		return nil, nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if kept := c.entries[hash]; kept != nil {
		// Compiled meanwhile by another instance.
		_ = f.module.Close(ctx)
		c.touch(hash)
		kept.users++
		return kept, func() { c.release(ctx, kept) }, nil
	}
	f.users = 1
	c.entries[hash] = f
	c.order = append(c.order, hash)
	for len(c.order) > c.limit {
		oldest := c.order[0]
		c.order = c.order[1:]
		old := c.entries[oldest]
		delete(c.entries, oldest)
		old.evicted = true
		if old.users == 0 {
			_ = old.module.Close(ctx)
		}
	}
	return f, func() { c.release(ctx, f) }, nil
}

func (c *compiledCache) touch(hash [32]byte) {
	for i, h := range c.order {
		if h == hash {
			c.order = append(append(c.order[:i:i], c.order[i+1:]...), hash)
			return
		}
	}
}

func (c *compiledCache) release(ctx context.Context, f *compiledFile) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f.users--
	if f.evicted && f.users == 0 {
		_ = f.module.Close(context.WithoutCancel(ctx))
	}
}

// guestRun is one module running for a script.
type guestRun struct {
	in  *Instance
	run uint32
	// outer is the context of the call of hardness.wasm the run is part of:
	// the calls back into hardness.wasm are made with it.
	outer  context.Context
	memory wasm.Memory
	// stopped tells that hardness.wasm stopped the module.
	stopped bool
	// failure is the error of hardness.wasm itself during a call of the
	// module: it is broken, and the run goes up as its crash.
	failure error
	// linker links the libraries the module loads, from its first dlopen.
	linker *linker
	// dlErr is the last error of dlopen or dlsym.
	dlErr string
}

type guestKey struct{}

// wasiTrampoline returns the WASI function fn of a module: it hands the call
// to hardness.wasm, which serves it from the files of the shell.
func wasiTrampoline(fn uint32, params int, result bool) wasm.GoModuleFunction {
	return wasm.GoModuleFunc(func(ctx context.Context, m wasm.Module, stack []uint64) {
		run, _ := ctx.Value(guestKey{}).(*guestRun)
		if run == nil || run.in.mod == nil {
			panic(sys.NewExitError(1))
		}
		var args [11]uint64
		args[0], args[1] = uint64(run.run), uint64(fn)
		for i := 0; i < params && i < len(stack); i++ {
			args[2+i] = stack[i]
		}
		// A fresh function for each call: the module may be running one of
		// its exports already, the one that runs this module.
		out, err := run.in.mod.ExportedFunction("hardness_wasi").Call(run.outer, args[:]...)
		if err != nil || len(out) != 1 {
			if err == nil {
				err = errors.New("hardness_wasi returned no result")
			}
			run.failure = err
			panic(sys.NewExitError(1))
		}
		errno := uint32(out[0])
		if errno&stopFlag != 0 {
			run.stopped = true
			panic(sys.NewExitError(0))
		}
		if result {
			stack[0] = uint64(errno)
		}
	})
}

// moduleRun is the module_run import of hardness.wasm: it runs a module, for
// the run number run, and returns its status and a message.
func moduleRun(ctx context.Context, m wasm.Module, run, reqPtr, reqLen, codePtr, codeLen, msgPtr, msgCap uint32) uint64 {
	in, _ := ctx.Value(instanceKey{}).(*Instance)
	report := func(status uint32, text string) uint64 {
		text = text[:min(len(text), int(msgCap))]
		if !m.Memory().WriteString(msgPtr, text) {
			text = ""
		}
		return uint64(status)<<32 | uint64(len(text))
	}
	if in == nil || in.engine.guests == nil {
		return report(runRefused, "this host runs no modules")
	}
	g := in.engine.guests
	raw, ok := m.Memory().Read(reqPtr, reqLen)
	var request struct {
		Name      string `json:"name"`
		TimeoutMs int64  `json:"timeout_ms"`
	}
	if !ok || json.Unmarshal(raw, &request) != nil {
		return report(runRefused, "the request is not valid")
	}
	var compiled wazero.CompiledModule
	if request.Name != "" {
		compiled = g.named[request.Name]
		if compiled == nil {
			return report(runRefused, "the host has no module "+request.Name)
		}
	} else {
		view, ok := m.Memory().Read(codePtr, codeLen)
		if !ok {
			return report(runRefused, "the module is outside the memory")
		}
		code := append([]byte(nil), view...)
		var release func()
		var err error
		compiled, release, err = g.file(ctx, code)
		if err != nil {
			return report(runRefused, "the module is not valid: "+firstLine(err.Error()))
		}
		defer release()
	}

	guestCtx := ctx
	if request.TimeoutMs > 0 {
		var cancel context.CancelFunc
		guestCtx, cancel = context.WithTimeout(ctx, time.Duration(request.TimeoutMs)*time.Millisecond)
		defer cancel()
	}
	state := &guestRun{in: in, run: run, outer: ctx}
	guestCtx = context.WithValue(guestCtx, guestKey{}, state)
	mod, err := g.runtime.InstantiateModule(guestCtx, compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return report(runRefused, "the module could not start: "+firstLine(err.Error()))
	}
	defer func() {
		_ = mod.Close(context.WithoutCancel(ctx))
		if state.linker != nil {
			state.linker.close(context.WithoutCancel(ctx))
		}
	}()
	state.memory = mod.Memory()
	in.runs[run] = state
	defer delete(in.runs, run)
	start := mod.ExportedFunction("_start")
	if start == nil {
		return report(runRefused, "the module exports no _start function")
	}
	_, err = start.Call(guestCtx)
	if state.failure != nil {
		// hardness.wasm failed under the module: it is broken, so it is
		// taken down as well.
		panic(state.failure)
	}
	var exit *sys.ExitError
	switch {
	case err == nil:
		return report(runEnded, "")
	case state.stopped, errors.As(err, &exit):
		// Stopped by hardness.wasm, or closed at its deadline.
		return report(runStopped, "")
	}
	return report(runTrapped, firstLine(err.Error()))
}

// guestRead is the guest_read import of hardness.wasm.
func guestRead(ctx context.Context, m wasm.Module, run, offset, length, dst uint32) uint32 {
	state := runOf(ctx, run)
	if state == nil || state.memory == nil {
		return 1
	}
	data, ok := state.memory.Read(offset, length)
	if !ok || !m.Memory().Write(dst, data) {
		return 1
	}
	return 0
}

// guestWrite is the guest_write import of hardness.wasm.
func guestWrite(ctx context.Context, m wasm.Module, run, src, length, offset uint32) uint32 {
	state := runOf(ctx, run)
	if state == nil || state.memory == nil {
		return 1
	}
	data, ok := m.Memory().Read(src, length)
	if !ok || !state.memory.Write(offset, data) {
		return 1
	}
	return 0
}

func runOf(ctx context.Context, run uint32) *guestRun {
	in, _ := ctx.Value(instanceKey{}).(*Instance)
	if in == nil {
		return nil
	}
	return in.runs[run]
}

func firstLine(text string) string {
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	return strings.TrimSpace(text)
}
