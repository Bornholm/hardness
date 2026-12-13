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
	"unsafe"
)

// DefaultMaxBytes is the quota applied when MemoryOptions.MaxBytes is zero.
const DefaultMaxBytes = 64 << 20

// DefaultMaxFiles is the number of files and directories allowed when
// MemoryOptions.MaxFiles is zero. An empty file costs no content byte, so the
// byte quota alone does not bound the memory a tree takes.
const DefaultMaxFiles = 100_000

// DefaultMaxPathBytes is the total length of the paths of the files and
// directories allowed when MemoryOptions.MaxPathBytes is zero. A snapshot
// lists every path in full: within MaxFiles and MaxPath alone, the paths
// could take 400 MB.
const DefaultMaxPathBytes = 16 << 20

// MemoryOptions configures an in-memory filesystem.
type MemoryOptions struct {
	// MaxBytes bounds the total size of file contents. Zero means DefaultMaxBytes.
	MaxBytes int64
	// MaxFiles bounds the number of files and directories, the root apart.
	// Zero means DefaultMaxFiles.
	MaxFiles int
	// MaxPathBytes bounds the sum of the lengths of the full paths of the
	// files and directories. Zero means DefaultMaxPathBytes.
	MaxPathBytes int64
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// Memory is a FileSystem held in memory, with a byte quota. It also is a
// ChangeTracker.
type Memory struct {
	mu       sync.Mutex
	root     *node
	used     int64
	maxBytes int64
	files    int
	maxFiles int
	// pathBytes is the sum of the lengths of the full paths of the tree.
	pathBytes    int64
	maxPathBytes int64
	now          func() time.Time

	// generation counts the changes made to the tree and to file contents.
	generation uint64
	// changed maps a path to the generation of its last change.
	changed map[string]uint64
}

var (
	_ FileSystem    = (*Memory)(nil)
	_ ChangeTracker = (*Memory)(nil)
)

type node struct {
	name     string
	mode     fs.FileMode
	mtime    time.Time
	data     []byte
	children map[string]*node
}

func (n *node) isDir() bool { return n.mode.IsDir() }

// NewMemory returns an empty filesystem holding only the root directory.
func NewMemory(opts MemoryOptions) *Memory {
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = DefaultMaxBytes
	}
	if opts.MaxFiles <= 0 {
		opts.MaxFiles = DefaultMaxFiles
	}
	if opts.MaxPathBytes <= 0 {
		opts.MaxPathBytes = DefaultMaxPathBytes
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Memory{
		maxPathBytes: opts.MaxPathBytes,
		maxFiles:     opts.MaxFiles,
		root:         &node{name: "/", mode: fs.ModeDir | 0o755, mtime: opts.Now(), children: map[string]*node{}},
		maxBytes:     opts.MaxBytes,
		now:          opts.Now,
		changed:      map[string]uint64{},
	}
}

// Sibling returns an empty filesystem with the limits and the clock of m.
func (m *Memory) Sibling() *Memory {
	return NewMemory(MemoryOptions{MaxBytes: m.maxBytes, MaxFiles: m.maxFiles, MaxPathBytes: m.maxPathBytes, Now: m.now})
}

// ReplaceWith moves the tree of other into m, in place of the tree of m, and
// leaves other empty. Every path of both trees counts as changed, so that a
// ChangeTracker client sees what went away and what came. other must not be
// in use, and must fit the limits of m.
func (m *Memory) ReplaceWith(other *Memory) error {
	if other == m {
		return nil
	}
	// Always in the same order, whichever of the two is the receiver.
	first, second := m, other
	if uintptr(unsafe.Pointer(second)) < uintptr(unsafe.Pointer(first)) {
		first, second = second, first
	}
	first.mu.Lock()
	defer first.mu.Unlock()
	second.mu.Lock()
	defer second.mu.Unlock()
	if other.used > m.maxBytes {
		return ErrQuota
	}
	if other.files > m.maxFiles {
		return ErrTooManyFiles
	}
	if other.pathBytes > m.maxPathBytes {
		return ErrQuota
	}
	for name, child := range m.root.children {
		m.touchTree("/"+name, child)
	}
	m.root, m.used, m.files, m.pathBytes = other.root, other.used, other.files, other.pathBytes
	for name, child := range m.root.children {
		m.touchTree("/"+name, child)
	}
	other.root = &node{name: "/", mode: fs.ModeDir | 0o755, mtime: other.now(), children: map[string]*node{}}
	other.used, other.files, other.pathBytes = 0, 0, 0
	other.changed = map[string]uint64{}
	return nil
}

// Used returns the number of content bytes stored.
func (m *Memory) Used() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.used
}

