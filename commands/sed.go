package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strconv"
	"strings"

	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// sedAddress selects lines: a line number, $ for the last line, a regular
// expression, or +N lines after the start of a range.
type sedAddress struct {
	line int
	re   *regexp.Regexp
	plus int
	kind byte // 'n', '$', '/', '+'
}

func (a *sedAddress) matches(lineNo int, line string, last bool) bool {
	switch a.kind {
	case 'n':
		return lineNo == a.line
	case '$':
		return last
	case '/':
		return a.re.MatchString(line)
	}
	return false
}

// sedCommand is one command of a sed script, with the lines it applies to.
type sedCommand struct {
	from, to *sedAddress
	negate   bool
	name     byte // s, y, p, d, q, or { for a block
	exit     int  // of q
	block    []*sedCommand
	from2to  map[rune]rune // of y

	re     *regexp.Regexp
	repl   string
	global bool
	nth    int
	print  bool

	// State of a from,to range.
	inRange bool
	start   int
}

// selects tells whether the command applies to a line, and follows ranges.
func (c *sedCommand) selects(lineNo int, line string, last bool) bool {
	return c.inside(lineNo, line, last) != c.negate
}

func (c *sedCommand) inside(lineNo int, line string, last bool) bool {
	if c.from == nil {
		return true
	}
	if c.to == nil {
		return c.from.matches(lineNo, line, last)
	}
	if !c.inRange {
		if !c.from.matches(lineNo, line, last) {
			return false
		}
		c.inRange, c.start = true, lineNo
		// A range whose end is a line already passed is that one line.
		if c.to.kind == 'n' && c.to.line <= lineNo || c.to.kind == '+' && c.to.plus == 0 {
			c.inRange = false
		}
		return true
	}
	switch c.to.kind {
	case 'n':
		c.inRange = lineNo < c.to.line
	case '+':
		c.inRange = lineNo < c.start+c.to.plus
	default:
		c.inRange = !c.to.matches(lineNo, line, last)
	}
	return true
}

// substitute applies an s command and tells whether it changed the line.
func (c *sedCommand) substitute(line string) (string, bool) {
	limit := -1
	if !c.global && c.nth <= 1 {
		limit = 1
	}
	matches := c.re.FindAllStringSubmatchIndex(line, limit)
	first := max(c.nth, 1)
	var out []byte
	done, changed := 0, false
	for i, m := range matches {
		if n := i + 1; n < first || n > first && !c.global {
			continue
		}
		out = append(out, line[done:m[0]]...)
		out = c.re.ExpandString(out, c.repl, line, m)
		done, changed = m[1], true
	}
	if !changed {
		return line, false
	}
	return string(append(out, line[done:]...)), true
}

// sedParser reads the commands of a sed script.
type sedParser struct {
	src      string
	pos      int
	extended bool
}

func (p *sedParser) skip(chars string) {
	for p.pos < len(p.src) && strings.IndexByte(chars, p.src[p.pos]) >= 0 {
		p.pos++
	}
}

func (p *sedParser) number() (int, bool) {
	start := p.pos
	for p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9' {
		p.pos++
	}
	if start == p.pos {
		return 0, false
	}
	n, err := strconv.Atoi(p.src[start:p.pos])
	return n, err == nil
}

// exitCode reads the exit code of q, keeping its low byte as an exit status
// does: q1000 exits with 232, as in GNU sed, whatever the number of digits.
func (p *sedParser) exitCode() int {
	code := 0
	for ; p.pos < len(p.src) && p.src[p.pos] >= '0' && p.src[p.pos] <= '9'; p.pos++ {
		code = (code*10 + int(p.src[p.pos]-'0')) & 0xff
	}
	return code
}

// until reads up to the next delim that no backslash escapes, and moves past
// it. An escaped delim loses its backslash; a "\n" becomes a line break.
func (p *sedParser) until(delim byte) (string, bool) {
	var out strings.Builder
	for ; p.pos < len(p.src); p.pos++ {
		ch := p.src[p.pos]
		switch {
		case ch == '\\' && p.pos+1 < len(p.src) && p.src[p.pos+1] == delim:
			out.WriteByte(delim)
			p.pos++
		case ch == '\\' && p.pos+1 < len(p.src):
			out.WriteByte(ch)
			out.WriteByte(p.src[p.pos+1])
			p.pos++
		case ch == delim:
			p.pos++
			return out.String(), true
		default:
			out.WriteByte(ch)
		}
	}
	return "", false
}

