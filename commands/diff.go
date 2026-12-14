package commands

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bornholm/hardness/shell"
)

// Output formats of diff.
const (
	diffNormal = iota
	diffUnified
	diffContext
)

// White space handling of diff, from the weakest: -Z, -b, -w.
const (
	spaceExact = iota
	spaceTrailing
	spaceChange
	spaceAll
)

// binaryPrefix is how much of a file diff looks at for a NUL byte, as GNU
// diff does with the first block it reads.
const binaryPrefix = 4096

// diffOptions holds the parsed command line of diff.
type diffOptions struct {
	format      int
	context     int
	brief       bool
	identical   bool
	recursive   bool
	newFile     bool
	ignoreCase  bool
	ignoreBlank bool
	space       int
	text        bool
	minimal     bool
	labels      []string
	// switches are the options as given, for the "diff -r a/x b/x" lines.
	switches []string
}

// diffLongOptions lists every long option of GNU diff, so that an
// abbreviation resolves, or is ambiguous, as it is there. The value says
// whether the option takes an argument: 0 none, 1 required, 2 optional.
var diffLongOptions = map[string]int{
	"normal": 0, "brief": 0, "report-identical-files": 0, "context": 2, "unified": 2,
	"ed": 0, "rcs": 0, "side-by-side": 0, "width": 1, "left-column": 0,
	"suppress-common-lines": 0, "show-c-function": 0, "show-function-line": 1,
	"label": 1, "expand-tabs": 0, "initial-tab": 0, "tabsize": 1,
	"suppress-blank-empty": 0, "paginate": 0, "new-file": 0,
	"unidirectional-new-file": 0, "ignore-case": 0, "ignore-file-name-case": 0,
	"no-ignore-file-name-case": 0, "ignore-tab-expansion": 0,
	"ignore-trailing-space": 0, "ignore-space-change": 0, "ignore-all-space": 0,
	"ignore-blank-lines": 0, "ignore-matching-lines": 1, "text": 0,
	"strip-trailing-cr": 0, "ifdef": 1, "old-group-format": 1, "new-group-format": 1,
	"unchanged-group-format": 1, "changed-group-format": 1, "old-line-format": 1,
	"new-line-format": 1, "unchanged-line-format": 1, "line-format": 1,
	"minimal": 0, "horizon-lines": 1, "speed-large-files": 0, "recursive": 0,
	"no-dereference": 0, "starting-file": 1, "exclude": 1, "exclude-from": 1,
	"from-file": 1, "to-file": 1, "color": 2, "palette": 1, "help": 0,
	"version": 0, "binary": 0,
}

// diffShortFor maps the supported long options without argument to their
// short form.
var diffShortFor = map[string]byte{
	"brief": 'q', "report-identical-files": 's', "new-file": 'N', "ignore-case": 'i',
	"ignore-trailing-space": 'Z', "ignore-space-change": 'b', "ignore-all-space": 'w',
	"ignore-blank-lines": 'B', "text": 'a', "minimal": 'd', "recursive": 'r',
}

// diffUsageError reports a bad command line as GNU diff does.
func diffUsageError(c *shell.Call, format string, args ...any) int {
	c.Errorf(format, args...)
	c.Errorf("Try 'diff --help' for more information.")
	return 2
}

