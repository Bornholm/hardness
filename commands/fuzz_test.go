package commands_test

import (
	"context"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// cappedWriter fails after a number of bytes, as a closed pipe would.
type cappedWriter struct{ left int }

func (w *cappedWriter) Write(p []byte) (int, error) {
	if w.left -= len(p); w.left < 0 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

// FuzzCommands calls each command with arbitrary arguments and input: it
// returns in bounded time, without a panic, and leaves the files within the
// quota.
func FuzzCommands(f *testing.F) {
	all := commands.All()
	var names []string
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)
	for i := range names {
		f.Add(uint8(i), "-n", "2", "f", "a\nb\nc\n")
	}
	for _, seed := range [][3]string{
		{"-n", "2,+1p;$!d", "f"}, {"s/\\(a\\)*/[\\1&]/3gp", "f", "g"}, {"-E", "(a|b){2,}", "f"},
		{"-c", "1-3,7-", "f"}, {"-cs", "[:alpha:]", "\\n"}, {"-d:", "-f-2,4", "f"}, {"-rn", "x", "/"},
		{"-A1", "-B2", "a"}, {"1", "-1", "9"}, {"-r", "d", "d/sub"}, {"u+x,go-w", "f", "d"}, {"-name", "*.txt", "-type"},
		{"-9223372036854775808", "1", "9223372036854775807"}, {"-c", "+0", "f"}, {"y/abc/\\n\\\\x/", "", ""},
	} {
		for i := range names {
			f.Add(uint8(i), seed[0], seed[1], seed[2], "banana\napple\n\xff\x00no newline")
		}
	}
	f.Fuzz(func(t *testing.T, which uint8, a, b, c, stdin string) {
		const quota = 1 << 16
		fsys := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: quota})
		vfs.MkdirAll(fsys, "/w/d/sub", 0o755)
		vfs.WriteFile(fsys, "/w/f", []byte("banana\napple\ncherry\napple\n"), 0o644)
		vfs.WriteFile(fsys, "/w/g", []byte("no newline"), 0o644)
		vfs.WriteFile(fsys, "/w/d/sub/h", []byte("x\n"), 0o644)
		name := names[int(which)%len(names)]
		args := []string{name}
		for _, arg := range []string{a, b, c} {
			if arg != "" {
				args = append(args, arg)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		code := all[name](ctx, &shell.Call{
			Args:   args,
			Stdin:  strings.NewReader(stdin),
			Stdout: &cappedWriter{left: 1 << 20},
			Stderr: io.Discard,
			Dir:    "/w",
			FS:     fsys,
		})
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("%q took %s", args, took)
		}
		if code < 0 || code > 255 {
			t.Fatalf("%q exited with %d", args, code)
		}
		if fsys.Used() > quota {
			t.Fatalf("%q left %d bytes in a filesystem of %d", args, fsys.Used(), quota)
		}
	})
}
