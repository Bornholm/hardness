package vfs

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// ExtractTar writes the directories and the regular files of the tar archive
// r into fsys, below the directory dir, which it creates if needed. The
// archive is not compressed: gunzip it first. A name of the archive that
// would land outside dir, a link or a special file is an error: the files
// written up to it stay.
func ExtractTar(fsys FileSystem, dir string, r io.Reader) error {
	dir = Clean(dir)
	if err := MkdirAll(fsys, dir, 0o755); err != nil {
		return err
	}
	type dirTime struct {
		path string
		hdr  *tar.Header
	}
	var dirs []dirTime
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("tar: %w", err)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if name == "" || name == "." {
			continue
		}
		if strings.HasPrefix(name, "/") || hasDotDot(name) {
			return fmt.Errorf("tar: %s: the name leaves the directory of the archive", hdr.Name)
		}
		p := Clean(dir + "/" + name)
		mode := fs.FileMode(hdr.Mode).Perm()
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := MkdirAll(fsys, p, 0o755); err != nil {
				return err
			}
			if err := fsys.Chmod(p, mode|0o700); err != nil {
				return err
			}
			// Writing into a directory changes its time: set it last.
			dirs = append(dirs, dirTime{p, hdr})
		case tar.TypeReg:
			if err := MkdirAll(fsys, parentDir(p), 0o755); err != nil {
				return err
			}
			f, err := fsys.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			if err := fsys.Chmod(p, mode); err != nil {
				return err
			}
			if err := fsys.Chtimes(p, hdr.ModTime); err != nil {
				return err
			}
		case tar.TypeXGlobalHeader:
			continue
		default:
			return fmt.Errorf("tar: %s: only directories and regular files are supported", hdr.Name)
		}
	}
	done := map[string]bool{}
	for i := len(dirs) - 1; i >= 0; i-- {
		// The last entry of a directory wins, as with tar -x.
		if done[dirs[i].path] {
			continue
		}
		done[dirs[i].path] = true
		if err := fsys.Chmod(dirs[i].path, fs.FileMode(dirs[i].hdr.Mode).Perm()); err != nil {
			return err
		}
		if err := fsys.Chtimes(dirs[i].path, dirs[i].hdr.ModTime); err != nil {
			return err
		}
	}
	return nil
}

func hasDotDot(name string) bool {
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func parentDir(p string) string {
	if i := strings.LastIndex(p, "/"); i > 0 {
		return p[:i]
	}
	return "/"
}
