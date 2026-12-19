// Package api exposes a shell session through JSON requests and responses.
//
// It is the boundary used by hosts that cannot call Go directly, such as the
// WebAssembly module loaded by a browser.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/hostcmd"
	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
	"github.com/bornholm/hardness/wasi"
)

// ProtocolVersion is the version of the requests and responses of this
// package, and of the functions the WebAssembly module exports and imports.
// It changes when a host written for the previous one would stop working.
const ProtocolVersion = 4

// MaxChunkBytes bounds the content one read_chunk or restore_write request
// carries. ChunkBytes is the size the client functions of this package use.
const (
	MaxChunkBytes = 4 << 20
	ChunkBytes    = 1 << 20
)

// Request is one operation on the session. Op selects which fields are read.
type Request struct {
	// Version is the ProtocolVersion the host speaks. A request without one
	// is read as the current version; one with another version is refused.
	Version int `json:"v,omitempty"`
	// Op is one of: exec, read_file, read_bytes, write_file, list_dir, stat,
	// mkdir, remove, snapshot, changes, read_chunk, restore_begin,
	// restore_write, restore_commit, register_commands, register_modules,
	// add_base, set_policy.
	Op string `json:"op"`
	// Script is the shell script of an exec request.
	Script string `json:"script,omitempty"`
	// Stream asks an exec request to hand what the script prints to
	// Options.Output as it prints it, besides the result.
	Stream bool `json:"stream,omitempty"`
	// Path is absolute, or relative to the shell working directory.
	Path    string `json:"path,omitempty"`
	Content string `json:"content,omitempty"`
	// Recursive lets remove delete a non-empty directory.
	Recursive bool `json:"recursive,omitempty"`
	// Snapshot is the state a restore_begin request starts to bring back,
	// in place of the files of the session. Its files are written by
	// restore_write requests and take effect with restore_commit.
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	// Offset and Length select the part of a file a read_chunk request
	// reads, and Offset where a restore_write request writes.
	Offset int64 `json:"offset,omitempty"`
	Length int   `json:"length,omitempty"`
	// Payload is the content a restore_write request writes, or the
	// uncompressed tar archive an add_base request unpacks into the base
	// below Path. It travels outside the JSON: see HandleJSONWithPayload.
	Payload []byte `json:"-"`
	// Since is the generation a changes request starts after: the one of
	// the last ChangeSet or Snapshot the host has dealt with, or 0 for
	// everything.
	Since uint64 `json:"since,omitempty"`
	// Commands lists the host commands a register_commands request adds
	// to the shell.
	Commands []hostcmd.Info `json:"commands,omitempty"`
	// Modules lists the WebAssembly modules of the host a
	// register_modules request adds to the shell as commands.
	Modules []ModuleInfo `json:"modules,omitempty"`
	// Config holds the limits and the policy of the session, for configure,
	// or only its allow, deny and blocked lists, for set_policy.
	Config *Config `json:"config,omitempty"`
}

// Snapshot describes the filesystem and the shell working directory. It does
// not hold shell variables or functions, nor the content of the files, which
// read_chunk requests read and restore_write requests write: content in JSON
// takes several times its size in memory. ReadSnapshot and Restore do both.
type Snapshot struct {
	Dir string `json:"cwd"`
	// Generation is set by a snapshot request: a changes request sent with
	// it as Since returns what happened after the snapshot.
	Generation uint64 `json:"generation"`
	// Entries lists every directory before the entries it contains.
	Entries []SnapshotEntry `json:"entries"`
}

// SnapshotEntry is one file or directory of a Snapshot or of a ChangeSet.
type SnapshotEntry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir,omitempty"`
	// Size is the size of the file content.
	Size int64 `json:"size,omitempty"`
	// ModTime is the modification time, in RFC 3339 format.
	ModTime string `json:"mod_time,omitempty"`
	// Mode holds the permission bits. A snapshot without one leaves the
	// default bits, which is not the same as a mode of zero.
	Mode *uint32 `json:"mode,omitempty"`
}

// ChangeSet lists what changed in the filesystem after a given generation.
// Applying it to a copy of the files as they were at that generation, removals
// first, yields the files as they are at Generation.
type ChangeSet struct {
	// Generation is the value to send as Since in the next changes request.
	Generation uint64 `json:"generation"`
	Dir        string `json:"cwd"`
	// Removed lists paths that no longer exist. A removed directory stands
	// for everything it contained.
	Removed []string `json:"removed"`
	// Upserts lists the files and directories created or modified, each
	// directory before the entries it contains.
	Upserts []SnapshotEntry `json:"upserts"`
}

