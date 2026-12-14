package commands

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// rev reverses the characters of each line.
func rev(ctx context.Context, c *shell.Call) int {
	return eachInput(c, c.Args[1:], func(name string, r io.Reader) error {
		return eachRawLine(r, func(line, end string) error {
			runes := []rune(line)
			for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
				runes[i], runes[j] = runes[j], runes[i]
			}
			_, err := io.WriteString(c.Stdout, string(runes)+end)
			return err
		})
	})
}

// nl numbers lines.
func nl(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "b:n:w:s:v:i:")
	if err != nil {
		c.Errorf("%s", err)
		return 1
	}
	style, format, sep := "t", "rn", "\t"
	width, start, incr := 6, 1, 1
	if v, ok := f.values['b']; ok {
		if v != "a" && v != "t" && v != "n" {
			c.Errorf("invalid body numbering style: '%s'", v)
			return 1
		}
		style = v
	}
	if v, ok := f.values['n']; ok {
		if v != "ln" && v != "rn" && v != "rz" {
			c.Errorf("invalid line numbering format: '%s'", v)
			return 1
		}
		format = v
	}
	if v, ok := f.values['s']; ok {
		sep = v
	}
	for flag, dst := range map[byte]*int{'w': &width, 'v': &start, 'i': &incr} {
		v, ok := f.values[flag]
		if !ok {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || (flag == 'w' && (n < 1 || n > 1<<10)) {
			c.Errorf("invalid argument: '%s'", v)
			return 1
		}
		*dst = n
	}
	number := start
	return eachInput(c, f.rest, func(name string, r io.Reader) error {
		return eachRawLine(r, func(line, end string) error {
			numbered := style == "a" || (style == "t" && line != "")
			var out string
			if !numbered {
				out = strings.Repeat(" ", width+len(sep)) + line + end
				if line == "" {
					out = strings.Repeat(" ", width+utf8.RuneCountInString(sep)) + end
				}
			} else {
				n := strconv.Itoa(number)
				switch format {
				case "ln":
					n = fmt.Sprintf("%-*s", width, n)
				case "rz":
					n = zeroPad(number, width)
				default:
					n = fmt.Sprintf("%*s", width, n)
				}
				out = n + sep + line + end
				number += incr
			}
			_, err := io.WriteString(c.Stdout, out)
			return err
		})
	})
}

func zeroPad(n, width int) string {
	if n < 0 {
		s := strconv.Itoa(-n)
		if len(s) < width-1 {
			s = strings.Repeat("0", width-1-len(s)) + s
		}
		return "-" + s
	}
	s := strconv.Itoa(n)
	if len(s) < width {
		s = strings.Repeat("0", width-len(s)) + s
	}
	return s
}

// paste joins the lines of files side by side.
func paste(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "d:s")
	if err != nil {
		c.Errorf("%s", err)
		return 1
	}
	delims := []string{"\t"}
	if v, ok := f.values['d']; ok {
		delims = pasteDelims(v)
	}
	names := f.rest
	if len(names) == 0 {
		names = []string{"-"}
	}
	var stdin *bufio.Reader
	readers := make([]*bufio.Reader, len(names))
	for i, name := range names {
		if name == "-" {
			if stdin == nil {
				stdin = bufio.NewReader(c.Stdin)
			}
			readers[i] = stdin
			continue
		}
		file, err := c.FS.OpenFile(c.Path(name), 0, 0)
		if err != nil {
			c.Errorf("%s: %s", name, errText(err))
			return 1
		}
		defer func() { _ = file.Close() }() // read only
		readers[i] = bufio.NewReader(file)
	}
	w := bufio.NewWriter(c.Stdout)
	defer func() { _ = w.Flush() }()
	readLine := func(r *bufio.Reader) (string, bool, error) {
		var b strings.Builder
		for {
			chunk, err := r.ReadSlice('\n')
			if b.Len()+len(chunk) > MaxLineBytes {
				return "", false, fmt.Errorf("a line is longer than %d MiB", MaxLineBytes>>20)
			}
			b.Write(chunk)
			if err == bufio.ErrBufferFull {
				continue
			}
			line := strings.TrimSuffix(b.String(), "\n")
			if err == io.EOF {
				return line, b.Len() > 0, nil
			}
			return line, true, err
		}
	}
	if f.has('s') {
		for _, r := range readers {
			first := true
			n := 0
			for {
				if err := ctx.Err(); err != nil {
					return 1
				}
				line, ok, err := readLine(r)
				if err != nil {
					c.Errorf("%s", err)
					return 1
				}
				if !ok {
					break
				}
				if !first {
					_, _ = w.WriteString(delims[(n-1)%len(delims)])
				}
				_, _ = w.WriteString(line)
				first = false
				n++
			}
			_ = w.WriteByte('\n')
		}
		return 0
	}
	done := make([]bool, len(readers))
	for {
		if err := ctx.Err(); err != nil {
			return 1
		}
		var out strings.Builder
		any := false
		for i, r := range readers {
			if i > 0 {
				out.WriteString(delims[(i-1)%len(delims)])
			}
			if done[i] {
				continue
			}
			line, ok, err := readLine(r)
			if err != nil {
				c.Errorf("%s", err)
				return 1
			}
			if !ok {
				done[i] = true
				continue
			}
			any = true
			out.WriteString(line)
		}
		if !any {
			return 0
		}
		out.WriteByte('\n')
		if _, err := w.WriteString(out.String()); err != nil {
			return 1
		}
	}
}

