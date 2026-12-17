// Package tools holds the commands of hardness-tools.wasm: archives, binary
// files and encodings. They run as a WebAssembly module that the host loads
// when a script first calls one of them, so they cost hardness.wasm nothing.
//
// The commands work on a vfs.FileSystem, as those of the commands package do,
// but without the shell: the module would otherwise carry the interpreter.
// cmd/hardness-tools runs them on the files the module sees through WASI.
package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"

	"github.com/bornholm/hardness/vfs"
)

// writeFlags opens a file to replace its content, readFlags to read it.
const (
	writeFlags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	readFlags  = os.O_RDONLY
)

// Call is one run of a command.
type Call struct {
	// Args holds the command name followed by its arguments.
	Args   []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Dir is the working directory, absolute.
	Dir string
	FS  vfs.FileSystem
}

// Path resolves p against the working directory.
func (c *Call) Path(p string) string {
	if path.IsAbs(p) {
		return vfs.Clean(p)
	}
	return vfs.Clean(path.Join(c.Dir, p))
}

// Errorf writes a "name: message" line to stderr.
func (c *Call) Errorf(format string, args ...any) {
	fmt.Fprintf(c.Stderr, "%s: %s\n", c.Args[0], fmt.Sprintf(format, args...))
}

// Command runs one call and returns its exit code.
type Command func(ctx context.Context, c *Call) int

// Info describes a command for the help of the shell.
type Info struct {
	Name        string
	Description string
}

var commands = map[string]struct {
	run         Command
	description string
}{
	"base64": {base64Cmd, "encode or decode base64"},
	"file":   {file, "tell the kind of a file"},
	"gunzip": {gunzip, "decompress gzip files"},
	"gzip":   {gzipCmd, "compress or decompress gzip files"},
	"od":     {od, "dump bytes in octal, hexadecimal or as characters"},
	"tar":    {tarCmd, "create, list or extract tar archives"},
	"unzip":  {unzip, "list, test or extract zip archives"},
	"xxd":    {xxd, "dump bytes in hexadecimal, or turn a dump back into bytes"},
	"zcat":   {zcat, "write gzip files decompressed"},
	"zip":    {zipCmd, "create or update zip archives"},
}

// List returns the commands, sorted by name.
func List() []Info {
	infos := make([]Info, 0, len(commands))
	for name, cmd := range commands {
		infos = append(infos, Info{Name: name, Description: cmd.description})
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
	return infos
}

// Run runs the command c.Args[0] names, by the base of that name.
func Run(ctx context.Context, c *Call) int {
	if len(c.Args) == 0 {
		fmt.Fprintln(c.Stderr, "hardness-tools: no command")
		return 2
	}
	name := path.Base(c.Args[0])
	name = strings.TrimSuffix(name, ".wasm")
	if name == "hardness-tools" {
		if len(c.Args) < 2 {
			fmt.Fprintf(c.Stderr, "usage: hardness-tools COMMAND [ARG]..., where COMMAND is one of %s\n", names())
			return 2
		}
		c.Args = c.Args[1:]
		name = path.Base(c.Args[0])
	}
	cmd, ok := commands[name]
	if !ok {
		fmt.Fprintf(c.Stderr, "hardness-tools: %s: no such command, it has %s\n", name, names())
		return 127
	}
	c.Args = append([]string{name}, c.Args[1:]...)
	return cmd.run(ctx, c)
}

func names() string {
	var out []string
	for _, info := range List() {
		out = append(out, info.Name)
	}
	return strings.Join(out, ", ")
}

// errText words an error the way the commands of a system do.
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
	case errors.Is(err, fs.ErrPermission):
		return "Permission denied"
	}
	return err.Error()
}

// flags holds the options parsed from a command line.
type flags struct {
	set    map[byte]bool
	values map[byte]string
	// order lists the options in the order they came, repeated ones included.
	order []byte
	rest  []string
}

