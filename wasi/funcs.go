package wasi

import (
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/bornholm/hardness/vfs"
)

// The errno values of WASI.
const (
	errnoSuccess     = 0
	errno2big        = 1
	errnoAcces       = 2
	errnoBadf        = 8
	errnoCanceled    = 11
	errnoExist       = 20
	errnoFault       = 21
	errnoFbig        = 22
	errnoInval       = 28
	errnoIO          = 29
	errnoIsdir       = 31
	errnoMfile       = 33
	errnoNametoolong = 37
	errnoNoent       = 44
	errnoNospc       = 51
	errnoNosys       = 52
	errnoNotdir      = 54
	errnoNotempty    = 55
	errnoNotsup      = 58
	errnoSpipe       = 70
)

const (
	filetypeUnknown   = 0
	filetypeDirectory = 3
	filetypeRegular   = 4
)

const (
	oflagCreat     = 1
	oflagDirectory = 2
	oflagExcl      = 4
	oflagTrunc     = 8
	fdflagAppend   = 1
	rightFdRead    = 1 << 1
	rightFdWrite   = 1 << 6
	rightFdReaddir = 1 << 14
	rightsAll      = 1<<30 - 1
	// What a file opened for reading only is not given.
	rightsWriteOnly = rightFdWrite | 1<<8 | 1<<22 // write, allocate, filestat_set_size
)

// ValueType is a type of WebAssembly value.
type ValueType string

// The two types the functions of WASI preview 1 take.
const (
	I32 ValueType = "i32"
	I64 ValueType = "i64"
)

// Function is a function of wasi_snapshot_preview1.
type Function struct {
	Name    string      `json:"name"`
	Params  []ValueType `json:"params"`
	Results []ValueType `json:"results"`
	impl    func(*call) uint32
}

func fn(name string, params string, results bool, impl func(*call) uint32) Function {
	f := Function{Name: name, impl: impl, Params: []ValueType{}, Results: []ValueType{}}
	for _, ch := range params {
		if ch == 'I' {
			f.Params = append(f.Params, I64)
		} else {
			f.Params = append(f.Params, I32)
		}
	}
	if results {
		f.Results = []ValueType{I32}
	}
	return f
}

// Functions lists the functions of wasi_snapshot_preview1, with the types of
// their parameters: i is an i32, I an i64. A host imports each of them, by
// index, into the modules it runs. Every one but proc_exit returns an errno.
var Functions = []Function{
	fn("args_get", "ii", true, argsGet),
	fn("args_sizes_get", "ii", true, argsSizesGet),
	fn("environ_get", "ii", true, environGet),
	fn("environ_sizes_get", "ii", true, environSizesGet),
	fn("clock_res_get", "ii", true, clockResGet),
	fn("clock_time_get", "iIi", true, clockTimeGet),
	fn("fd_advise", "iIIi", true, fdNoop),
	fn("fd_allocate", "iII", true, fdAllocate),
	fn("fd_close", "i", true, fdClose),
	fn("fd_datasync", "i", true, fdNoop),
	fn("fd_fdstat_get", "ii", true, fdFdstatGet),
	fn("fd_fdstat_set_flags", "ii", true, fdFdstatSetFlags),
	fn("fd_fdstat_set_rights", "iII", true, fdNoop),
	fn("fd_filestat_get", "ii", true, fdFilestatGet),
	fn("fd_filestat_set_size", "iI", true, fdFilestatSetSize),
	fn("fd_filestat_set_times", "iIIi", true, fdFilestatSetTimes),
	fn("fd_pread", "iiiIi", true, fdPread),
	fn("fd_prestat_get", "ii", true, fdPrestatGet),
	fn("fd_prestat_dir_name", "iii", true, fdPrestatDirName),
	fn("fd_pwrite", "iiiIi", true, fdPwrite),
	fn("fd_read", "iiii", true, fdRead),
	fn("fd_readdir", "iiiIi", true, fdReaddir),
	fn("fd_renumber", "ii", true, fdRenumber),
	fn("fd_seek", "iIii", true, fdSeek),
	fn("fd_sync", "i", true, fdNoop),
	fn("fd_tell", "ii", true, fdTell),
	fn("fd_write", "iiii", true, fdWrite),
	fn("path_create_directory", "iii", true, pathCreateDirectory),
	fn("path_filestat_get", "iiiii", true, pathFilestatGet),
	fn("path_filestat_set_times", "iiiiIIi", true, pathFilestatSetTimes),
	fn("path_link", "iiiiiii", true, notsup),
	fn("path_open", "iiiiiIIii", true, pathOpen),
	fn("path_readlink", "iiiiii", true, pathReadlink),
	fn("path_remove_directory", "iii", true, pathRemoveDirectory),
	fn("path_rename", "iiiiii", true, pathRename),
	fn("path_symlink", "iiiii", true, notsup),
	fn("path_unlink_file", "iii", true, pathUnlinkFile),
	fn("poll_oneoff", "iiii", true, pollOneoff),
	fn("proc_exit", "i", false, procExit),
	fn("proc_raise", "i", true, notsup),
	fn("sched_yield", "", true, func(*call) uint32 { return errnoSuccess }),
	fn("random_get", "ii", true, randomGet),
	fn("sock_accept", "iii", true, notsup),
	fn("sock_recv", "iiiiii", true, notsup),
	fn("sock_send", "iiiii", true, notsup),
	fn("sock_shutdown", "ii", true, notsup),
}

