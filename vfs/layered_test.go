package vfs_test

import (
	"archive/tar"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/hardness/vfs"
)

// layered returns a base holding /usr/lib/a.txt and /usr/lib/sub/b.txt
// under an empty upper filesystem.
func layered(t *testing.T) (*vfs.Layered, *vfs.Memory, *vfs.Memory) {
	t.Helper()
	base := vfs.NewMemory(vfs.MemoryOptions{})
	for p, data := range map[string]string{"/usr/lib/a.txt": "base a", "/usr/lib/sub/b.txt": "base b"} {
		if err := vfs.MkdirAll(base, p[:strings.LastIndex(p, "/")], 0o755); err != nil {
			t.Fatal(err)
		}
		if err := vfs.WriteFile(base, p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	upper := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1 << 20})
	if err := vfs.MkdirAll(upper, "/home/user", 0o755); err != nil {
		t.Fatal(err)
	}
	return vfs.NewLayered(base, upper), base, upper
}

func names(t *testing.T, fsys vfs.FileSystem, p string) string {
	t.Helper()
	entries, err := fsys.ReadDir(p)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return strings.Join(out, " ")
}

func read(t *testing.T, fsys vfs.FileSystem, p string) string {
	t.Helper()
	data, err := vfs.ReadFile(fsys, p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestLayeredReadsBothLayers(t *testing.T) {
	l, _, upper := layered(t)
	if got := names(t, l, "/"); got != "home usr" {
		t.Errorf("root: %q", got)
	}
	if got := read(t, l, "/usr/lib/a.txt"); got != "base a" {
		t.Errorf("a: %q", got)
	}
	// Nothing of the base reached the upper filesystem.
	if got := names(t, upper, "/"); got != "home" {
		t.Errorf("upper: %q", got)
	}
}

func TestLayeredCopiesOnWrite(t *testing.T) {
	l, base, upper := layered(t)
	since := upper.Generation()
	if err := vfs.WriteFile(l, "/usr/lib/a.txt", []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := l.OpenFile("/usr/lib/sub/b.txt", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte(" appended"))
	_ = f.Close()
	if err := vfs.WriteFile(l, "/usr/lib/new.txt", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := read(t, l, "/usr/lib/a.txt") + "|" + read(t, l, "/usr/lib/sub/b.txt"); got != "changed|base b appended" {
		t.Errorf("merged: %q", got)
	}
	if got := read(t, base, "/usr/lib/a.txt"); got != "base a" {
		t.Errorf("the base changed: %q", got)
	}
	if got := strings.Join(upper.ChangedSince(since), " "); got != "/usr /usr/lib /usr/lib/a.txt /usr/lib/new.txt /usr/lib/sub /usr/lib/sub/b.txt" {
		t.Errorf("changes: %q", got)
	}
	if got := names(t, l, "/usr/lib"); got != "a.txt new.txt sub" {
		t.Errorf("listing: %q", got)
	}
}

func TestLayeredRefusesToRemoveTheBase(t *testing.T) {
	l, _, _ := layered(t)
	for _, err := range []error{
		l.Remove("/usr/lib/a.txt"),
		l.Remove("/usr/lib/sub"),
		l.Rename("/usr/lib/a.txt", "/home/user/a.txt"),
		vfs.RemoveAll(l, "/usr"),
	} {
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("got %v, want a permission error", err)
		}
	}
	// A copy goes, and the file of the base comes back.
	if err := vfs.WriteFile(l, "/usr/lib/a.txt", []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove("/usr/lib/a.txt"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, l, "/usr/lib/a.txt"); got != "base a" {
		t.Errorf("after removing the copy: %q", got)
	}
	// What the upper filesystem added below the base goes as usual.
	if err := vfs.WriteFile(l, "/usr/lib/mine", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Rename("/usr/lib/mine", "/usr/lib/sub/mine"); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove("/usr/lib/sub/mine"); err != nil {
		t.Fatal(err)
	}
	// Nothing replaces a directory of the base, and a file may hide a file.
	if err := vfs.WriteFile(l, "/home/user/f", []byte("over"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Rename("/home/user/f", "/usr/lib/sub"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("over a directory: %v", err)
	}
	if err := l.Rename("/home/user/f", "/usr/lib/a.txt"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, l, "/usr/lib/a.txt"); got != "over" {
		t.Errorf("hidden: %q", got)
	}
}

func TestLayeredErrors(t *testing.T) {
	l, _, _ := layered(t)
	if err := l.Mkdir("/usr/lib", 0o755); !errors.Is(err, fs.ErrExist) {
		t.Errorf("mkdir over the base: %v", err)
	}
	if _, err := l.OpenFile("/usr/lib/a.txt", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); !errors.Is(err, fs.ErrExist) {
		t.Errorf("exclusive create: %v", err)
	}
	if _, err := l.OpenFile("/usr/lib", os.O_WRONLY, 0); err == nil {
		t.Error("opened a directory of the base for writing")
	}
	if _, err := l.Stat("/usr/nope/x"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat: %v", err)
	}
	if err := vfs.WriteFile(l, "/usr/nope/x", nil, 0o644); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("create without a parent: %v", err)
	}
}

func TestLayeredChmodAndChtimesCopy(t *testing.T) {
	l, _, upper := layered(t)
	if err := l.Chmod("/usr/lib/a.txt", 0o755); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := l.Chtimes("/usr/lib/sub", when); err != nil {
		t.Fatal(err)
	}
	info, err := upper.Stat("/usr/lib/a.txt")
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("chmod: %v %v", info, err)
	}
	if got := read(t, upper, "/usr/lib/a.txt"); got != "base a" {
		t.Errorf("copy: %q", got)
	}
	if info, err := l.Stat("/usr/lib/sub"); err != nil || !info.ModTime().Equal(when) {
		t.Errorf("chtimes: %v %v", info, err)
	}
	// The directory was copied, not what it holds.
	if _, err := upper.Stat("/usr/lib/sub/b.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("b was copied: %v", err)
	}
}

func TestLayeredQuotaCountsTheUpperOnly(t *testing.T) {
	base := vfs.NewMemory(vfs.MemoryOptions{})
	if err := vfs.WriteFile(base, "/big", bytes.Repeat([]byte("x"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	upper := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1024})
	l := vfs.NewLayered(base, upper)
	if err := l.Mkdir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(l, "/d/small", make([]byte, 512), 0o644); err != nil {
		t.Fatal(err)
	}
	// Copying the big file in would go over the quota of the upper one.
	if err := l.Chmod("/big", 0o600); !errors.Is(err, vfs.ErrQuota) {
		t.Errorf("copy over the quota: %v", err)
	}
	if _, err := upper.Stat("/big"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a partial copy stayed: %v", err)
	}
}

func tarOf(t *testing.T, entries ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, h := range entries {
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = w.Write(bytes.Repeat([]byte("y"), int(h.Size)))
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractTar(t *testing.T) {
	when := time.Date(2021, 5, 6, 7, 8, 9, 0, time.UTC)
	archive := tarOf(t,
		&tar.Header{Name: "./python3.15/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: when},
		&tar.Header{Name: "python3.15/os.py", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3, ModTime: when},
		&tar.Header{Name: "python3.15/enc/x.py", Typeflag: tar.TypeReg, Mode: 0o600, Size: 2, ModTime: when},
	)
	fsys := vfs.NewMemory(vfs.MemoryOptions{})
	if err := vfs.ExtractTar(fsys, "/usr/local/lib", bytes.NewReader(archive)); err != nil {
		t.Fatal(err)
	}
	if got := read(t, fsys, "/usr/local/lib/python3.15/os.py"); got != "yyy" {
		t.Errorf("content: %q", got)
	}
	info, err := fsys.Stat("/usr/local/lib/python3.15/enc/x.py")
	if err != nil || info.Mode().Perm() != 0o600 || !info.ModTime().Equal(when) {
		t.Errorf("x.py: %v %v", info, err)
	}
	if info, err := fsys.Stat("/usr/local/lib/python3.15"); err != nil || !info.ModTime().Equal(when) {
		t.Errorf("directory time: %v %v", info, err)
	}
	archive = tarOf(t, &tar.Header{Name: "ro/", Typeflag: tar.TypeDir, Mode: 0o555, ModTime: when},
		&tar.Header{Name: "ro/f", Typeflag: tar.TypeReg, Mode: 0o444, Size: 1, ModTime: when})
	if err := vfs.ExtractTar(fsys, "/m", bytes.NewReader(archive)); err != nil {
		t.Fatal(err)
	}
	if info, err := fsys.Stat("/m/ro"); err != nil || info.Mode().Perm() != 0o555 {
		t.Errorf("directory mode: %v %v", info, err)
	}
	// The last entry of a directory wins.
	archive = tarOf(t, &tar.Header{Name: "d/", Typeflag: tar.TypeDir, Mode: 0o700, ModTime: when},
		&tar.Header{Name: "d/", Typeflag: tar.TypeDir, Mode: 0o750, ModTime: when})
	if err := vfs.ExtractTar(fsys, "/n", bytes.NewReader(archive)); err != nil {
		t.Fatal(err)
	}
	if info, err := fsys.Stat("/n/d"); err != nil || info.Mode().Perm() != 0o750 {
		t.Errorf("twice the same directory: %v %v", info, err)
	}
	for _, bad := range [][]byte{
		tarOf(t, &tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o644}),
		tarOf(t, &tar.Header{Name: "/abs", Typeflag: tar.TypeReg, Mode: 0o644}),
		tarOf(t, &tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}),
		[]byte("not a tar archive at all, but long enough to have a header block......"),
	} {
		if err := vfs.ExtractTar(fsys, "/x", bytes.NewReader(bad)); err == nil {
			t.Errorf("accepted %q", bad[:20])
		}
	}
}

func TestLayeredCopiesGoAway(t *testing.T) {
	l, _, upper := layered(t)
	// The copy of a file moves away, and the file of the base shows again.
	if err := vfs.WriteFile(l, "/usr/lib/a.txt", []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Rename("/usr/lib/a.txt", "/home/user/a.txt"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, l, "/usr/lib/a.txt") + "|" + read(t, l, "/home/user/a.txt"); got != "base a|changed" {
		t.Errorf("after the rename: %q", got)
	}
	// Directories copied to hold a file go with it.
	if err := vfs.WriteFile(l, "/usr/lib/sub/tmp", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove("/usr/lib/sub/tmp"); err != nil {
		t.Fatal(err)
	}
	if got := names(t, upper, "/"); got != "home" {
		t.Errorf("upper after the removal: %q", got)
	}
	// A directory whose mode changed stays.
	if err := l.Chmod("/usr/lib/sub", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(l, "/usr/lib/sub/tmp", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove("/usr/lib/sub/tmp"); err != nil {
		t.Fatal(err)
	}
	if _, err := upper.Stat("/usr/lib/sub"); err != nil {
		t.Errorf("the changed directory went: %v", err)
	}
	if _, err := upper.Stat("/usr/lib/a.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a.txt: %v", err)
	}
}

func TestLayeredKeepsTheClock(t *testing.T) {
	when := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	upper := vfs.NewMemory(vfs.MemoryOptions{Now: func() time.Time { return when }})
	l := vfs.NewLayered(vfs.NewMemory(vfs.MemoryOptions{}), upper)
	if got := l.Now(); !got.Equal(when) {
		t.Errorf("now: %v", got)
	}
}

func TestLayeredFailedCopyLeavesNothing(t *testing.T) {
	base := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.MkdirAll(base, "/a/b", 0o755)
	_ = vfs.WriteFile(base, "/a/b/big", make([]byte, 4096), 0o644)
	upper := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1024})
	l := vfs.NewLayered(base, upper)
	if _, err := l.OpenFile("/a/b/big", os.O_WRONLY|os.O_APPEND, 0); !errors.Is(err, vfs.ErrQuota) {
		t.Fatalf("copy over the quota: %v", err)
	}
	if got := names(t, upper, "/"); got != "" {
		t.Errorf("upper: %q", got)
	}
}

func TestLayeredFailedMkdirLeavesNothing(t *testing.T) {
	base := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.MkdirAll(base, "/a/b/c/d", 0o755)
	upper := vfs.NewMemory(vfs.MemoryOptions{MaxFiles: 2})
	l := vfs.NewLayered(base, upper)
	if err := l.Mkdir("/a/b/c/d/e", 0o755); err == nil {
		t.Fatal("mkdir past the quota of files succeeded")
	}
	if got := names(t, upper, "/"); got != "" {
		t.Errorf("upper: %q", got)
	}
}

func TestLayeredFailedRenameLeavesNothing(t *testing.T) {
	base := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.MkdirAll(base, "/a/b/c/d", 0o755)
	upper := vfs.NewMemory(vfs.MemoryOptions{MaxFiles: 3})
	_ = vfs.WriteFile(upper, "/f", []byte("x"), 0o644)
	l := vfs.NewLayered(base, upper)
	if err := l.Rename("/f", "/a/b/c/d/f"); err == nil {
		t.Fatal("rename past the quota of files succeeded")
	}
	if got := names(t, upper, "/"); got != "f" {
		t.Errorf("upper: %q", got)
	}
}

func TestLayeredDirectoryOverAFileGoes(t *testing.T) {
	base := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.WriteFile(base, "/x", []byte("base"), 0o644)
	upper := vfs.NewMemory(vfs.MemoryOptions{})
	// A restore can bring such a tree into the upper filesystem.
	_ = upper.Mkdir("/x", 0o755)
	l := vfs.NewLayered(base, upper)
	if err := l.Remove("/x"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, l, "/x"); got != "base" {
		t.Errorf("x: %q", got)
	}
}

func TestLayeredCopyKeepsTheTimesOfDirectories(t *testing.T) {
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	base := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.MkdirAll(base, "/usr/lib", 0o755)
	_ = vfs.WriteFile(base, "/usr/lib/a.txt", []byte("a"), 0o644)
	for _, p := range []string{"/usr/lib", "/usr"} {
		_ = base.Chtimes(p, old)
	}
	l := vfs.NewLayered(base, vfs.NewMemory(vfs.MemoryOptions{}))
	if err := vfs.WriteFile(l, "/usr/lib/a.txt", []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/usr", "/usr/lib"} {
		if info, err := l.Stat(p); err != nil || !info.ModTime().Equal(old) {
			t.Errorf("%s: %v %v", p, info.ModTime(), err)
		}
	}
	// A directory already copied keeps its time when one below it is.
	_ = vfs.MkdirAll(base, "/usr/share/doc", 0o755)
	_ = vfs.WriteFile(base, "/usr/share/doc/x", []byte("x"), 0o644)
	for _, p := range []string{"/usr/share/doc", "/usr/share", "/usr"} {
		_ = base.Chtimes(p, old)
	}
	if err := vfs.WriteFile(l, "/usr/share/doc/x", []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/usr", "/usr/share", "/usr/share/doc"} {
		if info, err := l.Stat(p); err != nil || !info.ModTime().Equal(old) {
			t.Errorf("then %s: %v %v", p, info.ModTime(), err)
		}
	}
}

func TestLayeredPruneKeepsTheTimeOfTheParent(t *testing.T) {
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	base := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.MkdirAll(base, "/usr/lib/sub", 0o755)
	_ = vfs.WriteFile(base, "/usr/lib/a.txt", []byte("a"), 0o644)
	for _, p := range []string{"/usr/lib/sub", "/usr/lib", "/usr"} {
		_ = base.Chtimes(p, old)
	}
	upper := vfs.NewMemory(vfs.MemoryOptions{})
	l := vfs.NewLayered(base, upper)
	// The copy of a.txt keeps /usr/lib in the upper filesystem.
	if err := vfs.WriteFile(l, "/usr/lib/a.txt", []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(l, "/usr/lib/sub/tmp", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove("/usr/lib/sub/tmp"); err != nil {
		t.Fatal(err)
	}
	if _, err := upper.Stat("/usr/lib/sub"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("sub stayed: %v", err)
	}
	if info, err := l.Stat("/usr/lib"); err != nil || !info.ModTime().Equal(old) {
		t.Errorf("/usr/lib: %v %v", info.ModTime(), err)
	}
}

// The root holds directories only, which modules built with wasi-libc reach
// each through a preopen of its own; a file already there stays usable.
func TestLayeredRootHoldsDirectoriesOnly(t *testing.T) {
	l, _, upper := layered(t)
	if err := vfs.WriteFile(l, "/f", []byte("x"), 0o644); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("file created at the root: %v", err)
	}
	if err := vfs.WriteFile(l, "/home/user/f", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Rename("/home/user/f", "/f"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("file renamed into the root: %v", err)
	}
	if err := l.Mkdir("/data", 0o755); err != nil {
		t.Errorf("directory at the root: %v", err)
	}
	if err := l.Rename("/data", "/data2"); err != nil {
		t.Errorf("directory renamed at the root: %v", err)
	}
	if names(t, l, "/") != "data2 home usr" {
		t.Errorf("root: %s", names(t, l, "/"))
	}
	// As restored from a snapshot taken before.
	if err := vfs.WriteFile(upper, "/old", []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(l, "/old", []byte("b"), 0o644); err != nil || read(t, l, "/old") != "b" {
		t.Errorf("write over a file at the root: %v", err)
	}
	if err := l.Remove("/old"); err != nil {
		t.Errorf("remove a file at the root: %v", err)
	}
}