// Entry describes a file or a directory.
type Entry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time"`
}

// Response is the answer to a Request. OK is false when Error is set.
type Response struct {
	// Version is the ProtocolVersion of the session.
	Version int           `json:"v"`
	OK      bool          `json:"ok"`
	Error   string        `json:"error,omitempty"`
	Result  *shell.Result `json:"result,omitempty"`
	Content *string       `json:"content,omitempty"`
	// Data answers a read_bytes request, base64-encoded in JSON. It is a
	// pointer so that an empty file still yields a "data" field.
	Data    *[]byte `json:"data,omitempty"`
	Entries []Entry `json:"entries,omitempty"`
	Entry   *Entry  `json:"entry,omitempty"`
	// Snapshot answers a snapshot request.
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	// Changes answers a changes request.
	Changes *ChangeSet `json:"changes,omitempty"`
	// Payload is the content a read_chunk request read. It travels outside
	// the JSON: see HandleJSONWithPayload.
	Payload []byte `json:"-"`
	// Generation changes whenever the filesystem does. A host compares it
	// between two responses to know whether a changes request is worth
	// sending. It stays 0 when the filesystem does not track changes.
	Generation uint64 `json:"generation"`
	// Dir is the working directory of the shell after the request.
	Dir string `json:"cwd"`
}

// ModuleInfo declares a WebAssembly module of the host to the shell.
type ModuleInfo struct {
	Name string `json:"name"`
	// Description is shown by the help command.
	Description string `json:"description,omitempty"`
}

// Options configures a session.
type Options struct {
	// FS is the filesystem of the session, its workspace. Nil creates an
	// in-memory one.
	FS vfs.FileSystem
	// Base holds files the shell reads below those of FS, and cannot change:
	// see vfs.Layered. The base takes no part in snapshots, changes,
	// restores and the limits of FS. Nil creates an empty in-memory one,
	// which add_base requests fill. It has no quota of its own: a host
	// that lets untrusted clients send requests filters add_base out, or
	// gives a Base with its own limits.
	Base vfs.FileSystem
	// MaxBytes is the quota of the in-memory filesystem created when FS is
	// nil. Zero means vfs.DefaultMaxBytes.
	MaxBytes int64
	// MaxFiles bounds the files and directories of that filesystem. Zero
	// means vfs.DefaultMaxFiles.
	MaxFiles int
	// Timeout bounds one exec request. Zero means shell.DefaultTimeout.
	Timeout time.Duration
	// Shell holds the other limits of the shell: output size, size of a
	// variable, depth of calls. Its FS and Timeout are replaced by the ones
	// above.
	Shell shell.Options
	// Commands configures the standard commands.
	Commands commands.Options
	// Host runs the commands added by register_commands requests. Nil
	// makes those requests fail.
	Host hostcmd.Func
	// Modules runs WebAssembly modules: those of the host, added by
	// register_modules requests, and the executable files of the session
	// that hold one. Nil makes the requests fail and refuses the files.
	Modules wasi.Host
	// Output receives what the script of an exec request with Stream set
	// prints, as shell.RunOptions.Output does. Nil ignores Stream.
	Output func(stream int, p []byte)
}

// Config is what a host that only speaks the protocol can set of a session:
// the configure request of the WebAssembly module carries one, before any
// other request. A zero field keeps the default.
type Config struct {
	// TimeoutMs bounds one exec request, in milliseconds.
	TimeoutMs int `json:"timeout_ms,omitempty"`
	// MaxOutputBytes bounds each of stdout and stderr.
	MaxOutputBytes int `json:"max_output_bytes,omitempty"`
	// MaxFileBytes is the quota of the filesystem, MaxFiles the number of
	// files and directories it may hold.
	MaxFileBytes int64 `json:"max_file_bytes,omitempty"`
	MaxFiles     int   `json:"max_files,omitempty"`
	// See shell.Options for these.
	MaxValueBytes  int `json:"max_value_bytes,omitempty"`
	MaxWords       int `json:"max_words,omitempty"`
	MaxDepth       int `json:"max_depth,omitempty"`
	MaxScriptBytes int `json:"max_script_bytes,omitempty"`
	MaxCommands    int `json:"max_commands,omitempty"`
	// MaxSortBytes bounds what sort and tail hold in memory.
	MaxSortBytes int `json:"max_sort_bytes,omitempty"`
	// Allow lists the only commands a script may run, when not empty. Deny
	// lists commands it may not run, and wins over Allow. Running a script
	// file counts as running sh.
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
	// Blocked lists texts a script must not contain, see shell.Options.
	Blocked []string `json:"blocked,omitempty"`
}

