package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/bornholm/leash2/shell"
	"github.com/bornholm/leash2/vfs"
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
		var r io.Reader
		if name == "-" {
			r = c.Stdin
		} else {
			f, err := c.FS.OpenFile(c.Path(name), os.O_RDONLY, 0)
			if err != nil {
				c.Errorf("%s: %s", name, errText(err))
				code = 1
				continue
			}
			if info, _ := f.Stat(); info.IsDir() {
				c.Errorf("%s: Is a directory", name)
				code = 1
				continue
			}
			r = f
		}
		if err := fn(name, r); err != nil {
			// A closed pipe downstream ends the command quietly.
			if errors.Is(err, io.ErrClosedPipe) {
				return code
			}
			c.Errorf("%s: %s", name, errText(err))
			code = 1
		}
	}
	return code
}

func cat(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "n")
	if err != nil {
		c.Errorf("%v", err)
		return 2
	}
	line := 0
	return eachInput(c, f.rest, func(name string, r io.Reader) error {
		if !f.has('n') {
			_, err := io.Copy(c.Stdout, r)
			return err
		}
		return eachLine(r, func(text string) error {
			line++
			_, err := fmt.Fprintf(c.Stdout, "%6d\t%s\n", line, text)
			return err
		})
	})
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

func ls(ctx context.Context, c *shell.Call) int {
	f, err := parseFlags(c.Args[1:], "la1Rh")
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
		fmt.Fprintf(c.Stdout, "%s %8d %s %s\n", info.Mode(), info.Size(), info.ModTime().Format("Jan _2 15:04"), name)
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
		if header {
			fmt.Fprintf(c.Stdout, "%s:\n", target)
		}
		entries, _ := c.FS.ReadDir(p)
		var dirs []string
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".") && !f.has('a') {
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
	for i, target := range targets {
		if i > 0 {
			fmt.Fprintln(c.Stdout)
		}
		list(target, len(targets) > 1 || f.has('R'))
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
			err = c.FS.MkdirAll(p, 0o755)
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
		if err := c.FS.RemoveAll(p); err != nil {
			c.Errorf("cannot remove '%s': %s", name, errText(err))
			code = 1
		}
	}
	return code
}

func touch(ctx context.Context, c *shell.Call) int {
	code := 0
	for _, name := range c.Args[1:] {
		if err := c.FS.Touch(c.Path(name)); err != nil {
			c.Errorf("cannot touch '%s': %s", name, errText(err))
			code = 1
		}
	}
	return code
}

// destination returns where src lands when copied or moved to dst: inside dst
// when dst is a directory, dst itself otherwise.
func destination(c *shell.Call, src, dst string) string {
	if info, err := c.FS.Stat(dst); err == nil && info.IsDir() {
		return path.Join(dst, path.Base(src))
	}
	return dst
}

func copyTree(fsys *vfs.FS, src, dst string) error {
	info, err := fsys.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		data, err := fsys.ReadFile(src)
		if err != nil {
			return err
		}
		return fsys.WriteFile(dst, data, info.Mode())
	}
	if err := fsys.MkdirAll(dst, info.Mode()); err != nil {
		return err
	}
	entries, err := fsys.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := copyTree(fsys, path.Join(src, entry.Name()), path.Join(dst, entry.Name())); err != nil {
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
		if err := copyTree(c.FS, src, target); err != nil {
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
	fmt.Fprintln(c.Stdout, path.Dir(c.Args[1]))
	return 0
}