func notsup(*call) uint32 { return errnoNotsup }

func fdNoop(c *call) uint32 {
	if _, ok := c.p.fds[c.u32(0)]; !ok {
		return errnoBadf
	}
	return errnoSuccess
}

// strings writes a list of strings as args_get and environ_get do: an array
// of pointers at ptrs, the strings with their NUL at buf.
func (c *call) strings(list []string, ptrs, buf uint32) uint32 {
	for i, s := range list {
		c.putU32(ptrs+uint32(i)*4, buf)
		c.write(buf, append([]byte(s), 0))
		buf += uint32(len(s)) + 1
	}
	return c.result(errnoSuccess)
}

func (c *call) sizes(list []string, count, size uint32) uint32 {
	total := 0
	for _, s := range list {
		total += len(s) + 1
	}
	if total > maxNames {
		return errno2big
	}
	c.putU32(count, uint32(len(list)))
	c.putU32(size, uint32(total))
	return c.result(errnoSuccess)
}

func argsGet(c *call) uint32 { return c.strings(c.p.opts.Args, c.u32(0), c.u32(1)) }
func argsSizesGet(c *call) uint32 {
	return c.sizes(c.p.opts.Args, c.u32(0), c.u32(1))
}
func environGet(c *call) uint32 { return c.strings(c.p.opts.Env, c.u32(0), c.u32(1)) }
func environSizesGet(c *call) uint32 {
	return c.sizes(c.p.opts.Env, c.u32(0), c.u32(1))
}

func clockResGet(c *call) uint32 {
	if c.u32(0) > 3 {
		return errnoInval
	}
	c.putU64(c.u32(1), 1000)
	return c.result(errnoSuccess)
}

func clockTimeGet(c *call) uint32 {
	var ns uint64
	switch c.u32(0) {
	case 0: // realtime
		ns = uint64(c.p.opts.Now().UnixNano())
	case 1, 2, 3: // monotonic and CPU time
		ns = uint64(time.Since(c.p.start).Nanoseconds()) + 1
	default:
		return errnoInval
	}
	c.putU64(c.u32(2), ns)
	return c.result(errnoSuccess)
}

func (c *call) fd(i int) (*fd, uint32) {
	f, ok := c.p.fds[c.u32(i)]
	if !ok {
		return nil, errnoBadf
	}
	return f, errnoSuccess
}

func fdClose(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	delete(c.p.fds, c.u32(0))
	if f.file != nil {
		return errnoOf(f.file.Close())
	}
	return errnoSuccess
}

