package tools

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"github.com/bornholm/hardness/vfs"
)

// tarOptions are the options of one tar call.
type tarOptions struct {
	mode       byte // 'c', 'x' or 't'
	file       string
	dir        string
	gzip       bool
	auto       bool
	verbose    bool
	toStdout   bool
	keepOld    bool
	strip      int
	excludes   []string
	members    []string
	removedTop map[string]bool
}

// tarArgs turns the old style of tar, "tar xzf a.tgz", into options.
func tarArgs(args []string) []string {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return args
	}
	letters, rest := args[0], args[1:]
	var out []string
	for _, ch := range letters {
		switch ch {
		case 'f', 'C', 'T', 'b', 'X':
			out = append(out, "-"+string(ch))
			if len(rest) > 0 {
				out = append(out, rest[0])
				rest = rest[1:]
			}
		default:
			out = append(out, "-"+string(ch))
		}
	}
	return append(out, rest...)
}

func tarCmd(ctx context.Context, c *Call) int {
	f, err := parseFlags(tarArgs(c.Args[1:]), "cxtf:C:zavOkpojJ", map[string]byte{
		"create": 'c', "extract": 'x', "get": 'x', "list": 't', "file=": 'f', "directory=": 'C',
		"gzip": 'z', "gunzip": 'z', "ungzip": 'z', "auto-compress": 'a', "verbose": 'v', "to-stdout": 'O',
		"keep-old-files": 'k', "preserve-permissions": 'p', "same-permissions": 'p', "no-same-owner": 'o',
		"overwrite": 'W', "strip-components=": 'S', "exclude=": 'E', "bzip2": 'j', "xz": 'J',
		"no-same-permissions": 'P', "numeric-owner": 'n',
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "tar: %v\nTry 'tar --help' or 'tar --usage' for more information.\n", err)
		return 2
	}
	o := tarOptions{file: "-", dir: c.Dir, removedTop: map[string]bool{}}
	modes := 0
	for _, m := range []byte{'c', 'x', 't'} {
		if f.has(m) {
			o.mode = m
			modes++
		}
	}
	switch {
	case modes == 0:
		fmt.Fprintf(c.Stderr, "tar: You must specify one of the '-Acdtrux', '--delete' or '--test-label' options\nTry 'tar --help' or 'tar --usage' for more information.\n")
		return 2
	case modes > 1:
		fmt.Fprintf(c.Stderr, "tar: You may not specify more than one '-Acdtrux', '--delete' or  '--test-label' option\nTry 'tar --help' or 'tar --usage' for more information.\n")
		return 2
	}
	if f.has('j') || f.has('J') {
		fmt.Fprintf(c.Stderr, "tar: only gzip compression is available here: use -z\n")
		return 2
	}
	if f.has('f') {
		o.file = f.values['f']
	}
	if f.has('C') {
		o.dir = c.Path(f.values['C'])
	}
	if f.has('S') {
		n, err := strconv.Atoi(f.values['S'])
		if err != nil || n < 0 {
			fmt.Fprintf(c.Stderr, "tar: %s: Invalid number of elements\n", f.values['S'])
			return 2
		}
		o.strip = n
	}
	o.excludes = excludesOf(c.Args[1:])
	o.gzip, o.auto, o.verbose, o.toStdout, o.keepOld = f.has('z'), f.has('a'), f.has('v'), f.has('O'), f.has('k')
	o.members = f.rest
	if o.mode == 'c' {
		if len(o.members) == 0 {
			fmt.Fprintf(c.Stderr, "tar: Cowardly refusing to create an empty archive\nTry 'tar --help' or 'tar --usage' for more information.\n")
			return 2
		}
		return tarCreate(c, o)
	}
	return tarRead(c, o)
}

// excludesOf returns the patterns given to --exclude.
func excludesOf(args []string) []string {
	var out []string
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if v, ok := strings.CutPrefix(arg, "--exclude="); ok {
			out = append(out, v)
		} else if arg == "--exclude" && i+1 < len(args) {
			out = append(out, args[i+1])
		}
	}
	return out
}