// pasteDelims reads the list of -d: each character in turn, with \n, \t, \\
// and \0, the empty delimiter.
func pasteDelims(v string) []string {
	var out []string
	for i := 0; i < len(v); i++ {
		if v[i] != '\\' || i+1 == len(v) {
			_, size := utf8.DecodeRuneInString(v[i:])
			out = append(out, v[i:i+size])
			i += size - 1
			continue
		}
		i++
		switch v[i] {
		case 'n':
			out = append(out, "\n")
		case 't':
			out = append(out, "\t")
		case '0':
			out = append(out, "")
		default:
			out = append(out, string(v[i]))
		}
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

// comm compares two sorted files line by line.
func comm(ctx context.Context, c *shell.Call) int {
	args := c.Args[1:]
	hide := map[byte]bool{}
	delim := "\t"
	checkOrder, nocheck := false, false
	var names []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--check-order":
			checkOrder = true
		case arg == "--nocheck-order":
			nocheck = true
		case strings.HasPrefix(arg, "--output-delimiter="):
			delim = strings.TrimPrefix(arg, "--output-delimiter=")
		case arg == "--output-delimiter":
			if i+1 >= len(args) {
				c.Errorf("option '%s' requires an argument", arg)
				return 1
			}
			i++
			delim = args[i]
		case arg == "--":
			names = append(names, args[i+1:]...)
			i = len(args)
		case len(arg) > 1 && arg[0] == '-' && strings.Trim(arg[1:], "123") == "":
			for _, ch := range arg[1:] {
				hide[byte(ch)] = true
			}
		case len(arg) > 1 && arg[0] == '-':
			c.Errorf("invalid option -- '%c'", arg[1])
			return 1
		default:
			names = append(names, arg)
		}
	}
	if len(names) != 2 {
		if len(names) < 2 {
			c.Errorf("missing operand")
		} else {
			c.Errorf("extra operand '%s'", names[2])
		}
		return 1
	}
	var readers [2]*bufio.Reader
	for i, name := range names {
		if name == "-" {
			readers[i] = bufio.NewReader(c.Stdin)
			continue
		}
		file, err := c.FS.OpenFile(c.Path(name), 0, 0)
		if err != nil {
			c.Errorf("%s: %s", name, errText(err))
			return 1
		}
		defer func() { _ = file.Close() }() // read only
		readers[i] = bufio.NewReader(file)
	}
	type input struct {
		r        *bufio.Reader
		line     string
		ok       bool
		prev     string
		hasPrev  bool
		unsorted bool
	}
	var in [2]*input
	for i := range in {
		in[i] = &input{r: readers[i]}
	}
	failed := false
	var readErr error
	advance := func(n int) {
		x := in[n]
		if x.ok {
			x.prev, x.hasPrev = x.line, true
		}
		line, err := x.r.ReadString('\n')
		if len(line) > MaxLineBytes {
			readErr = fmt.Errorf("a line is longer than %d MiB", MaxLineBytes>>20)
		}
		x.ok = line != ""
		x.line = strings.TrimSuffix(line, "\n")
		if err != nil && err != io.EOF {
			readErr = err
		}
	}
	w := bufio.NewWriter(c.Stdout)
	defer func() { _ = w.Flush() }()
	write := func(col int, line string) {
		if hide[byte('0'+col)] {
			return
		}
		for k := 1; k < col; k++ {
			if !hide[byte('0'+k)] {
				_, _ = w.WriteString(delim)
			}
		}
		_, _ = w.WriteString(line)
		_ = w.WriteByte('\n')
	}
	// unpaired reports an unsorted input once, as GNU does, when it shows on
	// a line that has no pair.
	unpaired := func(n int) bool {
		x := in[n]
		if nocheck || x.unsorted || !x.hasPrev || x.line >= x.prev {
			return false
		}
		x.unsorted = true
		_ = w.Flush()
		fmt.Fprintf(c.Stderr, "comm: file %d is not in sorted order\n", n+1)
		failed = true
		return checkOrder
	}
	advance(0)
	advance(1)
	for (in[0].ok || in[1].ok) && readErr == nil {
		if err := ctx.Err(); err != nil {
			return 1
		}
		switch {
		case in[0].ok && (!in[1].ok || in[0].line < in[1].line):
			if unpaired(0) {
				return 1
			}
			write(1, in[0].line)
			advance(0)
		case in[1].ok && (!in[0].ok || in[1].line < in[0].line):
			if unpaired(1) {
				return 1
			}
			write(2, in[1].line)
			advance(1)
		default:
			write(3, in[0].line)
			advance(0)
			advance(1)
		}
	}
	if readErr != nil {
		c.Errorf("%s", readErr)
		return 1
	}
	if failed {
		_ = w.Flush()
		fmt.Fprintln(c.Stderr, "comm: input is not in sorted order")
		return 1
	}
	return 0
}

