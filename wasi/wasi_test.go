package wasi

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// guest stands for a module: a memory and the calls it makes.
type guest struct {
	t   *testing.T
	p   *Process
	mem []byte
	top uint32 // next free byte
}

func (g *guest) Read(offset, length uint32) ([]byte, bool) {
	if uint64(offset)+uint64(length) > uint64(len(g.mem)) {
		return nil, false
	}
	return append([]byte(nil), g.mem[offset:offset+length]...), true
}

func (g *guest) Write(offset uint32, data []byte) bool {
	if uint64(offset)+uint64(len(data)) > uint64(len(g.mem)) {
		return false
	}
	copy(g.mem[offset:], data)
	return true
}

// alloc reserves n bytes of the memory, aligned on 8.
func (g *guest) alloc(n int) uint32 {
	g.top = (g.top + 7) &^ 7
	at := g.top
	g.top += uint32(n)
	return at
}

func (g *guest) bytes(b []byte) (uint32, uint32) {
	at := g.alloc(len(b))
	copy(g.mem[at:], b)
	return at, uint32(len(b))
}

func (g *guest) u32(at uint32) uint32 { return binary.LittleEndian.Uint32(g.mem[at:]) }
func (g *guest) u64(at uint32) uint64 { return binary.LittleEndian.Uint64(g.mem[at:]) }

// call calls the function name and returns its errno.
func (g *guest) call(name string, args ...uint64) uint32 {
	g.t.Helper()
	for i, f := range Functions {
		if f.Name == name {
			if len(args) != len(f.Params) {
				g.t.Fatalf("%s takes %d arguments, not %d", name, len(f.Params), len(args))
			}
			errno, _ := g.p.Call(g, uint32(i), args)
			return errno
		}
	}
	g.t.Fatalf("no function %s", name)
	return 0
}

// iov lays out one iovec over data and returns its address.
func (g *guest) iov(data []byte) uint32 {
	ptr, n := g.bytes(data)
	vec := g.alloc(8)
	binary.LittleEndian.PutUint32(g.mem[vec:], ptr)
	binary.LittleEndian.PutUint32(g.mem[vec+4:], n)
	return vec
}

// open opens name relative to the preopened directory 3, the root.
func (g *guest) open(name string, oflags uint32, rights uint64, fdflags uint32) (uint32, uint32) {
	g.t.Helper()
	ptr, n := g.bytes([]byte(name))
	out := g.alloc(4)
	errno := g.call("path_open", 3, 0, uint64(ptr), uint64(n), uint64(oflags), rights, rights, uint64(fdflags), uint64(out))
	return g.u32(out), errno
}

func (g *guest) write(fd uint32, data string) (uint32, uint32) {
	vec := g.iov([]byte(data))
	out := g.alloc(4)
	errno := g.call("fd_write", uint64(fd), uint64(vec), 1, uint64(out))
	return g.u32(out), errno
}

func (g *guest) read(fd uint32, n int) (string, uint32) {
	buf := make([]byte, n)
	vec := g.iov(buf)
	out := g.alloc(4)
	errno := g.call("fd_read", uint64(fd), uint64(vec), 1, uint64(out))
	ptr := binary.LittleEndian.Uint32(g.mem[vec:])
	return string(g.mem[ptr : ptr+g.u32(out)]), errno
}

func newGuest(t *testing.T, ctx context.Context, opts ProcessOptions) *guest {
	if opts.FS == nil {
		opts.FS = vfs.NewMemory(vfs.MemoryOptions{})
	}
	return &guest{t: t, p: NewProcess(ctx, opts), mem: make([]byte, 1<<20), top: 8}
}

const (
	read  = rightFdRead | rightFdReaddir
	write = rightFdWrite
)

