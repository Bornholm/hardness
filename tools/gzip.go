package tools

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
)

func gunzip(ctx context.Context, c *Call) int {
	return gzipRun(c, true, false)
}

func zcat(ctx context.Context, c *Call) int {
	return gzipRun(c, true, true)
}

func gzipCmd(ctx context.Context, c *Call) int {
	return gzipRun(c, false, false)
}

// gzipOptions are the options of gzip, gunzip and zcat.
type gzipOptions struct {
	decompress, stdout, keep, force, test, list, quiet, verbose, noName bool
	level                                                               int
}

// gzipRun runs gzip, or gunzip when decompress is set, or zcat when toStdout
// is set too. It exits with 1 on an error and 2 on a warning, as gzip does.
func gzipRun(c *Call, decompress, toStdout bool) int {
	// The levels -1 to -9 are options of their own.
	var args []string
	o := gzipOptions{decompress: decompress, stdout: toStdout, level: gzip.DefaultCompression}
	for i, arg := range c.Args[1:] {
		if arg == "--" {
			args = append(args, c.Args[1+i:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' && arg[1] != '-' {
			kept := "-"
			for _, ch := range arg[1:] {
				if ch >= '1' && ch <= '9' {
					o.level = int(ch - '0')
					continue
				}
				kept += string(ch)
			}
			if kept == "-" {
				continue
			}
			arg = kept
		}
		args = append(args, arg)
	}
	f, err := parseFlags(args, "cdfklnNqtv", map[string]byte{
		"stdout": 'c', "to-stdout": 'c', "decompress": 'd', "uncompress": 'd', "force": 'f', "keep": 'k',
		"list": 'l', "no-name": 'n', "name": 'N', "quiet": 'q', "test": 't', "verbose": 'v', "fast": '1', "best": '9',
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "gzip: %v\n", err)
		return 1
	}
	switch {
	case f.has('1'):
		o.level = 1
	case f.has('9'):
		o.level = 9
	}
	o.decompress = o.decompress || f.has('d') || f.has('t') || f.has('l')
	o.stdout = o.stdout || f.has('c')
	o.keep, o.force, o.test, o.list = f.has('k'), f.has('f'), f.has('t'), f.has('l')
	o.quiet, o.verbose, o.noName = f.has('q'), f.has('v'), f.has('n')
	names := f.rest
	if len(names) == 0 {
		names = []string{"-"}
	}
	code := 0
	warn := func() {
		if code == 0 {
			code = 2
		}
	}
	fail := func(format string, args ...any) {
		fmt.Fprintf(c.Stderr, "gzip: "+format+"\n", args...)
		code = 1
	}
	if o.list {
		fmt.Fprintf(c.Stdout, "%19s %19s %6s %s\n", "compressed", "uncompressed", "ratio", "uncompressed_name")
	}
	for _, name := range names {
		if name == "-" {
			var err error
			switch {
			case o.list:
				// As GNU gzip: the uncompressed name of stdin is "stdout".
				err = gzipList(c, c.Stdin, -1, "stdout")
			case o.test:
				if err = gzipStream(c, o, c.Stdin, io.Discard, "", time.Time{}); err == nil && o.verbose {
					fmt.Fprintf(c.Stderr, " OK\n")
				}
			default:
				err = gzipStream(c, o, c.Stdin, c.Stdout, "", time.Time{})
			}
			if err != nil {
				if isClosedPipe(err) {
					return code
				}
				fail("stdin: %s", err)
			}
			continue
		}
		p := c.Path(name)
		info, err := c.FS.Stat(p)
		if err != nil && o.decompress && !strings.HasSuffix(name, ".gz") {
			// gunzip f finds f.gz.
			if alt, altErr := c.FS.Stat(p + ".gz"); altErr == nil {
				name, p, info, err = name+".gz", p+".gz", alt, nil
			} else {
				name, err = name+".gz", altErr
			}
		}
		if err != nil {
			fail("%s: %s", name, errText(err))
			continue
		}
		if info.IsDir() {
			if !o.quiet {
				fmt.Fprintf(c.Stderr, "gzip: %s is a directory -- ignored\n", name)
			}
			warn()
			continue
		}
		var target string
		switch {
		case o.stdout, o.test, o.list:
		case o.decompress:
			base, ok := strings.CutSuffix(p, ".gz")
			if !ok {
				base, ok = strings.CutSuffix(p, ".tgz")
				base += ".tar"
			}
			if !ok {
				if !o.quiet {
					fmt.Fprintf(c.Stderr, "gzip: %s: unknown suffix -- ignored\n", name)
				}
				warn()
				continue
			}
			target = base
		default:
			if strings.HasSuffix(p, ".gz") || strings.HasSuffix(p, ".tgz") {
				if !o.quiet {
					fmt.Fprintf(c.Stderr, "gzip: %s already has .gz suffix -- unchanged\n", name)
				}
				warn()
				continue
			}
			target = p + ".gz"
		}
		if target != "" && !o.force {
			if _, err := c.FS.Stat(target); err == nil {
				fmt.Fprintf(c.Stderr, "gzip: %s already exists;\tnot overwritten\n", relativeTo(name, target, p))
				warn()
				continue
			}
		}
		in, err := c.FS.OpenFile(p, readFlags, 0)
		if err != nil {
			fail("%s: %s", name, errText(err))
			continue
		}
		out := c.Stdout
		var file interface {
			io.Writer
			Close() error
		}
		switch {
		case o.test:
			out = io.Discard
		case o.list:
			out = nil
		case target != "":
			file, err = c.FS.OpenFile(target, writeFlags, info.Mode().Perm())
			if err != nil {
				_ = in.Close()
				fail("%s: %s", relativeTo(name, target, p), errText(err))
				continue
			}
			out = file
		}
		var streamErr error
		if o.list {
			streamErr = gzipList(c, in, info.Size(), path.Base(strings.TrimSuffix(name, ".gz")))
		} else {
			streamErr = gzipStream(c, o, in, out, path.Base(name), info.ModTime())
		}
		_ = in.Close()
		if file != nil {
			if err := file.Close(); err != nil && streamErr == nil {
				streamErr = err
			}
		}
		if streamErr != nil {
			if target != "" {
				_ = c.FS.Remove(target)
			}
			if isClosedPipe(streamErr) {
				return code
			}
			fail("%s: %s", name, streamErr)
			continue
		}
		if o.test && o.verbose {
			fmt.Fprintf(c.Stderr, "%s:\t OK\n", name)
		}
		if target != "" {
			_ = c.FS.Chtimes(target, info.ModTime())
			if !o.keep {
				if err := c.FS.Remove(p); err != nil {
					fail("%s: %s", name, errText(err))
				}
			}
			if o.verbose {
				fmt.Fprintf(c.Stderr, "%s:\t -- replaced with %s\n", name, relativeTo(name, target, p))
			}
		}
	}
	return code
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}

// relativeTo names target the way name names p: by the same directory.
func relativeTo(name, target, p string) string {
	return path.Join(path.Dir(name), path.Base(target))
}

var errNotGzip = errors.New("not in gzip format")

// gzipStream compresses or decompresses in into out.
func gzipStream(c *Call, o gzipOptions, in io.Reader, out io.Writer, name string, mtime time.Time) error {
	bw := bufio.NewWriter(out)
	if o.decompress {
		br := bufio.NewReader(in)
		head, err := br.Peek(2)
		if err != nil || head[0] != 0x1f || head[1] != 0x8b {
			if len(head) == 0 && err == io.EOF {
				// gzip reads nothing from an empty input.
				return nil
			}
			return errNotGzip
		}
		zr, err := gzip.NewReader(br)
		if err != nil {
			return errNotGzip
		}
		if _, err := io.Copy(bw, zr); err != nil {
			if errors.Is(err, gzip.ErrChecksum) {
				return errors.New("invalid compressed data--crc error")
			}
			if isClosedPipe(err) {
				return err
			}
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return errors.New("unexpected end of file")
			}
			return fmt.Errorf("invalid compressed data--format violated")
		}
		return bw.Flush()
	}
	zw, err := gzip.NewWriterLevel(bw, o.level)
	if err != nil {
		return err
	}
	if !o.noName && name != "" {
		zw.Name = name
		zw.ModTime = mtime
	}
	if _, err := io.Copy(zw, in); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return bw.Flush()
}

// gzipList prints the line of gzip -l for one file.
// A size below 0 is counted from in, which is read to its end.
func gzipList(c *Call, in io.Reader, size int64, name string) error {
	counted := &countingReader{r: in}
	zr, err := gzip.NewReader(bufio.NewReader(counted))
	if err != nil {
		return errNotGzip
	}
	n, err := io.Copy(io.Discard, zr)
	if err != nil {
		return fmt.Errorf("invalid compressed data--format violated")
	}
	if size < 0 {
		if _, err := io.Copy(io.Discard, counted); err != nil {
			return err
		}
		size = counted.n
	}
	// The ratio leaves out the header and the trailer, as gzip -l does.
	data := size - 18
	if zr.Name != "" {
		data -= int64(len(zr.Name)) + 1
	}
	if zr.Comment != "" {
		data -= int64(len(zr.Comment)) + 1
	}
	ratio := 0.0
	if n > 0 {
		ratio = 100 * float64(n-data) / float64(n)
	}
	fmt.Fprintf(c.Stdout, "%19d %19d %5s%% %s\n", size, n, strconv.FormatFloat(ratio, 'f', 1, 64), name)
	return nil
}
