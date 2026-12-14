package commands

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"regexp"
	"strings"

	"github.com/bornholm/hardness/shell"
)

// awkEnvNames are the names ENVIRON holds from the start. The shell gives
// commands a lookup, not a list: ENVIRON["NAME"] looks any other name up the
// first time, and for (k in ENVIRON) lists only the names known so far.
var awkEnvNames = []string{"HOME", "PATH", "PWD", "USER", "TMPDIR", "SHELL", "LANG", "LC_ALL", "TERM"}

// awk is POSIX awk: awk [-F fs] [-v var=value]... [-f progfile | 'program']
// [file | var=value]... It runs in bounded time, memory and stack: a
// program stops with exit status 2 at the deadline of the script, past the
// memory of o.MaxSortBytes, or when it nests too deep. system(),
// print | cmd and cmd | getline run sh -c cmd through the shell, under its
// policy and its limit of commands: see awk_exec.go.
func (o Options) awk(ctx context.Context, c *shell.Call) int {
	var progFiles, assigns []string
	fs, hasFS := "", false
	args := c.Args[1:]
	i := 0
	for ; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			i++
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			break
		}
		opt := arg[1]
		if opt != 'F' && opt != 'v' && opt != 'f' {
			c.Errorf("invalid option '%s'", arg)
			c.Errorf("usage: awk [-F fs] [-v var=value] [-f progfile | 'program'] [file ...]")
			return 1
		}
		value := arg[2:]
		if value == "" {
			if i+1 >= len(args) {
				c.Errorf("option -%c needs an argument", opt)
				return 1
			}
			i++
			value = args[i]
		}
		switch opt {
		case 'F':
			fs, hasFS = value, true
		case 'v':
			if name, _, ok := strings.Cut(value, "="); !ok || name == "" {
				c.Errorf("invalid -v argument '%s': not var=value", value)
				return 2
			}
			assigns = append(assigns, value)
		case 'f':
			progFiles = append(progFiles, value)
		}
	}
	args = args[i:]
	var src string
	if len(progFiles) > 0 {
		var parts []string
		for _, name := range progFiles {
			text, err := readProgramFile(c.FS, c.Path(name))
			if err != nil {
				c.Errorf("can't open source file '%s' for reading: %s", name, errText(err))
				return 2
			}
			parts = append(parts, text)
		}
		src = strings.Join(parts, "\n")
	} else {
		if len(args) == 0 {
			c.Errorf("usage: awk [-F fs] [-v var=value] [-f progfile | 'program'] [file ...]")
			return 1
		}
		src, args = args[0], args[1:]
	}
	prog, err := awkParse(src)
	if err != nil {
		c.Errorf("%v", err)
		// As gawk: 1 for a syntax error, 2 for a call to a function that
		// is not defined.
		var se *awkSyntaxError
		if errors.As(err, &se) && se.fatal {
			return 2
		}
		return 1
	}
	in := newAwkInterp(ctx, c, prog, o.MaxSortBytes)
	return in.start(fs, hasFS, assigns, args)
}

func newAwkInterp(ctx context.Context, c *shell.Call, prog *awkProgram, budget int) *awkInterp {
	in := &awkInterp{
		ctx:     ctx,
		c:       c,
		prog:    prog,
		budget:  budget,
		globals: make([]awkCell, prog.nglobals),
		stdout:  bufio.NewWriterSize(c.Stdout, 32<<10),
		streams: map[string]*awkStream{},
		regexes: map[string]*regexp.Regexp{},
		rnd:     rand.New(rand.NewSource(0)),
		stdin:   newAwkReader(c.Stdin, nil),
	}
	g := in.globals
	g[gNR].v = awkNumber(0)
	g[gFNR].v = awkNumber(0)
	g[gFS].v = awkString(" ")
	g[gOFS].v = awkString(" ")
	g[gORS].v = awkString("\n")
	g[gRS].v = awkString("\n")
	g[gSUBSEP].v = awkString("\x1c")
	g[gRSTART].v = awkNumber(0)
	g[gRLENGTH].v = awkNumber(-1)
	g[gCONVFMT].v = awkString("%.6g")
	g[gOFMT].v = awkString("%.6g")
	g[gENVIRON].arr = newAwkArray()
	g[gENVIRON].arr.env = true
	g[gARGV].arr = newAwkArray()
	return in
}

// start sets the variables of the command line up and runs the program.
func (in *awkInterp) start(fs string, hasFS bool, assigns, operands []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(*awkError)
			if !ok {
				panic(r)
			}
			in.c.Errorf("%s", e.msg)
			code = 2
		}
	}()
	if hasFS {
		in.setCell(&in.globals[gFS], "FS", awkString(awkUnescape(fs)))
	}
	if in.c.Getenv != nil {
		for _, name := range awkEnvNames {
			if value := in.c.Getenv(name); value != "" {
				in.store(in.globals[gENVIRON].arr, name, awkInput(value))
			}
		}
	}
	argv := in.globals[gARGV].arr
	in.store(argv, "0", awkString("awk"))
	for i, arg := range operands {
		in.store(argv, fmt.Sprint(i+1), awkInput(arg))
	}
	in.globals[gARGC].v = awkNumber(float64(len(operands) + 1))
	for _, a := range assigns {
		if !in.assignOperand(a) {
			in.fail("invalid -v argument '%s'", a)
		}
	}
	return in.run()
}