// realpath prints the canonical absolute path of each operand. There are no
// symbolic links to resolve.
func realpath(ctx context.Context, c *shell.Call) int {
	mode := "E" // all but the last component must exist
	quiet, zero := false, false
	var relativeTo, relativeBase string
	var names []string
	args := c.Args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			names = append(names, args[i+1:]...)
			i = len(args)
		case strings.HasPrefix(arg, "--relative-to="):
			relativeTo = strings.TrimPrefix(arg, "--relative-to=")
		case strings.HasPrefix(arg, "--relative-base="):
			relativeBase = strings.TrimPrefix(arg, "--relative-base=")
		case arg == "--relative-to" || arg == "--relative-base":
			if i+1 >= len(args) {
				c.Errorf("option '%s' requires an argument", arg)
				return 1
			}
			i++
			if arg == "--relative-to" {
				relativeTo = args[i]
			} else {
				relativeBase = args[i]
			}
		case arg == "--canonicalize-existing":
			mode = "e"
		case arg == "--canonicalize-missing":
			mode = "m"
		case arg == "--quiet":
			quiet = true
		case arg == "--zero":
			zero = true
		case arg == "--no-symlinks" || arg == "--strip" || arg == "--logical" || arg == "--physical":
		case strings.HasPrefix(arg, "--"):
			c.Errorf("unrecognized option '%s'", arg)
			return 1
		case len(arg) > 1 && arg[0] == '-' && arg[1] != '-':
			for _, ch := range arg[1:] {
				switch ch {
				case 'e', 'm', 'E':
					mode = string(ch)
				case 'q':
					quiet = true
				case 'z':
					zero = true
				case 's', 'L', 'P':
				default:
					c.Errorf("invalid option -- '%c'", ch)
					return 1
				}
			}
		default:
			names = append(names, arg)
		}
	}
	if len(names) == 0 {
		c.Errorf("missing operand")
		return 1
	}
	resolve := func(name string) (string, bool) {
		p := c.Path(name)
		var err error
		switch mode {
		case "e":
			_, err = c.FS.Stat(p)
			if err == nil && strings.HasSuffix(name, "/") {
				err = notDirErr(c, p)
			}
		case "E":
			if dir := path.Dir(p); dir != p {
				var info fs.FileInfo
				info, err = c.FS.Stat(dir)
				if err == nil && !info.IsDir() {
					err = vfs.ErrNotDir
				}
			}
			if err == nil && strings.HasSuffix(name, "/") {
				if info, serr := c.FS.Stat(p); serr == nil && !info.IsDir() {
					err = vfs.ErrNotDir
				}
			}
		}
		if err != nil {
			if !quiet {
				c.Errorf("%s: %s", name, errText(err))
			}
			return "", false
		}
		return p, true
	}
	base := ""
	if relativeBase != "" {
		p, ok := resolve(relativeBase)
		if !ok {
			return 1
		}
		base = p
	}
	to := ""
	if relativeTo != "" {
		p, ok := resolve(relativeTo)
		if !ok {
			return 1
		}
		to = p
	}
	if base != "" && to != "" && !within(to, base) {
		// GNU prints absolute paths when the directory is outside the base.
		base, to = "", ""
	} else if base != "" && to == "" {
		to = base
	}
	end := "\n"
	if zero {
		end = "\x00"
	}
	status := 0
	for _, name := range names {
		p, ok := resolve(name)
		if !ok {
			status = 1
			continue
		}
		if to != "" && (base == "" || within(p, base)) {
			p = relativePath(to, p)
		}
		fmt.Fprint(c.Stdout, p+end)
	}
	return status
}

