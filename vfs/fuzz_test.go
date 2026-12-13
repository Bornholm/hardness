package vfs_test

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/hardness/vfs"
)

// used walks the filesystem and adds up the sizes of its files.
func used(t *testing.T, m *vfs.Memory, dir string) int64 {
	t.Helper()
	entries, err := m.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	var total int64
	for _, entry := range entries {
		p := strings.TrimSuffix(dir, "/") + "/" + entry.Name()
		info, err := m.Stat(p)
		if err != nil {
			t.Fatalf("%q is listed but Stat fails: %v", p, err)
		}
		if info.IsDir() {
			total += used(t, m, p)
		} else {
			total += info.Size()
		}
	}
	return total
}

// FuzzMemory applies a sequence of operations read from the input, then
// checks that the quota still counts what the files hold and that every
// listed entry exists. Paths come from a small set, so that operations meet.
func FuzzMemory(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
	f.Add([]byte("mkdir write rename remove write"))
	f.Add([]byte{1, 0, 9, 1, 1, 9, 4, 0, 1, 3, 1, 0, 2, 5, 7, 1, 5, 0, 200})
	names := []string{"/a", "/a/b", "/a/b/c", "/d", "/a/../d", "/", "", "a//b/", "/d/e", "/a/b/../../x", "/./d/.", "/x/y/z"}
	f.Fuzz(func(t *testing.T, ops []byte) {
		const quota = 512
		m := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: quota})
		next := func() byte {
			if len(ops) == 0 {
				return 0
			}
			b := ops[0]
			ops = ops[1:]
			return b
		}
		for len(ops) > 0 {
			op, p := next()%9, names[int(next())%len(names)]
			switch op {
			case 0:
				m.Mkdir(p, 0o755)
			case 1:
				vfs.WriteFile(m, p, make([]byte, int(next())), 0o644)
			case 2:
				m.Remove(p)
			case 3:
				m.Rename(p, names[int(next())%len(names)])
			case 4:
				vfs.MkdirAll(m, p, 0o755)
			case 5:
				vfs.RemoveAll(m, p)
			case 6:
				if file, err := m.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err == nil {
					file.Write(make([]byte, int(next())))
					file.Close()
				}
			case 7:
				m.Chmod(p, fs.FileMode(next()))
				m.Chtimes(p, time.Unix(int64(next()), 0))
			case 8:
				if file, err := m.OpenFile(p, os.O_RDWR|os.O_TRUNC, 0); err == nil {
					file.Write(make([]byte, int(next())))
					file.Close()
				}
			}
		}
		if count := countFiles(t, m, "/"); count != m.Files() {
			t.Fatalf("the tree holds %d files and directories and the limit counts %d", count, m.Files())
		}
		if bytes := pathBytes(t, m, "/"); bytes != m.PathBytes() {
			t.Fatalf("the paths of the tree take %d bytes and the quota counts %d", bytes, m.PathBytes())
		}
		total := used(t, m, "/")
		if total != m.Used() {
			t.Fatalf("the files hold %d bytes and the quota counts %d", total, m.Used())
		}
		if total > quota {
			t.Fatalf("the files hold %d bytes, over the quota of %d", total, quota)
		}
		if _, err := m.Stat("/"); err != nil {
			t.Fatalf("the root is gone: %v", err)
		}
		// Everything can be removed, and nothing is left counted.
		entries, _ := m.ReadDir("/")
		for _, entry := range entries {
			if err := vfs.RemoveAll(m, "/"+entry.Name()); err != nil {
				t.Fatalf("RemoveAll(%q): %v", entry.Name(), err)
			}
		}
		if m.Used() != 0 || m.PathBytes() != 0 {
			t.Fatalf("%d bytes and %d bytes of paths are still counted in an empty filesystem", m.Used(), m.PathBytes())
		}
	})
}

// FuzzClean checks that every path has one canonical form inside the root.
func FuzzClean(f *testing.F) {
	for _, seed := range []string{"", "/", "a/b", "../../etc/passwd", "/a/./b/../c/", "//a", "a/..", "\x00", "a\\..\\b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, p string) {
		clean := vfs.Clean(p)
		if !strings.HasPrefix(clean, "/") {
			t.Fatalf("Clean(%q) = %q is not absolute", p, clean)
		}
		if clean != vfs.Clean(clean) {
			t.Fatalf("Clean(%q) = %q is not stable", p, clean)
		}
		for _, part := range strings.Split(clean, "/")[1:] {
			if part == ".." || part == "." || part == "" && clean != "/" {
				t.Fatalf("Clean(%q) = %q keeps %q", p, clean, part)
			}
		}
		m := vfs.NewMemory(vfs.MemoryOptions{})
		if _, err := m.Stat(p); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, vfs.ErrNotDir) {
			t.Fatalf("Stat(%q): %v", p, err)
		}
	})
}

func countFiles(t *testing.T, m *vfs.Memory, dir string) int {
	entries, err := m.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	count := len(entries)
	for _, entry := range entries {
		if entry.IsDir() {
			count += countFiles(t, m, vfs.Clean(dir+"/"+entry.Name()))
		}
	}
	return count
}

// pathBytes adds up the lengths of the full paths below dir.
func pathBytes(t *testing.T, m *vfs.Memory, dir string) int64 {
	entries, err := m.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, entry := range entries {
		p := vfs.Clean(dir + "/" + entry.Name())
		total += int64(len(p))
		if entry.IsDir() {
			total += pathBytes(t, m, p)
		}
	}
	return total
}
