// Package vfs defines the filesystem the shell works on, and an in-memory
// implementation of it.
//
// Every path is virtual, absolute and slash-separated. Nothing here touches
// the host.
package vfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"
)

// Errors returned by filesystems, next to the io/fs ones (fs.ErrNotExist,
// fs.ErrExist, fs.ErrInvalid, fs.ErrPermission, fs.ErrClosed).
var (
	// ErrQuota is returned when a write would exceed the filesystem quota.
	ErrQuota = errors.New("filesystem quota exceeded")
	// ErrTooManyFiles is returned when a file or a directory would be one
	// more than the filesystem allows.
	ErrTooManyFiles = errors.New("too many files")
	// ErrNameTooLong is returned when a path or one of its names would be
	// longer than MaxPath or MaxName.
	ErrNameTooLong = errors.New("file name too long")
	ErrIsDir       = errors.New("is a directory")
	ErrNotDir      = errors.New("not a directory")
	ErrNotEmpty    = errors.New("directory not empty")
)

// The limits of Linux on a path and on one name, in bytes. Memory refuses to
// create a file or a directory past them, and to move a tree where one of its
// paths would be past them, so that no path of a Memory is longer than
// MaxPath: a snapshot lists every path in full, and a tree thousands of levels
// deep would otherwise make it quadratic in the depth.
const (
	MaxPath = 4095
	MaxName = 255
)

// FileSystem is what the shell and its commands need from a filesystem.
// Implementations must be safe for concurrent use: the stages of a pipeline
// run in separate goroutines.
//
// Paths are cleaned with Clean before use, so "a/../b" and "/b" are the same
// file. Errors wrap the sentinel errors above in an *fs.PathError.
type FileSystem interface {
	// Stat describes the file or directory at p.
	Stat(p string) (fs.FileInfo, error)
	// ReadDir lists the directory p, sorted by name.
	ReadDir(p string) ([]fs.DirEntry, error)
	// OpenFile opens p with the os.O_* flags. The parent directory must exist.
	OpenFile(p string, flag int, perm fs.FileMode) (File, error)
	// Mkdir creates the directory p. Its parent must exist.
	Mkdir(p string, perm fs.FileMode) error
	// Remove deletes the file or the empty directory p.
	Remove(p string) error
	// Rename moves oldPath to newPath, replacing a file at newPath if any.
	Rename(oldPath, newPath string) error
	// Chtimes sets the modification time of p.
	Chtimes(p string, mtime time.Time) error
	// Chmod sets the permission bits of p.
	Chmod(p string, mode fs.FileMode) error
}

// File is an open file.
//
// A file that also implements io.ReaderAt is read in parts without
// rereading what comes before: without it, reading a file in parts, as
// api does to copy the files of a session, takes time quadratic in its size.
type File interface {
	io.ReadWriteCloser
	Stat() (fs.FileInfo, error)
}

// Replaceable is a filesystem whose whole tree can be swapped for another at
// once, as *Memory does. api restores the files of a session that way,
// without the copy it makes of any other filesystem to roll back a failed
// restore. A filesystem that wraps a *Memory implements it by passing the
// calls on, and may reset its own state in ReplaceWith.
type Replaceable interface {
	// Sibling returns an empty filesystem with the limits of this one.
	Sibling() *Memory
	// ReplaceWith moves the tree of other in place of this one, and leaves
	// other empty: see Memory.ReplaceWith.
	ReplaceWith(other *Memory) error
}

var _ Replaceable = (*Memory)(nil)

// ChangeTracker is implemented by filesystems that can tell what changed, so
// that a host can copy the changes elsewhere instead of the whole tree.
type ChangeTracker interface {
	// Generation returns a counter that grows each time the filesystem
	// changes. Two equal values mean nothing was created, written, moved
	// or removed in between.
	Generation() uint64
	// ChangedSince returns the sorted paths that changed after the given
	// generation. A path is listed whether it was written, created, moved
	// to, or removed: the caller looks at what is there now. A removed
	// directory is listed alone, without what it contained.
	//
	// The filesystem forgets the changes up to since, which the caller
	// thereby declares it has dealt with. There is one caller at a time.
	ChangedSince(since uint64) []string
}

// Clean returns the canonical absolute form of p.
func Clean(p string) string {
	return path.Clean("/" + p)
}

// ReadFile returns the content of p.
func ReadFile(fsys FileSystem, p string) ([]byte, error) {
	f, err := fsys.OpenFile(p, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read only: nothing to lose
	return io.ReadAll(f)
}

// WriteFile replaces the content of p, creating the file if needed.
func WriteFile(fsys FileSystem, p string, data []byte, perm fs.FileMode) error {
	f, err := fsys.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close() // the write error is the one to report
		return err
	}
	return f.Close()
}

// Touch creates an empty file at p, or sets its modification time to now.
func Touch(fsys FileSystem, p string) error {
	f, err := fsys.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	now := time.Now()
	if clock, ok := fsys.(Clock); ok {
		now = clock.Now()
	}
	return fsys.Chtimes(p, now)
}

// Clock is implemented by a filesystem that has its own idea of the time.
type Clock interface {
	Now() time.Time
}

// MkdirAll creates p and any missing parent.
func MkdirAll(fsys FileSystem, p string, perm fs.FileMode) error {
	cur := ""
	for _, part := range strings.Split(strings.Trim(Clean(p), "/"), "/") {
		if part == "" {
			continue
		}
		cur += "/" + part
		info, err := fsys.Stat(cur)
		switch {
		case err == nil && info.IsDir():
			continue
		case err == nil:
			return &fs.PathError{Op: "mkdir", Path: cur, Err: ErrNotDir}
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		if err := fsys.Mkdir(cur, perm); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// RemoveAll deletes p and everything below it. A missing p is not an error.
func RemoveAll(fsys FileSystem, p string) error {
	info, err := fsys.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		entries, err := fsys.ReadDir(p)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := RemoveAll(fsys, path.Join(Clean(p), entry.Name())); err != nil {
				return err
			}
		}
	}
	return fsys.Remove(p)
}
