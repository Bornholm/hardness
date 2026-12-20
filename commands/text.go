package commands

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bornholm/hardness/shell"
)

// eachLine calls fn for every line of r, without its line terminator.
func eachLine(r io.Reader, fn func(line string) error) error {
	return eachRawLine(r, func(line, end string) error { return fn(line) })
}

// eachRawLine calls fn for every line of r, with its terminator apart: "\n",
// or "" for a last line that has none.
//
// A line longer than MaxLineBytes is an error: the commands that work line by
// line hold one line in memory, and an input without line ends is one line.
func eachRawLine(r io.Reader, fn func(line, end string) error) error {
	br := bufio.NewReader(r)
	for {
		// The pieces of a long line go to one buffer, which is copied once.
		var long []byte
		chunk, err := br.ReadSlice('\n')
		for err == bufio.ErrBufferFull {
			if len(long)+len(chunk) > MaxLineBytes {
				return fmt.Errorf("a line is longer than %d MiB", MaxLineBytes>>20)
			}
			long = append(long, chunk...)
			chunk, err = br.ReadSlice('\n')
		}
		raw := string(chunk)
		if long != nil {
			raw = string(append(long, chunk...))
		}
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

// DefaultMaxSortBytes is the memory sort and tail give to the lines they
// keep when Options.MaxSortBytes is zero. The quota of the filesystem bounds
// files, but a pipe can carry more than any file.
const DefaultMaxSortBytes = 64 << 20

// MaxLineBytes bounds one line of the commands that read line by line.
const MaxLineBytes = 16 << 20

// lineOverhead is what a line costs besides its bytes: its string header and
// what the allocator rounds up. Measured at about 70 bytes for short lines in
// the WebAssembly build.
const lineOverhead = 64

func errTooLarge(max int) error {
	if max < 1<<20 {
		return fmt.Errorf("the input needs more than %d bytes of memory", max)
	}
	return fmt.Errorf("the input needs more than %d MiB of memory", max>>20)
}

// readLines reads every line of the inputs in memory, up to max bytes.
func readLines(c *shell.Call, names []string, max int) ([]string, int) {
	var lines []string
	size := 0
	code := eachInput(c, names, func(name string, r io.Reader) error {
		return eachLine(r, func(line string) error {
			if size += len(line) + lineOverhead; size > max {
				return errTooLarge(max)
			}
			lines = append(lines, line)
			return nil
		})
	})
	return lines, code
}

// extent is how much head and tail print: a number of lines or of bytes,
// counted from the start of the input when fromStart is set (tail -n +3).
type extent struct {
	n         int
	bytes     bool
	fromStart bool
}

// parseExtent reads the -n and -c values of head and tail, including the "-5"
// shorthand.
func parseExtent(c *shell.Call, plus bool) (e extent, rest []string, ok bool) {
	args := c.Args[1:]
	if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && strings.Trim(args[0][1:], "0123456789") == "" {
		e.n, _ = strconv.Atoi(args[0][1:])
		return e, args[1:], true
	}
	f, err := parseFlags(args, "n:c:")
	if err != nil {
		c.Errorf("%v", err)
		return e, nil, false
	}
	e.n = 10
	value, isSet := f.values['n'], f.has('n')
	if f.has('c') {
		value, isSet, e.bytes = f.values['c'], true, true
	}
	if isSet {
		if plus && strings.HasPrefix(value, "+") {
			e.fromStart, value = true, value[1:]
		}
		if e.n, err = strconv.Atoi(value); err != nil || e.n < 0 {
			what := "lines"
			if e.bytes {
				what = "bytes"
			}
			c.Errorf("invalid number of %s: '%s'", what, value)
			return e, nil, false
		}
	}
	return e, f.rest, true
}

// header prints the "==> name <==" line of head and tail, when they are given
// several files.
func header(c *shell.Call, names []string, name string, first *bool) {
	if len(names) < 2 {
		return
	}
	if !*first {
		fmt.Fprintln(c.Stdout)
	}
	*first = false
	fmt.Fprintf(c.Stdout, "==> %s <==\n", name)
}

// head supports -n N, -c N and -N.
func head(ctx context.Context, c *shell.Call) int {
	e, names, ok := parseExtent(c, false)
	if !ok {
		return 1
	}
	first := true
	return eachInput(c, names, func(name string, r io.Reader) error {
		header(c, names, name, &first)
		if e.bytes {
			_, err := io.CopyN(c.Stdout, r, int64(e.n))
			if err == io.EOF {
				return nil
			}
			return err
		}
		count := 0
		err := eachRawLine(r, func(line, end string) error {
			if count >= e.n {
				return errStop
			}
			count++
			_, err := io.WriteString(c.Stdout, line+end)
			return err
		})
		if err == errStop {
			return nil
		}
		return err
	})
}

// tail supports -n N, -n +N, -c N, -c +N and -N.
func (o Options) tail(ctx context.Context, c *shell.Call) int {
	e, names, ok := parseExtent(c, true)
	if !ok {
		return 1
	}
	first := true
	return eachInput(c, names, func(name string, r io.Reader) error {
		header(c, names, name, &first)
		switch {
		case e.bytes && e.fromStart:
			if _, err := io.CopyN(io.Discard, r, int64(max(e.n-1, 0))); err != nil {
				if err == io.EOF {
					return nil
				}
				return err
			}
			_, err := io.Copy(c.Stdout, r)
			return err
		case e.bytes:
			return o.tailBytes(c, r, e.n)
		case e.fromStart:
			lineNo := 0
			return eachRawLine(r, func(line, end string) error {
				if lineNo++; lineNo < e.n {
					return nil
				}
				_, err := io.WriteString(c.Stdout, line+end)
				return err
			})
		}
		// The last n lines, which can be as many as the input has.
		var lines []string
		size := 0
		if err := eachRawLine(r, func(line, end string) error {
			lines = append(lines, line+end)
			size += len(line) + lineOverhead
			if len(lines) > e.n {
				size -= len(lines[0]) + lineOverhead
				lines = lines[1:]
			}
			if size > o.MaxSortBytes {
				return errTooLarge(o.MaxSortBytes)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, line := range lines {
			if _, err := io.WriteString(c.Stdout, line); err != nil {
				return err
			}
		}
		return nil
	})
}

// tailBytes prints the last n bytes of r.
func (o Options) tailBytes(c *shell.Call, r io.Reader, n int) error {
	if n > o.MaxSortBytes {
		return errTooLarge(o.MaxSortBytes)
	}
	var kept []byte
	chunk := make([]byte, 32<<10)
	for {
		read, err := r.Read(chunk)
		kept = append(kept, chunk[:read]...)
		if len(kept) > 2*n+len(chunk) {
			kept = append(kept[:0], kept[len(kept)-n:]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if len(kept) > n {
		kept = kept[len(kept)-n:]
	}
	_, err := c.Stdout.Write(kept)
	return err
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

// grep supports -i -v -n -c -l -r -q -w -x -o -h -H -s -F -E, -e PATTERN and
// the context options -A N, -B N and -C N. Patterns are POSIX ones, basic
// unless -E is given, without backreferences.
//
// wordMatches returns the matches of grep -w in line, the first one only
// unless all is set: those of the first group of re that no word character
// precedes. re itself requires that none follows.
func wordMatches(re *regexp.Regexp, line string, all bool) []string {
	var found []string
	for pos := 0; pos <= len(line); {
		loc := re.FindStringSubmatchIndex(line[pos:])
		if loc == nil {
			break
		}
		start, end := pos+loc[2], pos+loc[3]
		pos = start + 1
		if start > 0 && isWordByte(line[start-1]) {
			continue
		}
		found = append(found, line[start:end])
		if !all {
			break
		}
		pos = max(pos, end)
	}
	return found
}

func isWordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func grep(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "ivnclrRqFEe:wxohHsA:B:C:")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	pattern, names := f.values['e'], f.rest
	if !f.has('e') {
		if len(names) == 0 {
			c.Errorf("usage: grep [-ivnclrqwxohFE] [-A N] [-B N] [-C N] PATTERN [FILE...]")
			return 2
		}
		pattern, names = names[0], names[1:]
	}
	expr := regexp.QuoteMeta(pattern)
	if !f.has('F') {
		expr = posixToGo(pattern, f.has('E'))
	}
	switch {
	case f.has('x'):
		expr = "^(?:" + expr + ")$"
	case f.has('w'):
		// What follows the word is part of the expression, so that the
		// engine tries a shorter match; what precedes it is checked by
		// wordMatches.
		expr = "(" + expr + ")(?:[^0-9A-Za-z_]|$)"
	}
	if f.has('i') {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		c.Errorf("invalid pattern: %v", err)
		return 2
	}
	matches, findAll := re.MatchString, func(line string) []string { return re.FindAllString(line, -1) }
	if f.has('w') && !f.has('x') {
		matches = func(line string) bool { return len(wordMatches(re, line, false)) > 0 }
		findAll = func(line string) []string { return wordMatches(re, line, true) }
	}
	before, after := 0, 0
	for flag, target := range map[byte][]*int{'A': {&after}, 'B': {&before}, 'C': {&before, &after}} {
		if !f.has(flag) {
			continue
		}
		n, err := strconv.Atoi(f.values[flag])
		if err != nil || n < 0 {
			c.Errorf("invalid context length: '%s'", f.values[flag])
			return 2
		}
		for _, t := range target {
			*t = max(*t, n)
		}
	}
	context := before > 0 || after > 0
	recursive := f.has('r') || f.has('R')
	if recursive {
		if len(names) == 0 {
			names = []string{""}
		}
		names = expandDirs(c, names)
	}
	showName := (len(names) > 1 || recursive || f.has('H')) && !f.has('h')
	matched, printed := false, false
	code := eachInput(c, names, func(name string, r io.Reader) error {
		count, lineNo := 0, 0
		// Lines kept in case a match follows, and how many are still to
		// print after the last match.
		type kept struct {
			no   int
			text string
		}
		var ring []kept
		afterLeft, lastPrinted := 0, 0
		print := func(no int, text string, sep string) error {
			prefix := ""
			if showName {
				prefix = name + sep
			}
			if f.has('n') {
				prefix += strconv.Itoa(no) + sep
			}
			lastPrinted, printed = no, true
			_, err := fmt.Fprintln(c.Stdout, prefix+text)
			return err
		}
		err := eachLine(r, func(line string) error {
			lineNo++
			if matches(line) == f.has('v') {
				switch {
				case afterLeft > 0:
					afterLeft--
					return print(lineNo, line, "-")
				case before > 0:
					if ring = append(ring, kept{lineNo, line}); len(ring) > before {
						ring = ring[1:]
					}
				}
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
			if f.has('o') {
				for _, found := range findAll(line) {
					if found == "" || f.has('v') {
						continue
					}
					if err := print(lineNo, found, ":"); err != nil {
						return err
					}
				}
				return nil
			}
			if context {
				start := lineNo
				if len(ring) > 0 {
					start = ring[0].no
				}
				// A gap since what was printed last, in this file or another.
				if printed && (lastPrinted == 0 || start > lastPrinted+1) {
					if _, err := fmt.Fprintln(c.Stdout, "--"); err != nil {
						return err
					}
				}
				for _, k := range ring {
					if err := print(k.no, k.text, "-"); err != nil {
						return err
					}
				}
				ring, afterLeft = ring[:0], after
			}
			return print(lineNo, line, ":")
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
	case matched:
		return 0
	}
	return 1
}

var errNextFile = errors.New("next file")

// expandDirs replaces each directory with the files below it.
func expandDirs(c *shell.Call, names []string) []string {
	var files []string
	var walk func(display string)
	walk = func(display string) {
		target := display
		if target == "" {
			target = "."
		}
		info, err := c.FS.Stat(c.Path(target))
		if err != nil || !info.IsDir() {
			files = append(files, display)
			return
		}
		entries, _ := c.FS.ReadDir(c.Path(target))
		for _, entry := range entries {
			// The name is shown as grep builds it: "./d/f" for ".", and
			// "d/f" when no directory was named.
			switch {
			case display == "":
				walk(entry.Name())
			case strings.HasSuffix(display, "/"):
				walk(display + entry.Name())
			default:
				walk(display + "/" + entry.Name())
			}
		}
	}
	for _, name := range names {
		walk(name)
	}
	return files
}

func (o Options) sort(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "rnu")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	lines, code := readLines(c, f.rest, o.MaxSortBytes)
	if code != 0 {
		// A sorted part of the input would pass for the whole.
		return 2
	}
	// The number of each line is read once, not at each comparison.
	keys := make([]number, len(lines))
	if f.has('n') {
		for i, line := range lines {
			keys[i] = leadingNumber(line)
		}
	}
	order := make([]int, len(lines))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if f.has('r') {
			a, b = b, a
		}
		if f.has('n') {
			if c := compareNumbers(keys[a], keys[b]); c != 0 || f.has('u') {
				// With -u, lines of the same number keep their order,
				// so that the first of them is the one printed.
				return c < 0
			}
		}
		return lines[a] < lines[b]
	})
	// With -n, -u keeps one line of each number, as GNU sort does.
	same := func(a, b int) bool {
		if f.has('n') {
			return compareNumbers(keys[a], keys[b]) == 0
		}
		return lines[a] == lines[b]
	}
	for i, k := range order {
		if f.has('u') && i > 0 && same(k, order[i-1]) {
			continue
		}
		fmt.Fprintln(c.Stdout, lines[k])
	}
	return code
}

// number is the number a line starts with, as GNU sort -n reads it, kept
// as digits so that no rounding can make two numbers equal.
type number struct {
	negative bool
	whole    string // without its leading zeros
	fraction string // without its trailing zeros
}

// leadingNumber reads blanks, a minus sign, digits and a decimal point,
// whatever follows. A line that starts with none counts as 0.
func leadingNumber(s string) number {
	s = strings.TrimLeft(s, " \t")
	var n number
	if strings.HasPrefix(s, "-") {
		n.negative = true
		s = s[1:]
	}
	digits := func(from int) int {
		for from < len(s) && s[from] >= '0' && s[from] <= '9' {
			from++
		}
		return from
	}
	end := digits(0)
	n.whole = strings.TrimLeft(s[:end], "0")
	if end < len(s) && s[end] == '.' {
		n.fraction = strings.TrimRight(s[end+1:digits(end+1)], "0")
	}
	if n.whole == "" && n.fraction == "" {
		n.negative = false // -0 is 0
	}
	return n
}

// compareNumbers compares two numbers digit by digit.
func compareNumbers(a, b number) int {
	if a.negative != b.negative {
		if a.negative {
			return -1
		}
		return 1
	}
	c := cmp.Compare(len(a.whole), len(b.whole))
	if c == 0 {
		c = strings.Compare(a.whole, b.whole)
	}
	if c == 0 {
		c = strings.Compare(a.fraction, b.fraction)
	}
	if a.negative {
		return -c
	}
	return c
}

// uniq supports -c, -d, -u and -i.
func uniq(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "cdui")
	if err != nil {
		c.Errorf("%v", err)
		return 1
	}
	same := func(a, b string) bool { return a == b }
	if f.has('i') {
		same = strings.EqualFold
	}
	// Only the current run of equal lines is kept in memory.
	current, n := "", 0
	flush := func() error {
		var err error
		switch {
		case n == 0, f.has('d') && n < 2, f.has('u') && n > 1:
		case f.has('c'):
			_, err = fmt.Fprintf(c.Stdout, "%7d %s\n", n, current)
		default:
			_, err = fmt.Fprintln(c.Stdout, current)
		}
		return err
	}
	code := eachInput(c, f.rest, func(name string, r io.Reader) error {
		return eachLine(r, func(line string) error {
			if n > 0 && same(line, current) {
				n++
				return nil
			}
			err := flush()
			current, n = line, 1
			return err
		})
	})
	if flush() != nil {
		return 1
	}
	return code
}

// span is one item of a cut list: a position, or a range of them.
type span struct{ from, to int }

// parseSpans reads a cut list such as 1,3-5,7-.
func parseSpans(list string) ([]span, bool) {
	var spans []span
	for _, part := range strings.Split(list, ",") {
		from, to, isRange := strings.Cut(part, "-")
		s := span{1, 1 << 30}
		var err error
		if from != "" {
			s.from, err = strconv.Atoi(from)
		} else if !isRange || to == "" {
			return nil, false
		}
		if err == nil && !isRange {
			s.to = s.from
		} else if err == nil && to != "" {
			s.to, err = strconv.Atoi(to)
		}
		if err != nil || s.from < 1 || s.to < s.from {
			return nil, false
		}
		spans = append(spans, s)
	}
	return spans, true
}

func inSpans(spans []span, pos int) bool {
	for _, s := range spans {
		if pos >= s.from && pos <= s.to {
			return true
		}
	}
	return false
}

// cut supports -f LIST with -d DELIM, and -c LIST or -b LIST, where LIST is
// like 1,3-5. Positions come out in the order of the line, as cut does.
func cut(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "d:f:c:b:")
	if err != nil || !f.has('f') && !f.has('c') && !f.has('b') {
		c.Errorf("usage: cut -f LIST [-d DELIM] [FILE...], or cut -c LIST [FILE...]")
		return 1
	}
	delim := "\t"
	if f.has('d') {
		delim = f.values['d']
	}
	list := f.values['f']
	if !f.has('f') {
		if list = f.values['c']; f.has('b') {
			list = f.values['b']
		}
	}
	spans, ok := parseSpans(list)
	if !ok {
		c.Errorf("invalid list '%s'", list)
		return 1
	}
	return eachInput(c, f.rest, func(name string, r io.Reader) error {
		return eachLine(r, func(line string) error {
			var out string
			switch {
			case f.has('f'):
				fields := strings.Split(line, delim)
				if len(fields) == 1 {
					out = line
					break
				}
				var kept []string
				for i, field := range fields {
					if inSpans(spans, i+1) {
						kept = append(kept, field)
					}
				}
				out = strings.Join(kept, delim)
			case f.has('b'):
				var kept strings.Builder
				for i := 0; i < len(line); i++ {
					if inSpans(spans, i+1) {
						kept.WriteByte(line[i])
					}
				}
				out = kept.String()
			default:
				var kept strings.Builder
				pos := 0
				for _, r := range line {
					if pos++; inSpans(spans, pos) {
						kept.WriteRune(r)
					}
				}
				out = kept.String()
			}
			_, err := fmt.Fprintln(c.Stdout, out)
			return err
		})
	})
}

var trClasses = strings.NewReplacer(
	"[:upper:]", "A-Z", "[:lower:]", "a-z", "[:digit:]", "0-9",
	"[:alpha:]", "A-Za-z", "[:alnum:]", "0-9A-Za-z",
	"[:space:]", " \t\n\v\f\r", "[:blank:]", " \t",
	"[:punct:]", "!-/:-@[-`{-~",
	`\n`, "\n", `\t`, "\t", `\r`, "\r", `\\`, `\`,
)

// expandSet expands tr ranges such as a-z, classes such as [:upper:] and the
// escapes \n, \t, \r and \\.
func expandSet(set string) []rune {
	in := []rune(trClasses.Replace(set))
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

// tr supports translation (tr SET1 SET2), deletion (-d SET1), squeezing of
// repeats (-s) and the complement of SET1 (-c).
func tr(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "dscC")
	del, squeeze := false, false
	if err == nil {
		del, squeeze = f.has('d'), f.has('s')
	}
	want := 2
	if del != squeeze {
		want = 1
	}
	if err != nil || len(f.rest) < want || len(f.rest) > 2 || del && !squeeze && len(f.rest) != 1 {
		c.Errorf("usage: tr [-c] SET1 SET2, tr [-c] -d SET1, tr [-c] -s SET1 [SET2]")
		return 1
	}
	translate := !del && len(f.rest) == 2
	complement := f.has('c') || f.has('C')
	set1 := map[rune]int{}
	for i, r := range expandSet(f.rest[0]) {
		if _, seen := set1[r]; !seen {
			set1[r] = i
		}
	}
	in1 := func(r rune) (int, bool) {
		i, ok := set1[r]
		return i, ok != complement
	}
	var to []rune
	set2 := map[rune]bool{}
	if len(f.rest) == 2 {
		to = expandSet(f.rest[1])
		if len(to) == 0 && translate {
			c.Errorf("SET2 must not be empty")
			return 1
		}
		for _, r := range to {
			set2[r] = true
		}
	}
	squeezed := func(r rune) bool {
		if !squeeze {
			return false
		}
		if len(f.rest) == 2 {
			return set2[r]
		}
		_, ok := in1(r)
		return ok
	}
	in, out := bufio.NewReader(c.Stdin), bufio.NewWriter(c.Stdout)
	defer func() { _ = out.Flush() }() // the reader is gone if this fails
	last := rune(-1)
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
			_ = in.UnreadRune() // a rune was just read
			b, _ := in.ReadByte()
			last = -1
			if out.WriteByte(b) != nil {
				return 0
			}
			continue
		}
		i, ok := in1(r)
		switch {
		case ok && del:
			continue
		case ok && translate && complement:
			// Every character out of SET1 becomes the last one of SET2.
			r = to[len(to)-1]
		case ok && translate:
			r = to[min(i, len(to)-1)]
		}
		if r == last && squeezed(r) {
			continue
		}
		last = r
		if _, err := out.WriteRune(r); err != nil {
			return 0
		}
	}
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
	out := bufio.NewWriter(c.Stdout)
	line := make([]byte, 0, 24)
	for i := first; step > 0 && i <= last || step < 0 && i >= last; i += step {
		if ctx.Err() != nil {
			return 1
		}
		line = append(strconv.AppendInt(line[:0], int64(i), 10), '\n')
		if _, err := out.Write(line); err != nil {
			return 0
		}
	}
	_ = out.Flush() // a reader that is gone does not make seq fail
	return 0
}