// Options returns the options of a session configured by c.
func (c Config) Options() Options {
	opts := Options{
		MaxBytes: c.MaxFileBytes,
		MaxFiles: c.MaxFiles,
		Timeout:  time.Duration(c.TimeoutMs) * time.Millisecond,
		Shell: shell.Options{
			MaxOutput:      c.MaxOutputBytes,
			MaxValueBytes:  c.MaxValueBytes,
			MaxWords:       c.MaxWords,
			MaxDepth:       c.MaxDepth,
			MaxScriptBytes: c.MaxScriptBytes,
			MaxCommands:    c.MaxCommands,
			Blocked:        c.Blocked,
		},
		Commands: commands.Options{MaxSortBytes: c.MaxSortBytes},
	}
	opts.Shell.Allow = c.allowFunc()
	return opts
}

// allowFunc returns the shell.Options.Allow of c.Allow and c.Deny, or nil
// when both are empty.
func (c Config) allowFunc() func(name string) bool {
	if len(c.Allow) == 0 && len(c.Deny) == 0 {
		return nil
	}
	allow, deny := map[string]bool{}, map[string]bool{}
	for _, name := range c.Allow {
		allow[name] = true
	}
	for _, name := range c.Deny {
		deny[name] = true
	}
	return func(name string) bool {
		return !deny[name] && (len(allow) == 0 || allow[name])
	}
}

// setPolicy replaces the allow, deny and blocked lists of the session with
// those of c, for the scripts run from then on. The other fields of c must be
// left out: the limits stay those the session was created with.
func (s *Session) setPolicy(c *Config) error {
	if c == nil {
		return fmt.Errorf("set_policy: config is required")
	}
	rest := *c
	rest.Allow, rest.Deny, rest.Blocked = nil, nil, nil
	if !reflect.ValueOf(rest).IsZero() {
		return fmt.Errorf("set_policy: only allow, deny and blocked may change once the session exists")
	}
	s.sh.SetPolicy(c.allowFunc(), c.Blocked)
	return nil
}

// MaxHostStdin bounds the input the shell reads for one host command.
const MaxHostStdin = 4 << 20

// Session is a shell and its filesystem. Its methods can be called from
// several goroutines: requests are handled one after the other, in the order
// they get in. A host command must not send a request to the session that
// runs it: that request would wait for the command to end.
type Session struct {
	// mu is held while a request is handled.
	mu sync.Mutex
	sh *shell.Shell
	// files is the workspace, which snapshots, changes and restores deal
	// with, and base the files shown below it. The shell sees both.
	files   vfs.FileSystem
	base    vfs.FileSystem
	host    hostcmd.Func
	modules wasi.Host
	output  func(stream int, p []byte)
	// hostCommands holds the names added by register_commands and
	// register_modules.
	hostCommands map[string]bool
	// staged is the restore under way, between restore_begin and
	// restore_commit.
	staged *staging
	// maxBytes and maxFiles bound the filesystem a restore stages, when the
	// one of the session is not vfs.Replaceable. They are those of the
	// filesystem the session created, or none for one the caller gave: its
	// own limits apply when the staged files are copied into it.
	maxBytes int64
	maxFiles int
}

