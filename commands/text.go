package commands

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// eachLine calls fn for every line of r, without its line terminator.
func eachLine(r io.Reader, fn func(line string) error) error {
	return eachRawLine(r, func(line, end string) error { return fn(line) })
}

// eachRawLine calls fn for every line of r, with its terminator apart: "\n",
// or "" for a last line that has none.
func eachRawLine(r io.Reader, fn func(line, end string) error) error {
	br := bufio.NewReader(r)
	for {
		raw, err := br.ReadString('\n')
		if len(raw) > 0 {
			line := strings.TrimSuffix(raw, "\n")
			if ferr := fn(line, raw[len(line):]); ferr != nil {
				return ferr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// MaxSortBytes bounds the memory sort gives to its input. The quota of the
// filesystem bounds files, but a pipe can carry more than any file.
const MaxSortBytes = 64 << 20

// lineOverhead is what a line costs besides its bytes: its string header and
// what the allocator rounds up. Measured at about 70 bytes for short lines in
// the WebAssembly build.
const lineOverhead = 64

// readLines reads every line of the inputs in memory, up to MaxSortBytes.
func readLines(c *shell.Call, names []string) ([]string, int) {
	var lines []string
	size := 0
	code := eachInput(c, names, func(name string, r io.Reader) error {
		return eachLine(r, func(line string) error {
			if size += len(line) + lineOverhead; size > MaxSortBytes {
				return fmt.Errorf("the input needs more than %d MiB of memory", MaxSortBytes>>20)
			}
			lines = append(lines, line)
			return nil
		})
	})
	return lines, code
}

// lineCount reads the -n value of head and tail, including the "-5" shorthand.
func lineCount(c *shell.Call) (n int, rest []string, ok bool) {
	args := c.Args[1:]
	if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && strings.Trim(args[0][1:], "0123456789") == "" {
		n, _ = strconv.Atoi(args[0][1:])
		return n, args[1:], true
	}
	f, err := parseFlags(args, "n:")
	if err != nil {
		c.Errorf("%v", err)
		return 0, nil, false
	}
	n = 10
	if f.has('n') {
		if n, err = strconv.Atoi(f.values['n']); err != nil || n < 0 {
			c.Errorf("invalid number of lines: '%s'", f.values['n'])
			return 0, nil, false
		}
	}
	return n, f.rest, true
}

func head(ctx context.Context, c *shell.Call) int {
	n, names, ok := lineCount(c)
	if !ok {
		return 2
	}
	return eachInput(c, names, func(name string, r io.Reader) error {
		if len(names) > 1 {
			fmt.Fprintf(c.Stdout, "==> %s <==\n", name)
		}
		count := 0
		err := eachLine(r, func(line string) error {
			if count >= n {
				return errStop
			}
			count++
			_, err := fmt.Fprintln(c.Stdout, line)
			return err
		})
		if err == errStop {
			return nil
		}
		return err
	})
}

func tail(ctx context.Context, c *shell.Call) int {
	n, names, ok := lineCount(c)
	if !ok {
		return 2
	}
	return eachInput(c, names, func(name string, r io.Reader) error {
		if len(names) > 1 {
			fmt.Fprintf(c.Stdout, "==> %s <==\n", name)
		}
		var lines []string
		if err := eachLine(r, func(line string) error {
			lines = append(lines, line)
			if len(lines) > n {
				lines = lines[1:]
			}
			return nil
		}); err != nil {
			return err
		}
		for _, line := range lines {
			fmt.Fprintln(c.Stdout, line)
		}
		return nil
	})
}

func wc(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "lwc")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	all := !f.has('l') && !f.has('w') && !f.has('c')
	print := func(lines, words, bytes int, name string) {
		var cols []string
		if all || f.has('l') {
			cols = append(cols, strconv.Itoa(lines))
		}
		if all || f.has('w') {
			cols = append(cols, strconv.Itoa(words))
		}
		if all || f.has('c') {
			cols = append(cols, strconv.Itoa(bytes))
		}
		if name != "-" {
			cols = append(cols, name)
		}
		fmt.Fprintln(c.Stdout, strings.Join(cols, " "))
	}
	var totalLines, totalWords, totalBytes int
	code := eachInput(c, f.rest, func(name string, r io.Reader) error {
		lines, words, size, err := count(r)
		if err != nil {
			return err
		}
		totalLines, totalWords, totalBytes = totalLines+lines, totalWords+words, totalBytes+size
		print(lines, words, size, name)
		return nil
	})
	if len(f.rest) > 1 {
		print(totalLines, totalWords, totalBytes, "total")
	}
	return code
}

// count returns the number of lines, words and bytes of r, without holding
// more than one block of it.
func count(r io.Reader) (lines, words, size int, err error) {
	buf := make([]byte, 32<<10)
	inWord := false
	for {
		n, rerr := r.Read(buf)
		size += n
		for _, b := range buf[:n] {
			switch b {
			case '\n':
				lines++
				inWord = false
			case ' ', '\t', '\r', '\v', '\f':
				inWord = false
			default:
				if !inWord {
					words++
				}
				inWord = true
			}
		}
		if rerr == io.EOF {
			return lines, words, size, nil
		}
		if rerr != nil {
			return lines, words, size, rerr
		}
	}
}

// grep supports -i -v -n -c -l -r -q -F -E and -e PATTERN. Patterns use Go
// regular expression syntax, which is close to grep -E.
func grep(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "ivnclrRqFEe:")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	pattern, names := f.values['e'], f.rest
	if !f.has('e') {
		if len(names) == 0 {
			c.Errorf("usage: grep [-ivnclrqFE] PATTERN [FILE...]")
			return 2
		}
		pattern, names = names[0], names[1:]
	}
	if f.has('F') {
		pattern = regexp.QuoteMeta(pattern)
	}
	if f.has('i') {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		c.Errorf("invalid pattern: %v", err)
		return 2
	}
	recursive := f.has('r') || f.has('R')
	if recursive {
		if len(names) == 0 {
			names = []string{"."}
		}
		names = expandDirs(c, names)
	}
	showName := len(names) > 1 || recursive
	matched := false
	code := eachInput(c, names, func(name string, r io.Reader) error {
		count, lineNo := 0, 0
		err := eachLine(r, func(line string) error {
			lineNo++
			if re.MatchString(line) == f.has('v') {
				return nil
			}
			count++
			matched = true
			if f.has('q') || f.has('l') {
				return errNextFile
			}
			if f.has('c') {
				return nil
			}
			prefix := ""
			if showName {
				prefix = name + ":"
			}
			if f.has('n') {
				prefix += strconv.Itoa(lineNo) + ":"
			}
			_, err := fmt.Fprintln(c.Stdout, prefix+line)
			return err
		})
		if err != nil && err != errNextFile {
			return err
		}
		switch {
		case f.has('q'):
			// One match answers the question: the other files are not read.
			if count > 0 {
				return errStop
			}
		case f.has('l'):
			if count > 0 {
				fmt.Fprintln(c.Stdout, name)
			}
		case f.has('c'):
			if showName {
				fmt.Fprintf(c.Stdout, "%s:", name)
			}
			fmt.Fprintln(c.Stdout, count)
		}
		return nil
	})
	switch {
	case matched && f.has('q'):
		return 0
	case code != 0:
		return 2
	case !matched:
		return 1
	}
	return 0
}

// errNextFile ends the reading of one input of grep.
var errNextFile = errors.New("next file")

// expandDirs replaces each directory with the files below it.
func expandDirs(c *shell.Call, names []string) []string {
	var files []string
	var walk func(display string)
	walk = func(display string) {
		info, err := c.FS.Stat(c.Path(display))
		if err != nil || !info.IsDir() {
			files = append(files, display)
			return
		}
		entries, _ := c.FS.ReadDir(c.Path(display))
		for _, entry := range entries {
			walk(path.Join(display, entry.Name()))
		}
	}
	for _, name := range names {
		walk(name)
	}
	return files
}

func sortCmd(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "rnu")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	lines, code := readLines(c, f.rest)
	if code != 0 {
		// A sorted part of the input would pass for the whole.
		return 2
	}
	number := func(s string) float64 {
		v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
		return v
	}
	sort.SliceStable(lines, func(i, j int) bool {
		a, b := lines[i], lines[j]
		if f.has('r') {
			a, b = b, a
		}
		if f.has('n') && number(a) != number(b) {
			return number(a) < number(b)
		}
		return a < b
	})
	for i, line := range lines {
		if f.has('u') && i > 0 && line == lines[i-1] {
			continue
		}
		fmt.Fprintln(c.Stdout, line)
	}
	return code
}

func uniq(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "cd")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	// Only the current run of equal lines is kept in memory.
	current, n := "", 0
	flush := func() error {
		var err error
		switch {
		case n == 0, f.has('d') && n < 2:
		case f.has('c'):
			_, err = fmt.Fprintf(c.Stdout, "%7d %s\n", n, current)
		default:
			_, err = fmt.Fprintln(c.Stdout, current)
		}
		return err
	}
	code := eachInput(c, f.rest, func(name string, r io.Reader) error {
		return eachLine(r, func(line string) error {
			if n > 0 && line == current {
				n++
				return nil
			}
			err := flush()
			current, n = line, 1
			return err
		})
	})
	flush()
	return code
}

