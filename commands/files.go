package commands

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// errText strips the "op path:" prefix of a path error, since commands print
// the path themselves.
func errText(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "No such file or directory"
	case errors.Is(err, fs.ErrExist):
		return "File exists"
	case errors.Is(err, vfs.ErrIsDir):
		return "Is a directory"
	case errors.Is(err, vfs.ErrNotDir):
		return "Not a directory"
	case errors.Is(err, vfs.ErrNotEmpty):
		return "Directory not empty"
	}
	return err.Error()
}

// eachInput calls fn for every named file, or for stdin when there is none or
// when the name is "-". It returns 1 if any file could not be read.
func eachInput(c *shell.Call, names []string, fn func(name string, r io.Reader) error) int {
	if len(names) == 0 {
		names = []string{"-"}
	}
	code := 0
	for _, name := range names {
		err := withInput(c, name, func(r io.Reader) error { return fn(name, r) })
		switch {
		case err == nil:
		case errors.Is(err, errStop), errors.Is(err, io.ErrClosedPipe):
			// The command has what it wanted, or nobody reads its output.
			return code
		default:
			c.Errorf("%s: %s", name, errText(err))
			code = 1
		}
	}
	return code
}

// errStop is returned by an eachInput callback to end the command quietly.
var errStop = errors.New("stop")

// withInput opens one input of eachInput, and closes it after fn.
func withInput(c *shell.Call, name string, fn func(r io.Reader) error) error {
	if name == "-" {
		return fn(c.Stdin)
	}
	f, err := c.FS.OpenFile(c.Path(name), os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read only: nothing to lose
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		return vfs.ErrIsDir
	}
	return fn(f)
}

func cat(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "nbsvETAetu")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	o := catOptions{
		number:      f.has('n'),
		nonBlank:    f.has('b'),
		squeeze:     f.has('s'),
		nonPrinting: f.has('v') || f.has('A') || f.has('e') || f.has('t'),
		ends:        f.has('E') || f.has('A') || f.has('e'),
		tabs:        f.has('T') || f.has('A') || f.has('t'),
	}
	plain := o == catOptions{}
	// The state carries from one file to the next, as with GNU cat: a file
	// that ends without a newline continues its last line into the next.
	st := catState{atStart: true}
	return eachInput(c, f.rest, func(name string, r io.Reader) error {
		if plain {
			_, err := io.Copy(c.Stdout, r)
			return err
		}
		w := bufio.NewWriter(c.Stdout)
		err := catLines(r, w, o, &st)
		if flushErr := w.Flush(); err == nil {
			err = flushErr
		}
		return err
	})
}

type catOptions struct {
	number, nonBlank, squeeze, nonPrinting, ends, tabs bool
}

type catState struct {
	line    int
	atStart bool
	// blanks counts the blank lines in a row just written.
	blanks int
}

// catLines writes r to w with the options of cat that look at the lines.
func catLines(r io.Reader, w *bufio.Writer, o catOptions, st *catState) error {
	br := bufio.NewReader(r)
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			ended := chunk[len(chunk)-1] == '\n'
			body := chunk
			if ended {
				body = chunk[:len(chunk)-1]
			}
			blank := st.atStart && len(body) == 0 && ended
			if blank {
				st.blanks++
			} else if st.atStart {
				st.blanks = 0
			}
			squeezed := o.squeeze && blank && st.blanks > 1
			if !squeezed {
				if st.atStart && (o.nonBlank && !blank || o.number && !o.nonBlank) {
					st.line++
					fmt.Fprintf(w, "%6d\t", st.line)
				}
				catBytes(w, body, o)
				if ended {
					if o.ends {
						w.WriteByte('$')
					}
					w.WriteByte('\n')
				}
			}
			st.atStart = ended
		}
		switch {
		case err == bufio.ErrBufferFull:
			// A long line goes out in pieces: only its first gets a number.
		case err == io.EOF:
			return nil
		case err != nil:
			return err
		}
	}
}