// parseDiffArgs reads the options of diff, which may come after the file
// names, as getopt_long permutes them.
func parseDiffArgs(c *shell.Call) (*diffOptions, []string, int) {
	o := &diffOptions{context: -1}
	style := -1
	setStyle := func(s int) bool {
		if style >= 0 && style != s {
			return false
		}
		style = s
		return true
	}
	setContext := func(value string) bool {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return false
		}
		o.context = max(o.context, n)
		return true
	}
	var names []string
	args := c.Args[1:]
	conflict := func() (*diffOptions, []string, int) {
		return nil, nil, diffUsageError(c, "conflicting output style options")
	}
	badContext := func(v string) (*diffOptions, []string, int) {
		return nil, nil, diffUsageError(c, "invalid context length '%s'", v)
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			o.switches = append(o.switches, arg)
			names = append(names, args[i+1:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			names = append(names, arg)
			continue
		}
		o.switches = append(o.switches, arg)
		if strings.HasPrefix(arg, "--") {
			name, value, hasValue := strings.Cut(arg[2:], "=")
			full, ok := diffLongOptions[name]
			resolved := name
			if !ok {
				var matches []string
				for long := range diffLongOptions {
					if strings.HasPrefix(long, name) {
						matches = append(matches, long)
					}
				}
				switch len(matches) {
				case 0:
					return nil, nil, diffUsageError(c, "unrecognized option '%s'", arg)
				case 1:
					resolved = matches[0]
					full = diffLongOptions[resolved]
				default:
					sort.Strings(matches)
					return nil, nil, diffUsageError(c, "option '--%s' is ambiguous; possibilities: '--%s'", name, strings.Join(matches, "' '--"))
				}
			}
			switch {
			case full == 0 && hasValue:
				return nil, nil, diffUsageError(c, "option '--%s' doesn't allow an argument", resolved)
			case full == 1 && !hasValue:
				if i+1 >= len(args) {
					return nil, nil, diffUsageError(c, "option '--%s' requires an argument", resolved)
				}
				i++
				value = args[i]
				o.switches = append(o.switches, value)
			}
			switch resolved {
			case "normal":
				if !setStyle(diffNormal) {
					return conflict()
				}
			case "unified", "context":
				s := diffUnified
				if resolved == "context" {
					s = diffContext
				}
				if !setStyle(s) {
					return conflict()
				}
				if !hasValue {
					value = "3"
				}
				if !setContext(value) {
					return badContext(value)
				}
			case "label":
				o.labels = append(o.labels, value)
			default:
				short, ok := diffShortFor[resolved]
				if !ok {
					return nil, nil, diffUsageError(c, "option '--%s' is not supported", resolved)
				}
				o.setFlag(short)
			}
			continue
		}
		for j := 1; j < len(arg); j++ {
			ch := arg[j]
			switch ch {
			case 'q', 's', 'N', 'i', 'Z', 'b', 'w', 'B', 'a', 'd', 'r':
				o.setFlag(ch)
			case 'u', 'c':
				s := diffUnified
				if ch == 'c' {
					s = diffContext
				}
				if !setStyle(s) {
					return conflict()
				}
				o.context = max(o.context, 3)
			case 'U', 'C', 'L':
				value := arg[j+1:]
				if value == "" {
					if i+1 >= len(args) {
						return nil, nil, diffUsageError(c, "option requires an argument -- '%c'", ch)
					}
					i++
					value = args[i]
					o.switches = append(o.switches, value)
				}
				switch ch {
				case 'L':
					o.labels = append(o.labels, value)
				default:
					s := diffUnified
					if ch == 'C' {
						s = diffContext
					}
					if !setStyle(s) {
						return conflict()
					}
					if !setContext(value) {
						return badContext(value)
					}
				}
				j = len(arg)
			default:
				return nil, nil, diffUsageError(c, "invalid option -- '%c'", ch)
			}
		}
	}
	if style >= 0 {
		o.format = style
	}
	if o.format == diffNormal {
		o.context = 0
	}
	switch {
	case len(names) == 0:
		return nil, nil, diffUsageError(c, "missing operand after 'diff'")
	case len(names) == 1:
		return nil, nil, diffUsageError(c, "missing operand after '%s'", names[0])
	case len(names) > 2:
		return nil, nil, diffUsageError(c, "extra operand '%s'", names[2])
	case len(o.labels) > 2:
		return nil, nil, diffUsageError(c, "too many file label options")
	}
	return o, names, 0
}