func notDirErr(c *shell.Call, p string) error {
	info, err := c.FS.Stat(p)
	if err == nil && !info.IsDir() {
		return vfs.ErrNotDir
	}
	return err
}

// within tells whether p is base or below it.
func within(p, base string) bool {
	return p == base || base == "/" || strings.HasPrefix(p, base+"/")
}

// relativePath returns the path of p from the directory from.
func relativePath(from, p string) string {
	fromParts := strings.Split(strings.Trim(from, "/"), "/")
	pParts := strings.Split(strings.Trim(p, "/"), "/")
	if from == "/" {
		fromParts = nil
	}
	if p == "/" {
		pParts = nil
	}
	i := 0
	for i < len(fromParts) && i < len(pParts) && fromParts[i] == pParts[i] {
		i++
	}
	var out []string
	for range fromParts[i:] {
		out = append(out, "..")
	}
	out = append(out, pParts[i:]...)
	if len(out) == 0 {
		return "."
	}
	return strings.Join(out, "/")
}

// du sums the sizes of files and directories. There is no disk under the
// files: a size in blocks is the size of the content rounded up to blocks of
// 1024 bytes, and a directory counts for nothing itself.
func du(ctx context.Context, c *shell.Call) int {
	all, summarize, bytesMode, human, total, apparent := false, false, false, false, false, false
	maxDepth := -1
	blockSize := int64(1024)
	var names []string
	args := c.Args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			names = append(names, args[i+1:]...)
			i = len(args)
		case arg == "--apparent-size":
			apparent = true
		case arg == "--bytes":
			bytesMode = true
		case arg == "--human-readable":
			human = true
		case arg == "--summarize":
			summarize = true
		case arg == "--total":
			total = true
		case arg == "--all":
			all = true
		case strings.HasPrefix(arg, "--max-depth=") || arg == "--max-depth":
			v, given := strings.CutPrefix(arg, "--max-depth=")
			if !given {
				if i+1 >= len(args) {
					c.Errorf("option '--max-depth' requires an argument")
					return 1
				}
				i++
				v = args[i]
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				c.Errorf("invalid maximum depth '%s'", v)
				return 1
			}
			maxDepth = n
		case strings.HasPrefix(arg, "--"):
			c.Errorf("unrecognized option '%s'", arg)
			return 1
		case len(arg) > 1 && arg[0] == '-' && arg[1] != '-':
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case 'a':
					all = true
				case 's':
					summarize = true
				case 'b':
					bytesMode = true
				case 'h':
					human = true
				case 'c':
					total = true
				case 'k':
					blockSize = 1024
				case 'm':
					blockSize = 1 << 20
				case 'd':
					v := arg[j+1:]
					if v == "" && i+1 < len(args) {
						i++
						v = args[i]
					}
					n, err := strconv.Atoi(v)
					if err != nil || n < 0 {
						c.Errorf("invalid maximum depth '%s'", v)
						return 1
					}
					maxDepth = n
					j = len(arg)
				default:
					c.Errorf("invalid option -- '%c'", arg[j])
					return 1
				}
			}
		default:
			names = append(names, arg)
		}
	}
	if summarize {
		if maxDepth > 0 {
			c.Errorf("cannot both summarize and show all entries")
			return 1
		}
		maxDepth = 0
	}
	if len(names) == 0 {
		names = []string{"."}
	}
	exact := bytesMode || apparent
	size := func(n int64) int64 {
		if bytesMode {
			return n
		}
		if exact {
			return n
		}
		return (n + 1023) / 1024 * 1024
	}
	show := func(n int64) string {
		switch {
		case human:
			return humanSize(n)
		case bytesMode:
			return strconv.FormatInt(n, 10)
		}
		return strconv.FormatInt((n+blockSize-1)/blockSize, 10)
	}
	w := bufio.NewWriter(c.Stdout)
	defer func() { _ = w.Flush() }()
	status := 0
	var grand int64
	var walk func(p, shown string, depth int) (int64, error)
	walk = func(p, shown string, depth int) (int64, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		info, err := c.FS.Stat(p)
		if err != nil {
			c.Errorf("cannot access '%s': %s", shown, errText(err))
			status = 1
			return 0, nil
		}
		if !info.IsDir() {
			n := size(info.Size())
			if depth == 0 || (all && (maxDepth < 0 || depth <= maxDepth)) {
				fmt.Fprintf(w, "%s\t%s\n", show(n), shown)
			}
			return n, nil
		}
		entries, err := c.FS.ReadDir(p)
		if err != nil {
			c.Errorf("cannot read directory '%s': %s", shown, errText(err))
			status = 1
			return 0, nil
		}
		var sum int64
		for _, e := range entries {
			n, err := walk(path.Join(p, e.Name()), path.Join(shown, e.Name()), depth+1)
			if err != nil {
				return 0, err
			}
			sum += n
		}
		if maxDepth < 0 || depth <= maxDepth {
			fmt.Fprintf(w, "%s\t%s\n", show(sum), shown)
		}
		return sum, nil
	}
	for _, name := range names {
		n, err := walk(c.Path(name), name, 0)
		if err != nil {
			return 1
		}
		grand += n
	}
	if total {
		fmt.Fprintf(w, "%s\ttotal\n", show(grand))
	}
	return status
}