func TestArgsEnvironAndStreams(t *testing.T) {
	var stdout, stderr bytes.Buffer
	g := newGuest(t, context.Background(), ProcessOptions{
		Args: []string{"tool", "a b"}, Env: []string{"X=1"},
		Stdin: strings.NewReader("input"), Stdout: &stdout, Stderr: &stderr,
	})
	count, size := g.alloc(4), g.alloc(4)
	if errno := g.call("args_sizes_get", uint64(count), uint64(size)); errno != 0 || g.u32(count) != 2 || g.u32(size) != 9 {
		t.Fatalf("args_sizes_get: %d, %d, %d", errno, g.u32(count), g.u32(size))
	}
	ptrs, buf := g.alloc(8), g.alloc(9)
	if errno := g.call("args_get", uint64(ptrs), uint64(buf)); errno != 0 {
		t.Fatal(errno)
	}
	if got := string(g.mem[g.u32(ptrs+4) : g.u32(ptrs+4)+3]); got != "a b" {
		t.Errorf("second argument: %q", got)
	}
	ptrs, buf = g.alloc(4), g.alloc(4)
	g.call("environ_get", uint64(ptrs), uint64(buf))
	if got := string(g.mem[buf : buf+3]); got != "X=1" {
		t.Errorf("environment: %q", got)
	}
	if n, errno := g.write(1, "out"); n != 3 || errno != 0 {
		t.Errorf("fd_write 1: %d, %d", n, errno)
	}
	g.write(2, "err")
	if text, _ := g.read(0, 3); text != "inp" {
		t.Errorf("first read: %q", text)
	}
	if text, _ := g.read(0, 100); text != "ut" {
		t.Errorf("second read: %q", text)
	}
	if text, errno := g.read(0, 100); text != "" || errno != 0 {
		t.Errorf("at the end: %q, %d", text, errno)
	}
	if stdout.String() != "out" || stderr.String() != "err" {
		t.Errorf("streams: %q, %q", stdout.String(), stderr.String())
	}
	// The output is not a terminal, nor a file one can seek in.
	stat := g.alloc(24)
	g.call("fd_fdstat_get", 1, uint64(stat))
	if g.mem[stat] != filetypeUnknown {
		t.Errorf("stdout file type: %d", g.mem[stat])
	}
	if errno := g.call("fd_seek", 1, 0, 0, uint64(g.alloc(8))); errno != errnoSpipe {
		t.Errorf("seek on stdout: %d", errno)
	}
}