func fdFdstatGet(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	b := make([]byte, 24)
	rights := uint64(rightsAll)
	switch f.kind {
	case kindStdin, kindStdout, kindStderr:
		// Neither a terminal nor a file: a module that asks whether its
		// output is a terminal learns that it is not.
		b[0] = filetypeUnknown
		rights = rightFdRead | rightFdWrite | 1<<27 // poll_fd_readwrite
	case kindDir:
		b[0] = filetypeDirectory
	default:
		b[0] = filetypeRegular
		if !f.write {
			rights &^= rightsWriteOnly
		}
		if !f.read {
			rights &^= rightFdRead
		}
	}
	if f.append {
		binary.LittleEndian.PutUint16(b[2:], fdflagAppend)
	}
	binary.LittleEndian.PutUint64(b[8:], rights)
	binary.LittleEndian.PutUint64(b[16:], rightsAll)
	c.write(c.u32(1), b)
	return c.result(errnoSuccess)
}

func fdFdstatSetFlags(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	if f.kind == kindFile {
		f.append = c.u32(1)&fdflagAppend != 0
	}
	return errnoSuccess
}

func (p *Process) stat(f *fd) (fs.FileInfo, error) {
	if f.file != nil {
		return f.file.Stat()
	}
	return p.opts.FS.Stat(f.path)
}

func fdFilestatGet(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	if f.kind <= kindStderr {
		b := make([]byte, 64)
		c.write(c.u32(1), b)
		return c.result(errnoSuccess)
	}
	info, err := c.p.stat(f)
	if err != nil {
		return errnoOf(err)
	}
	c.write(c.u32(1), filestat(f.path, info))
	return c.result(errnoSuccess)
}

type truncater interface{ Truncate(int64) error }

func fdFilestatSetSize(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	return f.truncate(int64(c.u64(1)), false)
}

func fdAllocate(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	end := int64(c.u64(1)) + int64(c.u64(2))
	if end < 0 {
		return errnoFbig
	}
	return f.truncate(end, true)
}

// truncate sets the size of a file; growOnly leaves a larger file as it is.
func (f *fd) truncate(size int64, growOnly bool) uint32 {
	if f.kind != kindFile {
		if f.kind == kindDir {
			return errnoIsdir
		}
		return errnoInval
	}
	if !f.write {
		return errnoBadf
	}
	if size < 0 {
		return errnoInval
	}
	t, ok := f.file.(truncater)
	if !ok {
		return errnoNotsup
	}
	if growOnly {
		info, err := f.file.Stat()
		if err != nil {
			return errnoOf(err)
		}
		if info.Size() >= size {
			return errnoSuccess
		}
	}
	return errnoOf(t.Truncate(size))
}

func fdFilestatSetTimes(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	if f.kind != kindFile && f.kind != kindDir {
		return errnoBadf
	}
	return c.p.setTimes(f.path, c.u64(2), c.u32(3))
}

// setTimes sets the modification time of p from the arguments of
// *_set_times: the access time does not exist here.
func (p *Process) setTimes(name string, mtim uint64, flags uint32) uint32 {
	switch {
	case flags&8 != 0: // mtim_now
		return errnoOf(p.opts.FS.Chtimes(name, p.opts.Now()))
	case flags&4 != 0: // mtim
		return errnoOf(p.opts.FS.Chtimes(name, time.Unix(0, int64(mtim))))
	}
	if _, err := p.opts.FS.Stat(name); err != nil {
		return errnoOf(err)
	}
	return errnoSuccess
}

func fdPrestatGet(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	if f.preopen == "" {
		return errnoBadf
	}
	b := make([]byte, 8)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(f.preopen)))
	c.write(c.u32(1), b)
	return c.result(errnoSuccess)
}

func fdPrestatDirName(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	if f.preopen == "" {
		return errnoBadf
	}
	name := []byte(f.preopen)
	if int(c.u32(2)) < len(name) {
		return errnoNametoolong
	}
	c.write(c.u32(1), name)
	return c.result(errnoSuccess)
}

