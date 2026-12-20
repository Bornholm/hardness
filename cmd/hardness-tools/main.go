// Command hardness-tools is the module of the commands of package tools:
// unzip, zip, tar, gzip, gunzip, zcat, file, od, xxd and base64. Built with
// GOOS=wasip1, it is hardness-tools.wasm, which the host registers under each
// of these names: the name it is run by says which command to run. Run as
// hardness-tools, it takes the command as its first argument.
package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/bornholm/hardness/tools"
	"github.com/bornholm/hardness/vfs"
)

func main() {
	// The host says the working directory in PWD. TinyGo's Getwd asks
	// wasi-libc, which says "/" whatever it is.
	dir := os.Getenv("PWD")
	if !strings.HasPrefix(dir, "/") {
		var err error
		if dir, err = os.Getwd(); err != nil {
			dir = "/"
		}
	}
	os.Exit(tools.Run(context.Background(), &tools.Call{
		Args:   os.Args,
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Dir:    dir,
		FS:     newOSFS(dir, preopened()),
	}))
}

// osFS is the filesystem the module sees, through WASI.
//
// wasi-libc, the library of TinyGo, takes "/" for its working directory and
// looks a path up in the preopened directory with the longest matching name,
// "." on a tie with "/": a path directly at the root that is not a preopened
// directory of its own, "/f" or a directory made at the root since the run
// started, would name the same path in the working directory. osFS refuses
// those, unless the working directory is the root.
type osFS struct {
	// roots holds the directories at the root that have a preopen, nil
	// when every path is reachable.
	roots map[string]bool
}

func newOSFS(dir string, preopens []string) osFS {
	if preopens == nil || dir == "/" {
		return osFS{}
	}
	roots := map[string]bool{}
	for _, name := range preopens {
		if first := strings.TrimPrefix(name, "/"); strings.HasPrefix(name, "/") && first != "" && !strings.Contains(first, "/") {
			roots[first] = true
		}
	}
	return osFS{roots: roots}
}

// reach fails with fs.ErrPermission for a path this run cannot reach.
func (o osFS) reach(op, p string) error {
	if o.roots == nil || !path.IsAbs(p) {
		return nil
	}
	first, _, _ := strings.Cut(strings.TrimPrefix(path.Clean(p), "/"), "/")
	if o.roots[first] {
		return nil
	}
	return &fs.PathError{Op: op, Path: p, Err: fs.ErrPermission}
}

// vfsError gives the errors of the system the meaning vfs gives them, which
// the commands word.
func vfsError(err error) error {
	var pe *fs.PathError
	inner := err
	if errors.As(err, &pe) {
		inner = pe.Err
	}
	var mapped error
	switch {
	case errors.Is(inner, syscall.EISDIR):
		mapped = vfs.ErrIsDir
	case errors.Is(inner, syscall.ENOTDIR):
		mapped = vfs.ErrNotDir
	case errors.Is(inner, syscall.ENOTEMPTY):
		mapped = vfs.ErrNotEmpty
	default:
		return worded(err)
	}
	if pe != nil {
		return &fs.PathError{Op: pe.Op, Path: pe.Path, Err: mapped}
	}
	return mapped
}

// errnoText words the errors the host gives, those of wasi/funcs.go, as Go
// does on wasip1: TinyGo says "errno 51" for all of them.
var errnoText = map[syscall.Errno]string{
	syscall.E2BIG:        "Argument list too long",
	syscall.EACCES:       "Permission denied",
	syscall.EBADF:        "Bad file number",
	syscall.EBUSY:        "Device or resource busy",
	syscall.ECANCELED:    "Operation canceled.",
	syscall.EEXIST:       "File exists",
	syscall.EFAULT:       "Bad address",
	syscall.EFBIG:        "File too large",
	syscall.EINVAL:       "Invalid argument",
	syscall.EIO:          "I/O error",
	syscall.EISDIR:       "Is a directory",
	syscall.EMFILE:       "Too many open files",
	syscall.ENAMETOOLONG: "File name too long",
	syscall.ENOENT:       "No such file or directory",
	syscall.ENOSPC:       "No space left on device",
	syscall.ENOSYS:       "Not implemented on " + runtime.GOOS,
	syscall.ENOTDIR:      "Not a directory",
	syscall.ENOTEMPTY:    "Directory not empty",
	syscall.ENOTSUP:      "Not supported",
	syscall.EPIPE:        "Broken pipe",
	syscall.ESPIPE:       "Illegal seek",
}