func TestFiles(t *testing.T) {
	fsys := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.MkdirAll(fsys, "/home/user", 0o755)
	_ = vfs.MkdirAll(fsys, "/tmp", 0o755)
	g := newGuest(t, context.Background(), ProcessOptions{FS: fsys, Dir: "/home/user"})

	// The preopened directories: the root and the working directory.
	prestat := g.alloc(8)
	if errno := g.call("fd_prestat_get", 4, uint64(prestat)); errno != 0 || g.u32(prestat+4) != 1 {
		t.Fatalf("fd_prestat_get 4: %d, %d", errno, g.u32(prestat+4))
	}
	name := g.alloc(1)
	g.call("fd_prestat_dir_name", 4, uint64(name), 1)
	if g.mem[name] != '.' {
		t.Errorf("name of fd 4: %q", g.mem[name])
	}
	// Then each directory at the root, for wasi-libc.
	for i, want := range []string{"/home", "/tmp"} {
		fd := uint64(5 + i)
		if errno := g.call("fd_prestat_get", fd, uint64(prestat)); errno != 0 || g.u32(prestat+4) != uint32(len(want)) {
			t.Fatalf("fd_prestat_get %d: %d, %d", fd, errno, g.u32(prestat+4))
		}
		buf := g.alloc(len(want))
		g.call("fd_prestat_dir_name", fd, uint64(buf), uint64(len(want)))
		if got := string(g.mem[buf : buf+uint32(len(want))]); got != want {
			t.Errorf("name of fd %d: %q", fd, got)
		}
	}
	if errno := g.call("fd_prestat_get", 7, uint64(prestat)); errno != errnoBadf {
		t.Errorf("fd_prestat_get 7: %d", errno)
	}
	// wasi-libc opens /tmp/root-x through the preopen of /tmp, and the
	// relative path dir-x through that of the working directory.
	for _, c := range []struct {
		dir  uint64
		name string
		want string
	}{{6, "root-x", "/tmp/root-x"}, {4, "dir-x", "/home/user/dir-x"}} {
		ptr, n := g.bytes([]byte(c.name))
		out := g.alloc(4)
		if errno := g.call("path_open", c.dir, 0, uint64(ptr), uint64(n), uint64(oflagCreat), read|write, read|write, 0, uint64(out)); errno != 0 {
			t.Fatalf("open %s in fd %d: %d", c.name, c.dir, errno)
		}
		if _, err := fsys.Stat(c.want); err != nil {
			t.Errorf("%s: %v", c.want, err)
		}
	}

	fd, errno := g.open("tmp/new", oflagCreat|oflagTrunc, read|write, 0)
	if errno != 0 {
		t.Fatalf("create: %d", errno)
	}
	g.write(fd, "hello world")
	pos := g.alloc(8)
	if errno := g.call("fd_seek", uint64(fd), 6, 0, uint64(pos)); errno != 0 || g.u64(pos) != 6 {
		t.Fatalf("seek: %d, %d", errno, g.u64(pos))
	}
	if text, _ := g.read(fd, 100); text != "world" {
		t.Errorf("read after seek: %q", text)
	}
	g.call("fd_tell", uint64(fd), uint64(pos))
	if g.u64(pos) != 11 {
		t.Errorf("tell: %d", g.u64(pos))
	}
	if errno := g.call("fd_filestat_set_size", uint64(fd), 5); errno != 0 {
		t.Errorf("set size: %d", errno)
	}
	stat := g.alloc(64)
	g.call("fd_filestat_get", uint64(fd), uint64(stat))
	if g.mem[stat+16] != filetypeRegular || g.u64(stat+32) != 5 {
		t.Errorf("filestat: type %d, size %d", g.mem[stat+16], g.u64(stat+32))
	}
	g.call("fd_close", uint64(fd))
	if data, _ := vfs.ReadFile(fsys, "/tmp/new"); string(data) != "hello" {
		t.Errorf("content: %q", data)
	}

	// Append, then a file opened for reading only.
	fd, _ = g.open("tmp/new", 0, write, fdflagAppend)
	g.write(fd, "!")
	g.call("fd_close", uint64(fd))
	fd, _ = g.open("tmp/new", 0, read, 0)
	if text, _ := g.read(fd, 100); text != "hello!" {
		t.Errorf("after append: %q", text)
	}
	if _, errno := g.write(fd, "x"); errno != errnoBadf {
		t.Errorf("write to a file opened for reading: %d", errno)
	}

	// A relative path from the working directory.
	ptr, n := g.bytes([]byte("sub"))
	if errno := g.call("path_create_directory", 4, uint64(ptr), uint64(n)); errno != 0 {
		t.Fatalf("mkdir: %d", errno)
	}
	if _, err := fsys.Stat("/home/user/sub"); err != nil {
		t.Errorf("sub: %v", err)
	}

	// Errors.
	if _, errno := g.open("missing", 0, read, 0); errno != errnoNoent {
		t.Errorf("missing: %d", errno)
	}
	if _, errno := g.open("tmp/new", oflagCreat|oflagExcl, write, 0); errno != errnoExist {
		t.Errorf("exclusive: %d", errno)
	}
	if _, errno := g.open("tmp", 0, write, 0); errno != errnoIsdir {
		t.Errorf("directory for writing: %d", errno)
	}
	if _, errno := g.open("tmp/new", oflagDirectory, read, 0); errno != errnoNotdir {
		t.Errorf("file as directory: %d", errno)
	}
	ptr, n = g.bytes([]byte("home"))
	if errno := g.call("path_remove_directory", 3, uint64(ptr), uint64(n)); errno != errnoNotempty {
		t.Errorf("rmdir of a full directory: %d", errno)
	}
	if errno := g.call("path_unlink_file", 3, uint64(ptr), uint64(n)); errno != errnoIsdir {
		t.Errorf("unlink of a directory: %d", errno)
	}
	from, fromLen := g.bytes([]byte("tmp/new"))
	to, toLen := g.bytes([]byte("tmp/renamed"))
	if errno := g.call("path_rename", 3, uint64(from), uint64(fromLen), 3, uint64(to), uint64(toLen)); errno != 0 {
		t.Errorf("rename: %d", errno)
	}
	if errno := g.call("path_unlink_file", 3, uint64(to), uint64(toLen)); errno != 0 {
		t.Errorf("unlink: %d", errno)
	}
	// A directory into itself fails and leaves the files alone.
	_ = vfs.MkdirAll(fsys, "/a/b", 0o755)
	from, fromLen = g.bytes([]byte("a"))
	to, toLen = g.bytes([]byte("a/b"))
	if errno := g.call("path_rename", 3, uint64(from), uint64(fromLen), 3, uint64(to), uint64(toLen)); errno != errnoInval {
		t.Errorf("rename into itself: %d", errno)
	}
	if _, err := fsys.Stat("/a/b"); err != nil {
		t.Errorf("the destination is gone: %v", err)
	}
	// fd_renumber moves a descriptor onto an open one, as WASI has no dup2.
	fd, _ = g.open("tmp/renamed2", oflagCreat, read|write, 0)
	g.write(fd, "moved")
	if errno := g.call("fd_renumber", uint64(fd), 200); errno != errnoBadf {
		t.Errorf("renumber onto a free number: %d", errno)
	}
	other, _ := g.open("tmp", oflagDirectory, read, 0)
	if errno := g.call("fd_renumber", uint64(fd), uint64(other)); errno != 0 {
		t.Errorf("renumber: %d", errno)
	}
	g.call("fd_seek", uint64(other), 0, 0, uint64(g.alloc(8)))
	if text, _ := g.read(other, 10); text != "moved" {
		t.Errorf("after renumber: %q", text)
	}
	if errno := g.call("fd_close", uint64(fd)); errno != errnoBadf {
		t.Errorf("the old number is still open: %d", errno)
	}
	if errno := g.call("fd_read", 99, 0, 0, 0); errno != errnoBadf {
		t.Errorf("unknown fd: %d", errno)
	}
}

