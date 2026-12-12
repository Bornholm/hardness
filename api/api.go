// Package api exposes a shell session through JSON requests and responses.
//
// It is the boundary used by hosts that cannot call Go directly, such as the
// WebAssembly module loaded by a browser.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/hostcmd"
	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// ProtocolVersion is the version of the requests and responses of this
// package, and of the functions the WebAssembly module exports and imports.
// It changes when a host written for the previous one would stop working.
const ProtocolVersion = 1

// Request is one operation on the session. Op selects which fields are read.
type Request struct {
	// Version is the ProtocolVersion the host speaks. A request without one
	// is read as the current version; one with another version is refused.
	Version int `json:"v,omitempty"`
	// Op is one of: exec, read_file, read_bytes, write_file, list_dir, stat,
	// mkdir, remove, snapshot, restore, changes, register_commands.
	Op string `json:"op"`
	// Script is the shell script of an exec request.
	Script string `json:"script,omitempty"`
	// Path is absolute, or relative to the shell working directory.
	Path    string `json:"path,omitempty"`
	Content string `json:"content,omitempty"`
	// Recursive lets remove delete a non-empty directory.
	Recursive bool `json:"recursive,omitempty"`
	// Snapshot is the state a restore request brings back, in place of
	// the files of the session.
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	// Since is the generation a changes request starts after: the one of
	// the last ChangeSet or Snapshot the host has dealt with, or 0 for
	// everything.
	Since uint64 `json:"since,omitempty"`
	// Commands lists the host commands a register_commands request adds
	// to the shell.
	Commands []hostcmd.Info `json:"commands,omitempty"`
	// Config holds the limits and the policy of the session, for configure.
	Config *Config `json:"config,omitempty"`
}

// Snapshot is a copy of the filesystem and of the shell working directory.
// It does not hold shell variables or functions.
type Snapshot struct {
	Dir string `json:"cwd"`
	// Generation is set by a snapshot request: a changes request sent with
	// it as Since returns what happened after the snapshot.
	Generation uint64 `json:"generation,omitempty"`
	// Entries lists every directory before the entries it contains.
	Entries []SnapshotEntry `json:"entries"`
}

// SnapshotEntry is one file or directory of a Snapshot or of a ChangeSet.
type SnapshotEntry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir,omitempty"`
	// Data is the file content, base64-encoded in JSON.
	Data []byte `json:"data,omitempty"`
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
	// Generation changes whenever the filesystem does. A host compares it
	// between two responses to know whether a changes request is worth
	// sending. It stays 0 when the filesystem does not track changes.
	Generation uint64 `json:"generation"`
	// Dir is the working directory of the shell after the request.
	Dir string `json:"cwd"`
}

// Options configures a session.
type Options struct {
	// FS is the filesystem of the session. Nil creates an in-memory one.
	FS vfs.FileSystem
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
	if len(c.Allow) > 0 || len(c.Deny) > 0 {
		allow, deny := map[string]bool{}, map[string]bool{}
		for _, name := range c.Allow {
			allow[name] = true
		}
		for _, name := range c.Deny {
			deny[name] = true
		}
		opts.Shell.Allow = func(name string) bool {
			return !deny[name] && (len(allow) == 0 || allow[name])
		}
	}
	return opts
}

// MaxHostStdin bounds the input the shell reads for one host command.
const MaxHostStdin = 4 << 20

// Session is a shell and its filesystem. Its methods can be called from
// several goroutines: requests are handled one after the other, in the order
// they get in. A host command must not send a request to the session that
// runs it: that request would wait for the command to end.
type Session struct {
	// mu is held while a request is handled.
	mu   sync.Mutex
	sh   *shell.Shell
	host hostcmd.Func
	// hostCommands holds the names added by register_commands.
	hostCommands map[string]bool
}

// NewSession creates a session with the standard commands registered.
func NewSession(opts Options) (*Session, error) {
	if opts.FS == nil {
		opts.FS = vfs.NewMemory(vfs.MemoryOptions{MaxBytes: opts.MaxBytes, MaxFiles: opts.MaxFiles})
	}
	opts.Shell.FS, opts.Shell.Timeout = opts.FS, opts.Timeout
	sh, err := shell.New(opts.Shell)
	if err != nil {
		return nil, err
	}
	commands.RegisterWith(sh, opts.Commands)
	return &Session{sh: sh, host: opts.Host, hostCommands: map[string]bool{}}, nil
}

// Shell returns the underlying shell, to register more commands before the
// first request. The shell is not safe for concurrent use: once requests are
// being handled, go through them.
func (s *Session) Shell() *shell.Shell { return s.sh }

// HandleJSON decodes a request, runs it and encodes the response.
func (s *Session) HandleJSON(data []byte) []byte {
	var req Request
	var res Response
	if err := json.Unmarshal(data, &req); err != nil {
		res = Response{Version: ProtocolVersion, Error: "invalid request: " + err.Error()}
	} else {
		res = s.Handle(context.Background(), req)
	}
	out, err := json.Marshal(res)
	if err != nil {
		return []byte(fmt.Sprintf(`{"v":%d,"ok":false,"error":"could not encode the response"}`, ProtocolVersion))
	}
	return out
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
	if tracker, ok := s.sh.FS().(vfs.ChangeTracker); ok {
		res.Generation = tracker.Generation()
	}
	res.Dir = s.sh.Dir()
	return res
}

