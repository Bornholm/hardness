// Package commands implements the usual file and text utilities in Go, on
// top of a virtual filesystem. They cover the common options only.
package commands

import (
	"context"
	"fmt"
	"strings"

	"github.com/bornholm/hardness/shell"
)

// All returns every command of the package, by name.
func All() map[string]shell.Command {
	return map[string]shell.Command{
		"basename": basename,
		"cat":      cat,
		"chmod":    chmod,
		"cp":       cp,
		"cut":      cut,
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
		"sort":     sortCmd,
		"tail":     tail,
		"tee":      tee,
		"touch":    touch,
		"tr":       tr,
		"uniq":     uniq,
		"wc":       wc,
	}
}

// Register adds every command of the package to the shell, plus "help".
func Register(s *shell.Shell) {
	for name, cmd := range All() {
		s.Register(name, cmd)
	}
	s.Register("help", func(ctx context.Context, c *shell.Call) int {
		var plain, described []string
		for _, name := range s.Commands() {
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