// readInto fills the buffers of iovs from read, which reads at most len(b)
// bytes, and returns the total.
func (c *call) readInto(iovs, n uint32, read func(b []byte) (int, error)) (uint32, uint32) {
	vecs, ok := c.iovecs(iovs, n)
	if !ok {
		return 0, errnoFault
	}
	total := uint32(0)
	for _, v := range vecs {
		// total never exceeds maxIO: the room left cannot overflow, a sum
		// with a length the module chose could.
		length := min(v[1], maxIO-total)
		if length == 0 {
			continue
		}
		buf := make([]byte, length)
		got, err := read(buf)
		if got > 0 {
			c.write(v[0], buf[:got])
			if c.err {
				return 0, errnoFault
			}
			total += uint32(got)
		}
		if err != nil && err != io.EOF {
			if total > 0 {
				return total, errnoSuccess
			}
			return 0, errnoOf(err)
		}
		if got < int(length) || total >= maxIO {
			break
		}
	}
	return total, errnoSuccess
}

// gather reads the buffers of iovs, up to maxIO bytes.
func (c *call) gather(iovs, n uint32) ([]byte, uint32) {
	vecs, ok := c.iovecs(iovs, n)
	if !ok {
		return nil, errnoFault
	}
	var out []byte
	for _, v := range vecs {
		length := min(v[1], maxIO-uint32(len(out)))
		if length == 0 {
			continue
		}
		data := c.read(v[0], length)
		if c.err {
			return nil, errnoFault
		}
		out = append(out, data...)
		if len(out) >= maxIO {
			break
		}
	}
	return out, errnoSuccess
}

func fdRead(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	var read func([]byte) (int, error)
	switch f.kind {
	case kindStdin:
		r, errno := c.p.stdin()
		if errno != errnoSuccess {
			return errno
		}
		read = r.Read
	case kindFile:
		if !f.read {
			return errnoBadf
		}
		read = func(b []byte) (int, error) {
			n, err := f.readAt(b, f.offset)
			f.offset += int64(n)
			return n, err
		}
	case kindDir:
		return errnoIsdir
	default:
		return errnoBadf
	}
	total, errno := c.readInto(c.u32(1), c.u32(2), read)
	if errno != errnoSuccess {
		return errno
	}
	c.putU32(c.u32(3), total)
	return c.result(errnoSuccess)
}

func fdPread(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	switch {
	case f.kind == kindDir:
		return errnoIsdir
	case f.kind != kindFile:
		return errnoSpipe
	case !f.read:
		return errnoBadf
	}
	offset := int64(c.u64(3))
	if offset < 0 {
		return errnoInval
	}
	total, errno := c.readInto(c.u32(1), c.u32(2), func(b []byte) (int, error) {
		n, err := f.readAt(b, offset)
		offset += int64(n)
		return n, err
	})
	if errno != errnoSuccess {
		return errno
	}
	c.putU32(c.u32(4), total)
	return c.result(errnoSuccess)
}

// readAt reads at off, with the ReadAt of the file if it has one.
func (f *fd) readAt(b []byte, off int64) (int, error) {
	if r, ok := f.file.(io.ReaderAt); ok {
		return r.ReadAt(b, off)
	}
	return 0, errors.New("the file cannot be read at an offset")
}

// writeAt writes at off, with the WriteAt of the file if it has one.
func (f *fd) writeAt(b []byte, off int64) (int, error) {
	if w, ok := f.file.(io.WriterAt); ok {
		return w.WriteAt(b, off)
	}
	return 0, errors.New("the file cannot be written at an offset")
}

func fdWrite(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	data, errno := c.gather(c.u32(1), c.u32(2))
	if errno != errnoSuccess {
		return errno
	}
	var n int
	var err error
	switch f.kind {
	case kindStdout:
		n, err = c.p.opts.Stdout.Write(data)
	case kindStderr:
		n, err = c.p.opts.Stderr.Write(data)
	case kindFile:
		if !f.write {
			return errnoBadf
		}
		if f.append {
			info, serr := f.file.Stat()
			if serr != nil {
				return errnoOf(serr)
			}
			f.offset = info.Size()
		}
		n, err = f.writeAt(data, f.offset)
		f.offset += int64(n)
	case kindDir:
		return errnoIsdir
	default:
		return errnoBadf
	}
	if err != nil && n == 0 {
		if errors.Is(err, vfs.ErrQuota) {
			return errnoNospc
		}
		if f.kind == kindStdout || f.kind == kindStderr {
			return 64 // EPIPE: the reader is gone
		}
		return errnoOf(err)
	}
	c.putU32(c.u32(3), uint32(n))
	return c.result(errnoSuccess)
}

