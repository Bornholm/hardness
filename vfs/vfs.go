// Package vfs implements a small in-memory filesystem with a byte quota.
//
// It has no dependency on the host: every path is virtual, absolute and
// slash-separated. It is safe for concurrent use.
package vfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrQuota is returned when a write would exceed the filesystem quota.
var ErrQuota = errors.New("filesystem quota exceeded")

// ErrIsDir and ErrNotDir complete the io/fs sentinel errors.
var (
	ErrIsDir    = errors.New("is a directory")
	ErrNotDir   = errors.New("not a directory")
	ErrNotEmpty = errors.New("directory not empty")
)

// DefaultMaxBytes is the quota applied when Options.MaxBytes is zero.
const DefaultMaxBytes = 64 << 20

// Options configures a filesystem.
type Options struct {
	// MaxBytes bounds the total size of file contents. Zero means DefaultMaxBytes.
	MaxBytes int64
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// FS is an in-memory filesystem.
type FS struct {
	mu       sync.Mutex
	root     *node
	used     int64
	maxBytes int64
	// generation counts the changes made to the tree and to file contents.
	generation uint64
	now        func() time.Time
}

type node struct {
	name     string
	mode     fs.FileMode
	mtime    time.Time
	data     []byte
	children map[string]*node
}

func (n *node) isDir() bool { return n.mode.IsDir() }

// New returns an empty filesystem holding only the root directory.
func New(opts Options) *FS {
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = DefaultMaxBytes
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &FS{
		root:     &node{name: "/", mode: fs.ModeDir | 0o755, mtime: opts.Now(), children: map[string]*node{}},
		maxBytes: opts.MaxBytes,
		now:      opts.Now,
	}
}

// Clean returns the canonical absolute form of p.
func Clean(p string) string {
	return path.Clean("/" + p)
}

// Generation returns a counter that grows each time the filesystem changes.
// Two equal values mean nothing was created, written, moved or removed.
func (f *FS) Generation() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.generation
}

// Used returns the number of content bytes stored.
func (f *FS) Used() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.used
}

func pathErr(op, p string, err error) error {
	return &fs.PathError{Op: op, Path: p, Err: err}
}

