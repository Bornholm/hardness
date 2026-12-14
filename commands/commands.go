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

// Register adds every command of the package to the shell, plus "help", with
// the default options.
func Register(s *shell.Shell) { RegisterWith(s, Options{}) }

// RegisterWith adds every command of the package to the shell, plus "help".
func RegisterWith(s *shell.Shell, o Options) {
	for name, cmd := range New(o) {
		s.Register(name, cmd)
	}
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
		fmt.Fprintln(c.Stdout, "Shell builtins: cd pwd echo printf test read export set unset exit true false")
		if len(described) > 0 {
			fmt.Fprintln(c.Stdout, "More commands:")
			for _, name := range described {
				fmt.Fprintf(c.Stdout, "  %s: %s\n", name, s.Description(name))
			}
		}
		return 0
	})
}