func (o *diffOptions) setFlag(ch byte) {
	switch ch {
	case 'q':
		o.brief = true
	case 's':
		o.identical = true
	case 'N':
		o.newFile = true
	case 'i':
		o.ignoreCase = true
	case 'Z':
		o.space = max(o.space, spaceTrailing)
	case 'b':
		o.space = max(o.space, spaceChange)
	case 'w':
		o.space = spaceAll
	case 'B':
		o.ignoreBlank = true
	case 'a':
		o.text = true
	case 'd':
		o.minimal = true
	case 'r':
		o.recursive = true
	}
}

// diff compares two files, or two directories, as GNU diff does.
func (o Options) diff(ctx context.Context, c *shell.Call) int {
	opts, names, code := parseDiffArgs(c)
	if code != 0 {
		return code
	}
	d := &differ{ctx: ctx, c: c, o: opts, out: bufio.NewWriterSize(c.Stdout, 32<<10), max: o.MaxSortBytes}
	code = d.top(names[0], names[1])
	if d.writeErr == nil {
		d.writeErr = d.out.Flush()
	}
	if d.writeErr != nil {
		if !errors.Is(d.writeErr, io.ErrClosedPipe) {
			c.Errorf("%s", errText(d.writeErr))
		}
		return 2
	}
	return code
}

// differ runs one diff command.
type differ struct {
	ctx      context.Context
	c        *shell.Call
	o        *diffOptions
	out      *bufio.Writer
	writeErr error
	max      int
	// stdin holds standard input once read, since it can be read once.
	stdin     *string
	stdinTime time.Time
}

// diffSide is one of the two operands.
type diffSide struct {
	name   string // as shown
	stdin  bool
	absent bool // missing, and taken as empty under -N
	info   fs.FileInfo
}

func (d *differ) printf(format string, args ...any) {
	if d.writeErr == nil {
		_, d.writeErr = fmt.Fprintf(d.out, format, args...)
	}
}

func (d *differ) write(s string) {
	if d.writeErr == nil {
		_, d.writeErr = d.out.WriteString(s)
	}
}

// stat describes an operand: nil info and nil error for standard input.
func (d *differ) stat(name string) (fs.FileInfo, error) {
	return d.c.FS.Stat(d.c.Path(name))
}

// joinName appends a name to a directory as GNU diff shows it.
func joinName(dir, name string) string {
	if strings.HasSuffix(dir, "/") {
		return dir + name
	}
	return dir + "/" + name
}

// top compares the two operands of the command line.
func (d *differ) top(n0, n1 string) int {
	sides := [2]diffSide{{name: n0, stdin: n0 == "-"}, {name: n1, stdin: n1 == "-"}}
	var errs [2]error
	for i := range sides {
		if sides[i].stdin {
			continue
		}
		sides[i].info, errs[i] = d.stat(sides[i].name)
	}
	// A missing file is empty under -N, if the other one exists.
	for i := range sides {
		if errs[i] != nil && errors.Is(errs[i], fs.ErrNotExist) && d.o.newFile && errs[1-i] == nil {
			sides[i].absent, errs[i] = true, nil
		}
	}
	code := 0
	for i := range sides {
		if errs[i] != nil {
			d.c.Errorf("%s: %s", sides[i].name, errText(errs[i]))
			code = 2
		}
	}
	if code != 0 {
		return code
	}
	isDir := func(s diffSide) bool { return s.info != nil && s.info.IsDir() }
	switch {
	case isDir(sides[0]) && isDir(sides[1]):
		return d.dirs(sides[0], sides[1])
	case isDir(sides[0]) || isDir(sides[1]):
		dir, file := 0, 1
		if isDir(sides[1]) {
			dir, file = 1, 0
		}
		if sides[file].stdin {
			d.c.Errorf("cannot compare '-' to a directory")
			return 2
		}
		if sides[file].absent {
			// GNU compares the directory with the missing name, and
			// finds no file there either.
			d.c.Errorf("%s: %s", sides[file].name, errText(fs.ErrNotExist))
			return 2
		}
		name := joinName(sides[dir].name, path.Base(sides[file].name))
		info, err := d.stat(name)
		if err != nil {
			d.c.Errorf("%s: %s", name, errText(err))
			return 2
		}
		sides[dir] = diffSide{name: name, info: info}
		if info.IsDir() {
			return d.mismatch(sides[0], sides[1])
		}
	}
	return d.files(sides[0], sides[1], false)
}