// errnoError is an Errno with its words. errors.Is still finds the Errno,
// and through it fs.ErrNotExist and the others.
type errnoError struct {
	errno syscall.Errno
	text  string
}

func (e errnoError) Error() string { return e.text }
func (e errnoError) Unwrap() error { return e.errno }

// worded gives the Errno of err its words, in the *fs.PathError of an open
// or the *os.LinkError of a rename that holds it.
func worded(err error) error {
	errno, ok := err.(syscall.Errno)
	var pe *fs.PathError
	var le *os.LinkError
	switch {
	case ok:
	case errors.As(err, &pe):
		errno, ok = pe.Err.(syscall.Errno)
	case errors.As(err, &le):
		errno, ok = le.Err.(syscall.Errno)
	}
	text := errnoText[errno]
	if !ok || text == "" {
		return err
	}
	switch {
	case pe != nil:
		return &fs.PathError{Op: pe.Op, Path: pe.Path, Err: errnoError{errno, text}}
	case le != nil:
		return &os.LinkError{Op: le.Op, Old: le.Old, New: le.New, Err: errnoError{errno, text}}
	}
	return errnoError{errno, text}
}

// osFile words the errors of the reads and writes of a file, and names it
// by the path it was opened with: TinyGo names it from the preopened
// directory it found it in. The file is a named field, not embedded, so
// that no method of *os.File, such as WriteString, goes around these.
type osFile struct {
	file *os.File
	path string
}

func (f osFile) error(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		pe.Path = f.path
	}
	return vfsError(err)
}

func (f osFile) Read(b []byte) (int, error) {
	n, err := f.file.Read(b)
	if err == io.EOF {
		return n, err
	}
	return n, f.error(err)
}

func (f osFile) Write(b []byte) (int, error) {
	n, err := f.file.Write(b)
	return n, f.error(err)
}

func (f osFile) Close() error { return f.error(f.file.Close()) }

func (f osFile) Stat() (fs.FileInfo, error) {
	info, err := f.file.Stat()
	return info, f.error(err)
}

func (o osFS) Stat(p string) (fs.FileInfo, error) {
	if err := o.reach("stat", p); err != nil {
		return nil, err
	}
	info, err := os.Stat(p)
	return info, vfsError(err)
}

func (o osFS) ReadDir(p string) ([]fs.DirEntry, error) {
	if err := o.reach("open", p); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(p)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, vfsError(err)
}

func (o osFS) OpenFile(p string, flag int, perm fs.FileMode) (vfs.File, error) {
	if err := o.reach("open", p); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, flag, perm)
	if err != nil {
		return nil, vfsError(err)
	}
	return osFile{f, p}, nil
}

func (o osFS) Mkdir(p string, perm fs.FileMode) error {
	if err := o.reach("mkdir", p); err != nil {
		return err
	}
	return vfsError(os.Mkdir(p, perm))
}

func (o osFS) Remove(p string) error {
	if err := o.reach("remove", p); err != nil {
		return err
	}
	return vfsError(os.Remove(p))
}

func (o osFS) Rename(oldPath, newPath string) error {
	if err := o.reach("rename", oldPath); err != nil {
		return err
	}
	if err := o.reach("rename", newPath); err != nil {
		return err
	}
	return vfsError(os.Rename(oldPath, newPath))
}

func (o osFS) Chmod(p string, mode fs.FileMode) error {
	if err := o.reach("chmod", p); err != nil {
		return err
	}
	return vfsError(os.Chmod(p, mode))
}

func (o osFS) Chtimes(p string, mtime time.Time) error {
	if err := o.reach("chtimes", p); err != nil {
		return err
	}
	return vfsError(os.Chtimes(p, mtime, mtime))
}
