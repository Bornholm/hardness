// Package commands implements the usual file and text utilities in Go, on
// top of a virtual filesystem. They cover the common options only.
package commands

import (
	"context"
	"fmt"
	"strings"

	"github.com/bornholm/hardness/shell"
)

// Options configures the commands.
type Options struct {
	// MaxSortBytes bounds the memory sort and tail give to the lines they
	// keep. Zero means DefaultMaxSortBytes.
	MaxSortBytes int
}

// All returns every command of the package, by name, with the default
// options.
func All() map[string]shell.Command { return New(Options{}) }

// New returns every command of the package, by name.
func New(o Options) map[string]shell.Command {
	if o.MaxSortBytes <= 0 {
		o.MaxSortBytes = DefaultMaxSortBytes
	}
	return map[string]shell.Command{
		"awk":      o.awk,
		"basename": basename,
		"cat":      cat,
		"comm":     comm,
		"date":     date,
		"du":       du,
		"nl":       nl,
		"paste":    paste,
		"realpath": realpath,
		"rev":      rev,
		"stat":     stat,
		"chmod":    chmod,
		"cp":       cp,
		"cut":      cut,
		"diff":     o.diff,
		"dirname":  dirname,
		"find":     find,
		"grep":     grep,
		"head":     head,
		"ls":       ls,
		"mkdir":    mkdir,
		"mv":       mv,
		"rm":       rm,
		"rmdir":    rmdir,
		"sed":      sed,
		"seq":      seq,
		"sort":     o.sort,
		"tail":     o.tail,
		"tee":      tee,
		"touch":    touch,
		"tr":       tr,
		"uniq":     uniq,
		"wc":       wc,
		"xargs":    xargs,
	}
}

// Register adds every command of the package to the shell, plus "help" and
// "which", with the default options.
func Register(s *shell.Shell) { RegisterWith(s, Options{}) }

// RegisterWith adds every command of the package to the shell, plus "help"
// and "which".
func RegisterWith(s *shell.Shell, o Options) {
	for name, cmd := range New(o) {
		s.Register(name, cmd)
	}
	// which prints each command a script can run, as command -v does, and
	// fails when one is missing. Like the which of a system, it does not see
	// the functions of the script. -a is accepted, there is one of each.
	s.Register("which", func(ctx context.Context, c *shell.Call) int {
		f, err := parseFlags(c.Args[1:], "as")
		if err != nil || len(f.rest) == 0 {
			c.Errorf("usage: which [-as] COMMAND...")
			return 2
		}
		code := 0
		for _, name := range f.rest {
			// A builtin runs before a command of the same name.
			found, ok := name, shell.IsRunnableBuiltin(name)
			if !ok {
				found, ok = s.Lookup(c.Dir, name)
			}
			switch {
			case !ok:
				code = 1
			case !f.has('s'):
				fmt.Fprintln(c.Stdout, found)
			}
		}
		return code
	})
	s.Register("help", func(ctx context.Context, c *shell.Call) int {
		var plain, described []string
		for _, name := range s.Commands() {
			// What the policy refuses is not on offer.
			if !s.Allowed(name) {
				continue
			}
			if s.Description(name) == "" {
				plain = append(plain, name)
			} else {
				described = append(described, name)
			}
		}
		fmt.Fprintln(c.Stdout, "Commands:", strings.Join(plain, " "))
		fmt.Fprintln(c.Stdout, "Shell builtins: cd pwd echo printf test read export set unset exit true false type command")
		if len(described) > 0 {
			fmt.Fprintln(c.Stdout, "More commands:")
			for _, name := range described {
				fmt.Fprintf(c.Stdout, "  %s: %s\n", name, s.Description(name))
			}
		}
		return 0
	})
}