func TestReaddir(t *testing.T) {
	fsys := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.MkdirAll(fsys, "/d/sub", 0o755)
	_ = vfs.WriteFile(fsys, "/d/file", []byte("x"), 0o644)
	g := newGuest(t, context.Background(), ProcessOptions{FS: fsys})
	fd, errno := g.open("d", oflagDirectory, read, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	var names []string
	cookie := uint64(0)
	for range 10 {
		// A buffer that holds about one entry at a time.
		buf, used := g.alloc(32), g.alloc(4)
		if errno := g.call("fd_readdir", uint64(fd), uint64(buf), 32, cookie, uint64(used)); errno != 0 {
			t.Fatal(errno)
		}
		if g.u32(used) < 24 {
			break
		}
		next := g.u64(buf)
		length := g.u32(buf + 16)
		if 24+length > g.u32(used) {
			t.Fatalf("entry cut: %d bytes of %d", g.u32(used), 24+length)
		}
		names = append(names, string(g.mem[buf+24:buf+24+length]))
		cookie = next
	}
	if strings.Join(names, " ") != ". .. file sub" {
		t.Errorf("entries: %q", names)
	}
}

func TestFaultsAndLimits(t *testing.T) {
	fsys := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1000})
	g := newGuest(t, context.Background(), ProcessOptions{FS: fsys})
	// Pointers outside the memory.
	if errno := g.call("fd_write", 1, 1<<30, 1, 0); errno != errnoFault {
		t.Errorf("iovecs outside: %d", errno)
	}
	if errno := g.call("args_sizes_get", 1<<30, 0); errno != errnoFault {
		t.Errorf("result outside: %d", errno)
	}
	if errno := g.call("random_get", uint64(len(g.mem)-4), 8); errno != errnoFault {
		t.Errorf("random outside: %d", errno)
	}
	// A length that would wrap a sum past the limit of one call.
	full := g.alloc(65536)
	vecs := g.alloc(16)
	binary.LittleEndian.PutUint32(g.mem[vecs:], full)
	binary.LittleEndian.PutUint32(g.mem[vecs+4:], 65536)
	binary.LittleEndian.PutUint32(g.mem[vecs+8:], 0)
	binary.LittleEndian.PutUint32(g.mem[vecs+12:], 0xffff0000)
	// The call does at most maxIO, and allocates no more.
	out := g.alloc(4)
	if errno := g.call("fd_write", 1, uint64(vecs), 2, uint64(out)); errno != 0 || g.u32(out) != maxIO {
		t.Errorf("huge second iovec on write: %d, %d", errno, g.u32(out))
	}
	g.p.fds[0].reader = bytes.NewReader(make([]byte, 2<<20))
	if errno := g.call("fd_read", 0, uint64(vecs), 2, uint64(out)); errno != 0 || g.u32(out) != maxIO {
		t.Errorf("huge second iovec on read: %d, %d", errno, g.u32(out))
	}
	// The quota of the filesystem.
	fd, _ := g.open("big", oflagCreat, write, 0)
	if _, errno := g.write(fd, strings.Repeat("x", 2000)); errno != errnoNospc {
		t.Errorf("over the quota: %d", errno)
	}
	// A huge offset does not allocate.
	pwrite := g.iov([]byte("x"))
	if errno := g.call("fd_pwrite", uint64(fd), uint64(pwrite), 1, 1<<40, uint64(g.alloc(4))); errno != errnoNospc {
		t.Errorf("write far away: %d", errno)
	}
	// Open files.
	opened := 0
	for range MaxFDs + 10 {
		if _, errno := g.open("/", 0, read, 0); errno == errnoMfile {
			break
		}
		opened++
	}
	// The 5 of the start, and the file above.
	if opened+6 != MaxFDs {
		t.Errorf("%d files opened besides the 6 already open", opened)
	}
}