// catBytes writes b, with -v showing the bytes that do not print and -T the
// tabs.
func catBytes(w *bufio.Writer, b []byte, o catOptions) {
	if !o.nonPrinting && !o.tabs {
		w.Write(b)
		return
	}
	for _, c := range b {
		if c == '\t' {
			if o.tabs {
				w.WriteString("^I")
			} else {
				w.WriteByte(c)
			}
			continue
		}
		if !o.nonPrinting {
			w.WriteByte(c)
			continue
		}
		if c >= 0x80 {
			w.WriteString("M-")
			c -= 0x80
		}
		switch {
		case c < 0x20:
			w.WriteByte('^')
			w.WriteByte(c + 0x40)
		case c == 0x7f:
			w.WriteString("^?")
		default:
			w.WriteByte(c)
		}
	}
}

func tee(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "a")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	flag := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if f.has('a') {
		flag = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	}
	writers := []io.Writer{c.Stdout}
	code := 0
	for _, name := range f.rest {
		file, err := c.FS.OpenFile(c.Path(name), flag, 0o644)
		if err != nil {
			c.Errorf("%s: %s", name, errText(err))
			code = 1
			continue
		}
		writers = append(writers, file)
	}
	if _, err := io.Copy(io.MultiWriter(writers...), c.Stdin); err != nil {
		c.Errorf("%s", errText(err))
		return 1
	}
	return code
}

// ls never lists . or .., with or without -a or -A: the two options are the
// same here.
func ls(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "laA1Rh")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	targets := f.rest
	if len(targets) == 0 {
		targets = []string{"."}
	}
	print := func(info fs.FileInfo, name string) {
		if !f.has('l') {
			fmt.Fprintln(c.Stdout, name)
			return
		}
		fmt.Fprintf(c.Stdout, "%s %8d %s %s\n", info.Mode(), info.Size(), info.ModTime().Local().Format("Jan _2 15:04"), name)
	}
	code := 0
	var list func(target string, header bool)
	list = func(target string, header bool) {
		p := c.Path(target)
		info, err := c.FS.Stat(p)
		if err != nil {
			c.Errorf("cannot access '%s': %s", target, errText(err))
			code = 2
			return
		}
		if !info.IsDir() {
			print(info, target)
			return
		}
		if ctx.Err() != nil {
			code = 2
			return
		}
		if header {
			fmt.Fprintf(c.Stdout, "%s:\n", target)
		}
		entries, _ := c.FS.ReadDir(p)
		var dirs []string
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") && !f.has('a') && !f.has('A') {
				continue
			}
			entryInfo, _ := entry.Info()
			name := entry.Name()
			if entry.IsDir() {
				dirs = append(dirs, path.Join(target, name))
				if !f.has('l') {
					name += "/"
				}
			}
			print(entryInfo, name)
		}
		if f.has('R') {
			for _, dir := range dirs {
				fmt.Fprintln(c.Stdout)
				list(dir, true)
			}
		}
	}
	// As GNU ls: the missing operands are reported first, then the files are
	// listed together, then each directory under its name.
	var files, dirs []string
	infos := map[string]fs.FileInfo{}
	for _, target := range targets {
		info, err := c.FS.Stat(c.Path(target))
		switch {
		case err != nil:
			c.Errorf("cannot access '%s': %s", target, errText(err))
			code = 2
		case info.IsDir():
			dirs = append(dirs, target)
		default:
			files = append(files, target)
			infos[target] = info
		}
	}
	sort.Strings(files)
	sort.Strings(dirs)
	for _, file := range files {
		print(infos[file], file)
	}
	for i, dir := range dirs {
		if i > 0 || len(files) > 0 {
			fmt.Fprintln(c.Stdout)
		}
		list(dir, len(targets) > 1 || f.has('R'))
	}
	return code
}

func mkdir(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "p")
	if err != nil || len(f.rest) == 0 {
		c.Errorf("usage: mkdir [-p] DIR...")
		return 2
	}
	code := 0
	for _, name := range f.rest {
		p := c.Path(name)
		if f.has('p') {
			err = vfs.MkdirAll(c.FS, p, 0o755)
		} else {
			err = c.FS.Mkdir(p, 0o755)
		}
		if err != nil {
			c.Errorf("cannot create directory '%s': %s", name, errText(err))
			code = 1
		}
	}
	return code
}