// humanSize prints a size as du -h and ls -h do: one decimal below 10,
// rounded up.
func humanSize(n int64) string {
	if n < 1024 {
		return strconv.FormatInt(n, 10)
	}
	units := "KMGTPE"
	v := float64(n)
	unit := -1
	for v >= 1024 && unit < len(units)-1 {
		v /= 1024
		unit++
	}
	if v < 10 {
		tenths := int64(v * 10)
		if float64(tenths) < v*10 {
			tenths++
		}
		if tenths >= 100 {
			return fmt.Sprintf("%d%c", tenths/10, units[unit])
		}
		return fmt.Sprintf("%d.%d%c", tenths/10, tenths%10, units[unit])
	}
	whole := int64(v)
	if float64(whole) < v {
		whole++
	}
	if whole >= 1024 && unit < len(units)-1 {
		return fmt.Sprintf("1.0%c", units[unit+1])
	}
	return fmt.Sprintf("%d%c", whole, units[unit])
}

// stat describes files.
func stat(ctx context.Context, c *shell.Call) int {
	var format string
	hasFormat, printf, terse := false, false, false
	var names []string
	args := c.Args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			names = append(names, args[i+1:]...)
			i = len(args)
		case arg == "-c" || arg == "--format" || arg == "--printf":
			if i+1 == len(args) {
				c.Errorf("option requires an argument -- '%s'", strings.TrimLeft(arg, "-"))
				return 1
			}
			i++
			format, hasFormat, printf = args[i], true, arg == "--printf"
		case strings.HasPrefix(arg, "--format="):
			format, hasFormat = strings.TrimPrefix(arg, "--format="), true
		case strings.HasPrefix(arg, "--printf="):
			format, hasFormat, printf = strings.TrimPrefix(arg, "--printf="), true, true
		case strings.HasPrefix(arg, "-c") && len(arg) > 2:
			format, hasFormat = arg[2:], true
		case arg == "-L" || arg == "--dereference":
		case arg == "-t" || arg == "--terse":
			terse = true
		case len(arg) > 1 && arg[0] == '-':
			c.Errorf("invalid option -- '%c'", arg[1])
			return 1
		default:
			names = append(names, arg)
		}
	}
	if len(names) == 0 {
		c.Errorf("missing operand")
		return 1
	}
	status := 0
	for _, name := range names {
		info, err := c.FS.Stat(c.Path(name))
		if err != nil {
			c.Errorf("cannot statx '%s': %s", name, errText(err))
			status = 1
			continue
		}
		switch {
		case hasFormat:
			out := statFormat(format, name, info)
			if printf {
				out = unescapeC(out)
			} else {
				out += "\n"
			}
			_, _ = io.WriteString(c.Stdout, out)
		case terse:
			fmt.Fprintf(c.Stdout, "%s %d %d %x 0 0 0 0 1 0 0 %d %d %d 0 4096\n", name, info.Size(), statBlocks(info), statRawMode(info),
				info.ModTime().Unix(), info.ModTime().Unix(), info.ModTime().Unix())
		default:
			t := statTime(info.ModTime())
			fmt.Fprintf(c.Stdout, "  File: %s\n  Size: %-15d Blocks: %-10d IO Block: 4096   %s\nAccess: (%04o/%s)\nModify: %s\n",
				name, info.Size(), statBlocks(info), statType(info), info.Mode().Perm(), modeString(info), t)
		}
	}
	return status
}

