package wasi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/bornholm/hardness/vfs"
)

// Memory is the linear memory of a module. Read copies length bytes at
// offset; both return false when the range is outside the memory.
type Memory interface {
	Read(offset, length uint32) ([]byte, bool)
	Write(offset uint32, data []byte) bool
}

// MaxFDs bounds the files a module holds open at once.
const MaxFDs = 1024

// maxIO bounds what one call of a module reads or writes, and the iovecs it
// gives: a call asks for less than it gets, so a module asks again.
const (
	maxIO    = 1 << 20
	maxIovs  = 1024
	maxPath  = vfs.MaxPath
	maxNames = 64 << 10 // args and environment, in bytes
)

// ProcessOptions describes what a module sees.
type ProcessOptions struct {
	Args []string
	Env  []string
	FS   vfs.FileSystem
	// Dir is the working directory: relative paths of the module, and the
	// preopened directory ".", are in it.
	Dir string
	// Stdin is read whole, up to MaxStdin bytes, when the module first
	// reads its standard input. Run gives it read already: see the package
	// documentation.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Now returns the time of day. Nil is time.Now.
	Now func() time.Time
}

// Process is one run of a module: its arguments, its open files, how it
// ended. Its Call method is not safe for concurrent use: a module calls one
// function at a time.
type Process struct {
	ctx   context.Context
	opts  ProcessOptions
	fds   map[uint32]*fd
	start time.Time

	// started tells that the module called a function: it was running.
	started  bool
	exited   bool
	exitCode uint32
}

type fdKind int

const (
	kindStdin fdKind = iota
	kindStdout
	kindStderr
	kindDir
	kindFile
)

// fd is an open file descriptor.
type fd struct {
	kind fdKind
	// path is the path in the filesystem of a file or directory, preopen
	// the name a preopened directory is known by.
	path    string
	preopen string
	file    vfs.File
	offset  int64
	append  bool
	read    bool
	write   bool
	// entries is the listing of a directory being read, taken at its first
	// fd_readdir.
	entries []dirEntry
	reader  *bytes.Reader // stdin, once read
}

type dirEntry struct {
	name  string
	isDir bool
}

// NewProcess prepares a run of a module.
func NewProcess(ctx context.Context, opts ProcessOptions) *Process {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	if opts.Dir == "" {
		opts.Dir = "/"
	}
	if opts.Stdin == nil {
		opts.Stdin = bytes.NewReader(nil)
	}
	p := &Process{ctx: ctx, opts: opts, start: time.Now(), fds: map[uint32]*fd{
		0: {kind: kindStdin, read: true},
		1: {kind: kindStdout, write: true},
		2: {kind: kindStderr, write: true},
		3: {kind: kindDir, path: "/", preopen: "/", read: true},
		4: {kind: kindDir, path: vfs.Clean(opts.Dir), preopen: ".", read: true},
	}}
	// wasi-libc, which C, C++ and Rust programs use, takes "/" for its
	// working directory, drops the leading "/" or "." of the names of the
	// preopened directories, and looks a path up in the one whose name is
	// its longest prefix, the last one on a tie. "/" and "." tie for every
	// path, and "." wins, so that relative paths find the working directory:
	// each directory at the root gets a preopen of its own, which absolute
	// paths below it match first. A relative path whose first name is that
	// of a directory at the root goes there too. The Go runtime matches the
	// absolute names and joins a relative path to $PWD: it finds the same
	// files. One ReadDir of the root per module run; past MaxFDs/2 directories
	// at the root, the others are reached through "/" only, as before.
	next := uint32(5)
	if opts.FS == nil {
		return p
	}
	if entries, err := opts.FS.ReadDir("/"); err == nil {
		for _, e := range entries {
			if e.IsDir() && next < MaxFDs/2 {
				p.fds[next] = &fd{kind: kindDir, path: "/" + e.Name(), preopen: "/" + e.Name(), read: true}
				next++
			}
		}
	}
	return p
}

// ExitCode returns the code the module gave proc_exit, and whether it called
// it.
func (p *Process) ExitCode() (uint32, bool) { return p.exitCode, p.exited }

// Call runs the function of index fn in Functions with args, its arguments
// widened to 64 bits, and returns its errno. stop tells the host to stop the
// module: it exited, or its deadline passed.
func (p *Process) Call(mem Memory, fn uint32, args []uint64) (errno uint32, stop bool) {
	p.started = true
	if p.exited {
		return errnoCanceled, true
	}
	if p.ctx.Err() != nil {
		return errnoCanceled, true
	}
	if int(fn) >= len(Functions) {
		return errnoNosys, false
	}
	f := Functions[fn]
	if len(args) < len(f.Params) {
		return errnoInval, false
	}
	c := &call{p: p, mem: mem, args: args}
	defer func() {
		// A module must not be able to take the shell down: a bug here
		// fails its call.
		if r := recover(); r != nil {
			errno, stop = errnoIO, false
		}
	}()
	errno = f.impl(c)
	if p.exited || p.ctx.Err() != nil {
		return errno, true
	}
	return errno, false
}

func (p *Process) closeAll() {
	for _, f := range p.fds {
		if f.file != nil {
			_ = f.file.Close()
		}
	}
	p.fds = nil
}

// call holds the arguments of one function call.
type call struct {
	p    *Process
	mem  Memory
	args []uint64
	err  bool // a memory access failed
}