// NewSession creates a session with the standard commands registered.
func NewSession(opts Options) (*Session, error) {
	if opts.FS == nil {
		opts.FS = vfs.NewMemory(vfs.MemoryOptions{MaxBytes: opts.MaxBytes, MaxFiles: opts.MaxFiles})
	} else {
		opts.MaxBytes, opts.MaxFiles = 1<<62, maxInt
	}
	if opts.Base == nil {
		// Bounded by the memory of the module, as the host chooses what
		// goes in.
		opts.Base = vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1 << 62, MaxFiles: maxInt, MaxPathBytes: 1 << 62})
	}
	if opts.Modules != nil {
		modules := opts.Modules
		opts.Shell.RunWasm = func(ctx context.Context, c *shell.Call, code []byte) int {
			return wasi.Run(ctx, modules, wasi.FromCode(code), c)
		}
	}
	opts.Shell.FS, opts.Shell.Timeout = vfs.NewLayered(opts.Base, opts.FS), opts.Timeout
	sh, err := shell.New(opts.Shell)
	if err != nil {
		return nil, err
	}
	commands.RegisterWith(sh, opts.Commands)
	return &Session{sh: sh, files: opts.FS, base: opts.Base, host: opts.Host, modules: opts.Modules, output: opts.Output, hostCommands: map[string]bool{}, maxBytes: opts.MaxBytes, maxFiles: opts.MaxFiles}, nil
}

// Shell returns the underlying shell, to register more commands before the
// first request. The shell is not safe for concurrent use: once requests are
// being handled, go through them.
func (s *Session) Shell() *shell.Shell { return s.sh }

// HandleJSON decodes a request, runs it and encodes the response.
func (s *Session) HandleJSON(data []byte) []byte {
	out, _ := s.HandleJSONWithPayload(data, nil)
	return out
}

// HandleJSONWithPayload is HandleJSON for the requests and responses that
// carry raw bytes besides their JSON: payload is the Payload of the request,
// and the one of the response is returned with it.
func (s *Session) HandleJSONWithPayload(data, payload []byte) ([]byte, []byte) {
	res := s.handleJSON(data, payload)
	out, err := json.Marshal(res)
	if err != nil {
		return []byte(fmt.Sprintf(`{"v":%d,"ok":false,"error":"could not encode the response"}`, ProtocolVersion)), nil
	}
	return out, res.Payload
}

func (s *Session) handleJSON(data, payload []byte) Response {
	var req Request
	var res Response
	if err := json.Unmarshal(data, &req); err != nil {
		res = Response{Version: ProtocolVersion, Error: "invalid request: " + err.Error()}
	} else {
		req.Payload = payload
		res = s.Handle(context.Background(), req)
	}
	return res
}

// Handle runs one request.
func (s *Session) Handle(ctx context.Context, req Request) Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	var res Response
	var err error
	if req.Version != 0 && req.Version != ProtocolVersion {
		err = fmt.Errorf("unsupported protocol version %d: this session speaks version %d", req.Version, ProtocolVersion)
	} else {
		res, err = s.handle(ctx, req)
	}
	res.Version = ProtocolVersion
	if err != nil {
		res = Response{Version: ProtocolVersion, Error: err.Error()}
	} else {
		res.OK = true
	}
	if tracker, ok := s.files.(vfs.ChangeTracker); ok {
		res.Generation = tracker.Generation()
	}
	res.Dir = s.sh.Dir()
	return res
}