func split(p string) []string {
	p = strings.Trim(Clean(p), "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// lookup returns the node at p. The caller holds the lock.
func (f *FS) lookup(p string) (*node, error) {
	n := f.root
	for _, part := range split(p) {
		if !n.isDir() {
			return nil, ErrNotDir
		}
		child, ok := n.children[part]
		if !ok {
			return nil, fs.ErrNotExist
		}
		n = child
	}
	return n, nil
}

// lookupParent returns the directory holding p and the base name of p.
func (f *FS) lookupParent(p string) (*node, string, error) {
	p = Clean(p)
	if p == "/" {
		return nil, "", fs.ErrInvalid
	}
	dir, base := path.Split(p)
	parent, err := f.lookup(dir)
	if err != nil {
		return nil, "", err
	}
	if !parent.isDir() {
		return nil, "", ErrNotDir
	}
	return parent, base, nil
}

// Stat returns the file info of p.
func (f *FS) Stat(p string) (fs.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.lookup(p)
	if err != nil {
		return nil, pathErr("stat", p, err)
	}
	return infoOf(n), nil
}

// ReadDir lists the directory p, sorted by name.
func (f *FS) ReadDir(p string) ([]fs.DirEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.lookup(p)
	if err != nil {
		return nil, pathErr("readdir", p, err)
	}
	if !n.isDir() {
		return nil, pathErr("readdir", p, ErrNotDir)
	}
	entries := make([]fs.DirEntry, 0, len(n.children))
	for _, child := range n.children {
		entries = append(entries, infoOf(child))
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

// Mkdir creates the directory p. Its parent must exist.
func (f *FS) Mkdir(p string, perm fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mkdir(p, perm)
}

func (f *FS) mkdir(p string, perm fs.FileMode) error {
	parent, base, err := f.lookupParent(p)
	if err != nil {
		return pathErr("mkdir", p, err)
	}
	if _, ok := parent.children[base]; ok {
		return pathErr("mkdir", p, fs.ErrExist)
	}
	now := f.now()
	parent.children[base] = &node{name: base, mode: fs.ModeDir | perm.Perm(), mtime: now, children: map[string]*node{}}
	parent.mtime = now
	f.generation++
	return nil
}

// MkdirAll creates p and any missing parent.
func (f *FS) MkdirAll(p string, perm fs.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := ""
	for _, part := range split(p) {
		cur += "/" + part
		n, err := f.lookup(cur)
		switch {
		case err == nil && n.isDir():
			continue
		case err == nil:
			return pathErr("mkdir", cur, ErrNotDir)
		}
		if err := f.mkdir(cur, perm); err != nil {
			return err
		}
	}
	return nil
}

// Remove deletes the file or empty directory p.
func (f *FS) Remove(p string) error {
	return f.remove(p, false)
}

// RemoveAll deletes p and everything below it. A missing p is not an error.
func (f *FS) RemoveAll(p string) error {
	err := f.remove(p, true)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (f *FS) remove(p string, recursive bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	parent, base, err := f.lookupParent(p)
	if err != nil {
		return pathErr("remove", p, err)
	}
	n, ok := parent.children[base]
	if !ok {
		return pathErr("remove", p, fs.ErrNotExist)
	}
	if n.isDir() && len(n.children) > 0 && !recursive {
		return pathErr("remove", p, ErrNotEmpty)
	}
	f.used -= size(n)
	delete(parent.children, base)
	parent.mtime = f.now()
	f.generation++
	return nil
}

func size(n *node) int64 {
	total := int64(len(n.data))
	for _, child := range n.children {
		total += size(child)
	}
	return total
}

// Rename moves oldPath to newPath, replacing a file at newPath if any.
func (f *FS) Rename(oldPath, newPath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	oldPath, newPath = Clean(oldPath), Clean(newPath)
	if oldPath == newPath {
		return nil
	}
	if strings.HasPrefix(newPath, oldPath+"/") {
		return pathErr("rename", newPath, fs.ErrInvalid)
	}
	oldParent, oldBase, err := f.lookupParent(oldPath)
	if err != nil {
		return pathErr("rename", oldPath, err)
	}
	n, ok := oldParent.children[oldBase]
	if !ok {
		return pathErr("rename", oldPath, fs.ErrNotExist)
	}
	newParent, newBase, err := f.lookupParent(newPath)
	if err != nil {
		return pathErr("rename", newPath, err)
	}
	if existing, ok := newParent.children[newBase]; ok {
		if existing.isDir() {
			return pathErr("rename", newPath, fs.ErrExist)
		}
		f.used -= size(existing)
	}
	delete(oldParent.children, oldBase)
	n.name = newBase
	newParent.children[newBase] = n
	now := f.now()
	oldParent.mtime, newParent.mtime = now, now
	f.generation++
	return nil
}

// ReadFile returns a copy of the content of p.
func (f *FS) ReadFile(p string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.lookup(p)
	if err != nil {
		return nil, pathErr("open", p, err)
	}
	if n.isDir() {
		return nil, pathErr("read", p, ErrIsDir)
	}
	return append([]byte(nil), n.data...), nil
}

// WriteFile replaces the content of p, creating the file if needed.
func (f *FS) WriteFile(p string, data []byte, perm fs.FileMode) error {
	file, err := f.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	return file.Close()
}

// Touch creates an empty file at p, or updates its modification time.
func (f *FS) Touch(p string) error {
	file, err := f.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	f.mu.Lock()
	file.n.mtime = f.now()
	f.generation++
	f.mu.Unlock()
	return file.Close()
}

// OpenFile opens p with the given os.O_* flags.
func (f *FS) OpenFile(p string, flag int, perm fs.FileMode) (*File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p = Clean(p)
	n, err := f.lookup(p)
	switch {
	case err == nil:
		if flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0 {
			return nil, pathErr("open", p, fs.ErrExist)
		}
	case errors.Is(err, fs.ErrNotExist) && flag&os.O_CREATE != 0:
		parent, base, perr := f.lookupParent(p)
		if perr != nil {
			return nil, pathErr("open", p, perr)
		}
		now := f.now()
		n = &node{name: base, mode: perm.Perm(), mtime: now}
		parent.children[base] = n
		parent.mtime = now
		f.generation++
	default:
		return nil, pathErr("open", p, err)
	}
	access := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	writable := access == os.O_WRONLY || access == os.O_RDWR
	if n.isDir() && writable {
		return nil, pathErr("open", p, ErrIsDir)
	}
	if writable && flag&os.O_TRUNC != 0 {
		f.used -= int64(len(n.data))
		n.data = nil
		n.mtime = f.now()
		f.generation++
	}
	return &File{
		fs:       f,
		n:        n,
		path:     p,
		readable: access == os.O_RDONLY || access == os.O_RDWR,
		writable: writable,
		append:   flag&os.O_APPEND != 0,
	}, nil
}

// File is an open file. Reads and writes go straight to the filesystem.
type File struct {
	fs       *FS
	n        *node
	path     string
	off      int
	readable bool
	writable bool
	append   bool
	closed   bool
}

// Read implements io.Reader.
func (f *File) Read(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed {
		return 0, pathErr("read", f.path, fs.ErrClosed)
	}
	if f.n.isDir() {
		return 0, pathErr("read", f.path, ErrIsDir)
	}
	if !f.readable {
		return 0, pathErr("read", f.path, fs.ErrPermission)
	}
	if f.off >= len(f.n.data) {
		return 0, io.EOF
	}
	n := copy(p, f.n.data[f.off:])
	f.off += n
	return n, nil
}

// Write implements io.Writer.
func (f *File) Write(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.closed {
		return 0, pathErr("write", f.path, fs.ErrClosed)
	}
	if !f.writable {
		return 0, pathErr("write", f.path, fs.ErrPermission)
	}
	if f.append {
		f.off = len(f.n.data)
	}
	end := f.off + len(p)
	grow := int64(end - len(f.n.data))
	if grow > 0 {
		if f.fs.used+grow > f.fs.maxBytes {
			return 0, pathErr("write", f.path, ErrQuota)
		}
		f.fs.used += grow
		f.n.data = append(f.n.data, make([]byte, grow)...)
	}
	copy(f.n.data[f.off:], p)
	f.off = end
	f.n.mtime = f.fs.now()
	f.fs.generation++
	return len(p), nil
}

// Close implements io.Closer.
func (f *File) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	f.closed = true
	return nil
}

// Stat returns the file info of the open file.
func (f *File) Stat() (fs.FileInfo, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	return infoOf(f.n), nil
}

// info is a snapshot of a node. It implements fs.FileInfo and fs.DirEntry.
type info struct {
	n     *node
	name  string
	size  int64
	mode  fs.FileMode
	mtime time.Time
}

func infoOf(n *node) *info {
	return &info{n: n, name: n.name, size: int64(len(n.data)), mode: n.mode, mtime: n.mtime}
}

func (i *info) Name() string               { return i.name }
func (i *info) Size() int64                { return i.size }
func (i *info) Mode() fs.FileMode          { return i.mode }
func (i *info) ModTime() time.Time         { return i.mtime }
func (i *info) IsDir() bool                { return i.mode.IsDir() }
func (i *info) Type() fs.FileMode          { return i.mode.Type() }
func (i *info) Info() (fs.FileInfo, error) { return i, nil }

// Sys returns an identity for the file: two infos of the same file return the
// same value.
func (i *info) Sys() any { return i.n }