func fdPwrite(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	switch {
	case f.kind == kindDir:
		return errnoIsdir
	case f.kind != kindFile:
		return errnoSpipe
	case !f.write:
		return errnoBadf
	}
	offset := int64(c.u64(3))
	if offset < 0 {
		return errnoInval
	}
	data, errno := c.gather(c.u32(1), c.u32(2))
	if errno != errnoSuccess {
		return errno
	}
	n, err := f.writeAt(data, offset)
	if err != nil && n == 0 {
		return errnoOf(err)
	}
	c.putU32(c.u32(4), uint32(n))
	return c.result(errnoSuccess)
}

func fdSeek(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	if f.kind == kindDir {
		return errnoIsdir
	}
	if f.kind != kindFile {
		return errnoSpipe
	}
	offset := int64(c.u64(1))
	var base int64
	switch c.u32(2) {
	case 0:
	case 1:
		base = f.offset
	case 2:
		info, err := f.file.Stat()
		if err != nil {
			return errnoOf(err)
		}
		base = info.Size()
	default:
		return errnoInval
	}
	next := base + offset
	if next < 0 || (offset > 0 && next < base) {
		return errnoInval
	}
	f.offset = next
	c.putU64(c.u32(3), uint64(next))
	return c.result(errnoSuccess)
}

func fdTell(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	if f.kind != kindFile {
		return errnoSpipe
	}
	c.putU64(c.u32(1), uint64(f.offset))
	return c.result(errnoSuccess)
}

func fdRenumber(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	to := c.u32(1)
	old, ok := c.p.fds[to]
	if !ok {
		return errnoBadf
	}
	if old.file != nil && old != f {
		_ = old.file.Close()
	}
	delete(c.p.fds, c.u32(0))
	c.p.fds[to] = f
	return errnoSuccess
}

func fdReaddir(c *call) uint32 {
	f, errno := c.fd(0)
	if errno != errnoSuccess {
		return errno
	}
	if f.kind != kindDir {
		return errnoNotdir
	}
	cookie := c.u64(3)
	if cookie == 0 || f.entries == nil {
		list, err := c.p.opts.FS.ReadDir(f.path)
		if err != nil {
			return errnoOf(err)
		}
		f.entries = []dirEntry{{name: ".", isDir: true}, {name: "..", isDir: true}}
		for _, e := range list {
			f.entries = append(f.entries, dirEntry{name: e.Name(), isDir: e.IsDir()})
		}
	}
	bufLen := c.u32(2)
	var out []byte
	for i := cookie; i < uint64(len(f.entries)) && uint32(len(out)) < bufLen; i++ {
		e := f.entries[i]
		head := make([]byte, 24)
		binary.LittleEndian.PutUint64(head[0:], i+1)
		binary.LittleEndian.PutUint64(head[8:], inode(path.Join(f.path, e.name)))
		binary.LittleEndian.PutUint32(head[16:], uint32(len(e.name)))
		head[20] = filetypeRegular
		if e.isDir {
			head[20] = filetypeDirectory
		}
		out = append(out, head...)
		out = append(out, e.name...)
	}
	// A buffer too small for the last entry gets the part of it that fits,
	// and the module asks again with a larger one, as WASI says.
	if uint32(len(out)) > bufLen {
		out = out[:bufLen]
	}
	c.write(c.u32(1), out)
	c.putU32(c.u32(4), uint32(len(out)))
	return c.result(errnoSuccess)
}

func pathCreateDirectory(c *call) uint32 {
	p, errno := c.pathArg(c.u32(0), c.u32(1), c.u32(2))
	if errno != errnoSuccess {
		return errno
	}
	return errnoOf(c.p.opts.FS.Mkdir(p, 0o755))
}

