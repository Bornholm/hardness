package vfs

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"sync"
	"time"
)

// Layered shows a read-only base under a writable filesystem, the upper
// one. Reads look in the upper filesystem first, then in the base. Writes go
// to the upper filesystem only:
//
//   - opening a file of the base for writing, or changing its mode or its
//     time, first copies it into the upper filesystem, with the directories
//     above it;
//   - creating a file or a directory in a directory of the base creates that
//     directory in the upper filesystem;
//   - removing or renaming something of the base fails with
//     fs.ErrPermission. Removing or renaming the copy of a file of the base
//     brings the file of the base back;
//   - a directory copied from the base only to hold what the upper
//     filesystem added below it goes away with the last of those entries,
//     unless its mode differs from that of the base. A time set on such a
//     copy goes with it.
//
// Layered implements Clock, not ChangeTracker or Replaceable: the changes and
// the restores of the files of a session are those of the upper filesystem,
// which Upper returns.
//
// The base is never written. What the upper filesystem holds, and only that,
// counts against its limits and shows in its ChangeTracker: a host that
// saves the files of a session saves those of the upper filesystem.
//
// A file of the upper filesystem hides the directory of the base at the same
// path, with all it contains.
//
// The root holds directories only: creating a file there, or renaming one
// into it, fails with fs.ErrPermission. A WASI module built with wasi-libc
// finds a file at the root in its working directory instead, the way it
// finds a relative path: see wasi.NewProcess. A file already at the root,
// restored from an older snapshot, may still be read, written and removed.
type Layered struct {
	base, upper FileSystem
	// mu orders the writes, which may copy from the base, against the
	// lookups: a reader never sees a copy half made.
	mu sync.RWMutex
}

var (
	_ FileSystem = (*Layered)(nil)
	_ Clock      = (*Layered)(nil)
)

// Now implements Clock with the clock of the upper filesystem, or that of
// the base, or the time of the machine.
func (l *Layered) Now() time.Time {
	for _, fsys := range []FileSystem{l.upper, l.base} {
		if clock, ok := fsys.(Clock); ok {
			return clock.Now()
		}
	}
	return time.Now()
}

// NewLayered shows base under upper.
func NewLayered(base, upper FileSystem) *Layered {
	return &Layered{base: base, upper: upper}
}

// Base returns the read-only filesystem.
func (l *Layered) Base() FileSystem { return l.base }

// Upper returns the writable filesystem.
func (l *Layered) Upper() FileSystem { return l.upper }

func notExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// Stat implements FileSystem.
func (l *Layered) Stat(p string) (fs.FileInfo, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.stat(p)
}

func (l *Layered) stat(p string) (fs.FileInfo, error) {
	info, err := l.upper.Stat(p)
	if err == nil || !notExist(err) {
		return info, err
	}
	if info, berr := l.base.Stat(p); berr == nil {
		return info, nil
	}
	return nil, err
}

// ReadDir implements FileSystem.
func (l *Layered) ReadDir(p string) ([]fs.DirEntry, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	upper, uerr := l.upper.ReadDir(p)
	if uerr != nil && !notExist(uerr) {
		return nil, uerr
	}
	base, berr := l.base.ReadDir(p)
	switch {
	case uerr != nil && berr != nil:
		return nil, uerr
	case berr != nil:
		return upper, nil
	case uerr != nil:
		return base, nil
	}
	merged := make([]fs.DirEntry, 0, len(upper)+len(base))
	seen := make(map[string]bool, len(upper))
	for _, e := range upper {
		seen[e.Name()] = true
		merged = append(merged, e)
	}
	for _, e := range base {
		if !seen[e.Name()] {
			merged = append(merged, e)
		}
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Name() < merged[j].Name() })
	return merged, nil
}

const writeFlags = os.O_WRONLY | os.O_RDWR | os.O_CREATE | os.O_TRUNC | os.O_APPEND