func statBlocks(info fs.FileInfo) int64 {
	if info.IsDir() {
		return 0
	}
	return (info.Size() + 4095) / 4096 * 8
}

func statType(info fs.FileInfo) string {
	switch {
	case info.IsDir():
		return "directory"
	case info.Size() == 0:
		return "regular empty file"
	}
	return "regular file"
}

func statRawMode(info fs.FileInfo) uint32 {
	mode := uint32(info.Mode().Perm())
	if info.IsDir() {
		return mode | 0o40000
	}
	return mode | 0o100000
}

func modeString(info fs.FileInfo) string {
	s := info.Mode().Perm().String() // "-rwxr-xr-x"
	if info.IsDir() {
		s = "d" + s[1:]
	}
	return s
}

func statTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000000 -0700")
}

// statFormat expands the directives of stat -c.
func statFormat(format, name string, info fs.FileInfo) string {
	var b strings.Builder
	for i := 0; i < len(format); i++ {
		if format[i] != '%' || i+1 == len(format) {
			b.WriteByte(format[i])
			continue
		}
		i++
		switch format[i] {
		case '%':
			b.WriteByte('%')
		case 'n', 'N':
			b.WriteString(name)
		case 's':
			b.WriteString(strconv.FormatInt(info.Size(), 10))
		case 'F':
			b.WriteString(statType(info))
		case 'a':
			b.WriteString(strconv.FormatUint(uint64(info.Mode().Perm()), 8))
		case 'A':
			b.WriteString(modeString(info))
		case 'f':
			b.WriteString(strconv.FormatUint(uint64(statRawMode(info)), 16))
		case 'b':
			b.WriteString(strconv.FormatInt(statBlocks(info), 10))
		case 'B':
			b.WriteString("512")
		case 'o':
			b.WriteString("4096")
		case 'h':
			b.WriteString("1")
		case 'u', 'g':
			b.WriteString("1000")
		case 'U', 'G':
			b.WriteString("user")
		case 'y', 'x', 'z':
			b.WriteString(statTime(info.ModTime()))
		case 'Y', 'X', 'Z':
			b.WriteString(strconv.FormatInt(info.ModTime().Unix(), 10))
		case 'w':
			b.WriteByte('-')
		case 'W':
			b.WriteByte('0')
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}

// unescapeC interprets the backslash escapes of stat --printf.
func unescapeC(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case '\\':
			b.WriteByte('\\')
		case 'a':
			b.WriteByte('\a')
		case 'r':
			b.WriteByte('\r')
		case '"':
			b.WriteByte('"')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}
