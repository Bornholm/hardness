// leash2 additions: in-memory pipes and host-independent helpers, so that the
// interpreter runs on targets without os.Pipe (wasip1, js, TinyGo).

package interp

import (
	"io"
	"io/fs"
	"time"
)

func newPipe() (*io.PipeReader, *io.PipeWriter, error) {
	pr, pw := io.Pipe()
	return pr, pw, nil
}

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
