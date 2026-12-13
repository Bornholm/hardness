// leash2 additions: in-memory pipes and host-independent helpers, so that the
// interpreter runs on targets without os.Pipe (wasip1, js, TinyGo).

package interp

import (
	"io"
	"io/fs"
	"sync"
	"time"
)

// newPipe returns the two ends of an in-memory pipe that holds up to
// pipeBuffer bytes, as a pipe of the system does. io.Pipe holds none: each
// write waits for a read, so a command that writes line by line switches
// goroutines at each line, which costs a lot where switching unwinds the
// stack, as with TinyGo in WebAssembly.
func newPipe() (io.ReadCloser, io.WriteCloser, error) {
	p := &pipe{}
	p.cond = sync.NewCond(&p.mu)
	return pipeReader{p}, pipeWriter{p}, nil
}

const pipeBuffer = 64 << 10

type pipe struct {
	mu   sync.Mutex
	cond *sync.Cond
	// data[start:] is what was written and not read yet.
	data  []byte
	start int
	rdone bool // the reader closed its end
	wdone bool // the writer closed its end
}

func (p *pipe) write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for len(b) > 0 {
		for !p.rdone && !p.wdone && len(p.data)-p.start >= pipeBuffer {
			p.cond.Wait()
		}
		if p.rdone || p.wdone {
			return n, io.ErrClosedPipe
		}
		if p.data == nil {
			p.data = make([]byte, 0, pipeBuffer)
		}
		if p.start > 0 && len(p.data) == cap(p.data) {
			p.data = p.data[:copy(p.data, p.data[p.start:])]
			p.start = 0
		}
		k := min(len(b), cap(p.data)-len(p.data))
		p.data = append(p.data, b[:k]...)
		b, n = b[k:], n+k
		p.cond.Broadcast()
	}
	return n, nil
}

func (p *pipe) read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for !p.rdone && !p.wdone && p.start == len(p.data) {
		p.cond.Wait()
	}
	switch {
	case p.rdone:
		return 0, io.ErrClosedPipe
	case p.start == len(p.data):
		return 0, io.EOF
	}
	n := copy(b, p.data[p.start:])
	p.start += n
	if p.start == len(p.data) {
		p.data, p.start = p.data[:0], 0
	}
	p.cond.Broadcast()
	return n, nil
}

func (p *pipe) close(reader bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if reader {
		p.rdone = true
		p.data, p.start = nil, 0
	} else {
		p.wdone = true
	}
	p.cond.Broadcast()
}

type pipeReader struct{ p *pipe }

func (r pipeReader) Read(b []byte) (int, error) { return r.p.read(b) }
func (r pipeReader) Close() error               { r.p.close(true); return nil }

type pipeWriter struct{ p *pipe }

func (w pipeWriter) Write(b []byte) (int, error) { return w.p.write(b) }
func (w pipeWriter) Close() error                { w.p.close(false); return nil }

func setReadDeadline(r io.Reader, t time.Time) {
	if d, ok := r.(interface{ SetReadDeadline(time.Time) error }); ok {
		d.SetReadDeadline(t)
	}
}

// sameFile reports whether two infos describe the same file. Virtual
// filesystems can expose an identity through Sys().
func sameFile(a, b fs.FileInfo) bool {
	sa, sb := a.Sys(), b.Sys()
	return sa != nil && sa == sb
}