// fileType names a kind of file as GNU diff does.
func fileType(s diffSide) string {
	switch {
	case s.info.IsDir():
		return "directory"
	case s.info.Size() == 0:
		return "regular empty file"
	}
	return "regular file"
}

// mismatch reports a directory compared with a file.
func (d *differ) mismatch(s0, s1 diffSide) int {
	d.printf("File %s is a %s while file %s is a %s\n", s0.name, fileType(s0), s1.name, fileType(s1))
	return 1
}

// dirs compares two directories, one of which may be absent under -N.
func (d *differ) dirs(s0, s1 diffSide) int {
	var lists [2][]fs.DirEntry
	for i, s := range []diffSide{s0, s1} {
		if s.absent {
			continue
		}
		entries, err := d.c.FS.ReadDir(d.c.Path(s.name))
		if err != nil {
			d.c.Errorf("%s: %s", s.name, errText(err))
			return 2
		}
		lists[i] = entries
	}
	code := 0
	i, j := 0, 0
	for i < len(lists[0]) || j < len(lists[1]) {
		if d.ctx.Err() != nil {
			d.c.Errorf("%s", d.ctx.Err())
			return 2
		}
		if d.writeErr != nil {
			return 2
		}
		var name string
		in0, in1 := false, false
		switch {
		case j >= len(lists[1]) || (i < len(lists[0]) && lists[0][i].Name() < lists[1][j].Name()):
			name, in0 = lists[0][i].Name(), true
			i++
		case i >= len(lists[0]) || lists[1][j].Name() < lists[0][i].Name():
			name, in1 = lists[1][j].Name(), true
			j++
		default:
			name, in0, in1 = lists[0][i].Name(), true, true
			i++
			j++
		}
		sides := [2]diffSide{{name: joinName(s0.name, name)}, {name: joinName(s1.name, name)}}
		present := [2]bool{in0, in1}
		failed := false
		for k := range sides {
			if !present[k] {
				continue
			}
			info, err := d.stat(sides[k].name)
			if err != nil {
				d.c.Errorf("%s: %s", sides[k].name, errText(err))
				failed = true
				continue
			}
			sides[k].info = info
		}
		if failed {
			code = 2
			continue
		}
		var r int
		switch {
		case !in0 || !in1:
			k := 0
			if !in0 {
				k = 1
			}
			if !d.o.newFile {
				dir := s0.name
				if k == 1 {
					dir = s1.name
				}
				d.printf("Only in %s: %s\n", dir, name)
				r = 1
				break
			}
			sides[1-k].absent = true
			if sides[k].info.IsDir() {
				if d.o.recursive {
					r = d.dirs(sides[0], sides[1])
				} else {
					d.printf("Only in %s: %s\n", []string{s0.name, s1.name}[k], name)
					r = 1
				}
			} else {
				r = d.files(sides[0], sides[1], true)
			}
		case sides[0].info.IsDir() && sides[1].info.IsDir():
			if d.o.recursive {
				r = d.dirs(sides[0], sides[1])
			} else {
				d.printf("Common subdirectories: %s and %s\n", sides[0].name, sides[1].name)
			}
		case sides[0].info.IsDir() || sides[1].info.IsDir():
			r = d.mismatch(sides[0], sides[1])
		default:
			r = d.files(sides[0], sides[1], true)
		}
		code = max(code, r)
	}
	return code
}

// diffText is one file read in memory, split in lines.
type diffText struct {
	data  string
	lines []string // without their "\n"
	noEOL bool     // the last line has no "\n"
	mtime time.Time
}

