package shell

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/bornholm/hardness/third_party/mvdan-sh/expand"
	"github.com/bornholm/hardness/third_party/mvdan-sh/interp"
	"github.com/bornholm/hardness/third_party/mvdan-sh/syntax"
	"github.com/bornholm/hardness/vfs"
)

// scriptDepthCost is what running a script takes from Options.MaxDepth, on
// top of the calls it is nested in: a script has its own interpreter, whose
// calls nest inside those of its parent on the same stack. It also makes a
// script that runs itself end with an error.
const scriptDepthCost = 4

type usedDepthKey struct{}

// runScript runs a script the way a child shell would: it gets the exported
// variables and the working directory of its parent, its own positional
// parameters, and whatever it sets or defines is gone when it ends. options
// are set-style options such as -e.
func (s *Shell) runScript(ctx context.Context, c *Call, name string, src io.Reader, options, args []string) int {
	used, _ := ctx.Value(usedDepthKey{}).(int)
	used += interp.HandlerCtx(ctx).FuncDepth() + scriptDepthCost
	if used >= s.opts.MaxDepth {
		fmt.Fprintf(c.Stderr, "hardness: %s: calls nested over the limit of %d\n", name, s.opts.MaxDepth)
		return 126
	}
	ctx = context.WithValue(ctx, usedDepthKey{}, used)

	if s.opts.MaxScriptBytes > 0 || len(s.opts.Blocked) > 0 {
		// The policy reads the text, so the text is read first: one byte
		// more than the limit tells a script that is over it.
		limited := src
		if s.opts.MaxScriptBytes > 0 {
			limited = io.LimitReader(src, int64(s.opts.MaxScriptBytes)+1)
		}
		text, err := io.ReadAll(limited)
		if err != nil {
			fmt.Fprintf(c.Stderr, "%s: %v\n", name, err)
			return 1
		}
		if reason := s.refused(string(text)); reason != "" {
			fmt.Fprintf(c.Stderr, "hardness: %s: %s\n", name, reason)
			return 126
		}
		src = bytes.NewReader(text)
	}
	file, err := syntax.NewParser().Parse(src, name)
	if err != nil {
		fmt.Fprintf(c.Stderr, "%s: syntax error: %v\n", name, err)
		return 2
	}
	if reason := unsupported(file); reason != "" {
		fmt.Fprintf(c.Stderr, "hardness: %s: %s\n", name, reason)
		return 2
	}

	var env []string
	interp.HandlerCtx(ctx).Env.Each(func(name string, vr expand.Variable) bool {
		if vr.Exported && vr.IsSet() && vr.Kind == expand.String {
			env = append(env, name+"="+vr.Str)
		}
		return true
	})
	params := append(append(append([]string{}, options...), "--"), args...)
	runner, err := interp.New(
		interp.Env(expand.ListEnviron(env...)),
		interp.Dir(c.Dir),
		interp.Params(params...),
		interp.StdIO(c.Stdin, c.Stdout, c.Stderr),
		interp.ExecHandlers(s.execMiddleware),
		interp.OpenHandler(s.open),
		interp.ReadDirHandler2(s.readDir),
		interp.StatHandler(s.stat),
		interp.LookupHandler(s.lookup),
		interp.Limits(s.opts.MaxValueBytes, s.opts.MaxWords, s.opts.MaxDepth-used),
	)
	if err != nil {
		fmt.Fprintf(c.Stderr, "%s: %v\n", name, err)
		return 2
	}
	if err := runner.Run(ctx, file); err != nil {
		var status interp.ExitStatus
		switch {
		case errors.As(err, &status):
			return int(status)
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
			// The parent shell reports the timeout.
			s.mu.Lock()
			s.scriptTimedOut = true
			s.mu.Unlock()
			return 124
		case errors.Is(err, errTooManyCommands):
			// The shell that was given the script reports it.
			return 126
		default:
			fmt.Fprintf(c.Stderr, "%s: %v\n", name, err)
			return 1
		}
	}
	return 0
}