// rmdir removes empty directories; -p removes each parent named in the path
// too, as long as it is empty.
func rmdir(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "p")
	if err != nil || len(f.rest) == 0 {
		c.Errorf("usage: rmdir [-p] DIR...")
		return 2
	}
	code := 0
	for _, name := range f.rest {
		names := []string{name}
		if f.has('p') {
			for d := path.Dir(strings.TrimRight(name, "/")); d != "." && d != "/"; d = path.Dir(d) {
				names = append(names, d)
			}
		}
		for _, n := range names {
			if why := removeEmptyDir(c, n); why != "" {
				c.Errorf("failed to remove '%s': %s", n, why)
				code = 1
				break
			}
		}
	}
	return code
}

// removeEmptyDir removes the directory name when it is empty, and returns
// why it could not, as GNU rmdir says it, or "".
func removeEmptyDir(c *shell.Call, name string) string {
	// Like GNU rmdir, refuse . and .., and do not remove the working
	// directory of the script or the root under another name either.
	switch base := path.Base(name); {
	case name == "":
		return "No such file or directory"
	case base == "." || base == "..":
		return "Invalid argument"
	}
	p := c.Path(name)
	if p == "/" || p == c.Path(".") {
		return "Device or resource busy"
	}
	info, err := c.FS.Stat(p)
	switch {
	case err != nil:
		return errText(err)
	case !info.IsDir():
		return "Not a directory"
	}
	entries, err := c.FS.ReadDir(p)
	switch {
	case err != nil:
		return errText(err)
	case len(entries) > 0:
		return "Directory not empty"
	}
	if err := c.FS.Remove(p); err != nil {
		return errText(err)
	}
	return ""
}

func rm(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "rRf")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	recursive := f.has('r') || f.has('R')
	code := 0
	for _, name := range f.rest {
		p := c.Path(name)
		info, err := c.FS.Stat(p)
		switch {
		case err != nil && f.has('f'):
			continue
		case err != nil:
			c.Errorf("cannot remove '%s': %s", name, errText(err))
			code = 1
			continue
		case info.IsDir() && !recursive:
			c.Errorf("cannot remove '%s': Is a directory", name)
			code = 1
			continue
		case p == "/":
			c.Errorf("refusing to remove '/'")
			code = 1
			continue
		}
		if err := vfs.RemoveAll(c.FS, p); err != nil {
			c.Errorf("cannot remove '%s': %s", name, errText(err))
			code = 1
		}
	}
	return code
}

func touch(ctx context.Context, c *shell.Call) int {
	code := 0
	for _, name := range c.Args[1:] {
		if err := vfs.Touch(c.FS, c.Path(name)); err != nil {
			c.Errorf("cannot touch '%s': %s", name, errText(err))
			code = 1
		}
	}
	return code
}

// chmod MODE FILE... with an octal mode or clauses such as +x, u+rw, go-w, a=r.
func chmod(ctx context.Context, c *shell.Call) int {
	args := c.Args[1:]
	recursive := false
	for len(args) > 0 && (args[0] == "-R" || args[0] == "--") {
		recursive = recursive || args[0] == "-R"
		args = args[1:]
	}
	if len(args) < 2 {
		c.Errorf("usage: chmod [-R] MODE FILE...")
		return 2
	}
	code := 0
	var apply func(p, name string)
	apply = func(p, name string) {
		info, err := c.FS.Stat(p)
		if err != nil {
			c.Errorf("cannot access '%s': %s", name, errText(err))
			code = 1
			return
		}
		mode, ok := changeMode(info.Mode().Perm(), args[0], info.IsDir())
		if !ok {
			c.Errorf("invalid mode: '%s'", args[0])
			code = 2
			return
		}
		if err := c.FS.Chmod(p, mode); err != nil {
			c.Errorf("changing permissions of '%s': %s", name, errText(err))
			code = 1
		}
		if !recursive || !info.IsDir() {
			return
		}
		if ctx.Err() != nil {
			code = 1
			return
		}
		entries, err := c.FS.ReadDir(p)
		if err != nil {
			c.Errorf("cannot read directory '%s': %s", name, errText(err))
			code = 1
			return
		}
		for _, entry := range entries {
			apply(path.Join(p, entry.Name()), path.Join(name, entry.Name()))
		}
	}
	for _, name := range args[1:] {
		if apply(c.Path(name), name); code == 2 {
			break
		}
	}
	return code
}