func (s *Session) handle(ctx context.Context, req Request) (Response, error) {
	fsys := s.sh.FS()
	switch req.Op {
	case "exec":
		var run shell.RunOptions
		if req.Stream {
			run.Output = s.output
		}
		result := s.sh.RunWith(ctx, req.Script, run)
		return Response{Result: &result}, nil
	case "snapshot":
		snapshot, err := s.snapshot()
		return Response{Snapshot: snapshot}, err
	case "restore_begin":
		if req.Snapshot == nil {
			return Response{}, fmt.Errorf("restore_begin: snapshot is required")
		}
		return Response{}, s.restoreBegin(req.Snapshot)
	case "restore_write":
		return Response{}, s.restoreWrite(req.Path, req.Offset, req.Payload)
	case "restore_commit":
		return Response{}, s.restoreCommit(ctx)
	case "changes":
		changes, err := s.changes(req.Since)
		return Response{Changes: changes}, err
	case "register_commands":
		return Response{}, s.registerCommands(req.Commands)
	case "register_modules":
		return Response{}, s.registerModules(req.Modules)
	case "configure":
		return Response{}, fmt.Errorf("configure: the session exists already, send it before any other request")
	case "set_policy":
		return Response{}, s.setPolicy(req.Config)
	case "add_base":
		return Response{}, s.addBase(req.Path, req.Payload)
	}
	if req.Path == "" {
		return Response{}, fmt.Errorf("%s: path is required", req.Op)
	}
	p := (&shell.Call{Dir: s.sh.Dir()}).Path(req.Path)

	switch req.Op {
	case "read_file":
		data, err := vfs.ReadFile(fsys, p)
		if err != nil {
			return Response{}, err
		}
		if !utf8.Valid(data) {
			return Response{}, fmt.Errorf("read_file %s: not a UTF-8 text file", p)
		}
		content := string(data)
		return Response{Content: &content}, nil

	case "read_chunk":
		data, err := readChunk(fsys, p, req.Offset, req.Length)
		return Response{Payload: data}, err

	case "read_bytes":
		data, err := vfs.ReadFile(fsys, p)
		if err != nil {
			return Response{}, err
		}
		if data == nil {
			// A nil slice would be encoded as null instead of "".
			data = []byte{}
		}
		return Response{Data: &data}, nil

	case "write_file":
		if err := vfs.MkdirAll(fsys, dirOf(p), 0o755); err != nil {
			return Response{}, err
		}
		if err := vfs.WriteFile(fsys, p, []byte(req.Content), 0o644); err != nil {
			return Response{}, err
		}
		return s.statResponse(p)

	case "list_dir":
		entries, err := fsys.ReadDir(p)
		if err != nil {
			return Response{}, err
		}
		res := Response{Entries: make([]Entry, 0, len(entries))}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				return Response{}, err
			}
			res.Entries = append(res.Entries, describe(vfs.Clean(p+"/"+entry.Name()), info))
		}
		return res, nil

	case "stat":
		return s.statResponse(p)

	case "mkdir":
		if err := vfs.MkdirAll(fsys, p, 0o755); err != nil {
			return Response{}, err
		}
		return s.statResponse(p)

	case "remove":
		if p == "/" {
			return Response{}, fmt.Errorf("remove: refusing to remove /")
		}
		if req.Recursive {
			return Response{}, vfs.RemoveAll(fsys, p)
		}
		return Response{}, fsys.Remove(p)
	}
	return Response{}, fmt.Errorf("unknown op %q", req.Op)
}

// registerCommands adds host commands to the shell. A host command cannot
// take the name of a command of the shell itself, or it could stand in for
// cat or rm.
func (s *Session) registerCommands(infos []hostcmd.Info) error {
	if s.host == nil {
		return errors.New("register_commands: this session has no host to run commands")
	}
	if err := s.checkNames("register_commands", infos); err != nil {
		return err
	}
	for _, info := range infos {
		s.hostCommands[info.Name] = true
		s.sh.Register(info.Name, s.hostCommand(info))
		s.sh.Describe(info.Name, info.Description)
	}
	return nil
}

// checkNames refuses names a host cannot give its commands.
func (s *Session) checkNames(op string, infos []hostcmd.Info) error {
	seen := map[string]bool{}
	for _, info := range infos {
		if info.Name == "" || strings.ContainsAny(info.Name, "/ \t\n") {
			return fmt.Errorf("%s: invalid command name %q", op, info.Name)
		}
		if seen[info.Name] {
			return fmt.Errorf("%s: %s is listed twice", op, info.Name)
		}
		seen[info.Name] = true
		// A builtin of the interpreter runs before any command of that name.
		if shell.IsBuiltin(info.Name) || s.sh.Has(info.Name) && !s.hostCommands[info.Name] {
			return fmt.Errorf("%s: %s is already a command of the shell", op, info.Name)
		}
	}
	return nil
}

// registerModules adds the modules of the host to the shell, as commands,
// under the same rules as host commands.
func (s *Session) registerModules(infos []ModuleInfo) error {
	if s.modules == nil {
		return errors.New("register_modules: this session has no host to run modules")
	}
	commands := make([]hostcmd.Info, len(infos))
	for i, info := range infos {
		commands[i] = hostcmd.Info{Name: info.Name, Description: info.Description}
	}
	if err := s.checkNames("register_modules", commands); err != nil {
		return err
	}
	for _, info := range infos {
		s.hostCommands[info.Name] = true
		s.sh.Register(info.Name, wasi.Command(s.modules, info.Name))
		s.sh.Describe(info.Name, info.Description)
	}
	return nil
}