func (s *Session) handle(ctx context.Context, req Request) (Response, error) {
	fsys := s.sh.FS()
	switch req.Op {
	case "exec":
		result := s.sh.Run(ctx, req.Script)
		return Response{Result: &result}, nil
	case "snapshot":
		snapshot, err := s.snapshot()
		return Response{Snapshot: snapshot}, err
	case "restore":
		if req.Snapshot == nil {
			return Response{}, fmt.Errorf("restore: snapshot is required")
		}
		return Response{}, s.restore(ctx, req.Snapshot)
	case "changes":
		changes, err := s.changes(req.Since)
		return Response{Changes: changes}, err
	case "register_commands":
		return Response{}, s.registerCommands(req.Commands)
	case "configure":
		return Response{}, fmt.Errorf("configure: the session exists already, send it before any other request")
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
	seen := map[string]bool{}
	for _, info := range infos {
		if info.Name == "" || strings.ContainsAny(info.Name, "/ \t\n") {
			return fmt.Errorf("register_commands: invalid command name %q", info.Name)
		}
		if seen[info.Name] {
			return fmt.Errorf("register_commands: %s is listed twice", info.Name)
		}
		seen[info.Name] = true
		// A builtin of the interpreter runs before any command of that name.
		if shell.IsBuiltin(info.Name) || s.sh.Has(info.Name) && !s.hostCommands[info.Name] {
			return fmt.Errorf("register_commands: %s is already a command of the shell", info.Name)
		}
	}
	for _, info := range infos {
		s.hostCommands[info.Name] = true
		s.sh.Register(info.Name, s.hostCommand(info))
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

// copyEntry copies one file or directory.
func (s *Session) copyEntry(p string, info fs.FileInfo) (SnapshotEntry, error) {
	mode := uint32(info.Mode().Perm())
	item := SnapshotEntry{
		Path:    p,
		IsDir:   info.IsDir(),
		ModTime: info.ModTime().UTC().Format(time.RFC3339Nano),
		Mode:    &mode,
	}
	if info.IsDir() {
		return item, nil
	}
	data, err := vfs.ReadFile(s.sh.FS(), p)
	item.Data = data
	return item, err
}

// snapshot copies the whole filesystem.
func (s *Session) snapshot() (*Snapshot, error) {
	fsys := s.sh.FS()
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
			item, err := s.copyEntry(p, info)
			if err != nil {
				return err
			}
			snapshot.Entries = append(snapshot.Entries, item)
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
	fsys := s.sh.FS()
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
		item, err := s.copyEntry(p, info)
		if err != nil {
			return nil, err
		}
		set.Upserts = append(set.Upserts, item)
	}
	return set, nil
}

// restore replaces the filesystem with the content of a snapshot: what the
// snapshot does not hold is removed. The shell moves to the working directory
// of the snapshot, or to its home when that directory is not in the snapshot.
// Shell variables and functions are left as they are.
//
// The home directory and /tmp are created when the snapshot holds nothing at
// their paths, as in a new session.
//
// When the snapshot cannot be applied, because it exceeds the quota or holds
// a file where another entry needs a directory, the files come back as they
// were and the error is returned. Both the restore and its undoing rewrite
// every file, so the next changes request reports all of them.
func (s *Session) restore(ctx context.Context, snapshot *Snapshot) error {
	previous, err := s.snapshot()
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	if err := s.replace(snapshot, true); err != nil {
		if rerr := s.replace(previous, false); rerr != nil {
			return fmt.Errorf("restore: %w", errors.Join(err, fmt.Errorf("bringing the files back: %w", rerr)))
		}
		return fmt.Errorf("restore: %w", err)
	}
	// A shell can remove the directory it is in, so a snapshot can name one
	// that it does not hold, and it can hold a file where the home was.
	for _, dir := range []string{snapshot.Dir, s.sh.Home()} {
		if info, err := s.sh.FS().Stat(vfs.Clean(dir)); dir != "" && err == nil && info.IsDir() {
			return s.sh.Chdir(ctx, dir)
		}
	}
	return s.sh.Chdir(ctx, "/")
}

// replace empties the filesystem and writes the entries of a snapshot. With
// base, it then creates the home directory and /tmp where nothing has their
// path.
func (s *Session) replace(snapshot *Snapshot, base bool) error {
	fsys := s.sh.FS()
	existing, err := fsys.ReadDir("/")
	if err != nil {
		return err
	}
	for _, entry := range existing {
		if err := vfs.RemoveAll(fsys, "/"+entry.Name()); err != nil {
			return err
		}
	}
	for _, entry := range snapshot.Entries {
		p := vfs.Clean(entry.Path)
		if p == "/" {
			continue
		}
		if entry.IsDir {
			if err := vfs.MkdirAll(fsys, p, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := vfs.MkdirAll(fsys, dirOf(p), 0o755); err != nil {
			return err
		}
		if err := vfs.WriteFile(fsys, p, entry.Data, 0o644); err != nil {
			return err
		}
	}
	if base {
		for dir, perm := range map[string]fs.FileMode{s.sh.Home(): 0o755, "/tmp": 0o777} {
			if _, err := fsys.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			// A file among the parents: the snapshot has it that way.
			if err := vfs.MkdirAll(fsys, dir, perm); err != nil && !errors.Is(err, vfs.ErrNotDir) {
				return err
			}
		}
	}
	// Modes and times go last: writing into a directory changes its time.
	for _, entry := range snapshot.Entries {
		p := vfs.Clean(entry.Path)
		if p == "/" {
			continue
		}
		if entry.Mode != nil {
			if err := fsys.Chmod(p, fs.FileMode(*entry.Mode)); err != nil {
				return err
			}
		}
		mtime, err := time.Parse(time.RFC3339Nano, entry.ModTime)
		if err != nil {
			continue
		}
		if err := fsys.Chtimes(p, mtime); err != nil {
			return err
		}
	}
	return nil
}

func dirOf(p string) string {
	for i := len(p) - 1; i > 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "/"
}