// read loads one operand within the memory left in budget.
func (d *differ) read(s diffSide, budget *int) (*diffText, error) {
	t := &diffText{}
	switch {
	case s.absent:
		t.mtime = time.Unix(0, 0)
		return t, nil
	case s.stdin:
		if d.stdin == nil {
			data, err := readAtMost(d.c.Stdin, *budget)
			if err != nil {
				return nil, err
			}
			d.stdin = &data
			d.stdinTime = time.Now()
		}
		t.data, t.mtime = *d.stdin, d.stdinTime
	default:
		f, err := d.c.FS.OpenFile(d.c.Path(s.name), os.O_RDONLY, 0)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }() // read only: nothing to lose
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		t.mtime = info.ModTime()
		if t.data, err = readAtMost(f, *budget); err != nil {
			return nil, err
		}
	}
	*budget -= len(t.data)
	return t, nil
}

// readAtMost reads r whole, or fails past max bytes.
func readAtMost(r io.Reader, max int) (string, error) {
	if r == nil {
		return "", nil
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(r, int64(max)+1))
	if err != nil {
		return "", err
	}
	if n > int64(max) {
		return "", errTooLarge(max)
	}
	return buf.String(), nil
}

// split cuts the text in lines, each costing lineOverhead of the budget.
func (t *diffText) split(budget *int, maxBytes int) error {
	data := t.data
	for len(data) > 0 {
		if *budget -= lineOverhead; *budget < 0 {
			return errTooLarge(maxBytes)
		}
		i := strings.IndexByte(data, '\n')
		if i < 0 {
			t.lines = append(t.lines, data)
			t.noEOL = true
			break
		}
		t.lines = append(t.lines, data[:i])
		data = data[i+1:]
	}
	return nil
}

func isBinary(data string) bool {
	return strings.IndexByte(data[:min(len(data), binaryPrefix)], 0) >= 0
}

// shownName is the name of a file in headers: its label if one was given.
func (d *differ) shownName(s diffSide, i int) string {
	if i < len(d.o.labels) {
		return d.o.labels[i]
	}
	return s.name
}

// files compares two files. inDir tells that they were found in
// directories, which prints a "diff a/x b/x" line before their differences.
func (d *differ) files(s0, s1 diffSide, inDir bool) int {
	if s0.stdin && s1.stdin {
		// The same input on both sides.
		if d.o.identical {
			d.printf("Files %s and %s are identical\n", s0.name, s1.name)
		}
		return 0
	}
	budget := d.max
	var texts [2]*diffText
	for i, s := range []diffSide{s0, s1} {
		t, err := d.read(s, &budget)
		if err != nil {
			d.c.Errorf("%s: %s", s.name, errText(err))
			return 2
		}
		texts[i] = t
	}
	n0, n1 := d.shownName(s0, 0), d.shownName(s1, 1)
	binary := !d.o.text && (isBinary(texts[0].data) || isBinary(texts[1].data))
	if binary || (d.o.brief && d.o.space == spaceExact && !d.o.ignoreCase && !d.o.ignoreBlank) {
		if texts[0].data == texts[1].data {
			if d.o.identical {
				d.printf("Files %s and %s are identical\n", n0, n1)
			}
			return 0
		}
		if binary && !d.o.brief {
			d.printf("Binary files %s and %s differ\n", n0, n1)
		} else {
			d.printf("Files %s and %s differ\n", n0, n1)
		}
		return 1
	}
	for _, t := range texts {
		if err := t.split(&budget, d.max); err != nil {
			d.c.Errorf("%s", errText(err))
			return 2
		}
	}
	if len(texts[0].lines)+len(texts[1].lines) > math.MaxInt32/2 {
		// The search numbers lines with 32 bits.
		d.c.Errorf("%s", errTooLarge(d.max))
		return 2
	}
	a, b, nclasses, err := d.intern(texts, &budget)
	if err != nil {
		d.c.Errorf("%s", errText(err))
		return 2
	}
	horizon := 0
	if d.o.format != diffNormal {
		horizon = d.o.context
	}
	same := func(i, j int) bool {
		t0, t1 := texts[0], texts[1]
		return t0.lines[i] == t1.lines[j] &&
			(t0.noEOL && i == len(t0.lines)-1) == (t1.noEOL && j == len(t1.lines)-1)
	}
	res, err := diffLines(d.ctx, a, b, nclasses, horizon, d.o.minimal, same)
	if err != nil {
		d.c.Errorf("comparing %s and %s took too long", s0.name, s1.name)
		return 2
	}
	changes := res.changes()
	if d.o.ignoreBlank {
		for i := range changes {
			changes[i].ignore = d.blankChange(texts, changes[i])
		}
	}
	hunks := groupHunks(changes, d.o.context)
	if len(hunks) == 0 {
		if d.o.identical {
			d.printf("Files %s and %s are identical\n", n0, n1)
		}
		return 0
	}
	if d.o.brief {
		d.printf("Files %s and %s differ\n", n0, n1)
		return 1
	}
	if inDir {
		d.printf("diff%s %s %s\n", switchString(d.o.switches), quoteName(n0), quoteName(n1))
	}
	p := &diffPrinter{d: d, texts: texts, context: d.o.context}
	switch d.o.format {
	case diffNormal:
		for _, h := range hunks {
			p.normal(h)
		}
	case diffUnified:
		p.header(s0, s1, texts, "---", "+++", unifiedTime)
		for _, h := range hunks {
			p.unified(h)
		}
	case diffContext:
		p.header(s0, s1, texts, "***", "---", contextTime)
		for _, h := range hunks {
			p.contextHunk(h)
		}
	}
	return 1
}