func pathFilestatGet(c *call) uint32 {
	p, errno := c.pathArg(c.u32(0), c.u32(2), c.u32(3))
	if errno != errnoSuccess {
		return errno
	}
	info, err := c.p.opts.FS.Stat(p)
	if err != nil {
		return errnoOf(err)
	}
	c.write(c.u32(4), filestat(p, info))
	return c.result(errnoSuccess)
}

func pathFilestatSetTimes(c *call) uint32 {
	p, errno := c.pathArg(c.u32(0), c.u32(2), c.u32(3))
	if errno != errnoSuccess {
		return errno
	}
	return c.p.setTimes(p, c.u64(5), c.u32(6))
}

func pathReadlink(c *call) uint32 {
	p, errno := c.pathArg(c.u32(0), c.u32(1), c.u32(2))
	if errno != errnoSuccess {
		return errno
	}
	if _, err := c.p.opts.FS.Stat(p); err != nil {
		return errnoOf(err)
	}
	return errnoInval // there are no symbolic links
}

func pathRemoveDirectory(c *call) uint32 {
	p, errno := c.pathArg(c.u32(0), c.u32(1), c.u32(2))
	if errno != errnoSuccess {
		return errno
	}
	info, err := c.p.opts.FS.Stat(p)
	switch {
	case err != nil:
		return errnoOf(err)
	case !info.IsDir():
		return errnoNotdir
	case p == "/":
		return errnoBusy()
	}
	return errnoOf(c.p.opts.FS.Remove(p))
}

func errnoBusy() uint32 { return 10 }

func pathUnlinkFile(c *call) uint32 {
	p, errno := c.pathArg(c.u32(0), c.u32(1), c.u32(2))
	if errno != errnoSuccess {
		return errno
	}
	info, err := c.p.opts.FS.Stat(p)
	switch {
	case err != nil:
		return errnoOf(err)
	case info.IsDir():
		return errnoIsdir
	}
	return errnoOf(c.p.opts.FS.Remove(p))
}

func pathRename(c *call) uint32 {
	from, errno := c.pathArg(c.u32(0), c.u32(1), c.u32(2))
	if errno != errnoSuccess {
		return errno
	}
	to, errno := c.pathArg(c.u32(3), c.u32(4), c.u32(5))
	if errno != errnoSuccess {
		return errno
	}
	src, err := c.p.opts.FS.Stat(from)
	if err != nil {
		return errnoOf(err)
	}
	// A directory into itself fails before anything changes.
	if src.IsDir() && (to == from || strings.HasPrefix(to, from+"/") || from == "/") {
		if to == from {
			return errnoSuccess
		}
		return errnoInval
	}
	if dst, err := c.p.opts.FS.Stat(to); err == nil {
		switch {
		case src.IsDir() && !dst.IsDir():
			return errnoNotdir
		case !src.IsDir() && dst.IsDir():
			return errnoIsdir
		case src.IsDir() && dst.IsDir() && from != to:
			// As rename(2), an empty directory is replaced.
			if entries, err := c.p.opts.FS.ReadDir(to); err != nil || len(entries) > 0 {
				return errnoNotempty
			}
			if err := c.p.opts.FS.Remove(to); err != nil {
				return errnoOf(err)
			}
		}
	}
	return errnoOf(c.p.opts.FS.Rename(from, to))
}