// hostCommand returns the shell command that hands its call to the host.
func (s *Session) hostCommand(info hostcmd.Info) shell.Command {
	return func(ctx context.Context, c *shell.Call) int {
		call := hostcmd.Call{Name: info.Name, Args: c.Args[1:], Dir: c.Dir}
		if info.Stdin {
			stdin, err := io.ReadAll(io.LimitReader(c.Stdin, MaxHostStdin+1))
			if err != nil {
				c.Errorf("could not read the input: %v", err)
				return 1
			}
			if len(stdin) > MaxHostStdin {
				c.Errorf("the input is larger than %d bytes", MaxHostStdin)
				return 1
			}
			call.Stdin = stdin
		}
		result := s.host(ctx, call)
		// A reader that is gone does not change how the command ended.
		_, _ = c.Stdout.Write(result.Stdout)
		_, _ = c.Stderr.Write(result.Stderr)
		if result.Error != "" {
			c.Errorf("%s", result.Error)
			if result.ExitCode == 0 {
				return 1
			}
		}
		if result.ExitCode < 0 || result.ExitCode > 255 {
			return 1
		}
		return result.ExitCode
	}
}

func describe(p string, info fs.FileInfo) Entry {
	return Entry{
		Name:    info.Name(),
		Path:    p,
		IsDir:   info.IsDir(),
		Size:    info.Size(),
		ModTime: info.ModTime().UTC().Format(time.RFC3339),
	}
}

func (s *Session) statResponse(p string) (Response, error) {
	info, err := s.sh.FS().Stat(p)
	if err != nil {
		return Response{}, err
	}
	entry := describe(p, info)
	return Response{Entry: &entry}, nil
}

// snapshotEntry describes one file or directory.
func snapshotEntry(p string, info fs.FileInfo) SnapshotEntry {
	mode := uint32(info.Mode().Perm())
	item := SnapshotEntry{
		Path:    p,
		IsDir:   info.IsDir(),
		ModTime: info.ModTime().UTC().Format(time.RFC3339Nano),
		Mode:    &mode,
	}
	if !info.IsDir() {
		item.Size = info.Size()
	}
	return item
}