// intern gives each line the number of its class: lines equal under the
// options share one.
func (d *differ) intern(texts [2]*diffText, budget *int) (a, b []int32, nclasses int, err error) {
	o := d.o
	classes := map[string]int32{}
	// An incomplete last line only equals the other incomplete last line,
	// unless white space at the end of lines is ignored.
	incomplete := map[string]int32{}
	var buf []byte
	var out [2][]int32
	for f, t := range texts {
		out[f] = make([]int32, len(t.lines))
		for i, line := range t.lines {
			key := line
			if o.ignoreCase || o.space != spaceExact {
				buf = normalizeLine(buf[:0], line, o.space, o.ignoreCase)
				key = string(buf)
			}
			m := classes
			if t.noEOL && i == len(t.lines)-1 && o.space < spaceTrailing {
				m = incomplete
			}
			id, ok := m[key]
			if !ok {
				if o.ignoreCase || o.space != spaceExact {
					// The key is a copy.
					if *budget -= len(key); *budget < 0 {
						return nil, nil, 0, errTooLarge(d.max)
					}
				}
				id = int32(nclasses)
				nclasses++
				m[key] = id
			}
			out[f][i] = id
		}
	}
	return out[0], out[1], nclasses, nil
}

func isCSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\v' || b == '\f' || b == '\r'
}

// normalizeLine appends to buf the line as the options compare it.
func normalizeLine(buf []byte, line string, space int, fold bool) []byte {
	for i := 0; i < len(line); i++ {
		b := line[i]
		if isCSpace(b) && space != spaceExact {
			j := i
			for j < len(line) && isCSpace(line[j]) {
				j++
			}
			atEnd := j == len(line)
			switch {
			case space == spaceAll, atEnd:
			case space == spaceChange:
				buf = append(buf, ' ')
			default:
				buf = append(buf, line[i:j]...)
			}
			i = j - 1
			continue
		}
		if fold && 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		buf = append(buf, b)
	}
	return buf
}

// blankChange tells whether every line of a change is blank, so that -B
// ignores it.
func (d *differ) blankChange(texts [2]*diffText, ch diffChange) bool {
	var buf []byte
	check := func(lines []string) bool {
		for _, line := range lines {
			if buf = normalizeLine(buf[:0], line, d.o.space, false); len(buf) > 0 {
				return false
			}
		}
		return true
	}
	return check(texts[0].lines[ch.line0:ch.line0+ch.deleted]) &&
		check(texts[1].lines[ch.line1:ch.line1+ch.inserted])
}