// excluded tells whether name matches a pattern of --exclude, by its whole
// path or by any of its elements.
func excluded(patterns []string, name string) bool {
	name = strings.TrimSuffix(name, "/")
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
		for _, part := range strings.Split(name, "/") {
			if ok, _ := path.Match(p, part); ok {
				return true
			}
		}
	}
	return false
}

func tarFailed(c *Call, failed bool) int {
	if failed {
		fmt.Fprintf(c.Stderr, "tar: Exiting with failure status due to previous errors\n")
		return 2
	}
	return 0
}

func tarCreate(c *Call, o tarOptions) int {
	out := c.Stdout
	var archivePath string
	var archive vfs.File
	if o.file != "-" {
		archivePath = c.Path(o.file)
		file, err := c.FS.OpenFile(archivePath, writeFlags, 0o644)
		if err != nil {
			fmt.Fprintf(c.Stderr, "tar: %s: Cannot open: %s\ntar: Error is not recoverable: exiting now\n", o.file, errText(err))
			return 2
		}
		// Closed and checked at the end; the defer is for the early returns.
		archive = file
		defer func() {
			if archive != nil {
				_ = archive.Close()
			}
		}()
		out = file
	}
	if o.auto && (strings.HasSuffix(o.file, ".gz") || strings.HasSuffix(o.file, ".tgz")) {
		o.gzip = true
	}
	bw := bufio.NewWriter(out)
	var zw *gzip.Writer
	var w io.Writer = bw
	if o.gzip {
		zw = gzip.NewWriter(bw)
		w = zw
	}
	tw := tar.NewWriter(w)
	failed := false
	warnedRoot := false
	var add func(name, p string) bool
	add = func(name, p string) bool {
		if excluded(o.excludes, name) {
			return true
		}
		info, err := c.FS.Stat(p)
		if err != nil {
			fmt.Fprintf(c.Stderr, "tar: %s: Cannot stat: %s\n", name, errText(err))
			failed = true
			return true
		}
		if p == archivePath {
			fmt.Fprintf(c.Stderr, "tar: %s: file is the archive; not dumped\n", name)
			return true
		}
		member := strings.TrimLeft(name, "/")
		if member != name && !warnedRoot {
			fmt.Fprintf(c.Stderr, "tar: Removing leading `/' from member names\n")
			warnedRoot = true
		}
		if member == "" {
			member = "."
		}
		hdr := &tar.Header{
			Name:    member,
			Mode:    int64(info.Mode().Perm()),
			ModTime: info.ModTime().Truncate(1e9),
			Format:  tar.FormatPAX,
		}
		if info.IsDir() {
			hdr.Typeflag = tar.TypeDir
			if !strings.HasSuffix(hdr.Name, "/") {
				hdr.Name += "/"
			}
		} else {
			hdr.Typeflag = tar.TypeReg
			hdr.Size = info.Size()
		}
		if o.verbose {
			fmt.Fprintln(verboseOut(c, o), hdr.Name)
		}
		if err := tw.WriteHeader(hdr); err != nil {
			fmt.Fprintf(c.Stderr, "tar: %s: %s\n", name, err)
			return false
		}
		if info.IsDir() {
			entries, err := c.FS.ReadDir(p)
			if err != nil {
				fmt.Fprintf(c.Stderr, "tar: %s: Cannot open: %s\n", name, errText(err))
				failed = true
				return true
			}
			for _, e := range entries {
				child := strings.TrimSuffix(name, "/") + "/" + e.Name()
				if name == "/" {
					child = "/" + e.Name()
				}
				if !add(child, path.Join(p, e.Name())) {
					return false
				}
			}
			return true
		}
		file, err := c.FS.OpenFile(p, readFlags, 0)
		if err != nil {
			fmt.Fprintf(c.Stderr, "tar: %s: Cannot open: %s\n", name, errText(err))
			failed = true
			// The header is written: the archive needs the bytes it promised.
			_, _ = io.CopyN(tw, zeroReader{}, info.Size())
			return true
		}
		n, err := io.Copy(tw, file)
		_ = file.Close()
		if err != nil || n != info.Size() {
			fmt.Fprintf(c.Stderr, "tar: %s: File shrank or could not be read\n", name)
			return false
		}
		return true
	}
	for _, name := range o.members {
		p := name
		if !path.IsAbs(p) {
			p = path.Join(o.dir, p)
		}
		if !add(name, p) {
			return 2
		}
	}
	if err := tw.Close(); err != nil {
		fmt.Fprintf(c.Stderr, "tar: %s\n", err)
		return 2
	}
	if zw != nil {
		if err := zw.Close(); err != nil {
			fmt.Fprintf(c.Stderr, "tar: %s\n", err)
			return 2
		}
	}
	if err := bw.Flush(); err != nil && !isClosedPipe(err) {
		fmt.Fprintf(c.Stderr, "tar: %s: Cannot write: %s\n", o.file, errText(err))
		return 2
	}
	if archive != nil {
		err := archive.Close()
		archive = nil
		if err != nil {
			fmt.Fprintf(c.Stderr, "tar: %s: Cannot write: %s\n", o.file, errText(err))
			return 2
		}
	}
	return tarFailed(c, failed)
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// verboseOut is where -v lists the members: stderr when the archive or the
// files go to stdout.
func verboseOut(c *Call, o tarOptions) io.Writer {
	if (o.mode == 'c' && o.file == "-") || o.toStdout {
		return c.Stderr
	}
	return c.Stdout
}

// safeMember cleans the name of a member for extraction. It returns "" for
// a member to skip, after saying why.
func safeMember(c *Call, o *tarOptions, name string) (string, bool) {
	trimmed := strings.TrimLeft(name, "/")
	if trimmed != name && !o.removedTop["/"] {
		fmt.Fprintf(c.Stderr, "tar: Removing leading `/' from member names\n")
		o.removedTop["/"] = true
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == ".." {
			fmt.Fprintf(c.Stderr, "tar: %s: Member name contains '..'\n", name)
			return "", false
		}
	}
	return trimmed, true
}

// stripComponents removes the first n elements of name, or returns "" when it
// has no more.
func stripComponents(name string, n int) string {
	for ; n > 0; n-- {
		i := strings.Index(name, "/")
		if i < 0 {
			return ""
		}
		name = name[i+1:]
	}
	return name
}

// memberWanted tells whether name is one of the members asked for, or below
// one of them, and marks it found.
func memberWanted(members []string, found []bool, name string) bool {
	if len(members) == 0 {
		return true
	}
	clean := strings.TrimSuffix(name, "/")
	for i, m := range members {
		m = strings.TrimSuffix(strings.TrimPrefix(m, "./"), "/")
		if clean == m || strings.HasPrefix(clean, m+"/") {
			found[i] = true
			return true
		}
	}
	return false
}

func tarRead(c *Call, o tarOptions) int {
	in := c.Stdin
	if o.file != "-" {
		file, err := c.FS.OpenFile(c.Path(o.file), readFlags, 0)
		if err != nil {
			fmt.Fprintf(c.Stderr, "tar: %s: Cannot open: %s\ntar: Error is not recoverable: exiting now\n", o.file, errText(err))
			return 2
		}
		defer func() { _ = file.Close() }()
		in = file
	}
	br := bufio.NewReader(in)
	// A gzipped archive is read as such, with or without -z, as GNU tar does.
	if head, err := br.Peek(2); err == nil && head[0] == 0x1f && head[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			fmt.Fprintf(c.Stderr, "tar: %s: not in gzip format\n", o.file)
			return 2
		}
		in = zr
	} else {
		if o.gzip {
			fmt.Fprintf(c.Stderr, "gzip: stdin: not in gzip format\ntar: Child returned status 1\ntar: Error is not recoverable: exiting now\n")
			return 2
		}
		in = br
	}
	tr := tar.NewReader(in)
	out := bufio.NewWriter(c.Stdout)
	defer func() { _ = out.Flush() }() // the reader is gone if this fails
	found := make([]bool, len(o.members))
	failed := false
	// Files extracted, by member name, for the hard links that point to them.
	extracted := map[string]string{}
	var dirs []extractedDir
	// The directories get their mode and time once their members are in,
	// whatever way tar ends.
	defer func() {
		for i := len(dirs) - 1; i >= 0; i-- {
			d := dirs[i]
			_ = c.FS.Chmod(d.path, fs.FileMode(d.hdr.Mode).Perm())
			_ = c.FS.Chtimes(d.path, d.hdr.ModTime)
		}
	}()
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			_ = out.Flush()
			if errors.Is(err, io.ErrUnexpectedEOF) {
				fmt.Fprintf(c.Stderr, "tar: Unexpected EOF in archive\ntar: Error is not recoverable: exiting now\n")
			} else {
				fmt.Fprintf(c.Stderr, "tar: This does not look like a tar archive\ntar: Exiting with failure status due to previous errors\n")
			}
			return 2
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if !memberWanted(o.members, found, hdr.Name) || excluded(o.excludes, hdr.Name) {
			continue
		}
		if o.mode == 't' {
			if o.verbose {
				fmt.Fprintf(out, "%s %s %*d %s %s\n", tarMode(hdr), tarOwner(hdr), 5, hdr.Size, hdr.ModTime.UTC().Format("2006-01-02 15:04"), tarName(hdr))
			} else {
				fmt.Fprintln(out, hdr.Name)
			}
			continue
		}
		name, ok := safeMember(c, &o, hdr.Name)
		if !ok {
			failed = true
			continue
		}
		name = stripComponents(name, o.strip)
		if name == "" || name == "." || name == "./" {
			continue
		}
		if o.verbose {
			fmt.Fprintln(verboseOut(c, o), hdr.Name)
		}
		if o.toStdout {
			if hdr.Typeflag == tar.TypeReg {
				if _, err := io.Copy(out, tr); err != nil {
					if isClosedPipe(err) {
						return 0
					}
					fmt.Fprintf(c.Stderr, "tar: %s: %s\n", hdr.Name, err)
					return 2
				}
			}
			continue
		}
		target := path.Join(o.dir, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := mkdirAll(c.FS, target, 0o755); err != nil {
				fmt.Fprintf(c.Stderr, "tar: %s: Cannot mkdir: %s\n", hdr.Name, errText(err))
				failed = true
				continue
			}
			// Open while the members go in; its mode and time are set at the
			// end, as GNU tar does.
			_ = c.FS.Chmod(target, fs.FileMode(hdr.Mode).Perm()|0o700)
			dirs = append(dirs, extractedDir{target, hdr})
		case tar.TypeReg, tar.TypeLink:
			var src io.Reader = tr
			if hdr.Typeflag == tar.TypeLink {
				// No links here: a hard link becomes a copy of its target.
				from, ok := extracted[strings.TrimLeft(hdr.Linkname, "/")]
				if !ok {
					fmt.Fprintf(c.Stderr, "tar: %s: Cannot hard link to '%s': No such file or directory\n", hdr.Name, hdr.Linkname)
					failed = true
					continue
				}
				data, err := readAll(c.FS, from)
				if err != nil {
					fmt.Fprintf(c.Stderr, "tar: %s: Cannot hard link to '%s': %s\n", hdr.Name, hdr.Linkname, errText(err))
					failed = true
					continue
				}
				src = bytes.NewReader(data)
			}
			if err := tarWriteFile(c, o, target, hdr, src); err != nil {
				tarWriteFailed(c, hdr, err)
				failed = true
				continue
			}
			extracted[strings.TrimLeft(hdr.Name, "/")] = target
		case tar.TypeSymlink:
			fmt.Fprintf(c.Stderr, "tar: %s: Cannot create symlink to '%s': symbolic links are not available here\n", hdr.Name, hdr.Linkname)
			failed = true
		default:
			fmt.Fprintf(c.Stderr, "tar: %s: Unknown file type '%c', extracted as normal file\n", hdr.Name, hdr.Typeflag)
			if err := tarWriteFile(c, o, target, hdr, tr); err != nil {
				tarWriteFailed(c, hdr, err)
				failed = true
			}
		}
	}
	for i, ok := range found {
		if !ok {
			fmt.Fprintf(c.Stderr, "tar: %s: Not found in archive\n", o.members[i])
			failed = true
		}
	}
	_ = out.Flush()
	return tarFailed(c, failed)
}