// readChunk reads at most length bytes of the file p from offset.
func readChunk(fsys vfs.FileSystem, p string, offset int64, length int) ([]byte, error) {
	if offset < 0 {
		return nil, fmt.Errorf("read_chunk %s: offset must not be negative", p)
	}
	if length < 0 || length > MaxChunkBytes {
		return nil, fmt.Errorf("read_chunk %s: length must be between 0 and %d", p, MaxChunkBytes)
	}
	if length == 0 {
		length = ChunkBytes
	}
	f, err := fsys.OpenFile(p, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("read_chunk %s: %w", p, vfs.ErrIsDir)
	}
	if offset >= info.Size() {
		return []byte{}, nil
	}
	buf := make([]byte, min(int64(length), info.Size()-offset))
	var n int
	if at, ok := f.(io.ReaderAt); ok {
		n, err = at.ReadAt(buf, offset)
	} else {
		if _, err = io.CopyN(io.Discard, f, offset); err == nil {
			n, err = io.ReadFull(f, buf)
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil
	}
	return buf[:n], err
}

// addBase unpacks the tar archive into the base, below dir.
func (s *Session) addBase(dir string, archive []byte) error {
	if !strings.HasPrefix(dir, "/") {
		return fmt.Errorf("add_base: path must be absolute, got %q", dir)
	}
	if len(archive) >= 2 && archive[0] == 0x1f && archive[1] == 0x8b {
		// Gunzipping is the work of the host, which keeps the module small:
		// hardness.js and wasmhost do it.
		return errors.New("add_base: the archive is gzipped, send it uncompressed")
	}
	if err := vfs.ExtractTar(s.base, dir, bytes.NewReader(archive)); err != nil {
		return fmt.Errorf("add_base: %w", err)
	}
	return nil
}

// snapshot copies the files of the workspace.
func (s *Session) snapshot() (*Snapshot, error) {
	fsys := s.files
	snapshot := &Snapshot{Dir: s.sh.Dir(), Entries: []SnapshotEntry{}}
	if tracker, ok := fsys.(vfs.ChangeTracker); ok {
		snapshot.Generation = tracker.Generation()
	}
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := fsys.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			p := vfs.Clean(dir + "/" + entry.Name())
			info, err := entry.Info()
			if err != nil {
				return err
			}
			snapshot.Entries = append(snapshot.Entries, snapshotEntry(p, info))
			if entry.IsDir() {
				if err := walk(p); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return snapshot, walk("/")
}

// changes describes what happened to the filesystem after generation since.
func (s *Session) changes(since uint64) (*ChangeSet, error) {
	fsys := s.files
	tracker, ok := fsys.(vfs.ChangeTracker)
	if !ok {
		return nil, errors.New("changes: this filesystem does not track changes")
	}
	set := &ChangeSet{
		Generation: tracker.Generation(),
		Dir:        s.sh.Dir(),
		Removed:    []string{},
		Upserts:    []SnapshotEntry{},
	}
	// Paths come sorted, so a directory precedes what it contains.
	for _, p := range tracker.ChangedSince(since) {
		info, err := fsys.Stat(p)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, vfs.ErrNotDir) {
			set.Removed = append(set.Removed, p)
			continue
		}
		if err != nil {
			return nil, err
		}
		set.Upserts = append(set.Upserts, snapshotEntry(p, info))
	}
	return set, nil
}

// staging is a restore under way: the files it brings back are written into
// a filesystem of their own, which takes the place of the one of the session
// at restore_commit. Until then the session keeps its files.
type staging struct {
	fs      *vfs.Memory
	dir     string
	entries []SnapshotEntry
	// files maps the path of each file to its size and the bytes written.
	files map[string]*stagedFile
}

type stagedFile struct{ size, written int64 }

// restoreBegin starts a restore: it creates the directories and the files of
// the snapshot, each file at its final size, which checks the quota before
// any content travels. A restore already under way is dropped.
func (s *Session) restoreBegin(snapshot *Snapshot) error {
	s.staged = nil
	var staged *vfs.Memory
	if live, ok := s.files.(vfs.Replaceable); ok {
		staged = live.Sibling()
	} else {
		staged = vfs.NewMemory(vfs.MemoryOptions{MaxBytes: s.maxBytes, MaxFiles: s.maxFiles, MaxPathBytes: 1 << 62})
	}
	st := &staging{fs: staged, dir: snapshot.Dir, entries: snapshot.Entries, files: map[string]*stagedFile{}}
	for _, entry := range snapshot.Entries {
		p := vfs.Clean(entry.Path)
		switch {
		case p == "/":
			continue
		case entry.Size < 0 || entry.IsDir && entry.Size != 0:
			return fmt.Errorf("restore_begin %s: invalid size %d", p, entry.Size)
		case entry.IsDir:
			if err := vfs.MkdirAll(staged, p, 0o755); err != nil {
				return fmt.Errorf("restore_begin: %w", err)
			}
			continue
		}
		if err := vfs.MkdirAll(staged, dirOf(p), 0o755); err != nil {
			return fmt.Errorf("restore_begin: %w", err)
		}
		if err := createSized(staged, p, entry.Size); err != nil {
			return fmt.Errorf("restore_begin: %w", err)
		}
		st.files[p] = &stagedFile{size: entry.Size}
	}
	s.staged = st
	return nil
}

// createSized creates the file p, or empties it, then sets its size.
func createSized(fsys vfs.FileSystem, p string, size int64) error {
	f, err := fsys.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if size == 0 {
		return nil
	}
	return f.(interface{ Truncate(int64) error }).Truncate(size)
}

// restoreWrite writes the next part of a file of the restore under way: the
// parts of a file come in order, without gaps.
func (s *Session) restoreWrite(p string, offset int64, data []byte) error {
	if s.staged == nil {
		return errors.New("restore_write: no restore under way, send restore_begin first")
	}
	p = vfs.Clean(p)
	file := s.staged.files[p]
	switch {
	case file == nil:
		return fmt.Errorf("restore_write %s: not a file of the snapshot", p)
	case len(data) > MaxChunkBytes:
		return fmt.Errorf("restore_write %s: a part holds at most %d bytes", p, MaxChunkBytes)
	case offset != file.written:
		return fmt.Errorf("restore_write %s: the next part starts at %d, not %d", p, file.written, offset)
	case offset+int64(len(data)) > file.size:
		return fmt.Errorf("restore_write %s: the snapshot gives it %d bytes", p, file.size)
	}
	f, err := s.staged.fs.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("restore_write: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.(io.WriterAt).WriteAt(data, offset); err != nil {
		return fmt.Errorf("restore_write: %w", err)
	}
	file.written += int64(len(data))
	return nil
}

// restoreCommit puts the files of the restore under way in place of those of
// the session. The shell moves to the working directory of the snapshot, or
// to its home when that directory is not in the snapshot. Shell variables
// and functions are left as they are.
//
// The home directory and /tmp are created when the snapshot holds nothing at
// their paths, as in a new session. When the files cannot be put in place,
// the session keeps its own. Every path, before and after, counts as
// changed for the next changes request.
func (s *Session) restoreCommit(ctx context.Context) error {
	st := s.staged
	if st == nil {
		return errors.New("restore_commit: no restore under way, send restore_begin first")
	}
	s.staged = nil
	for p, file := range st.files {
		if file.written != file.size {
			return fmt.Errorf("restore_commit %s: %d of its %d bytes were written", p, file.written, file.size)
		}
	}
	for dir, perm := range map[string]fs.FileMode{s.sh.Home(): 0o755, "/tmp": 0o777} {
		if _, err := st.fs.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		// A file among the parents: the snapshot has it that way.
		if err := vfs.MkdirAll(st.fs, dir, perm); err != nil && !errors.Is(err, vfs.ErrNotDir) {
			return fmt.Errorf("restore_commit: %w", err)
		}
	}
	// Modes and times go last: writing into a directory changes its time.
	for _, entry := range st.entries {
		p := vfs.Clean(entry.Path)
		if p == "/" {
			continue
		}
		if entry.Mode != nil {
			if err := st.fs.Chmod(p, fs.FileMode(*entry.Mode)); err != nil {
				return fmt.Errorf("restore_commit: %w", err)
			}
		}
		if mtime, err := time.Parse(time.RFC3339Nano, entry.ModTime); err == nil {
			if err := st.fs.Chtimes(p, mtime); err != nil {
				return fmt.Errorf("restore_commit: %w", err)
			}
		}
	}
	if err := s.replaceFiles(st.fs); err != nil {
		return fmt.Errorf("restore_commit: %w", err)
	}
	// A shell can remove the directory it is in, so a snapshot can name one
	// that it does not hold, and it can hold a file where the home was.
	for _, dir := range []string{st.dir, s.sh.Home()} {
		if info, err := s.sh.FS().Stat(vfs.Clean(dir)); dir != "" && err == nil && info.IsDir() {
			return s.sh.Chdir(ctx, dir)
		}
	}
	return s.sh.Chdir(ctx, "/")
}

// replaceFiles puts the tree of staged in place of the files of the session.
func (s *Session) replaceFiles(staged *vfs.Memory) error {
	live := s.files
	if replaceable, ok := live.(vfs.Replaceable); ok {
		return replaceable.ReplaceWith(staged)
	}
	// Another filesystem is rewritten, after a copy of it that brings it
	// back if the new files do not fit.
	previous := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1 << 62, MaxFiles: maxInt, MaxPathBytes: 1 << 62})
	if err := copyTree(previous, live); err != nil {
		return err
	}
	if err := copyTree(live, staged); err != nil {
		if rerr := copyTree(live, previous); rerr != nil {
			return errors.Join(err, fmt.Errorf("bringing the files back: %w", rerr))
		}
		return err
	}
	return nil
}