// changeMode applies a chmod mode to permission bits.
func changeMode(current fs.FileMode, spec string, isDir bool) (fs.FileMode, bool) {
	if octal, err := strconv.ParseUint(spec, 8, 32); err == nil {
		return fs.FileMode(octal) & fs.ModePerm, octal <= 0o777
	}
	for _, clause := range strings.Split(spec, ",") {
		i := strings.IndexAny(clause, "+-=")
		if i < 0 {
			return 0, false
		}
		who := fs.FileMode(0)
		for _, r := range clause[:i] {
			switch r {
			case 'u':
				who |= 0o700
			case 'g':
				who |= 0o070
			case 'o':
				who |= 0o007
			case 'a':
				who |= 0o777
			default:
				return 0, false
			}
		}
		if who == 0 {
			who = 0o777
		}
		bits := fs.FileMode(0)
		for _, r := range clause[i+1:] {
			switch r {
			case 'r':
				bits |= 0o444
			case 'w':
				bits |= 0o222
			case 'x':
				bits |= 0o111
			case 'X':
				if isDir || current&0o111 != 0 {
					bits |= 0o111
				}
			default:
				return 0, false
			}
		}
		switch clause[i] {
		case '+':
			current |= bits & who
		case '-':
			current &^= bits & who
		case '=':
			current = current&^who | bits&who
		}
	}
	return current, true
}

// destination returns where src lands when copied or moved to dst: inside dst
// when dst is a directory, dst itself otherwise.
func destination(c *shell.Call, src, dst string) string {
	if info, err := c.FS.Stat(dst); err == nil && info.IsDir() {
		return path.Join(dst, path.Base(src))
	}
	return dst
}

// validTarget refuses to copy or move several sources onto one file: each
// would overwrite the one before.
func validTarget(c *shell.Call, sources []string, dst string) bool {
	if len(sources) < 2 {
		return true
	}
	if info, err := c.FS.Stat(dst); err == nil && info.IsDir() {
		return true
	}
	c.Errorf("target '%s' is not a directory", c.Args[len(c.Args)-1])
	return false
}

// copyTree copies src to dst, whose parent directories it creates. It stops
// when ctx ends: a command on WebAssembly is not interrupted otherwise.
func copyTree(ctx context.Context, fsys vfs.FileSystem, src, dst string) error {
	return copyNode(ctx, fsys, src, dst, func(dir string, mode fs.FileMode) error {
		return vfs.MkdirAll(fsys, dir, mode)
	})
}

// copyNode copies src to dst with mkdir creating a directory. Below the
// first level, the parent of dst exists: Mkdir is enough, where MkdirAll
// would look up every directory of the path again at each level.
func copyNode(ctx context.Context, fsys vfs.FileSystem, src, dst string, mkdir func(string, fs.FileMode) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := fsys.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		data, err := vfs.ReadFile(fsys, src)
		if err != nil {
			return err
		}
		return vfs.WriteFile(fsys, dst, data, info.Mode())
	}
	if err := mkdir(dst, info.Mode()); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	entries, err := fsys.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := copyNode(ctx, fsys, path.Join(src, entry.Name()), path.Join(dst, entry.Name()), fsys.Mkdir); err != nil {
			return err
		}
	}
	return nil
}