func (p *sedParser) address(second bool) (*sedAddress, error) {
	if p.pos >= len(p.src) {
		return nil, nil
	}
	switch ch := p.src[p.pos]; {
	case ch == '$':
		p.pos++
		return &sedAddress{kind: '$'}, nil
	case ch == '/':
		p.pos++
		expr, ok := p.until('/')
		if !ok {
			return nil, errors.New("unterminated address regex")
		}
		re, err := compileRegex(expr, p.extended, false)
		if err != nil {
			return nil, fmt.Errorf("invalid pattern: %v", err)
		}
		return &sedAddress{kind: '/', re: re}, nil
	case ch == '+' && second:
		p.pos++
		n, ok := p.number()
		if !ok {
			return nil, errors.New("expected a number after +")
		}
		return &sedAddress{kind: '+', plus: n}, nil
	case ch >= '0' && ch <= '9':
		n, ok := p.number()
		if !ok {
			return nil, errors.New("invalid line number")
		}
		return &sedAddress{kind: 'n', line: n}, nil
	}
	return nil, nil
}

func (p *sedParser) parse() ([]*sedCommand, error) {
	cmds, err := p.commands(false)
	if err == nil && p.pos < len(p.src) {
		err = errors.New("unexpected '}'")
	}
	return cmds, err
}

// commands reads commands to the end of the script, or to the } that closes
// the block they are in.
func (p *sedParser) commands(inBlock bool) ([]*sedCommand, error) {
	var cmds []*sedCommand
	for {
		p.skip(" \t\n;")
		if p.pos >= len(p.src) {
			if inBlock {
				return nil, errors.New("unmatched '{'")
			}
			return cmds, nil
		}
		if p.src[p.pos] == '}' {
			if inBlock {
				p.pos++
			}
			return cmds, nil
		}
		cmd := &sedCommand{}
		var err error
		if cmd.from, err = p.address(false); err != nil {
			return nil, err
		}
		if cmd.from != nil && p.pos < len(p.src) && p.src[p.pos] == ',' {
			p.pos++
			if cmd.to, err = p.address(true); err != nil {
				return nil, err
			}
			if cmd.to == nil {
				return nil, errors.New("unexpected ','")
			}
		}
		p.skip(" \t")
		if p.pos < len(p.src) && p.src[p.pos] == '!' {
			cmd.negate = true
			p.pos++
			p.skip(" \t")
		}
		if p.pos >= len(p.src) {
			return nil, errors.New("missing command")
		}
		cmd.name = p.src[p.pos]
		p.pos++
		switch cmd.name {
		case 'p', 'd':
		case 'q':
			p.skip(" \t")
			cmd.exit = p.exitCode()
		case 's':
			if err := p.substitution(cmd); err != nil {
				return nil, err
			}
		case 'y':
			if err := p.transliteration(cmd); err != nil {
				return nil, err
			}
		case '{':
			if cmd.block, err = p.commands(true); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unsupported command '%c' (s, y, p, d, q and blocks are implemented)", cmd.name)
		}
		p.skip(" \t")
		if p.pos < len(p.src) && strings.IndexByte(";\n}", p.src[p.pos]) < 0 {
			return nil, fmt.Errorf("extra characters after command '%c'", cmd.name)
		}
		cmds = append(cmds, cmd)
	}
}

func (p *sedParser) substitution(cmd *sedCommand) error {
	if p.pos >= len(p.src) || p.src[p.pos] == '\n' || p.src[p.pos] == '\\' {
		return errors.New("unterminated 's' command")
	}
	delim := p.src[p.pos]
	p.pos++
	expr, ok := p.until(delim)
	if !ok {
		return errors.New("unterminated 's' command")
	}
	repl, ok := p.until(delim)
	if !ok {
		return errors.New("unterminated 's' command")
	}
	ignoreCase := false
	for p.pos < len(p.src) && strings.IndexByte(";\n \t}", p.src[p.pos]) < 0 {
		switch ch := p.src[p.pos]; {
		case ch == 'g':
			cmd.global = true
		case ch == 'p':
			cmd.print = true
		case ch == 'i' || ch == 'I':
			ignoreCase = true
		case ch >= '1' && ch <= '9':
			cmd.nth, _ = p.number()
			continue
		default:
			return fmt.Errorf("unknown option to 's': '%c'", ch)
		}
		p.pos++
	}
	re, err := compileRegex(expr, p.extended, ignoreCase)
	if err != nil {
		return fmt.Errorf("invalid pattern: %v", err)
	}
	cmd.re, cmd.repl = re, sedReplacement(repl)
	return nil
}

