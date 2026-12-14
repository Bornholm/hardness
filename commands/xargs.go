package commands

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/bornholm/hardness/shell"
)

// xargsMaxLine is the default bound on the length of one command line built
// by xargs, the arguments and a byte after each, as GNU's -s default.
const xargsMaxLine = 128 << 10

// errXargsStop ends xargs at once, as GNU does when a command exits with 255.
var errXargsStop = errors.New("stop")

type xargsOptions struct {
	maxArgs   int    // -n, 0 for no bound
	maxLines  int    // -L, 0 for none
	replace   string // -I, "" for none
	delim     byte   // -d or -0
	hasDelim  bool
	noEmpty   bool // -r
	trace     bool // -t
	maxLine   int  // -s
	eof       string
	hasEOF    bool
	inputFile string // -a
}

func xargs(ctx context.Context, c *shell.Call) int {
	o := xargsOptions{maxLine: xargsMaxLine}
	args := c.Args[1:]
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			args = args[1:]
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			break
		}
		value := func(rest string) (string, bool) {
			if rest != "" {
				return rest, true
			}
			if len(args) < 2 {
				c.Errorf("option requires an argument -- '%c'", arg[1])
				return "", false
			}
			args = args[1:]
			return args[0], true
		}
		number := func(rest string, min int) (int, bool) {
			v, ok := value(rest)
			if !ok {
				return 0, false
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < min {
				c.Errorf("invalid number \"%s\" for -%c option", v, arg[1])
				return 0, false
			}
			return n, true
		}
		var ok = true
		switch {
		case arg == "--null":
			o.delim, o.hasDelim = 0, true
		case arg == "--no-run-if-empty":
			o.noEmpty = true
		case arg == "--verbose":
			o.trace = true
		case strings.HasPrefix(arg, "--"):
			c.Errorf("unrecognized option '%s'", arg)
			return 1
		default:
			switch rest := arg[2:]; arg[1] {
			case '0':
				o.delim, o.hasDelim = 0, true
				if rest != "" {
					args = append([]string{"-" + rest}, args[1:]...)
					continue
				}
			case 'r':
				o.noEmpty = true
				if rest != "" {
					args = append([]string{"-" + rest}, args[1:]...)
					continue
				}
			case 't':
				o.trace = true
				if rest != "" {
					args = append([]string{"-" + rest}, args[1:]...)
					continue
				}
			case 'o':
				// The command reads the terminal, of which there is none:
				// it gets an empty input, as every command xargs runs.
			case 'x', 'p':
				// -x has nothing to check below the line bound; -p needs a
				// terminal to ask on.
				if arg[1] == 'p' {
					c.Errorf("-p is not supported: there is no terminal to ask on")
					return 1
				}
			case 'n':
				o.maxArgs, ok = number(rest, 1)
			case 'L':
				o.maxLines, ok = number(rest, 1)
			case 's':
				o.maxLine, ok = number(rest, 1)
				if ok && o.maxLine > xargsMaxLine {
					o.maxLine = xargsMaxLine
				}
			case 'P':
				// Commands run one after the other: there is no parallelism
				// to give, and the output is the same.
				_, ok = number(rest, 0)
			case 'I':
				o.replace, ok = value(rest)
				o.maxLines = 1
			case 'i':
				o.replace = "{}"
				if rest != "" {
					o.replace = rest
				}
				o.maxLines = 1
			case 'd':
				var v string
				if v, ok = value(rest); ok {
					o.delim, ok = parseDelim(v)
					o.hasDelim = true
					if !ok {
						c.Errorf("invalid input delimiter specification %s: the delimiter must be either a single character or an escape sequence starting with \\.", v)
					}
				}
			case 'E':
				o.eof, ok = value(rest)
				o.hasEOF = o.eof != ""
			case 'a':
				o.inputFile, ok = value(rest)
			default:
				c.Errorf("invalid option -- '%c'", arg[1])
				return 1
			}
		}
		if !ok {
			return 1
		}
		args = args[1:]
	}
	command := args
	if len(command) == 0 {
		command = []string{"echo"}
	}
	if o.replace != "" && o.maxArgs > 0 {
		o.maxArgs = 0 // as GNU: -I takes one line, whatever -n says
	}

	input := c.Stdin
	if o.inputFile != "" {
		f, err := c.FS.OpenFile(c.Path(o.inputFile), 0, 0)
		if err != nil {
			c.Errorf("Cannot open input file '%s': %s", o.inputFile, errText(err))
			return 1
		}
		defer func() { _ = f.Close() }() // read only
		input = f
	}
	x := &xargsRun{ctx: ctx, c: c, o: o, command: command}
	err := x.read(bufio.NewReaderSize(input, 64<<10))
	switch {
	case errors.Is(err, errXargsStop):
	case err != nil:
		c.Errorf("%s", err)
		if x.status == 0 {
			x.status = 1
		}
	}
	return x.status
}