func TestExitAndDeadline(t *testing.T) {
	g := newGuest(t, context.Background(), ProcessOptions{})
	errno, stop := g.p.Call(g, index(t, "proc_exit"), []uint64{3})
	if !stop || errno != 0 {
		t.Errorf("proc_exit: %d, %v", errno, stop)
	}
	if code, ok := g.p.ExitCode(); !ok || code != 3 {
		t.Errorf("exit code: %d, %v", code, ok)
	}

	ctx, cancel := context.WithCancel(context.Background())
	g = newGuest(t, ctx, ProcessOptions{})
	cancel()
	if _, stop := g.p.Call(g, index(t, "sched_yield"), nil); !stop {
		t.Error("a call after the deadline does not stop the module")
	}

	// poll_oneoff sleeps until the clock, not past the deadline.
	ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	g = newGuest(t, ctx, ProcessOptions{})
	sub := g.alloc(48)
	g.mem[sub+8] = 0                                    // clock
	binary.LittleEndian.PutUint64(g.mem[sub+24:], 10e9) // ten seconds
	start := time.Now()
	g.p.Call(g, index(t, "poll_oneoff"), []uint64{uint64(sub), uint64(g.alloc(32)), 1, uint64(g.alloc(4))})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("poll_oneoff slept %s past the deadline", elapsed)
	}
}

func index(t *testing.T, name string) uint32 {
	for i, f := range Functions {
		if f.Name == name {
			return uint32(i)
		}
	}
	t.Fatalf("no function %s", name)
	return 0
}

// fakeHost runs a Go function as the module.
type fakeHost struct {
	run func(g *guest) error
	t   *testing.T
}

func (h fakeHost) RunModule(ctx context.Context, m Module, p *Process) error {
	g := &guest{t: h.t, p: p, mem: make([]byte, 1<<16), top: 8}
	return h.run(g)
}

func TestRun(t *testing.T) {
	fsys := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.MkdirAll(fsys, "/w", 0o755)
	var stdout, stderr bytes.Buffer
	c := &shell.Call{
		Args: []string{"tool"}, Stdin: strings.NewReader("in"), Stdout: &stdout, Stderr: &stderr,
		Dir: "/w", FS: fsys, Environ: func() []string { return []string{"A=1"} },
	}
	host := fakeHost{t: t, run: func(g *guest) error {
		text, _ := g.read(0, 10)
		g.write(1, "got "+text)
		_, stop := g.p.Call(g, index(t, "proc_exit"), []uint64{7})
		if !stop {
			t.Error("proc_exit does not stop")
		}
		return nil
	}}
	if code := Run(context.Background(), host, Module{Name: "tool"}, c); code != 7 || stdout.String() != "got in" {
		t.Errorf("exit %d, %q, %q", code, stdout.String(), stderr.String())
	}

	// The module sees one PWD, the directory of the call, whatever the shell
	// exported.
	c.Stdin = strings.NewReader("")
	c.Environ = func() []string { return []string{"PWD=/home/user", "A=1"} }
	var env []string
	look := fakeHost{t: t, run: func(g *guest) error {
		env = g.p.opts.Env
		return nil
	}}
	Run(context.Background(), look, Module{Name: "tool"}, c)
	if strings.Join(env, " ") != "A=1 PWD=/w" {
		t.Errorf("environment %q", env)
	}
	c.Environ = func() []string { return []string{"A=1"} }

	stderr.Reset()
	trap := fakeHost{t: t, run: func(g *guest) error {
		g.p.Call(g, index(t, "sched_yield"), nil)
		return errors.New("wasm error: unreachable")
	}}
	if code := Run(context.Background(), trap, Module{Name: "tool"}, c); code != 134 || !strings.Contains(stderr.String(), "unreachable") {
		t.Errorf("trap: exit %d, %q", code, stderr.String())
	}
	stderr.Reset()
	if code := Run(context.Background(), nil, Module{Name: "tool"}, c); code != 126 {
		t.Errorf("no host: exit %d, %q", code, stderr.String())
	}
	c.Stdin = strings.NewReader(strings.Repeat("x", MaxStdin+1))
	if code := Run(context.Background(), host, Module{Name: "tool"}, c); code != 1 {
		t.Errorf("input over the limit: exit %d", code)
	}
	// A Process given a larger input fails the read.
	g := newGuest(t, context.Background(), ProcessOptions{Stdin: strings.NewReader(strings.Repeat("x", MaxStdin+1))})
	if _, errno := g.read(0, 10); errno != errnoFbig {
		t.Errorf("read over the limit: %d", errno)
	}
}