// cut supports -d DELIM -f LIST, where LIST is like 1,3-5.
func cut(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "d:f:")
	if err != nil || !f.has('f') {
		c.Errorf("usage: cut -f LIST [-d DELIM] [FILE...]")
		return 2
	}
	delim := "\t"
	if f.has('d') {
		delim = f.values['d']
	}
	type span struct{ from, to int }
	var spans []span
	for _, part := range strings.Split(f.values['f'], ",") {
		from, to, isRange := strings.Cut(part, "-")
		s := span{1, 1 << 30}
		if from != "" {
			s.from, err = strconv.Atoi(from)
		}
		if err == nil && !isRange {
			s.to = s.from
		} else if err == nil && to != "" {
			s.to, err = strconv.Atoi(to)
		}
		if err != nil || s.from < 1 {
			c.Errorf("invalid field list '%s'", f.values['f'])
			return 2
		}
		spans = append(spans, s)
	}
	return eachInput(c, f.rest, func(name string, r io.Reader) error {
		return eachLine(r, func(line string) error {
			fields := strings.Split(line, delim)
			if len(fields) == 1 {
				_, err := fmt.Fprintln(c.Stdout, line)
				return err
			}
			var out []string
			for i, field := range fields {
				for _, s := range spans {
					if i+1 >= s.from && i+1 <= s.to {
						out = append(out, field)
						break
					}
				}
			}
			_, err := fmt.Fprintln(c.Stdout, strings.Join(out, delim))
			return err
		})
	})
}