const maxInt = int(^uint(0) >> 1)

// copyTree empties dst, then copies the files of src into it, with their
// modes and times.
func copyTree(dst, src vfs.FileSystem) error {
	existing, err := dst.ReadDir("/")
	if err != nil {
		return err
	}
	for _, entry := range existing {
		if err := vfs.RemoveAll(dst, "/"+entry.Name()); err != nil {
			return err
		}
	}
	var entries []SnapshotEntry
	var walk func(dir string) error
	walk = func(dir string) error {
		children, err := src.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, child := range children {
			p := vfs.Clean(dir + "/" + child.Name())
			info, err := child.Info()
			if err != nil {
				return err
			}
			entries = append(entries, snapshotEntry(p, info))
			if info.IsDir() {
				if err := dst.Mkdir(p, 0o755); err != nil {
					return err
				}
				if err := walk(p); err != nil {
					return err
				}
				continue
			}
			if err := copyFile(dst, src, p); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk("/"); err != nil {
		return err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		if err := dst.Chmod(entry.Path, fs.FileMode(*entry.Mode)); err != nil {
			return err
		}
		mtime, _ := time.Parse(time.RFC3339Nano, entry.ModTime)
		if err := dst.Chtimes(entry.Path, mtime); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(dst, src vfs.FileSystem, p string) error {
	in, err := src.OpenFile(p, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := dst.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func dirOf(p string) string {
	for i := len(p) - 1; i > 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "/"
}