// OpenFile implements FileSystem.
func (l *Layered) OpenFile(p string, flag int, perm fs.FileMode) (File, error) {
	p = Clean(p)
	if flag&writeFlags == 0 {
		l.mu.RLock()
		defer l.mu.RUnlock()
		f, err := l.upper.OpenFile(p, flag, perm)
		if err == nil || !notExist(err) {
			return f, err
		}
		if f, berr := l.base.OpenFile(p, flag, perm); berr == nil {
			return f, nil
		}
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.upper.Stat(p); err == nil || !notExist(err) {
		return l.upper.OpenFile(p, flag, perm)
	}
	info, err := l.base.Stat(p)
	switch {
	case err != nil:
		if flag&os.O_CREATE != 0 {
			if path.Dir(p) == "/" && notExist(err) {
				return nil, pathErr("open", p, fs.ErrPermission)
			}
			if err := l.upperDir(path.Dir(p), "open"); err != nil {
				return nil, err
			}
		}
		f, err := l.upper.OpenFile(p, flag, perm)
		if err != nil {
			// The directories copied for nothing go.
			l.prune(path.Dir(p))
		}
		return f, err
	case flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0:
		return nil, pathErr("open", p, fs.ErrExist)
	case info.IsDir():
		return nil, pathErr("open", p, ErrIsDir)
	}
	if err := l.copyUp(p, info, flag&os.O_TRUNC == 0); err != nil {
		l.prune(path.Dir(p))
		return nil, err
	}
	return l.upper.OpenFile(p, flag&^os.O_EXCL, perm)
}

// Mkdir implements FileSystem.
func (l *Layered) Mkdir(p string, perm fs.FileMode) error {
	p = Clean(p)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.upper.Stat(p); notExist(err) {
		if _, err := l.base.Stat(p); err == nil {
			return pathErr("mkdir", p, fs.ErrExist)
		}
	}
	if p != "/" {
		if err := l.upperDir(path.Dir(p), "mkdir"); err != nil {
			return err
		}
	}
	if err := l.upper.Mkdir(p, perm); err != nil {
		l.prune(path.Dir(p))
		return err
	}
	return nil
}

// Remove implements FileSystem.
func (l *Layered) Remove(p string) error {
	p = Clean(p)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.base.Stat(p); err == nil && !l.isCopy(p) {
		return pathErr("remove", p, fs.ErrPermission)
	}
	if err := l.upper.Remove(p); err != nil {
		return err
	}
	l.prune(path.Dir(p))
	return nil
}

// isCopy tells whether p, which the base has, is in the upper filesystem as
// something other than a copy of a directory of the base: a file over
// anything, or a directory over a file. It may go, and what the base has at p
// shows again.
func (l *Layered) isCopy(p string) bool {
	info, err := l.upper.Stat(p)
	if err != nil {
		return false
	}
	if !info.IsDir() {
		return true
	}
	base, err := l.base.Stat(p)
	return err == nil && !base.IsDir()
}

// prune removes dir from the upper filesystem, and the directories above it,
// as long as each is empty there, is a directory of the base too, and has
// the mode of the base: such a copy was made only to hold entries that have
// gone. It looks at the state alone, which a restore may have brought. The
// caller holds the write lock.
func (l *Layered) prune(dir string) {
	for dir != "/" {
		info, err := l.upper.Stat(dir)
		if notExist(err) {
			// A copy of the chain may have stopped below an ancestor
			// it made.
			dir = path.Dir(dir)
			continue
		}
		if err != nil || !info.IsDir() {
			return
		}
		if base, err := l.base.Stat(dir); err != nil || !base.IsDir() || base.Mode().Perm() != info.Mode().Perm() {
			return
		}
		if entries, err := l.upper.ReadDir(dir); err != nil || len(entries) > 0 {
			return
		}
		// The copy goes from a directory whose entries, as the shell sees
		// them, stay: so does its time.
		parent := path.Dir(dir)
		before, err := l.upper.Stat(parent)
		if err != nil || l.upper.Remove(dir) != nil {
			return
		}
		if parent != "/" {
			_ = l.upper.Chtimes(parent, before.ModTime())
		}
		dir = parent
	}
}

// Rename implements FileSystem.
func (l *Layered) Rename(oldPath, newPath string) error {
	oldPath, newPath = Clean(oldPath), Clean(newPath)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.base.Stat(oldPath); err == nil && !l.isCopy(oldPath) {
		return pathErr("rename", oldPath, fs.ErrPermission)
	}
	if info, err := l.upper.Stat(oldPath); err == nil {
		if path.Dir(newPath) == "/" && !info.IsDir() {
			return pathErr("rename", newPath, fs.ErrPermission)
		}
		if target, err := l.base.Stat(newPath); err == nil && (target.IsDir() || info.IsDir()) {
			// A file of the upper filesystem may hide one of the base, the
			// way a write does, but nothing replaces a directory of the base.
			return pathErr("rename", newPath, fs.ErrPermission)
		}
	}
	if newPath != "/" {
		if err := l.upperDir(path.Dir(newPath), "rename"); err != nil {
			return err
		}
	}
	if err := l.upper.Rename(oldPath, newPath); err != nil {
		l.prune(path.Dir(newPath))
		return err
	}
	l.prune(path.Dir(oldPath))
	return nil
}

// Chtimes implements FileSystem.
func (l *Layered) Chtimes(p string, mtime time.Time) error {
	return l.change(p, "chtimes", func() error { return l.upper.Chtimes(p, mtime) })
}

// Chmod implements FileSystem.
func (l *Layered) Chmod(p string, mode fs.FileMode) error {
	return l.change(p, "chmod", func() error { return l.upper.Chmod(p, mode) })
}

// change applies fn to p in the upper filesystem, after copying p there
// from the base when it is only there.
func (l *Layered) change(p, op string, fn func() error) error {
	p = Clean(p)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.upper.Stat(p); err != nil && notExist(err) {
		if info, berr := l.base.Stat(p); berr == nil {
			if info.IsDir() {
				// upperDir cleans up after itself.
				if err := l.upperDir(p, op); err != nil {
					return err
				}
			} else if err := l.copyUp(p, info, true); err != nil {
				// A failed copy leaves the directories made for it.
				l.prune(path.Dir(p))
				return err
			}
		}
	}
	return fn()
}

// upperDir copies the directory p of the base, and the directories above
// it, into the upper filesystem, with their modes and times, when the upper
// filesystem does not have it. Anything else is left for the operation that
// follows to report, as the upper filesystem words it. The caller holds the
// write lock.
func (l *Layered) upperDir(p, op string) error {
	c := chain{}
	err := l.upperDirs(Clean(p), &c)
	// Making a directory changes the time of its parent: once the chain is
	// made, each copy gets the time of the base, and the directory above it
	// its own, but the root, whose time a change list would then report
	// for every copy.
	if err == nil && len(c.made) > 0 && c.above != nil {
		err = l.upper.Chtimes(path.Dir(c.made[0]), c.above.ModTime())
	}
	for i := len(c.made) - 1; err == nil && i >= 0; i-- {
		var info fs.FileInfo
		if info, err = l.base.Stat(c.made[i]); err == nil {
			err = l.upper.Chtimes(c.made[i], info.ModTime())
		}
	}
	if err != nil {
		// The directories copied before the failure go, and the one above
		// them gets its time back.
		l.prune(Clean(p))
		if len(c.made) > 0 && c.above != nil {
			_ = l.upper.Chtimes(path.Dir(c.made[0]), c.above.ModTime())
		}
		return err
	}
	return nil
}

// chain lists the directories upperDirs made, the topmost first, and holds
// the directory of the upper filesystem above them as it was before, unless
// that is the root.
type chain struct {
	made  []string
	above fs.FileInfo
}

// upperDirs does the work of upperDir.
func (l *Layered) upperDirs(p string, c *chain) error {
	if p == "/" {
		return nil
	}
	if info, err := l.upper.Stat(p); !notExist(err) {
		c.above = info
		return nil
	}
	info, err := l.base.Stat(p)
	if err != nil || !info.IsDir() {
		return nil
	}
	if err := l.upperDirs(path.Dir(p), c); err != nil {
		return err
	}
	if err := l.upper.Mkdir(p, info.Mode().Perm()); err != nil {
		return err
	}
	c.made = append(c.made, p)
	return nil
}

// copyUp copies the file p of the base into the upper filesystem, its
// content too unless withContent is false. The caller holds the write lock.
func (l *Layered) copyUp(p string, info fs.FileInfo, withContent bool) error {
	if err := l.upperDir(path.Dir(p), "open"); err != nil {
		return err
	}
	// A copy adds no entry to its directory as the shell sees it: the time
	// of the directory stays.
	dir := path.Dir(p)
	parent, err := l.stat(dir)
	if err != nil {
		return err
	}
	dst, err := l.upper.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	if err := l.fill(dst, p, info, withContent); err != nil {
		// No partial copy stays.
		_ = l.upper.Remove(p)
		return err
	}
	if dir == "/" {
		return nil
	}
	if err := l.upper.Chtimes(dir, parent.ModTime()); err != nil {
		_ = l.upper.Remove(p)
		return err
	}
	return nil
}

// fill writes the content of the file p of the base into dst when
// withContent is set, closes dst and gives the copy the mode and the time of
// the file of the base.
func (l *Layered) fill(dst File, p string, info fs.FileInfo, withContent bool) error {
	if withContent {
		src, err := l.base.OpenFile(p, os.O_RDONLY, 0)
		if err != nil {
			_ = dst.Close()
			return err
		}
		_, err = io.Copy(dst, src)
		_ = src.Close()
		if err != nil {
			_ = dst.Close()
			return err
		}
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := l.upper.Chmod(p, info.Mode().Perm()); err != nil {
		return err
	}
	return l.upper.Chtimes(p, info.ModTime())
}
