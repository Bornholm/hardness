package interp

import (
	"context"
	"errors"
)

// LookupHandlerFunc tells type, command -v and command -V whether name runs
// a command that is not a builtin or a function, and what to print for it:
// a path, or the name itself for a command with no file. dir is the working
// directory of the script.
type LookupHandlerFunc func(ctx context.Context, dir, name string) (string, bool)

// LookupHandler sets how type and command -v find commands. Without it they
// look name up in $PATH on the disk of the machine, which a runner that
// executes no program of the machine has no use for.
func LookupHandler(f LookupHandlerFunc) RunnerOption {
	return func(r *Runner) error {
		r.lookupHandler = f
		return nil
	}
}

var errNotFound = errors.New("not found")

// lookPath finds name for type and command.
func (r *Runner) lookPath(ctx context.Context, name string) (string, error) {
	if r.lookupHandler == nil {
		return LookPathDir(r.Dir, r.writeEnv, name)
	}
	if p, ok := r.lookupHandler(ctx, r.Dir, name); ok {
		return p, nil
	}
	return "", errNotFound
}

// IsRunnableBuiltin tells whether name is a builtin that this interpreter
// runs: IsBuiltin also lists the builtins of POSIX and Bash it does not
// implement, which fail with "unimplemented builtin".
func IsRunnableBuiltin(name string) bool {
	switch name {
	case "bg", "fg", "jobs", "kill", "newgrp", "umask", "fc", "times", "bind", "caller",
		"compgen", "complete", "compopt", "disown", "enable", "history", "logout", "suspend", "ulimit":
		return false
	}
	return IsBuiltin(name)
}