func pathOpen(c *call) uint32 {
	p, errno := c.pathArg(c.u32(0), c.u32(2), c.u32(3))
	if errno != errnoSuccess {
		return errno
	}
	oflags := c.u32(4)
	rights := c.u64(5)
	fdflags := c.u32(7)
	read := rights&(rightFdRead|rightFdReaddir) != 0
	write := rights&rightsWriteOnly != 0 || fdflags&fdflagAppend != 0 || oflags&oflagTrunc != 0
	if !read && !write {
		read = true
	}

	info, err := c.p.opts.FS.Stat(p)
	exists := err == nil
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return errnoOf(err)
	case exists && oflags&oflagCreat != 0 && oflags&oflagExcl != 0:
		return errnoExist
	case !exists && oflags&oflagCreat == 0:
		return errnoNoent
	case exists && info.IsDir():
		if write {
			return errnoIsdir
		}
		n, errno := c.p.newFD(&fd{kind: kindDir, path: p, read: true})
		if errno != errnoSuccess {
			return errno
		}
		c.putU32(c.u32(8), n)
		return c.result(errnoSuccess)
	case oflags&oflagDirectory != 0:
		if !exists {
			return errnoNoent
		}
		return errnoNotdir
	}

	flag := os.O_RDONLY
	switch {
	case read && write:
		flag = os.O_RDWR
	case write:
		flag = os.O_WRONLY
	}
	if oflags&oflagCreat != 0 {
		flag |= os.O_CREATE
	}
	if oflags&oflagExcl != 0 {
		flag |= os.O_EXCL
	}
	if oflags&oflagTrunc != 0 {
		flag |= os.O_TRUNC
	}
	if len(c.p.fds) >= MaxFDs {
		return errnoMfile
	}
	file, err := c.p.opts.FS.OpenFile(p, flag, 0o644)
	if err != nil {
		return errnoOf(err)
	}
	n, errno := c.p.newFD(&fd{kind: kindFile, path: p, file: file, read: read, write: write, append: fdflags&fdflagAppend != 0})
	if errno != errnoSuccess {
		_ = file.Close()
		return errno
	}
	c.putU32(c.u32(8), n)
	return c.result(errnoSuccess)
}

func pollOneoff(c *call) uint32 {
	in, out, n := c.u32(0), c.u32(1), c.u32(2)
	if n == 0 {
		return errnoInval
	}
	if n > 64 {
		n = 64
	}
	subs := c.read(in, n*48)
	if c.err {
		return errnoFault
	}
	// Files and the input are always ready: only a clock makes the module
	// wait, until the earliest timeout, and not past the deadline.
	var wait time.Duration = -1
	for i := uint32(0); i < n; i++ {
		sub := subs[i*48:]
		if sub[8] != 0 { // not a clock
			wait = 0
			continue
		}
		timeout := time.Duration(binary.LittleEndian.Uint64(sub[24:]))
		if binary.LittleEndian.Uint16(sub[40:])&1 != 0 { // absolute
			id := binary.LittleEndian.Uint32(sub[16:])
			now := time.Duration(time.Since(c.p.start)) + 1
			if id == 0 {
				now = time.Duration(c.p.opts.Now().UnixNano())
			}
			timeout -= now
		}
		if timeout < 0 {
			timeout = 0
		}
		if wait < 0 || timeout < wait {
			wait = timeout
		}
	}
	// The context of the shell tells its deadline without closing Done
	// when it passes: the wait stops there, and Process.Call then stops
	// the module.
	if deadline, ok := c.p.ctx.Deadline(); ok && wait > 0 {
		wait = max(min(wait, time.Until(deadline)), 0)
	}
	if wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-c.p.ctx.Done():
			timer.Stop()
		}
	}
	events := make([]byte, 0, n*32)
	for i := uint32(0); i < n; i++ {
		sub := subs[i*48:]
		event := make([]byte, 32)
		copy(event[0:8], sub[0:8]) // userdata
		event[10] = sub[8]         // type
		if sub[8] != 0 {
			binary.LittleEndian.PutUint64(event[16:], 1<<20)
		}
		events = append(events, event...)
	}
	c.write(out, events)
	c.putU32(c.u32(3), n)
	return c.result(errnoSuccess)
}

func procExit(c *call) uint32 {
	c.p.exitCode = c.u32(0)
	c.p.exited = true
	return errnoSuccess
}

func randomGet(c *call) uint32 {
	ptr, length := c.u32(0), c.u32(1)
	for length > 0 {
		chunk := length
		if chunk > 64<<10 {
			chunk = 64 << 10
		}
		buf := make([]byte, chunk)
		if err := randomFill(buf); err != nil {
			return errnoIO
		}
		c.write(ptr, buf)
		if c.err {
			return errnoFault
		}
		ptr += chunk
		length -= chunk
	}
	return errnoSuccess
}
