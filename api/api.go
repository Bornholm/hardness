// Package api exposes a shell session through JSON requests and responses.
//
// It is the boundary used by hosts that cannot call Go directly, such as the
// WebAssembly module loaded by a browser.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/bornholm/leash2/commands"
	"github.com/bornholm/leash2/shell"
	"github.com/bornholm/leash2/vfs"
)

// Request is one operation on the session. Op selects which fields are read.
type Request struct {
	// Op is one of: exec, read_file, read_bytes, write_file, list_dir, stat,
	// mkdir, remove, snapshot, restore.
	Op string `json:"op"`
	// Script is the shell script of an exec request.
	Script string `json:"script,omitempty"`
	// Path is absolute, or relative to the shell working directory.
	Path    string `json:"path,omitempty"`
	Content string `json:"content,omitempty"`
	// Recursive lets remove delete a non-empty directory.
	Recursive bool `json:"recursive,omitempty"`
	// Snapshot is the state a restore request brings back.
	Snapshot *Snapshot `json:"snapshot,omitempty"`
}

// Snapshot is a copy of the filesystem and of the shell working directory.
// It does not hold shell variables or functions.
type Snapshot struct {
	Dir string `json:"cwd"`
	// Entries lists every directory before the entries it contains.
	Entries []SnapshotEntry `json:"entries"`
}

// SnapshotEntry is one file or directory of a Snapshot.
type SnapshotEntry struct {
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir,omitempty"`
	// Data is the file content, base64-encoded in JSON.
	Data []byte `json:"data,omitempty"`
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
	// Generation changes whenever the filesystem does. A host compares it
	// between two responses to know whether a new snapshot is worth taking.
	Generation uint64 `json:"generation"`
}

// Options configures a session.
type Options struct {
	// MaxBytes is the filesystem quota. Zero means vfs.DefaultMaxBytes.
	MaxBytes int64
	// Timeout bounds one exec request. Zero means shell.DefaultTimeout.
	Timeout time.Duration
}

// Session is a shell and its filesystem.
type Session struct {
	sh *shell.Shell
}

// NewSession creates a session with the standard commands registered.
func NewSession(opts Options) (*Session, error) {
	sh, err := shell.New(shell.Options{
		FS:      vfs.New(vfs.Options{MaxBytes: opts.MaxBytes}),
		Timeout: opts.Timeout,
	})
	if err != nil {
		return nil, err
	}
	commands.Register(sh)
	return &Session{sh: sh}, nil
}

// Shell returns the underlying shell, to register more commands.
func (s *Session) Shell() *shell.Shell { return s.sh }

// HandleJSON decodes a request, runs it and encodes the response.
func (s *Session) HandleJSON(data []byte) []byte {
	var req Request
	var res Response
	if err := json.Unmarshal(data, &req); err != nil {
		res = Response{Error: "invalid request: " + err.Error()}
	} else {
		res = s.Handle(context.Background(), req)
	}
	out, err := json.Marshal(res)
	if err != nil {
		return []byte(`{"ok":false,"error":"could not encode the response"}`)
	}
	return out
}

// Handle runs one request.
func (s *Session) Handle(ctx context.Context, req Request) Response {
	res, err := s.handle(ctx, req)
	if err != nil {
		res = Response{Error: err.Error()}
	} else {
		res.OK = true
	}
	res.Generation = s.sh.FS().Generation()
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
	}
	if req.Path == "" {
		return Response{}, fmt.Errorf("%s: path is required", req.Op)
	}
	p := (&shell.Call{Dir: s.sh.Dir()}).Path(req.Path)

	switch req.Op {
	case "read_file":
		data, err := fsys.ReadFile(p)
		if err != nil {
			return Response{}, err
		}
		if !utf8.Valid(data) {
			return Response{}, fmt.Errorf("read_file %s: not a UTF-8 text file", p)
		}
		content := string(data)
		return Response{Content: &content}, nil

	case "read_bytes":
		data, err := fsys.ReadFile(p)
		if err != nil {
			return Response{}, err
		}
		if data == nil {
			// A nil slice would be encoded as null instead of "".
			data = []byte{}
		}
		return Response{Data: &data}, nil

	case "write_file":
		if err := fsys.MkdirAll(dirOf(p), 0o755); err != nil {
			return Response{}, err
		}
		if err := fsys.WriteFile(p, []byte(req.Content), 0o644); err != nil {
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
			info, _ := entry.Info()
			res.Entries = append(res.Entries, Entry{
				Name:    entry.Name(),
				Path:    vfs.Clean(p + "/" + entry.Name()),
				IsDir:   entry.IsDir(),
				Size:    info.Size(),
				ModTime: info.ModTime().UTC().Format(time.RFC3339),
			})
		}
		return res, nil

	case "stat":
		return s.statResponse(p)

	case "mkdir":
		if err := fsys.MkdirAll(p, 0o755); err != nil {
			return Response{}, err
		}
		return s.statResponse(p)

	case "remove":
		if p == "/" {
			return Response{}, fmt.Errorf("remove: refusing to remove /")
		}
		if req.Recursive {
			return Response{}, fsys.RemoveAll(p)
		}
		return Response{}, fsys.Remove(p)
	}
	return Response{}, fmt.Errorf("unknown op %q", req.Op)
}

// snapshot copies the whole filesystem.
func (s *Session) snapshot() (*Snapshot, error) {
	fsys := s.sh.FS()
	snapshot := &Snapshot{Dir: s.sh.Dir(), Entries: []SnapshotEntry{}}
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := fsys.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			p := vfs.Clean(dir + "/" + entry.Name())
			if entry.IsDir() {
				snapshot.Entries = append(snapshot.Entries, SnapshotEntry{Path: p, IsDir: true})
				if err := walk(p); err != nil {
					return err
				}
				continue
			}
			data, err := fsys.ReadFile(p)
			if err != nil {
				return err
			}
			snapshot.Entries = append(snapshot.Entries, SnapshotEntry{Path: p, Data: data})
		}
		return nil
	}
	return snapshot, walk("/")
}

// restore writes the entries of a snapshot over the current filesystem and
// moves the shell to the working directory of the snapshot. It is meant for
// a session that was just created.
func (s *Session) restore(ctx context.Context, snapshot *Snapshot) error {
	fsys := s.sh.FS()
	for _, entry := range snapshot.Entries {
		p := vfs.Clean(entry.Path)
		if entry.IsDir {
			if err := fsys.MkdirAll(p, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := fsys.MkdirAll(dirOf(p), 0o755); err != nil {
			return err
		}
		if err := fsys.WriteFile(p, entry.Data, 0o644); err != nil {
			return err
		}
	}
	if snapshot.Dir == "" {
		return nil
	}
	return s.sh.Chdir(ctx, snapshot.Dir)
}

func (s *Session) statResponse(p string) (Response, error) {
	info, err := s.sh.FS().Stat(p)
	if err != nil {
		return Response{}, err
	}
	return Response{Entry: &Entry{
		Name:    info.Name(),
		Path:    p,
		IsDir:   info.IsDir(),
		Size:    info.Size(),
		ModTime: info.ModTime().UTC().Format(time.RFC3339),
	}}, nil
}

func dirOf(p string) string {
	for i := len(p) - 1; i > 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "/"
}
