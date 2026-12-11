package vfs_test

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/bornholm/leash2/vfs"
)

func TestWriteReadAndList(t *testing.T) {
	f := vfs.New(vfs.Options{})
	if err := f.MkdirAll("/a/b", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/a/b/file.txt", []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	data, err := f.ReadFile("a/b/../b/file.txt")
	if err != nil || string(data) != "hello" {
		t.Fatalf("data=%q err=%v", data, err)
	}
	entries, err := f.ReadDir("/a")
	if err != nil || len(entries) != 1 || entries[0].Name() != "b" || !entries[0].IsDir() {
		t.Fatalf("entries=%v err=%v", entries, err)
	}
}

func TestErrors(t *testing.T) {
	f := vfs.New(vfs.Options{})
	f.WriteFile("/file", []byte("x"), 0o644)
	f.MkdirAll("/dir/sub", 0o755)

	if _, err := f.ReadFile("/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	if err := f.WriteFile("/missing/file", nil, 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing parent: %v", err)
	}
	if err := f.WriteFile("/file/child", nil, 0o644); !errors.Is(err, vfs.ErrNotDir) {
		t.Errorf("file as directory: %v", err)
	}
	if _, err := f.ReadFile("/dir"); !errors.Is(err, vfs.ErrIsDir) {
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
	f := vfs.New(vfs.Options{MaxBytes: 10})
	if err := f.WriteFile("/a", []byte("12345678"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/b", []byte("123"), 0o644); !errors.Is(err, vfs.ErrQuota) {
		t.Fatalf("over quota: %v", err)
	}
	// Replacing and removing files gives the space back.
	if err := f.WriteFile("/a", []byte("12"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/b", []byte("12345678"), 0o644); err != nil {
		t.Fatalf("after shrinking /a: %v", err)
	}
	f.RemoveAll("/b")
	if used := f.Used(); used != 2 {
		t.Fatalf("used=%d, want 2", used)
	}
}

func TestAppendAndRename(t *testing.T) {
	f := vfs.New(vfs.Options{})
	f.WriteFile("/log", []byte("a"), 0o644)
	file, err := f.OpenFile("/log", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	file.Write([]byte("b"))
	file.Close()
	if err := f.Rename("/log", "/moved"); err != nil {
		t.Fatal(err)
	}
	if data, _ := f.ReadFile("/moved"); string(data) != "ab" {
		t.Fatalf("data=%q", data)
	}
	if _, err := f.Stat("/log"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old path still there: %v", err)
	}
}