// parseDelim reads the argument of -d: one byte, or an escape such as \n,
// \t, \0, \x41 or \101.
func parseDelim(v string) (byte, bool) {
	if len(v) == 1 {
		return v[0], true
	}
	if len(v) < 2 || v[0] != '\\' {
		return 0, false
	}
	switch v[1:] {
	case "n":
		return '\n', true
	case "t":
		return '\t', true
	case "r":
		return '\r', true
	case "a":
		return '\a', true
	case "b":
		return '\b', true
	case "f":
		return '\f', true
	case "v":
		return '\v', true
	case "\\":
		return '\\', true
	}
	base, digits := 8, v[1:]
	if v[1] == 'x' {
		base, digits = 16, v[2:]
	}
	n, err := strconv.ParseUint(digits, base, 8)
	if err != nil || digits == "" {
		return 0, false
	}
	return byte(n), true
}

type xargsRun struct {
	ctx     context.Context
	c       *shell.Call
	o       xargsOptions
	command []string
	// batch holds the arguments read for the next command, lines the input
	// lines they came from, and size the length of the command line.
	batch  []string
	lines  int
	size   int
	ran    bool
	status int
}

// read splits the input into arguments and runs the command on batches of
// them.
func (x *xargsRun) read(r *bufio.Reader) error {
	base := 0
	for _, a := range x.command {
		base += len(a) + 1
	}
	if x.o.replace == "" && base > x.o.maxLine {
		return fmt.Errorf("argument list too long")
	}
	x.size = base
	for {
		if err := x.ctx.Err(); err != nil {
			return err
		}
		arg, lineEnd, err := x.next(r)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if arg != nil {
			if x.o.hasEOF && *arg == x.o.eof {
				break
			}
			if err := x.add(*arg, base); err != nil {
				return err
			}
		}
		if lineEnd && arg != nil {
			x.lines++
			if x.o.maxLines > 0 && x.lines >= x.o.maxLines {
				if err := x.flush(base); err != nil {
					return err
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if len(x.batch) > 0 || (!x.ran && !x.o.noEmpty && x.o.replace == "") {
		return x.flush(base)
	}
	return nil
}

// add appends an argument to the batch, running the command first when the
// argument would not fit.
func (x *xargsRun) add(arg string, base int) error {
	if x.o.replace == "" && x.size+len(arg)+1 > x.o.maxLine {
		if len(x.batch) == 0 {
			return fmt.Errorf("argument line too long")
		}
		if err := x.flush(base); err != nil {
			return err
		}
		if x.size+len(arg)+1 > x.o.maxLine {
			return fmt.Errorf("argument line too long")
		}
	}
	x.batch = append(x.batch, arg)
	x.size += len(arg) + 1
	if x.o.maxArgs > 0 && len(x.batch) >= x.o.maxArgs {
		return x.flush(base)
	}
	return nil
}

// flush runs the command on the batch.
func (x *xargsRun) flush(base int) error {
	argv := append([]string{}, x.command...)
	if x.o.replace != "" {
		line := strings.Join(x.batch, " ")
		size := 0
		for i, a := range argv {
			if !strings.Contains(a, x.o.replace) {
				size += len(a) + 1
				continue
			}
			n := strings.Count(a, x.o.replace)
			if len(a)+n*len(line) > x.o.maxLine {
				return fmt.Errorf("argument line too long")
			}
			argv[i] = strings.ReplaceAll(a, x.o.replace, line)
			size += len(argv[i]) + 1
		}
		if size > x.o.maxLine {
			return fmt.Errorf("argument line too long")
		}
	} else {
		argv = append(argv, x.batch...)
	}
	x.batch, x.lines, x.size, x.ran = x.batch[:0], 0, base, true
	if x.o.trace {
		fmt.Fprintln(x.c.Stderr, strings.Join(argv, " "))
	}
	if x.c.Exec == nil {
		x.c.Errorf("%s: no shell to run commands with", argv[0])
		x.status = 126
		return errXargsStop
	}
	code := x.c.Exec(x.ctx, argv, strings.NewReader(""), x.c.Stdout, x.c.Stderr)
	switch {
	case code == 255:
		x.c.Errorf("%s: exited with status 255; aborting", argv[0])
		x.status = 124
		return errXargsStop
	case code == 126 || code == 127:
		x.status = code
		return errXargsStop
	case code != 0:
		x.status = 123
	}
	return x.ctx.Err()
}

// next reads one argument. lineEnd tells that a line ended after it, for -L;
// a nil argument with a nil error is a blank line or a delimiter run.
func (x *xargsRun) next(r *bufio.Reader) (arg *string, lineEnd bool, err error) {
	if x.o.hasDelim {
		var b strings.Builder
		for {
			ch, err := r.ReadByte()
			if err != nil {
				if b.Len() == 0 {
					return nil, true, err
				}
				s := b.String()
				return &s, true, err
			}
			if ch == x.o.delim {
				s := b.String()
				return &s, true, nil
			}
			if b.Len() >= MaxLineBytes {
				return nil, false, fmt.Errorf("argument line too long")
			}
			b.WriteByte(ch)
		}
	}
	if x.o.replace != "" {
		// -I takes whole lines, without their leading blanks.
		var b strings.Builder
		started := false
		for {
			ch, err := r.ReadByte()
			if err != nil || ch == '\n' {
				if err != nil && !started {
					return nil, true, err
				}
				s := b.String()
				if !started {
					return nil, true, err
				}
				return &s, true, err
			}
			if !started && (ch == ' ' || ch == '\t') {
				continue
			}
			started = true
			if b.Len() >= MaxLineBytes {
				return nil, false, fmt.Errorf("argument line too long")
			}
			b.WriteByte(ch)
		}
	}
	// Blanks separate arguments; quotes and backslashes protect them.
	var b strings.Builder
	have := false
	var quote byte
	for {
		ch, err := r.ReadByte()
		if err != nil {
			if quote != 0 {
				kind := "single"
				if quote == '"' {
					kind = "double"
				}
				return nil, false, fmt.Errorf("unmatched %s quote; by default quotes are special to xargs unless you use the -0 option", kind)
			}
			if !have {
				return nil, true, err
			}
			s := b.String()
			return &s, true, err
		}
		if b.Len() >= MaxLineBytes {
			return nil, false, fmt.Errorf("argument line too long")
		}
		switch {
		case quote != 0:
			switch ch {
			case quote:
				quote = 0
			case '\n':
				kind := "single"
				if quote == '"' {
					kind = "double"
				}
				return nil, false, fmt.Errorf("unmatched %s quote; by default quotes are special to xargs unless you use the -0 option", kind)
			default:
				b.WriteByte(ch)
			}
		case ch == '\'' || ch == '"':
			quote, have = ch, true
		case ch == '\\':
			next, err := r.ReadByte()
			if err != nil {
				s := b.String()
				return &s, true, err
			}
			b.WriteByte(next)
			have = true
		case ch == ' ' || ch == '\t' || ch == '\n':
			if have {
				s := b.String()
				if ch == '\n' {
					return &s, true, nil
				}
				// As in GNU xargs, blanks at the end of a line continue it
				// on the next one, for -L.
				return &s, false, nil
			}
		default:
			b.WriteByte(ch)
			have = true
		}
	}
}