func (f *flags) has(c byte) bool { return f.set[c] }

// parseFlags parses getopt-style short options. In spec, a letter followed by
// a colon takes a value. Options and operands may mix, as with GNU getopt,
// unless the spec starts with "+": then parsing stops at the first operand.
// "--" ends the options. long maps long options to the letter they stand for,
// "name=" for one that takes a value.
func parseFlags(args []string, spec string, long map[string]byte) (*flags, error) {
	inOrder := strings.HasPrefix(spec, "+")
	spec = strings.TrimPrefix(spec, "+")
	takesValue := map[byte]bool{}
	known := map[byte]bool{}
	for i := 0; i < len(spec); i++ {
		if spec[i] == ':' {
			continue
		}
		known[spec[i]] = true
		if i+1 < len(spec) && spec[i+1] == ':' {
			takesValue[spec[i]] = true
		}
	}
	f := &flags{set: map[byte]bool{}, values: map[byte]string{}}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			f.rest = append(f.rest, args[i+1:]...)
			return f, nil
		case strings.HasPrefix(arg, "--"):
			name, value, hasValue := strings.Cut(arg[2:], "=")
			c, ok := long[name]
			wantsValue := false
			if !ok {
				c, ok = long[name+"="]
				wantsValue = ok
			}
			if !ok {
				return nil, fmt.Errorf("unrecognized option '%s'", arg)
			}
			if wantsValue && !hasValue {
				if i+1 >= len(args) {
					return nil, fmt.Errorf("option '--%s' requires an argument", name)
				}
				i++
				value = args[i]
			} else if !wantsValue && hasValue {
				return nil, fmt.Errorf("option '--%s' doesn't allow an argument", name)
			}
			f.set[c] = true
			f.order = append(f.order, c)
			if wantsValue {
				f.values[c] = value
			}
		case len(arg) > 1 && arg[0] == '-':
			for j := 1; j < len(arg); j++ {
				c := arg[j]
				if !known[c] {
					return nil, fmt.Errorf("invalid option -- '%c'", c)
				}
				f.set[c] = true
				f.order = append(f.order, c)
				if !takesValue[c] {
					continue
				}
				if j+1 < len(arg) {
					f.values[c] = arg[j+1:]
				} else if i+1 < len(args) {
					i++
					f.values[c] = args[i]
				} else {
					return nil, fmt.Errorf("option requires an argument -- '%c'", c)
				}
				break
			}
		default:
			if inOrder {
				f.rest = append(f.rest, args[i:]...)
				return f, nil
			}
			f.rest = append(f.rest, arg)
		}
	}
	return f, nil
}

// openInput opens a named file, or stdin for "-".
func openInput(c *Call, name string) (io.ReadCloser, error) {
	if name == "-" {
		return io.NopCloser(c.Stdin), nil
	}
	p := c.Path(name)
	info, err := c.FS.Stat(p)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, vfs.ErrIsDir
	}
	return c.FS.OpenFile(p, os.O_RDONLY, 0)
}

// readAll returns the content of the file p.
func readAll(fsys vfs.FileSystem, p string) ([]byte, error) {
	return vfs.ReadFile(fsys, p)
}

// mkdirAll creates p and its parents.
func mkdirAll(fsys vfs.FileSystem, p string, perm fs.FileMode) error {
	p = vfs.Clean(p)
	if info, err := fsys.Stat(p); err == nil {
		if !info.IsDir() {
			return &fs.PathError{Op: "mkdir", Path: p, Err: vfs.ErrNotDir}
		}
		return nil
	}
	if parent := path.Dir(p); parent != p {
		if err := mkdirAll(fsys, parent, perm); err != nil {
			return err
		}
	}
	if err := fsys.Mkdir(p, perm); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// isClosedPipe tells that nobody reads the output any more.
func isClosedPipe(err error) bool {
	return errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE)
}
