package commands

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/bornholm/hardness/vfs"
)

// awkReader reads records.
type awkReader struct {
	br     *bufio.Reader
	closer io.Closer
}

func newAwkReader(r io.Reader, closer io.Closer) *awkReader {
	return &awkReader{br: bufio.NewReader(r), closer: closer}
}

var errLongRecord = fmt.Errorf("a record is longer than %d MiB", MaxLineBytes>>20)

// readUntil reads up to delim, which it drops. found is false at the end of
// the input; ok is false when there was nothing left to read.
func (r *awkReader) readUntil(delim byte) (s string, found, ok bool, err error) {
	var buf []byte
	for {
		chunk, err := r.br.ReadSlice(delim)
		if len(buf)+len(chunk) > MaxLineBytes+1 {
			return "", false, false, errLongRecord
		}
		buf = append(buf, chunk...)
		switch err {
		case bufio.ErrBufferFull:
			continue
		case nil:
			return string(buf[:len(buf)-1]), true, true, nil
		case io.EOF:
			if len(buf) == 0 {
				return "", false, false, nil
			}
			return string(buf), false, true, nil
		}
		return "", false, false, err
	}
}

// read reads one record, separated by rs: a single character, or "" for
// paragraphs separated by blank lines. ok is false at the end of the input.
func (r *awkReader) read(rs string) (string, bool, error) {
	switch len(rs) {
	case 1:
		s, _, ok, err := r.readUntil(rs[0])
		return s, ok, err
	case 0:
	default:
		return "", false, errors.New("RS longer than one character is not supported")
	}
	// Paragraph mode: skip the line breaks before the record.
	for {
		b, err := r.br.ReadByte()
		if err == io.EOF {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if b != '\n' {
			_ = r.br.UnreadByte() // the byte just read: cannot fail
			break
		}
	}
	var buf []byte
	for {
		line, found, ok, err := r.readUntil('\n')
		if err != nil {
			return "", false, err
		}
		if !ok || line == "" {
			break
		}
		if len(buf) > 0 {
			buf = append(buf, '\n')
		}
		buf = append(buf, line...)
		if len(buf) > MaxLineBytes {
			return "", false, errLongRecord
		}
		if !found {
			break
		}
	}
	return string(buf), true, nil
}

func (r *awkReader) close() error {
	if r.closer != nil {
		return r.closer.Close()
	}
	return nil
}

// awkStream is a file opened by print or getline.
type awkStream struct {
	w      *bufio.Writer
	closer io.Closer
	r      *awkReader
	std    bool // stdout or stderr: never closed
}

// The main input.

// nextMain reads the next record of the main input, going through ARGV.
func (in *awkInterp) nextMain() (string, bool) {
	for {
		if in.main == nil && !in.openNextMain() {
			return "", false
		}
		rec, ok, err := in.main.read(in.rsValue())
		if err != nil {
			in.fail("%s: %s", in.special(gFILENAME), errText(err))
		}
		if ok {
			return rec, true
		}
		in.closeMain()
	}
}

func (in *awkInterp) rsValue() string { return in.special(gRS) }

func (in *awkInterp) closeMain() {
	if in.main != nil && in.main != in.stdin {
		_ = in.main.close() // read only: nothing to lose
	}
	in.main = nil
}

// openNextMain opens the next file operand, running the assignments met on
// the way. Without any file operand, the input is stdin.
func (in *awkInterp) openNextMain() bool {
	for {
		in.argIndex++
		argc := int(awkToNum(in.globals[gARGC].v))
		if in.argIndex >= argc {
			break
		}
		argv := in.arrayOfCell(&in.globals[gARGV], "ARGV")
		v, ok := argv.m[fmt.Sprint(in.argIndex)]
		if !ok {
			continue
		}
		arg := in.toStr(v)
		if arg == "" || in.assignOperand(arg) {
			continue
		}
		in.sawFile = true
		if arg == "-" || arg == "/dev/stdin" {
			in.main = in.stdin
		} else {
			f, err := in.c.FS.OpenFile(in.c.Path(arg), os.O_RDONLY, 0)
			if err != nil {
				in.fail("cannot open file '%s' for reading: %s", arg, errText(err))
			}
			if info, err := f.Stat(); err == nil && info.IsDir() {
				_ = f.Close() // read only
				in.c.Errorf("warning: command line argument '%s' is a directory: skipped", arg)
				continue
			}
			in.main = newAwkReader(f, f)
		}
		in.startFile(arg)
		return true
	}
	if in.sawFile {
		return false
	}
	in.sawFile = true
	in.main = in.stdin
	in.startFile("-")
	return true
}

func (in *awkInterp) startFile(name string) {
	in.setCell(&in.globals[gFILENAME], "FILENAME", awkString(name))
	in.setCell(&in.globals[gFNR], "FNR", awkNumber(0))
}

// getline runs the three forms of getline.
func (in *awkInterp) getline(e *awkGetline) awkValue {
	var rec string
	switch {
	case e.cmd != nil:
		r := in.pipeInput(in.toStr(in.eval(e.cmd)))
		if r == nil {
			return awkNumber(-1)
		}
		var ok bool
		var err error
		if rec, ok, err = r.read(in.rsValue()); err != nil || !ok {
			return awkNumber(0)
		}
	case e.file != nil:
		r := in.inputStream(in.toStr(in.eval(e.file)))
		if r == nil {
			return awkNumber(-1)
		}
		var ok bool
		var err error
		rec, ok, err = r.read(in.rsValue())
		if errors.Is(err, errLongRecord) {
			in.fail("%v", err)
		}
		if err != nil {
			return awkNumber(-1)
		}
		if !ok {
			return awkNumber(0)
		}
	default:
		var ok bool
		if rec, ok = in.nextMain(); !ok {
			return awkNumber(0)
		}
		in.countRecord()
	}
	if e.target == nil {
		in.setRecord(rec)
	} else {
		in.set(in.place(e.target), awkInput(rec))
	}
	return awkNumber(1)
}

// inputStream returns the reader of a file for getline, opening it the
// first time. It returns nil when the file cannot be read.
func (in *awkInterp) inputStream(name string) *awkReader {
	if s, ok := in.streams[name]; ok {
		return s.r // nil if the name is open for output
	}
	if name == "-" || name == "/dev/stdin" {
		in.addStream(name, &awkStream{r: in.stdin, std: true})
		return in.stdin
	}
	f, err := in.c.FS.OpenFile(in.c.Path(name), os.O_RDONLY, 0)
	if err != nil {
		return nil
	}
	if info, err := f.Stat(); err != nil || info.IsDir() {
		_ = f.Close() // read only
		return nil
	}
	r := newAwkReader(f, f)
	in.addStream(name, &awkStream{r: r, closer: f})
	return r
}

func (in *awkInterp) addStream(name string, s *awkStream) {
	if len(in.streams) >= awkMaxStreams {
		in.fail("too many open files: more than %d", awkMaxStreams)
	}
	in.streams[name] = s
}

// output returns where a print statement writes.
func (in *awkInterp) output(s *awkPrintStmt) *bufio.Writer {
	if s.redir == 0 {
		return in.stdout
	}
	name := in.toStr(in.eval(s.dest))
	if s.redir == tPipe {
		return in.pipeOutput(name)
	}
	if st, ok := in.streams[name]; ok {
		if st.w == nil {
			in.fail("'%s' is open for reading, not for writing", name)
		}
		return st.w
	}
	switch name {
	case "/dev/stdout", "-":
		in.addStream(name, &awkStream{w: in.stdout, std: true})
		return in.stdout
	case "/dev/stderr":
		if in.stderr == nil {
			in.stderr = bufio.NewWriter(in.c.Stderr)
		}
		in.addStream(name, &awkStream{w: in.stderr, std: true})
		return in.stderr
	}
	flag := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if s.redir == tAppend {
		flag = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	}
	f, err := in.c.FS.OpenFile(in.c.Path(name), flag, 0o644)
	if err != nil {
		in.fail("can't redirect to '%s': %s", name, errText(err))
	}
	w := bufio.NewWriter(f)
	in.addStream(name, &awkStream{w: w, closer: f})
	return w
}

func (in *awkInterp) write(w *bufio.Writer, s string) {
	if _, err := w.WriteString(s); err != nil {
		if errors.Is(err, io.ErrClosedPipe) {
			panic(&awkError{quiet: true})
		}
		in.fail("write error: %s", errText(err))
	}
}

func (s *awkStream) close() error {
	var err error
	if s.w != nil {
		err = s.w.Flush()
	}
	if s.std {
		return err
	}
	if s.r != nil {
		return s.r.close()
	}
	if s.closer != nil {
		if cerr := s.closer.Close(); err == nil {
			err = cerr
		}
	}
	return err
}

// closeStream closes a file of print or getline: 0 on success, -1 when it
// was not open or failed.
func (in *awkInterp) closeStream(name string) int {
	s, ok := in.streams[name]
	if !ok {
		return -1
	}
	delete(in.streams, name)
	if err := s.close(); err != nil {
		return -1
	}
	return 0
}

func (in *awkInterp) flushStream(name string) int {
	s, ok := in.streams[name]
	if !ok || s.w == nil {
		return -1
	}
	if s.w.Flush() != nil {
		return -1
	}
	return 0
}

func (in *awkInterp) flushAll() int {
	code := 0
	if in.stdout.Flush() != nil {
		code = -1
	}
	for _, s := range in.streams {
		if s.w != nil && s.w.Flush() != nil {
			code = -1
		}
	}
	return code
}

// closeAll flushes stdout and closes every stream, returning the first
// error.
func (in *awkInterp) closeAll() error {
	var first error
	for name, s := range in.streams {
		// Out of the list first: a close that fails the program, as a
		// command of print | cmd can, is not tried again.
		delete(in.streams, name)
		if err := s.close(); err != nil && first == nil {
			first = fmt.Errorf("%s: %w", name, err)
		}
	}
	if err := in.stdout.Flush(); err != nil && first == nil {
		first = err
	}
	in.closeMain()
	return first
}

// readProgramFile reads a -f file.
func readProgramFile(fsys vfs.FileSystem, p string) (string, error) {
	data, err := vfs.ReadFile(fsys, p)
	return string(data), err
}
