package vfs_test

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/bornholm/hardness/vfs"
)

func TestWriteReadAndList(t *testing.T) {
	f := vfs.NewMemory(vfs.MemoryOptions{})
	if err := vfs.MkdirAll(f, "/a/b", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(f, "/a/b/file.txt", []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, err := vfs.ReadFile(f, "a/b/../b/file.txt")
	if err != nil || string(data) != "hello" {
		t.Fatalf("data=%q err=%v", data, err)
	}
	entries, err := f.ReadDir("/a")
	if err != nil || len(entries) != 1 || entries[0].Name() != "b" || !entries[0].IsDir() {
		t.Fatalf("entries=%v err=%v", entries, err)
	}
}

func TestErrors(t *testing.T) {
	f := vfs.NewMemory(vfs.MemoryOptions{})
	vfs.WriteFile(f, "/file", []byte("x"), 0o644)
	vfs.MkdirAll(f, "/dir/sub", 0o755)

	if _, err := vfs.ReadFile(f, "/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	if err := vfs.WriteFile(f, "/missing/file", nil, 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing parent: %v", err)
	}
	if err := vfs.WriteFile(f, "/file/child", nil, 0o644); !errors.Is(err, vfs.ErrNotDir) {
		t.Errorf("file as directory: %v", err)
	}
	if _, err := vfs.ReadFile(f, "/dir"); !errors.Is(err, vfs.ErrIsDir) {
		t.Errorf("read a directory: %v", err)
	}
	if err := f.Remove("/dir"); !errors.Is(err, vfs.ErrNotEmpty) {
		t.Errorf("remove a non-empty directory: %v", err)
	}
	if err := f.Rename("/dir", "/dir/sub/inside"); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("rename into itself: %v", err)
	}
	if _, err := f.OpenFile("/file", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); !errors.Is(err, fs.ErrExist) {
		t.Errorf("exclusive create: %v", err)
	}
}

func TestQuota(t *testing.T) {
	f := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 10})
	if err := vfs.WriteFile(f, "/a", []byte("12345678"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(f, "/b", []byte("123"), 0o644); !errors.Is(err, vfs.ErrQuota) {
		t.Fatalf("over quota: %v", err)
	}
	// Replacing and removing files gives the space back.
	if err := vfs.WriteFile(f, "/a", []byte("12"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(f, "/b", []byte("12345678"), 0o644); err != nil {
		t.Fatalf("after shrinking /a: %v", err)
	}
	vfs.RemoveAll(f, "/b")
	if used := f.Used(); used != 2 {
		t.Fatalf("used=%d, want 2", used)
	}
}

func TestAppendAndRename(t *testing.T) {
	f := vfs.NewMemory(vfs.MemoryOptions{})
	vfs.WriteFile(f, "/log", []byte("a"), 0o644)
	file, err := f.OpenFile("/log", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	file.Write([]byte("b"))
	file.Close()
	if err := f.Rename("/log", "/moved"); err != nil {
		t.Fatal(err)
	}
	if data, _ := vfs.ReadFile(f, "/moved"); string(data) != "ab" {
		t.Fatalf("data=%q", data)
	}
	if _, err := f.Stat("/log"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old path still there: %v", err)
	}
}

func TestMemoryBoundsTheNumberOfFiles(t *testing.T) {
	m := vfs.NewMemory(vfs.MemoryOptions{MaxFiles: 3})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(m.Mkdir("/d", 0o755))
	must(vfs.WriteFile(m, "/d/a", nil, 0o644))
	must(vfs.WriteFile(m, "/b", nil, 0o644))
	if err := vfs.WriteFile(m, "/c", nil, 0o644); !errors.Is(err, vfs.ErrTooManyFiles) {
		t.Fatalf("a fourth file: %v", err)
	}
	if err := m.Mkdir("/e", 0o755); !errors.Is(err, vfs.ErrTooManyFiles) {
		t.Fatalf("a fourth directory: %v", err)
	}
	// Writing to a file that exists, renaming over one and removing make room.
	must(vfs.WriteFile(m, "/b", []byte("x"), 0o644))
	must(m.Rename("/b", "/d/a"))
	must(vfs.WriteFile(m, "/c", nil, 0o644))
	must(vfs.RemoveAll(m, "/d"))
	if m.Files() != 1 {
		t.Fatalf("files = %d", m.Files())
	}
}