func cp(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "rRf")
	if err != nil || len(f.rest) < 2 {
		c.Errorf("usage: cp [-r] SOURCE... DEST")
		return 2
	}
	sources, dst := f.rest[:len(f.rest)-1], c.Path(f.rest[len(f.rest)-1])
	if !validTarget(c, sources, dst) {
		return 1
	}
	code := 0
	for _, name := range sources {
		src := c.Path(name)
		info, err := c.FS.Stat(src)
		if err != nil {
			c.Errorf("cannot stat '%s': %s", name, errText(err))
			code = 1
			continue
		}
		if info.IsDir() && !f.has('r') && !f.has('R') {
			c.Errorf("-r not specified; omitting directory '%s'", name)
			code = 1
			continue
		}
		target := destination(c, src, dst)
		if target == src || strings.HasPrefix(target, src+"/") {
			c.Errorf("cannot copy '%s' into itself", name)
			code = 1
			continue
		}
		if err := copyTree(ctx, c.FS, src, target); err != nil {
			c.Errorf("cannot copy '%s': %s", name, errText(err))
			code = 1
		}
	}
	return code
}

func mv(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "f")
	if err != nil || len(f.rest) < 2 {
		c.Errorf("usage: mv SOURCE... DEST")
		return 2
	}
	sources, dst := f.rest[:len(f.rest)-1], c.Path(f.rest[len(f.rest)-1])
	if !validTarget(c, sources, dst) {
		return 1
	}
	code := 0
	for _, name := range sources {
		src := c.Path(name)
		if err := c.FS.Rename(src, destination(c, src, dst)); err != nil {
			c.Errorf("cannot move '%s': %s", name, errText(err))
			code = 1
		}
	}
	return code
}

// find supports: find [PATH...] [-name PATTERN] [-type f|d] [-maxdepth N]
func find(ctx context.Context, c *shell.Call) int {
	var roots []string
	args := c.Args[1:]
	for len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		roots = append(roots, args[0])
		args = args[1:]
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	namePattern, kind, maxDepth := "", "", -1
	for i := 0; i < len(args); i++ {
		if i+1 >= len(args) {
			c.Errorf("missing argument to '%s'", args[i])
			return 1
		}
		value := args[i+1]
		switch args[i] {
		case "-name":
			namePattern = value
		case "-type":
			kind = value
		case "-maxdepth":
			if _, err := fmt.Sscanf(value, "%d", &maxDepth); err != nil {
				c.Errorf("invalid -maxdepth '%s'", value)
				return 1
			}
		default:
			c.Errorf("unsupported predicate '%s'", args[i])
			return 1
		}
		i++
	}
	code := 0
	var walk func(display, p string, depth int)
	walk = func(display, p string, depth int) {
		info, err := c.FS.Stat(p)
		if err != nil {
			c.Errorf("'%s': %s", display, errText(err))
			code = 1
			return
		}
		match := true
		if namePattern != "" {
			match, _ = path.Match(namePattern, path.Base(p))
		}
		if kind == "f" && info.IsDir() || kind == "d" && !info.IsDir() {
			match = false
		}
		if match {
			fmt.Fprintln(c.Stdout, display)
		}
		if !info.IsDir() || maxDepth >= 0 && depth >= maxDepth {
			return
		}
		if ctx.Err() != nil {
			code = 1
			return
		}
		entries, _ := c.FS.ReadDir(p)
		for _, entry := range entries {
			// Not path.Join: find prints "./a", which Join would shorten to "a".
			walk(strings.TrimSuffix(display, "/")+"/"+entry.Name(), path.Join(p, entry.Name()), depth+1)
		}
	}
	for _, root := range roots {
		walk(root, c.Path(root), 0)
	}
	return code
}

func basename(ctx context.Context, c *shell.Call) int {
	if len(c.Args) < 2 {
		c.Errorf("missing operand")
		return 1
	}
	name := path.Base(c.Args[1])
	if c.Args[1] == "" {
		name = ""
	}
	if len(c.Args) > 2 && name != c.Args[2] {
		name = strings.TrimSuffix(name, c.Args[2])
	}
	fmt.Fprintln(c.Stdout, name)
	return 0
}

func dirname(ctx context.Context, c *shell.Call) int {
	if len(c.Args) < 2 {
		c.Errorf("missing operand")
		return 1
	}
	// path.Dir takes "a/b/" for a directory holding nothing named: dirname
	// drops the trailing slashes first.
	name := strings.TrimRight(c.Args[1], "/")
	if name == "" && c.Args[1] != "" {
		name = "/"
	}
	fmt.Fprintln(c.Stdout, path.Dir(name))
	return 0
}