func tarWriteFile(c *Call, o tarOptions, target string, hdr *tar.Header, src io.Reader) error {
	if err := mkdirAll(c.FS, path.Dir(target), 0o755); err != nil {
		return err
	}
	if o.keepOld {
		if _, err := c.FS.Stat(target); err == nil {
			return fs.ErrExist
		}
	}
	if info, err := c.FS.Stat(target); err == nil && info.IsDir() {
		return fs.ErrExist
	}
	file, err := c.FS.OpenFile(target, writeFlags, fs.FileMode(hdr.Mode).Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, src); err != nil {
		// GNU tar keeps what it wrote of a member cut short.
		_ = file.Close()
		return writeError{err}
	}
	if err := file.Close(); err != nil {
		return writeError{err}
	}
	_ = c.FS.Chmod(target, fs.FileMode(hdr.Mode).Perm())
	_ = c.FS.Chtimes(target, hdr.ModTime)
	return nil
}

// extractedDir is a directory tar made, to finish once its members are in.
type extractedDir struct {
	path string
	hdr  *tar.Header
}

// writeError is an error met once the file of a member was open.
type writeError struct{ err error }

func (e writeError) Error() string { return e.err.Error() }
func (e writeError) Unwrap() error { return e.err }

// tarWriteFailed reports a member tar could not write, as GNU tar does.
func tarWriteFailed(c *Call, hdr *tar.Header, err error) {
	var we writeError
	switch {
	case errors.As(err, &we) && errors.Is(we.err, io.ErrUnexpectedEOF):
		fmt.Fprintf(c.Stderr, "tar: Unexpected EOF in archive\n")
	case errors.As(err, &we):
		fmt.Fprintf(c.Stderr, "tar: %s: Cannot write: %s\n", hdr.Name, errText(we.err))
	default:
		fmt.Fprintf(c.Stderr, "tar: %s: Cannot open: %s\n", hdr.Name, errText(err))
	}
}

// tarMode writes the type and the permissions of a member, as ls -l does.
func tarMode(hdr *tar.Header) string {
	kind := byte('-')
	switch hdr.Typeflag {
	case tar.TypeDir:
		kind = 'd'
	case tar.TypeSymlink:
		kind = 'l'
	case tar.TypeLink:
		kind = 'h'
	}
	perm := fs.FileMode(hdr.Mode).Perm().String()
	return string(kind) + perm[1:]
}

func tarOwner(hdr *tar.Header) string {
	user, group := hdr.Uname, hdr.Gname
	if user == "" {
		user = strconv.Itoa(hdr.Uid)
	}
	if group == "" {
		group = strconv.Itoa(hdr.Gid)
	}
	return user + "/" + group
}

func tarName(hdr *tar.Header) string {
	switch hdr.Typeflag {
	case tar.TypeSymlink:
		return hdr.Name + " -> " + hdr.Linkname
	case tar.TypeLink:
		return hdr.Name + " link to " + hdr.Linkname
	}
	return hdr.Name
}