func (p *sedParser) transliteration(cmd *sedCommand) error {
	if p.pos >= len(p.src) || p.src[p.pos] == '\n' || p.src[p.pos] == '\\' {
		return errors.New("unterminated 'y' command")
	}
	delim := p.src[p.pos]
	p.pos++
	from, ok1 := p.until(delim)
	to, ok2 := p.until(delim)
	if !ok1 || !ok2 {
		return errors.New("unterminated 'y' command")
	}
	unescape := strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\\`, `\`)
	source, target := []rune(unescape.Replace(from)), []rune(unescape.Replace(to))
	if len(source) != len(target) {
		return errors.New("strings for 'y' command are different lengths")
	}
	cmd.from2to = map[rune]rune{}
	for i, r := range source {
		cmd.from2to[r] = target[i]
	}
	return nil
}

// sedReplacement converts a sed replacement (&, \1, \n) to the syntax of
// Regexp.Expand (${0}, ${1}).
func sedReplacement(repl string) string {
	var out strings.Builder
	for i := 0; i < len(repl); i++ {
		switch ch := repl[i]; {
		case ch == '\\' && i+1 < len(repl) && repl[i+1] >= '0' && repl[i+1] <= '9':
			out.WriteString("${" + string(repl[i+1]) + "}")
			i++
		case ch == '\\' && i+1 < len(repl) && repl[i+1] == 'n':
			out.WriteByte('\n')
			i++
		case ch == '\\' && i+1 < len(repl) && repl[i+1] == 't':
			out.WriteByte('\t')
			i++
		case ch == '\\' && i+1 < len(repl):
			if repl[i+1] == '$' {
				out.WriteByte('$')
			}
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

// sedRun applies the commands to a stream of lines. It holds one line back,
// since $ needs to know which line is the last.
type sedRun struct {
	cmds   []*sedCommand
	quiet  bool
	w      io.Writer
	lineNo int

	pending, pendingEnd string
	hasPending          bool
	quit                bool
	exit                int // of the q command that ended the run
	// missingEnd is set once a line without a line end was printed: the
	// end is added if something else follows.
	missingEnd bool
}

// emit prints a line. Only the last line of the input can lack its end.
func (s *sedRun) emit(line, end string) error {
	if s.missingEnd {
		line = "\n" + line
	}
	s.missingEnd = end == ""
	_, err := io.WriteString(s.w, line+end)
	return err
}

func (s *sedRun) feed(r io.Reader) error {
	if s.quit {
		return nil
	}
	return eachRawLine(r, func(line, end string) error {
		if s.hasPending {
			if err := s.process(s.pending, s.pendingEnd, false); err != nil {
				return err
			}
		}
		s.pending, s.pendingEnd, s.hasPending = line, end, true
		return nil
	})
}

// finish processes the line held back, which is the last one.
func (s *sedRun) finish() error {
	if !s.hasPending || s.quit {
		return nil
	}
	s.hasPending = false
	if err := s.process(s.pending, s.pendingEnd, true); err != nil && err != errStop {
		return err
	}
	return nil
}

// apply runs commands on a line. It tells whether the line was deleted.
func (s *sedRun) apply(cmds []*sedCommand, line *string, end string, last bool) (deleted bool, err error) {
	for _, cmd := range cmds {
		if !cmd.selects(s.lineNo, *line, last) {
			continue
		}
		switch cmd.name {
		case 's':
			changed := false
			if *line, changed = cmd.substitute(*line); changed && cmd.print {
				err = s.emit(*line, end)
			}
		case 'y':
			*line = strings.Map(func(r rune) rune {
				if to, ok := cmd.from2to[r]; ok {
					return to
				}
				return r
			}, *line)
		case 'p':
			err = s.emit(*line, end)
		case 'd':
			return true, nil
		case 'q':
			s.quit, s.exit = true, cmd.exit
		case '{':
			deleted, err = s.apply(cmd.block, line, end, last)
		}
		if deleted || err != nil || s.quit {
			return deleted, err
		}
	}
	return false, nil
}

func (s *sedRun) process(line, end string, last bool) error {
	s.lineNo++
	deleted, err := s.apply(s.cmds, &line, end, last)
	if deleted || err != nil {
		return err
	}
	if !s.quiet {
		if err := s.emit(line, end); err != nil {
			return err
		}
	}
	if s.quit {
		s.hasPending = false
		return errStop
	}
	return nil
}

// sed supports the commands s, y, p, d, q and { } blocks, with the addresses N, $, /RE/,
// FROM,TO and FROM,+N, and ! to negate them: sed [-n] [-E] [-i] [-e SCRIPT]...
// [FILE...]. Commands are separated by ; or line breaks. s takes the flags g,
// p, i and a number. Patterns are POSIX ones, without backreferences.
func sed(ctx context.Context, c *shell.Call) int {
	var scripts, names []string
	inPlace, quiet, extended, explicit := false, false, false, false
	args := c.Args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			names = append(names, args[i+1:]...)
			i = len(args)
		case len(arg) > 1 && arg[0] == '-' && arg[len(arg)-1] == 'e' && strings.Trim(arg[1:len(arg)-1], "inErs") == "" && i+1 < len(args):
			// -e SCRIPT, with other options in front of it as in -ne.
			inPlace = inPlace || strings.Contains(arg, "i")
			quiet = quiet || strings.Contains(arg, "n")
			extended = extended || strings.ContainsAny(arg, "Er")
			i++
			scripts = append(scripts, args[i])
			explicit = true
		case len(arg) > 1 && arg[0] == '-' && strings.Trim(arg[1:], "inErs") == "":
			inPlace = inPlace || strings.Contains(arg, "i")
			quiet = quiet || strings.Contains(arg, "n")
			extended = extended || strings.ContainsAny(arg, "Er")
		case len(arg) > 1 && arg[0] == '-':
			c.Errorf("invalid option '%s'", arg)
			return 1
		case len(scripts) == 0 && !explicit:
			scripts = append(scripts, arg)
		default:
			names = append(names, arg)
		}
	}
	if len(scripts) == 0 {
		c.Errorf("usage: sed [-n] [-E] [-i] SCRIPT [FILE...]")
		return 1
	}
	parse := func() ([]*sedCommand, error) {
		p := sedParser{src: strings.Join(scripts, "\n"), extended: extended}
		return p.parse()
	}
	if _, err := parse(); err != nil {
		c.Errorf("%v", err)
		return 1
	}
	if !inPlace {
		// The files make one stream: line numbers go on from one to the next.
		cmds, _ := parse()
		run := &sedRun{cmds: cmds, quiet: quiet, w: c.Stdout}
		code := eachInput(c, names, func(name string, r io.Reader) error {
			if err := run.feed(r); err != nil && err != errStop {
				return err
			}
			return nil
		})
		if err := run.finish(); err != nil {
			return 1
		}
		if code != 0 {
			return 2
		}
		return run.exit
	}
	code := 0
	for _, name := range names {
		p := c.Path(name)
		data, err := vfs.ReadFile(c.FS, p)
		if err != nil {
			c.Errorf("can't read %s: %s", name, errText(err))
			code = 2
			continue
		}
		cmds, _ := parse()
		var out strings.Builder
		run := &sedRun{cmds: cmds, quiet: quiet, w: &out}
		err = run.feed(strings.NewReader(string(data)))
		if err == nil || err == errStop {
			err = run.finish()
		}
		if err != nil {
			c.Errorf("can't edit %s: %s", name, errText(err))
			code = 2
			continue
		}
		mode := fs.FileMode(0o644)
		if info, err := c.FS.Stat(p); err == nil {
			mode = info.Mode().Perm()
		}
		if err := vfs.WriteFile(c.FS, p, []byte(out.String()), mode); err != nil {
			c.Errorf("can't write %s: %s", name, errText(err))
			code = 2
		}
	}
	return code
}