// PathBytes returns the sum of the lengths of the full paths of the files
// and directories.
func (m *Memory) PathBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pathBytes
}

// Files returns the number of files and directories, the root apart.
func (m *Memory) Files() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.files
}

// Generation implements ChangeTracker.
func (m *Memory) Generation() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.generation
}

// ChangedSince implements ChangeTracker.
func (m *Memory) ChangedSince(since uint64) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	paths := make([]string, 0, len(m.changed))
	for p, generation := range m.changed {
		if generation <= since {
			delete(m.changed, p)
			continue
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// Now implements Clock.
func (m *Memory) Now() time.Time { return m.now() }

// touchParent records that the directory holding p got a new modification
// time. The root is left out: a snapshot does not list it either.
func (m *Memory) touchParent(p string) {
	if dir := path.Dir(p); dir != "/" {
		m.touch(dir)
	}
}

// touch records a change of p. The caller holds the lock.
func (m *Memory) touch(p string) {
	m.generation++
	m.changed[p] = m.generation
}

// touchTree records a change of p and of everything below it.
func (m *Memory) touchTree(p string, n *node) {
	m.touch(p)
	for name, child := range n.children {
		m.touchTree(path.Join(p, name), child)
	}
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

// checkPath returns ErrNameTooLong if the clean path p, or one of the paths
// below it as measured by below, is past MaxPath, or if its base name is past
// MaxName.
func checkPath(p string, below int) error {
	if len(path.Base(p)) > MaxName || len(p)+below > MaxPath {
		return ErrNameTooLong
	}
	return nil
}

// reserve counts cost more bytes of paths, or returns ErrQuota past the
// limit. The caller holds the lock.
func (m *Memory) reserve(cost int64) error {
	if cost > m.maxPathBytes-m.pathBytes {
		return ErrQuota
	}
	m.pathBytes += cost
	return nil
}

// subtree describes what lies below a node.
type subtree struct {
	// count is the number of files and directories below the node.
	count int64
	// longest is the length of the longest path below the node, relative
	// to it: 5 for "/a/bc".
	longest int
}

func measure(n *node) subtree {
	var t subtree
	for name, child := range n.children {
		c := measure(child)
		t.count += 1 + c.count
		t.longest = max(t.longest, 1+len(name)+c.longest)
	}
	return t
}

// lookup returns the node at p. The caller holds the lock.
func (m *Memory) lookup(p string) (*node, error) {
	n := m.root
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
func (m *Memory) lookupParent(p string) (*node, string, error) {
	p = Clean(p)
	if p == "/" {
		return nil, "", fs.ErrInvalid
	}
	dir, base := path.Split(p)
	parent, err := m.lookup(dir)
	if err != nil {
		return nil, "", err
	}
	if !parent.isDir() {
		return nil, "", ErrNotDir
	}
	return parent, base, nil
}

// Stat implements FileSystem.
func (m *Memory) Stat(p string) (fs.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.lookup(p)
	if err != nil {
		return nil, pathErr("stat", p, err)
	}
	return infoOf(n), nil
}

// ReadDir implements FileSystem.
func (m *Memory) ReadDir(p string) ([]fs.DirEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.lookup(p)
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

// Mkdir implements FileSystem.
func (m *Memory) Mkdir(p string, perm fs.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p = Clean(p)
	parent, base, err := m.lookupParent(p)
	if err != nil {
		return pathErr("mkdir", p, err)
	}
	if _, ok := parent.children[base]; ok {
		return pathErr("mkdir", p, fs.ErrExist)
	}
	if err := checkPath(p, 0); err != nil {
		return pathErr("mkdir", p, err)
	}
	if m.files >= m.maxFiles {
		return pathErr("mkdir", p, ErrTooManyFiles)
	}
	if err := m.reserve(int64(len(p))); err != nil {
		return pathErr("mkdir", p, err)
	}
	m.files++
	now := m.now()
	parent.children[base] = &node{name: base, mode: fs.ModeDir | perm.Perm(), mtime: now, children: map[string]*node{}}
	parent.mtime = now
	m.touchParent(p)
	m.touch(p)
	return nil
}

// Remove implements FileSystem.
func (m *Memory) Remove(p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p = Clean(p)
	parent, base, err := m.lookupParent(p)
	if err != nil {
		return pathErr("remove", p, err)
	}
	n, ok := parent.children[base]
	if !ok {
		return pathErr("remove", p, fs.ErrNotExist)
	}
	if n.isDir() && len(n.children) > 0 {
		return pathErr("remove", p, ErrNotEmpty)
	}
	m.used -= int64(len(n.data))
	m.pathBytes -= int64(len(p))
	delete(parent.children, base)
	m.files--
	parent.mtime = m.now()
	m.touchParent(p)
	m.touch(p)
	return nil
}

func size(n *node) int64 {
	total := int64(len(n.data))
	for _, child := range n.children {
		total += size(child)
	}
	return total
}

// Rename implements FileSystem.
func (m *Memory) Rename(oldPath, newPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	oldPath, newPath = Clean(oldPath), Clean(newPath)
	if oldPath == newPath {
		return nil
	}
	if strings.HasPrefix(newPath, oldPath+"/") {
		return pathErr("rename", newPath, fs.ErrInvalid)
	}
	oldParent, oldBase, err := m.lookupParent(oldPath)
	if err != nil {
		return pathErr("rename", oldPath, err)
	}
	n, ok := oldParent.children[oldBase]
	if !ok {
		return pathErr("rename", oldPath, fs.ErrNotExist)
	}
	newParent, newBase, err := m.lookupParent(newPath)
	if err != nil {
		return pathErr("rename", newPath, err)
	}
	// Moving a tree walks it, as touchTree does below: every path of it
	// changes, and the quota counts their lengths.
	below := measure(n)
	if err := checkPath(newPath, below.longest); err != nil {
		return pathErr("rename", newPath, err)
	}
	existing, replaced := newParent.children[newBase]
	if replaced && existing.isDir() {
		return pathErr("rename", newPath, fs.ErrExist)
	}
	// Every path of the moved tree changes its prefix; a replaced file
	// gives its path back.
	delta := (1 + below.count) * int64(len(newPath)-len(oldPath))
	if replaced {
		delta -= int64(len(newPath))
	}
	if delta > 0 {
		if err := m.reserve(delta); err != nil {
			return pathErr("rename", newPath, err)
		}
	} else {
		m.pathBytes += delta
	}
	if replaced {
		m.used -= size(existing)
		m.files--
	}
	delete(oldParent.children, oldBase)
	n.name = newBase
	newParent.children[newBase] = n
	now := m.now()
	oldParent.mtime, newParent.mtime = now, now
	// The old path is gone as a whole; everything at the new one is new.
	m.touchParent(oldPath)
	m.touchParent(newPath)
	m.touch(oldPath)
	m.touchTree(newPath, n)
	return nil
}

// Chtimes implements FileSystem.
func (m *Memory) Chtimes(p string, mtime time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p = Clean(p)
	n, err := m.lookup(p)
	if err != nil {
		return pathErr("chtimes", p, err)
	}
	n.mtime = mtime
	m.touch(p)
	return nil
}

// Chmod implements FileSystem.
func (m *Memory) Chmod(p string, mode fs.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p = Clean(p)
	n, err := m.lookup(p)
	if err != nil {
		return pathErr("chmod", p, err)
	}
	n.mode = n.mode&^fs.ModePerm | mode.Perm()
	m.touch(p)
	return nil
}

// OpenFile implements FileSystem.
func (m *Memory) OpenFile(p string, flag int, perm fs.FileMode) (File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p = Clean(p)
	n, err := m.lookup(p)
	switch {
	case err == nil:
		if flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0 {
			return nil, pathErr("open", p, fs.ErrExist)
		}
	case errors.Is(err, fs.ErrNotExist) && flag&os.O_CREATE != 0:
		parent, base, perr := m.lookupParent(p)
		if perr != nil {
			return nil, pathErr("open", p, perr)
		}
		if err := checkPath(p, 0); err != nil {
			return nil, pathErr("open", p, err)
		}
		if m.files >= m.maxFiles {
			return nil, pathErr("open", p, ErrTooManyFiles)
		}
		if err := m.reserve(int64(len(p))); err != nil {
			return nil, pathErr("open", p, err)
		}
		m.files++
		now := m.now()
		n = &node{name: base, mode: perm.Perm(), mtime: now}
		parent.children[base] = n
		parent.mtime = now
		m.touchParent(p)
		m.touch(p)
	default:
		return nil, pathErr("open", p, err)
	}
	access := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	writable := access == os.O_WRONLY || access == os.O_RDWR
	if n.isDir() && writable {
		return nil, pathErr("open", p, ErrIsDir)
	}
	if writable && flag&os.O_TRUNC != 0 && len(n.data) > 0 {
		m.used -= int64(len(n.data))
		n.data = nil
		n.mtime = m.now()
		m.touch(p)
	}
	return &memoryFile{
		fs:       m,
		n:        n,
		path:     p,
		readable: access == os.O_RDONLY || access == os.O_RDWR,
		writable: writable,
		append:   flag&os.O_APPEND != 0,
	}, nil
}

// memoryFile is an open file. Reads and writes go straight to the filesystem.
type memoryFile struct {
	fs       *Memory
	n        *node
	path     string
	off      int
	readable bool
	writable bool
	append   bool
	closed   bool
}

func (f *memoryFile) Read(p []byte) (int, error) {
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

func (f *memoryFile) Write(p []byte) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.append && !f.closed {
		f.off = len(f.n.data)
	}
	n, err := f.writeAt(p, f.off)
	f.off += n
	return n, err
}

// WriteAt writes p at offset off, leaving the offset of f where it is.
func (f *memoryFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if off < 0 || off > int64(maxInt-len(p)) {
		return 0, pathErr("write", f.path, fs.ErrInvalid)
	}
	return f.writeAt(p, int(off))
}

const maxInt = int(^uint(0) >> 1)

// writeAt writes p at off. The caller holds the lock.
func (f *memoryFile) writeAt(p []byte, off int) (int, error) {
	if f.closed {
		return 0, pathErr("write", f.path, fs.ErrClosed)
	}
	if !f.writable {
		return 0, pathErr("write", f.path, fs.ErrPermission)
	}
	if len(p) == 0 {
		return 0, nil
	}
	end := off + len(p)
	grow := int64(end - len(f.n.data))
	if grow > 0 {
		if f.fs.used+grow > f.fs.maxBytes {
			return 0, pathErr("write", f.path, ErrQuota)
		}
		f.fs.used += grow
		f.n.data = append(f.n.data, make([]byte, grow)...)
	}
	copy(f.n.data[off:], p)
	f.n.mtime = f.fs.now()
	f.fs.touch(f.path)
	return len(p), nil
}

// ReadAt reads from offset off, leaving the offset of f where it is.
func (f *memoryFile) ReadAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	switch {
	case f.closed:
		return 0, pathErr("read", f.path, fs.ErrClosed)
	case f.n.isDir():
		return 0, pathErr("read", f.path, ErrIsDir)
	case !f.readable:
		return 0, pathErr("read", f.path, fs.ErrPermission)
	case off < 0:
		return 0, pathErr("read", f.path, fs.ErrInvalid)
	case off >= int64(len(f.n.data)):
		return 0, io.EOF
	}
	n := copy(p, f.n.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// Truncate sets the size of the file to size, adding zeros or dropping its
// end. Growing a file this way allocates its content once, at its final
// size, where writes in sequence would reallocate it as it grows.
func (f *memoryFile) Truncate(size int64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	switch {
	case f.closed:
		return pathErr("truncate", f.path, fs.ErrClosed)
	case !f.writable:
		return pathErr("truncate", f.path, fs.ErrPermission)
	case size < 0 || size > int64(maxInt):
		return pathErr("truncate", f.path, fs.ErrInvalid)
	}
	grow := size - int64(len(f.n.data))
	switch {
	case grow > 0:
		if f.fs.used+grow > f.fs.maxBytes {
			return pathErr("truncate", f.path, ErrQuota)
		}
		data := make([]byte, size)
		copy(data, f.n.data)
		f.n.data = data
	case size == 0:
		f.n.data = nil
	default:
		f.n.data = f.n.data[:size]
	}
	f.fs.used += grow
	f.n.mtime = f.fs.now()
	f.fs.touch(f.path)
	return nil
}

func (f *memoryFile) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	f.closed = true
	return nil
}

func (f *memoryFile) Stat() (fs.FileInfo, error) {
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