// expandSet expands tr ranges such as a-z and the classes [:upper:] and [:lower:].
func expandSet(set string) []rune {
	set = strings.ReplaceAll(set, "[:upper:]", "A-Z")
	set = strings.ReplaceAll(set, "[:lower:]", "a-z")
	set = strings.ReplaceAll(set, "[:digit:]", "0-9")
	set = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\\`, `\`).Replace(set)
	in := []rune(set)
	var out []rune
	for i := 0; i < len(in); i++ {
		if i+2 < len(in) && in[i+1] == '-' && in[i+2] >= in[i] {
			for r := in[i]; r <= in[i+2]; r++ {
				out = append(out, r)
			}
			i += 2
			continue
		}
		out = append(out, in[i])
	}
	return out
}

// tr supports translation (tr SET1 SET2) and deletion (tr -d SET1).
func tr(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "d")
	if err != nil || len(f.rest) == 0 || (!f.has('d') && len(f.rest) < 2) {
		c.Errorf("usage: tr [-d] SET1 [SET2]")
		return 2
	}
	from := expandSet(f.rest[0])
	mapping := map[rune]rune{}
	if !f.has('d') {
		to := expandSet(f.rest[1])
		if len(to) == 0 {
			c.Errorf("SET2 must not be empty")
			return 2
		}
		for i, r := range from {
			if i < len(to) {
				mapping[r] = to[i]
			} else {
				mapping[r] = to[len(to)-1]
			}
		}
	} else {
		for _, r := range from {
			mapping[r] = -1
		}
	}
	in, out := bufio.NewReader(c.Stdin), bufio.NewWriter(c.Stdout)
	defer out.Flush()
	for {
		r, size, err := in.ReadRune()
		if err == io.EOF {
			return 0
		}
		if err != nil {
			c.Errorf("%v", err)
			return 1
		}
		if r == utf8.RuneError && size == 1 {
			// Not UTF-8: the byte goes through as it is.
			in.UnreadRune()
			b, _ := in.ReadByte()
			err = out.WriteByte(b)
		} else if to, ok := mapping[r]; !ok {
			_, err = out.WriteRune(r)
		} else if to >= 0 {
			_, err = out.WriteRune(to)
		}
		if err != nil {
			return 0
		}
	}
}

// sed supports the substitution command only: sed [-i] [-E] [-n] 's/RE/REPL/[gp]'.
// Several commands can be given with -e or separated by ';'. Patterns use Go
// regular expression syntax, and & or \1 refer to matches in the replacement.
func sed(ctx context.Context, c *shell.Call) int {
	var scripts, names []string
	inPlace, quiet := false, false
	args := c.Args[1:]
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-i":
			inPlace = true
		case arg == "-n":
			quiet = true
		case arg == "-E" || arg == "-r":
		case arg == "-e" && i+1 < len(args):
			i++
			scripts = append(scripts, args[i])
		case len(scripts) == 0:
			scripts = append(scripts, arg)
		default:
			names = append(names, arg)
		}
	}
	type substitution struct {
		re     *regexp.Regexp
		repl   string
		global bool
		print  bool
	}
	var subs []substitution
	for _, script := range scripts {
		for _, cmd := range strings.Split(script, ";") {
			cmd = strings.TrimSpace(cmd)
			if cmd == "" {
				continue
			}
			if len(cmd) < 4 || cmd[0] != 's' {
				c.Errorf("unsupported command '%s' (only s/RE/REPL/ is implemented)", cmd)
				return 1
			}
			parts := splitUnescaped(cmd[2:], cmd[1])
			if len(parts) != 3 {
				c.Errorf("unterminated 's' command")
				return 1
			}
			re, err := regexp.Compile(parts[0])
			if err != nil {
				c.Errorf("invalid pattern: %v", err)
				return 1
			}
			subs = append(subs, substitution{
				re:     re,
				repl:   sedReplacement(parts[1]),
				global: strings.Contains(parts[2], "g"),
				print:  strings.Contains(parts[2], "p"),
			})
		}
	}
	if len(subs) == 0 {
		c.Errorf("usage: sed [-i] [-n] 's/RE/REPL/[g]' [FILE...]")
		return 1
	}
	// A last line without a newline stays without one.
	apply := func(r io.Reader, w io.Writer) error {
		return eachRawLine(r, func(line, end string) error {
			printed := false
			for _, sub := range subs {
				changed := false
				if sub.global {
					next := sub.re.ReplaceAllString(line, sub.repl)
					changed, line = sub.re.MatchString(line), next
				} else if loc := sub.re.FindStringSubmatchIndex(line); loc != nil {
					replaced := sub.re.ExpandString(nil, sub.repl, line, loc)
					line, changed = line[:loc[0]]+string(replaced)+line[loc[1]:], true
				}
				if changed && sub.print {
					printed = true
				}
			}
			if quiet && !printed {
				return nil
			}
			_, err := io.WriteString(w, line+end)
			return err
		})
	}
	if !inPlace {
		return eachInput(c, names, func(name string, r io.Reader) error { return apply(r, c.Stdout) })
	}
	code := 0
	for _, name := range names {
		p := c.Path(name)
		data, err := vfs.ReadFile(c.FS, p)
		if err != nil {
			c.Errorf("can't read %s: %s", name, errText(err))
			code = 1
			continue
		}
		var out strings.Builder
		if err := apply(strings.NewReader(string(data)), &out); err != nil {
			c.Errorf("can't edit %s: %s", name, errText(err))
			code = 1
			continue
		}
		if err := vfs.WriteFile(c.FS, p, []byte(out.String()), 0o644); err != nil {
			c.Errorf("can't write %s: %s", name, errText(err))
			code = 1
		}
	}
	return code
}

// splitUnescaped splits s on sep, ignoring separators preceded by a backslash.
func splitUnescaped(s string, sep byte) []string {
	var parts []string
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s) && s[i+1] == sep:
			cur.WriteByte(sep)
			i++
		case s[i] == sep:
			parts = append(parts, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(s[i])
		}
	}
	return append(parts, cur.String())
}

// sedReplacement converts a sed replacement (&, \1) to Go's syntax (${0}, ${1}).
func sedReplacement(repl string) string {
	var out strings.Builder
	for i := 0; i < len(repl); i++ {
		switch ch := repl[i]; {
		case ch == '\\' && i+1 < len(repl) && repl[i+1] >= '0' && repl[i+1] <= '9':
			out.WriteString("${" + string(repl[i+1]) + "}")
			i++
		case ch == '\\' && i+1 < len(repl):
			out.WriteByte(repl[i+1])
			i++
		case ch == '&':
			out.WriteString("${0}")
		case ch == '$':
			out.WriteString("$$")
		default:
			out.WriteByte(ch)
		}
	}
	return out.String()
}

func seq(ctx context.Context, c *shell.Call) int {
	nums := make([]int, 0, 3)
	for _, arg := range c.Args[1:] {
		n, err := strconv.Atoi(arg)
		if err != nil {
			c.Errorf("invalid number: '%s'", arg)
			return 1
		}
		nums = append(nums, n)
	}
	first, step, last := 1, 1, 0
	switch len(nums) {
	case 1:
		last = nums[0]
	case 2:
		first, last = nums[0], nums[1]
	case 3:
		first, step, last = nums[0], nums[1], nums[2]
	default:
		c.Errorf("usage: seq [FIRST [STEP]] LAST")
		return 1
	}
	if step == 0 {
		c.Errorf("STEP must not be zero")
		return 1
	}
	for i := first; step > 0 && i <= last || step < 0 && i >= last; i += step {
		if ctx.Err() != nil {
			return 1
		}
		if _, err := fmt.Fprintln(c.Stdout, i); err != nil {
			return 0
		}
	}
	return 0
}