// groupHunks gathers the changes close enough to print together: GNU merges
// two changes when fewer than 2*context+1 lines separate them, or fewer
// than context when the second one is ignored. Hunks of ignored changes
// only are dropped.
func groupHunks(changes []diffChange, context int) [][]diffChange {
	var hunks [][]diffChange
	for i := 0; i < len(changes); {
		j := i
		for j+1 < len(changes) {
			prev, next := changes[j], changes[j+1]
			thresh := 2*context + 1
			if next.ignore {
				thresh = context
			}
			if next.line0-(prev.line0+prev.deleted) >= thresh {
				break
			}
			j++
		}
		h := changes[i : j+1]
		keep := false
		for _, ch := range h {
			keep = keep || !ch.ignore
		}
		if keep {
			hunks = append(hunks, h)
		}
		i = j + 1
	}
	return hunks
}

// switchString shows the options as given, quoted for the shell when
// needed, for the "diff -r a/x b/x" lines.
func switchString(switches []string) string {
	var sb strings.Builder
	for _, s := range switches {
		sb.WriteByte(' ')
		sb.WriteString(shellQuote(s))
	}
	return sb.String()
}

func shellQuote(s string) string {
	safe := s != ""
	for i := 0; i < len(s) && safe; i++ {
		b := s[i]
		safe = 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9' || strings.IndexByte("%+,-./:@^_", b) >= 0
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// quoteName quotes a file name of a "diff a/x b/x" line as GNU does: in
// double quotes, with C escapes, when it holds a space or a special byte.
func quoteName(s string) string {
	needs := false
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= ' ' || b == '"' || b == '\\' || b == '$' || b == '`' || b == '\'' || b >= 0x7f {
			needs = true
			break
		}
	}
	if !needs {
		return s
	}
	var sb strings.Builder
	sb.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch b := s[i]; b {
		case '"', '\\':
			sb.WriteByte('\\')
			sb.WriteByte(b)
		case '\n':
			sb.WriteString(`\n`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			if b < ' ' || b == 0x7f {
				fmt.Fprintf(&sb, "\\%03o", b)
			} else {
				sb.WriteByte(b)
			}
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

func unifiedTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000000 -0700")
}

func contextTime(t time.Time) string {
	return t.UTC().Format("Mon Jan _2 15:04:05 2006")
}

// diffPrinter prints hunks in the three formats.
type diffPrinter struct {
	d       *differ
	texts   [2]*diffText
	context int
}

// line prints one line of a file with its prefix, and the note GNU adds
// after a last line without newline.
func (p *diffPrinter) line(prefix string, f, i int) {
	t := p.texts[f]
	p.d.write(prefix)
	p.d.write(t.lines[i])
	p.d.write("\n")
	if t.noEOL && i == len(t.lines)-1 {
		p.d.write("\\ No newline at end of file\n")
	}
}

func (p *diffPrinter) header(s0, s1 diffSide, texts [2]*diffText, mark0, mark1 string, format func(time.Time) string) {
	times := [2]time.Time{texts[0].mtime, texts[1].mtime}
	if s0.absent {
		// GNU 3.12 shows the epoch for both files when the first is
		// missing under -N.
		times[1] = times[0]
	}
	for i, s := range []diffSide{s0, s1} {
		mark := mark0
		if i == 1 {
			mark = mark1
		}
		if i < len(p.d.o.labels) {
			p.d.printf("%s %s\n", mark, p.d.o.labels[i])
		} else {
			p.d.printf("%s %s\t%s\n", mark, s.name, format(times[i]))
		}
	}
}

// rangeOf prints a range of lines of the normal format: "3", or "3,5".
func rangeOf(start, count int) string {
	if count <= 1 {
		return strconv.Itoa(start + 1)
	}
	return strconv.Itoa(start+1) + "," + strconv.Itoa(start+count)
}

func (p *diffPrinter) normal(h []diffChange) {
	for _, ch := range h {
		switch {
		case ch.inserted == 0:
			p.d.printf("%sd%d\n", rangeOf(ch.line0, ch.deleted), ch.line1)
		case ch.deleted == 0:
			p.d.printf("%da%s\n", ch.line0, rangeOf(ch.line1, ch.inserted))
		default:
			p.d.printf("%sc%s\n", rangeOf(ch.line0, ch.deleted), rangeOf(ch.line1, ch.inserted))
		}
		for i := ch.line0; i < ch.line0+ch.deleted; i++ {
			p.line("< ", 0, i)
		}
		if ch.deleted > 0 && ch.inserted > 0 {
			p.d.write("---\n")
		}
		for i := ch.line1; i < ch.line1+ch.inserted; i++ {
			p.line("> ", 1, i)
		}
	}
}

// bounds gives the lines a hunk shows, with its context: [first, last) in
// each file.
func (p *diffPrinter) bounds(h []diffChange) (first0, last0, first1, last1 int) {
	lo, hi := h[0], h[len(h)-1]
	first0 = max(lo.line0-p.context, 0)
	first1 = max(lo.line1-p.context, 0)
	last0 = min(hi.line0+hi.deleted+p.context, len(p.texts[0].lines))
	last1 = min(hi.line1+hi.inserted+p.context, len(p.texts[1].lines))
	return
}

// unifiedRange prints a range of a unified hunk header: "3", "3,4", or
// "2,0" for no line after line 2.
func unifiedRange(first, last int) string {
	switch last - first {
	case 0:
		return strconv.Itoa(first) + ",0"
	case 1:
		return strconv.Itoa(first + 1)
	}
	return strconv.Itoa(first+1) + "," + strconv.Itoa(last-first)
}

func (p *diffPrinter) unified(h []diffChange) {
	first0, last0, first1, last1 := p.bounds(h)
	p.d.printf("@@ -%s +%s @@\n", unifiedRange(first0, last0), unifiedRange(first1, last1))
	i := first0
	for _, ch := range h {
		for ; i < ch.line0; i++ {
			p.line(" ", 0, i)
		}
		for k := 0; k < ch.deleted; k++ {
			p.line("-", 0, ch.line0+k)
		}
		for k := 0; k < ch.inserted; k++ {
			p.line("+", 1, ch.line1+k)
		}
		i = ch.line0 + ch.deleted
	}
	for ; i < last0; i++ {
		p.line(" ", 0, i)
	}
}

// contextRange prints a range of a context hunk header: "3", "3,5", or "2"
// for no line after line 2.
func contextRange(first, last int) string {
	switch last - first {
	case 0:
		return strconv.Itoa(first)
	case 1:
		return strconv.Itoa(first + 1)
	}
	return strconv.Itoa(first+1) + "," + strconv.Itoa(last)
}

func (p *diffPrinter) contextHunk(h []diffChange) {
	first0, last0, first1, last1 := p.bounds(h)
	deletes, inserts := false, false
	for _, ch := range h {
		deletes = deletes || ch.deleted > 0
		inserts = inserts || ch.inserted > 0
	}
	p.d.write("***************\n")
	p.d.printf("*** %s ****\n", contextRange(first0, last0))
	section := func(f, first, last int, mark func(ch diffChange) string) {
		i := first
		for _, ch := range h {
			start, count := ch.line0, ch.deleted
			if f == 1 {
				start, count = ch.line1, ch.inserted
			}
			for ; i < start; i++ {
				p.line("  ", f, i)
			}
			for k := 0; k < count; k++ {
				p.line(mark(ch), f, start+k)
			}
			i = start + count
		}
		for ; i < last; i++ {
			p.line("  ", f, i)
		}
	}
	if deletes {
		section(0, first0, last0, func(ch diffChange) string {
			if ch.inserted > 0 {
				return "! "
			}
			return "- "
		})
	}
	p.d.printf("--- %s ----\n", contextRange(first1, last1))
	if inserts {
		section(1, first1, last1, func(ch diffChange) string {
			if ch.deleted > 0 {
				return "! "
			}
			return "+ "
		})
	}
}
