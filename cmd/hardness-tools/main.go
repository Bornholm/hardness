// Command hardness-tools is the module of the commands of package tools:
// unzip, zip, tar, gzip, gunzip, zcat, file, od, xxd and base64. Built with
// GOOS=wasip1, it is hardness-tools.wasm, which the host registers under each
// of these names: the name it is run by says which command to run. Run as
// hardness-tools, it takes the command as its first argument.
package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sort"
	"syscall"
	"time"

	"github.com/bornholm/hardness/tools"
	"github.com/bornholm/hardness/vfs"
)

func main() {
	dir, err := os.Getwd()
	if err != nil {
		dir = "/"
	}
	os.Exit(tools.Run(context.Background(), &tools.Call{
		Args:   os.Args,
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Dir:    dir,
		FS:     osFS{},
	}))
}

// osFS is the filesystem the module sees, through WASI.
type osFS struct{}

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
		return err
	}
	if pe != nil {
		return &fs.PathError{Op: pe.Op, Path: pe.Path, Err: mapped}
	}
	return mapped
}

func (osFS) Stat(p string) (fs.FileInfo, error) {
	info, err := os.Stat(p)
	return info, vfsError(err)
}

func (osFS) ReadDir(p string) ([]fs.DirEntry, error) {
	entries, err := os.ReadDir(p)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, vfsError(err)
}

func (osFS) OpenFile(p string, flag int, perm fs.FileMode) (vfs.File, error) {
	f, err := os.OpenFile(p, flag, perm)
	if err != nil {
		return nil, vfsError(err)
	}
	return f, nil
}

func (osFS) Mkdir(p string, perm fs.FileMode) error { return vfsError(os.Mkdir(p, perm)) }
func (osFS) Remove(p string) error                  { return vfsError(os.Remove(p)) }
func (osFS) Rename(oldPath, newPath string) error   { return vfsError(os.Rename(oldPath, newPath)) }
func (osFS) Chmod(p string, mode fs.FileMode) error { return vfsError(os.Chmod(p, mode)) }
func (osFS) Chtimes(p string, mtime time.Time) error {
	return vfsError(os.Chtimes(p, mtime, mtime))
}
