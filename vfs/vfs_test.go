package vfs_test

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"strings"
	"testing"
	"time"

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

func TestMemoryReplaceWithReportsBothTrees(t *testing.T) {
	live := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 100})
	mustWrite(t, live, "/old", "gone")
	since := live.Generation()
	staged := live.Sibling()
	if err := vfs.MkdirAll(staged, "/d", 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, staged, "/d/new", "came")
	if err := live.ReplaceWith(staged); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(live.ChangedSince(since), " "); got != "/d /d/new /old" {
		t.Fatalf("changed paths: %s", got)
	}
	if data, err := vfs.ReadFile(live, "/d/new"); err != nil || string(data) != "came" {
		t.Fatalf("%q %v", data, err)
	}
	if live.Used() != 4 || live.Files() != 2 || staged.Used() != 0 || staged.Files() != 0 {
		t.Fatalf("accounting: live %d bytes %d files, staged %d bytes %d files", live.Used(), live.Files(), staged.Used(), staged.Files())
	}

	big := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1000})
	mustWrite(t, big, "/f", strings.Repeat("x", 200))
	if err := live.ReplaceWith(big); !errors.Is(err, vfs.ErrQuota) {
		t.Fatalf("a tree over the quota: %v", err)
	}
}

func TestMemoryFileTruncateReadAtWriteAt(t *testing.T) {
	m := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 10})
	f, err := m.OpenFile("/f", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	type sized interface {
		Truncate(int64) error
		io.ReaderAt
		io.WriterAt
	}
	file := f.(sized)
	if err := file.Truncate(11); !errors.Is(err, vfs.ErrQuota) {
		t.Fatalf("over the quota: %v", err)
	}
	if err := file.Truncate(6); err != nil || m.Used() != 6 {
		t.Fatalf("%v, used %d", err, m.Used())
	}
	if _, err := file.WriteAt([]byte("cd"), 2); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if n, err := file.ReadAt(buf, 1); n != 4 || err != nil || string(buf) != "\x00cd\x00" {
		t.Fatalf("%d %v %q", n, err, buf)
	}
	if n, err := file.ReadAt(buf, 4); n != 2 || err != io.EOF {
		t.Fatalf("the end: %d %v", n, err)
	}
	if err := file.Truncate(3); err != nil || m.Used() != 3 {
		t.Fatalf("%v, used %d", err, m.Used())
	}
}

func mustWrite(t *testing.T, fsys vfs.FileSystem, p, content string) {
	t.Helper()
	if err := vfs.WriteFile(fsys, p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// WriteAt refuses an offset whose end would overflow an int.
func TestMemoryFileWriteAtRefusesAnOverflow(t *testing.T) {
	m := vfs.NewMemory(vfs.MemoryOptions{})
	f, err := m.OpenFile("/f", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := f.(io.WriterAt)
	if _, err := w.WriteAt([]byte("ab"), int64(math.MaxInt)-1); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("WriteAt near the largest int: %v", err)
	}
}

// Two trees swapped both ways at once do not wait on each other.
func TestMemoryReplaceWithBothWays(t *testing.T) {
	a, b := vfs.NewMemory(vfs.MemoryOptions{}), vfs.NewMemory(vfs.MemoryOptions{})
	done := make(chan struct{})
	go func() {
		for range 1000 {
			_ = a.ReplaceWith(b)
		}
		close(done)
	}()
	for range 1000 {
		_ = b.ReplaceWith(a)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a.ReplaceWith(b) and b.ReplaceWith(a) deadlocked")
	}
}

func TestMemoryRefusesPathsPastTheLimitsOfLinux(t *testing.T) {
	m := vfs.NewMemory(vfs.MemoryOptions{})
	long := "/" + strings.Repeat("n", vfs.MaxName+1)
	if err := m.Mkdir(long, 0o755); !errors.Is(err, vfs.ErrNameTooLong) {
		t.Errorf("Mkdir of a name of %d bytes: %v", vfs.MaxName+1, err)
	}
	if err := vfs.WriteFile(m, long, nil, 0o644); !errors.Is(err, vfs.ErrNameTooLong) {
		t.Errorf("creating a file with a name of %d bytes: %v", vfs.MaxName+1, err)
	}
	// Directories of 99 bytes, 100 with the slash, up to MaxPath.
	name := strings.Repeat("d", 99)
	p := ""
	for len(p)+100 <= vfs.MaxPath {
		p += "/" + name
		if err := m.Mkdir(p, 0o755); err != nil {
			t.Fatalf("Mkdir at %d bytes: %v", len(p), err)
		}
	}
	if err := m.Mkdir(p+"/"+name, 0o755); !errors.Is(err, vfs.ErrNameTooLong) {
		t.Errorf("Mkdir past %d bytes: %v", vfs.MaxPath, err)
	}
	// A tree moved under a longer prefix cannot take its paths past it.
	prefix := "/" + strings.Repeat("x", 99)
	if err := m.Mkdir(prefix, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.Rename("/"+name, prefix+"/"+name); !errors.Is(err, vfs.ErrNameTooLong) {
		t.Errorf("Rename of the deep tree 100 bytes lower: %v", err)
	}
	if _, err := m.Stat("/" + name); err != nil {
		t.Errorf("the refused rename moved the tree: %v", err)
	}
}

func TestMemoryCountsTheLengthOfPaths(t *testing.T) {
	m := vfs.NewMemory(vfs.MemoryOptions{MaxPathBytes: 19})
	for _, p := range []string{"/a", "/a/b", "/a/b/c"} { // 2+4+6 = 12 bytes
		if err := m.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.PathBytes(); got != 12 {
		t.Errorf("PathBytes = %d, want 12", got)
	}
	if err := m.Mkdir("/a/b/c/d", 0o755); !errors.Is(err, vfs.ErrQuota) {
		t.Errorf("Mkdir past the quota of paths: %v", err)
	}
	// /a to /aaa lengthens three paths by 2 bytes: 18.
	if err := m.Rename("/a", "/aaa"); err != nil {
		t.Fatal(err)
	}
	if got := m.PathBytes(); got != 18 {
		t.Errorf("PathBytes after the rename = %d, want 18", got)
	}
	// /aaa to /aaaaa would need 24.
	if err := m.Rename("/aaa", "/aaaaa"); !errors.Is(err, vfs.ErrQuota) {
		t.Errorf("Rename past the quota of paths: %v", err)
	}
	if err := vfs.RemoveAll(m, "/aaa"); err != nil {
		t.Fatal(err)
	}
	if got := m.PathBytes(); got != 0 {
		t.Errorf("PathBytes of an empty filesystem = %d", got)
	}
}

func TestMemoryCountsPathsWhenATreeReplacesAFile(t *testing.T) {
	m := vfs.NewMemory(vfs.MemoryOptions{})
	for _, p := range []string{"/d", "/d/x", "/d/x/y"} { // 2+4+6 = 12 bytes
		if err := m.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := vfs.WriteFile(m, "/file", nil, 0o644); err != nil { // 5 bytes
		t.Fatal(err)
	}
	// The three paths of the tree grow by 3 bytes each, the file goes:
	// 12 + 9 = 21 bytes, "/file", "/file/x" and "/file/x/y".
	if err := m.Rename("/d", "/file"); err != nil {
		t.Fatal(err)
	}
	if got := m.PathBytes(); got != 21 {
		t.Errorf("PathBytes = %d, want 21", got)
	}
	if got := m.Files(); got != 3 {
		t.Errorf("Files = %d, want 3", got)
	}
}