// sh is the sh and bash command: sh FILE [ARG...], sh -c SCRIPT [NAME ARG...],
// or a script on the standard input.
func (s *Shell) sh(ctx context.Context, c *Call) int {
	args := c.Args[1:]
	var options []string
	command := false
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		option := args[0]
		args = args[1:]
		if option == "--" {
			break
		}
		if option == "-c" {
			command = true
			continue
		}
		options = append(options, option)
		if option == "-o" && len(args) > 0 {
			options = append(options, args[0])
			args = args[1:]
		}
	}
	switch {
	case command:
		if len(args) == 0 {
			c.Errorf("-c: option requires an argument")
			return 2
		}
		// What follows the script is $0, then the positional parameters.
		name, rest := c.Args[0], args[1:]
		if len(rest) > 0 {
			name, rest = rest[0], rest[1:]
		}
		return s.runScript(ctx, c, name, strings.NewReader(args[0]), options, rest)
	case len(args) == 0:
		return s.runScript(ctx, c, c.Args[0], c.Stdin, options, nil)
	}
	data, err := vfs.ReadFile(c.FS, c.Path(args[0]))
	if err != nil {
		c.Errorf("%s: cannot open the script", args[0])
		return 127
	}
	return s.runScript(ctx, c, args[0], bytes.NewReader(data), options, args[1:])
}

// runFile runs a script named by its path, as in ./build.sh. The file must be
// executable and, if it names an interpreter, that must be a shell.
func (s *Shell) runFile(ctx context.Context, c *Call) int {
	name := c.Args[0]
	p := c.Path(name)
	info, err := c.FS.Stat(p)
	switch {
	case err != nil:
		fmt.Fprintf(c.Stderr, "hardness: %s: no such file or directory\n", name)
		return 127
	case info.IsDir():
		fmt.Fprintf(c.Stderr, "hardness: %s: is a directory\n", name)
		return 126
	case info.Mode()&0o111 == 0:
		fmt.Fprintf(c.Stderr, "hardness: %s: permission denied (run chmod +x %s, or sh %s)\n", name, name, name)
		return 126
	}
	data, err := vfs.ReadFile(c.FS, p)
	if err != nil {
		fmt.Fprintf(c.Stderr, "hardness: %s: %v\n", name, err)
		return 126
	}
	if interpreter := shebang(data); interpreter != "" && !isShell(interpreter) {
		fmt.Fprintf(c.Stderr, "hardness: %s: there is no %s here, only shell scripts can run\n", name, interpreter)
		return 126
	}
	return s.runScript(ctx, c, name, bytes.NewReader(data), nil, c.Args[1:])
}

// isWasmFile tells whether the file at p holds a WebAssembly module.
func (s *Shell) isWasmFile(p string) bool {
	f, err := s.fs.OpenFile(vfs.Clean(p), os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }() // read only
	head := make([]byte, 4)
	n, _ := io.ReadFull(f, head)
	return n == 4 && string(head) == "\x00asm"
}

// runWasmFile runs an executable file that holds a WebAssembly module.
func (s *Shell) runWasmFile(ctx context.Context, c *Call) int {
	name := c.Args[0]
	p := c.Path(name)
	info, err := c.FS.Stat(p)
	switch {
	case err != nil:
		fmt.Fprintf(c.Stderr, "hardness: %s: no such file or directory\n", name)
		return 127
	case info.Mode()&0o111 == 0:
		fmt.Fprintf(c.Stderr, "hardness: %s: permission denied (run chmod +x %s)\n", name, name)
		return 126
	case s.opts.RunWasm == nil:
		fmt.Fprintf(c.Stderr, "hardness: %s: this shell cannot run WebAssembly modules\n", name)
		return 126
	}
	code, err := vfs.ReadFile(c.FS, p)
	if err != nil {
		fmt.Fprintf(c.Stderr, "hardness: %s: %v\n", name, err)
		return 126
	}
	return s.opts.RunWasm(ctx, c, code)
}

// shebang returns the name of the interpreter a script asks for, or "".
func shebang(data []byte) string {
	if !bytes.HasPrefix(data, []byte("#!")) {
		return ""
	}
	line, _ := bufio.NewReader(bytes.NewReader(data[2:])).ReadString('\n')
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	// "#!/usr/bin/env bash" names bash.
	if path.Base(fields[0]) == "env" {
		for _, field := range fields[1:] {
			if !strings.HasPrefix(field, "-") {
				return path.Base(field)
			}
		}
		return ""
	}
	return path.Base(fields[0])
}

func isShell(name string) bool {
	switch name {
	case "sh", "bash", "dash", "ash":
		return true
	}
	return false
}
