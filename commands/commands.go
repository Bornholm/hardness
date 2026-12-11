// Package commands implements the usual file and text utilities in Go, on
// top of a virtual filesystem. They cover the common options only.
package commands

import (
	"context"
	"fmt"
	"strings"

	"github.com/bornholm/leash2/shell"
)

// All returns every command of the package, by name.
func All() map[string]shell.Command {
	return map[string]shell.Command{
		"basename": basename,
		"cat":      cat,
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
		fmt.Fprintln(c.Stdout, "Commands:", strings.Join(s.Commands(), " "))
		fmt.Fprintln(c.Stdout, "Shell builtins: cd pwd echo printf test read export set unset exit true false")
		return 0
	})
}