func (c *call) u32(i int) uint32 { return uint32(c.args[i]) }
func (c *call) u64(i int) uint64 { return c.args[i] }

func (c *call) read(offset, length uint32) []byte {
	if c.err {
		return nil
	}
	data, ok := c.mem.Read(offset, length)
	if !ok {
		c.err = true
	}
	return data
}

func (c *call) write(offset uint32, data []byte) {
	if c.err {
		return
	}
	if !c.mem.Write(offset, data) {
		c.err = true
	}
}

func (c *call) putU32(offset, v uint32) {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	c.write(offset, b[:])
}

func (c *call) putU64(offset uint32, v uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	c.write(offset, b[:])
}

// result returns errno, or EFAULT when a memory access failed.
func (c *call) result(errno uint32) uint32 {
	if c.err {
		return errnoFault
	}
	return errno
}

// iovecs reads the list of buffers at iovs.
func (c *call) iovecs(iovs, n uint32) ([][2]uint32, bool) {
	if n > maxIovs {
		n = maxIovs
	}
	raw := c.read(iovs, n*8)
	if c.err {
		return nil, false
	}
	out := make([][2]uint32, n)
	for i := range out {
		out[i] = [2]uint32{binary.LittleEndian.Uint32(raw[i*8:]), binary.LittleEndian.Uint32(raw[i*8+4:])}
	}
	return out, true
}

// pathArg reads a path the module gives, relative to the directory fd dirfd,
// and returns its place in the filesystem.
func (c *call) pathArg(dirfd, ptr, length uint32) (string, uint32) {
	dir, ok := c.p.fds[dirfd]
	if !ok {
		return "", errnoBadf
	}
	if dir.kind != kindDir {
		return "", errnoNotdir
	}
	if length > maxPath {
		return "", errnoNametoolong
	}
	raw := c.read(ptr, length)
	if c.err {
		return "", errnoFault
	}
	name := string(raw)
	if strings.IndexByte(name, 0) >= 0 {
		return "", errnoInval
	}
	if path.IsAbs(name) {
		// WASI paths are relative to their directory; an absolute one is
		// read from the root, which the module sees anyway.
		return vfs.Clean(name), errnoSuccess
	}
	return vfs.Clean(path.Join(dir.path, name)), errnoSuccess
}

// newFD stores f under the lowest free number.
func (p *Process) newFD(f *fd) (uint32, uint32) {
	if len(p.fds) >= MaxFDs {
		return 0, errnoMfile
	}
	for n := uint32(0); ; n++ {
		if _, used := p.fds[n]; !used {
			p.fds[n] = f
			return n, errnoSuccess
		}
	}
}

// errnoOf maps an error of the filesystem to an errno.
func errnoOf(err error) uint32 {
	switch {
	case err == nil:
		return errnoSuccess
	case errors.Is(err, fs.ErrNotExist):
		return errnoNoent
	case errors.Is(err, fs.ErrExist):
		return errnoExist
	case errors.Is(err, fs.ErrPermission):
		return errnoAcces
	case errors.Is(err, fs.ErrClosed):
		return errnoBadf
	case errors.Is(err, vfs.ErrIsDir):
		return errnoIsdir
	case errors.Is(err, vfs.ErrNotDir):
		return errnoNotdir
	case errors.Is(err, vfs.ErrNotEmpty):
		return errnoNotempty
	case errors.Is(err, vfs.ErrNameTooLong):
		return errnoNametoolong
	case errors.Is(err, vfs.ErrQuota), errors.Is(err, vfs.ErrTooManyFiles):
		return errnoNospc
	case errors.Is(err, fs.ErrInvalid):
		return errnoInval
	}
	return errnoIO
}

// inode returns a stable number for a path: the filesystem has none.
func inode(p string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(p))
	return h.Sum64()
}

func fileType(info fs.FileInfo) uint8 {
	if info.IsDir() {
		return filetypeDirectory
	}
	return filetypeRegular
}

// filestat encodes the 64 bytes of a filestat.
func filestat(p string, info fs.FileInfo) []byte {
	b := make([]byte, 64)
	binary.LittleEndian.PutUint64(b[8:], inode(p))
	b[16] = fileType(info)
	binary.LittleEndian.PutUint64(b[24:], 1)
	size := info.Size()
	if info.IsDir() {
		size = 0
	}
	binary.LittleEndian.PutUint64(b[32:], uint64(size))
	mtime := uint64(info.ModTime().UnixNano())
	binary.LittleEndian.PutUint64(b[40:], mtime)
	binary.LittleEndian.PutUint64(b[48:], mtime)
	binary.LittleEndian.PutUint64(b[56:], mtime)
	return b
}

// stdin returns the standard input, read whole the first time.
func (p *Process) stdin() (*bytes.Reader, uint32) {
	f := p.fds[0]
	if f == nil || f.kind != kindStdin {
		return nil, errnoBadf
	}
	if f.reader == nil {
		data, err := io.ReadAll(io.LimitReader(p.opts.Stdin, MaxStdin+1))
		if err != nil {
			return nil, errnoIO
		}
		if len(data) > MaxStdin {
			_, _ = io.WriteString(p.opts.Stderr, "the input is larger than the limit of a module\n")
			return nil, errnoFbig
		}
		f.reader = bytes.NewReader(data)
	}
	return f.reader, errnoSuccess
}

// randomFill writes random bytes in b.
func randomFill(b []byte) error {
	_, err := io.ReadFull(rand.Reader, b)
	return err
}
