// Package wasi runs WebAssembly modules built for WASI preview 1, such as
// tools compiled with wasi-sdk, Rust or TinyGo, as commands of the shell.
//
// The host instantiates the module and runs it: the engine of the browser,
// or wazero next to the module of the shell. Every function of
// wasi_snapshot_preview1 the module calls comes back here, to
// Process.Call, which serves it from the filesystem of the shell. The
// module thereby sees the files a script sees, and nothing of the host:
// no network, no clock beyond the time of day, no other process.
//
// A module gets its standard input whole, read before it starts, and writes
// its output as it runs. Reading it first is what lets two modules run in a
// pipeline: while a module runs, the host is blocked in a call of the shell,
// and the shell must not wait in it for another command, which cannot run
// until the call returns. Writing does not wait for a module: the command that
// reads the output of one reads it before it starts, if it is a module, or
// is Go code of the shell.
package wasi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/bornholm/hardness/shell"
)

// Module names the module to run: one the host holds, by Name, or the
// content of a file, in Code.
type Module struct {
	Name string
	Code []byte
	// Hash is the SHA-256 of Code, in hexadecimal: the key under which a
	// host keeps the module compiled.
	Hash string
}

// FromCode returns the module whose content is code.
func FromCode(code []byte) Module {
	sum := sha256.Sum256(code)
	return Module{Code: code, Hash: hex.EncodeToString(sum[:])}
}

// Host runs modules.
type Host interface {
	// RunModule instantiates m and calls its _start function. For each
	// function of wasi_snapshot_preview1 the module calls, the host calls
	// p.Call with its index in Functions, its arguments and the memory of
	// the module, and stops the module when Call says so. It returns once
	// the module has ended, with an error when the module could not start
	// or trapped.
	RunModule(ctx context.Context, m Module, p *Process) error
}

// ErrStopped is returned by Host.RunModule when the host stopped the module
// itself, because its deadline passed.
var ErrStopped = errors.New("the module was stopped")

// MaxStdin bounds the input of a module.
const MaxStdin = 16 << 20

// Magic is how the content of a WebAssembly module starts.
const Magic = "\x00asm"

// Command returns the shell command that runs the module of the host named
// name.
func Command(host Host, name string) shell.Command {
	return func(ctx context.Context, c *shell.Call) int {
		return Run(ctx, host, Module{Name: name}, c)
	}
}

// Run runs a module as the command c, and returns its exit code.
func Run(ctx context.Context, host Host, m Module, c *shell.Call) int {
	if host == nil {
		c.Errorf("this shell cannot run WebAssembly modules")
		return 126
	}
	stdin, err := io.ReadAll(io.LimitReader(c.Stdin, MaxStdin+1))
	if err != nil {
		c.Errorf("could not read the input: %v", err)
		return 1
	}
	if len(stdin) > MaxStdin {
		c.Errorf("the input is larger than %d bytes, the limit of a module", MaxStdin)
		return 1
	}
	// PWD says the working directory, which the exported PWD of the shell
	// may not: the Go runtime keeps the first of two, wasi-libc the last.
	var env []string
	if c.Environ != nil {
		for _, kv := range c.Environ() {
			if !strings.HasPrefix(kv, "PWD=") {
				env = append(env, kv)
			}
		}
	}
	env = append(env, "PWD="+c.Dir)
	p := NewProcess(ctx, ProcessOptions{
		Args:   c.Args,
		Env:    env,
		FS:     c.FS,
		Dir:    c.Dir,
		Stdin:  bytes.NewReader(stdin),
		Stdout: c.Stdout,
		Stderr: c.Stderr,
	})
	defer p.closeAll()
	err = host.RunModule(ctx, m, p)
	switch {
	case p.exited:
		return int(p.exitCode & 0xff)
	case ctx.Err() != nil || errors.Is(err, ErrStopped):
		// The shell reports the deadline.
		return 124
	case err != nil:
		text := err.Error()
		if !strings.Contains(text, "module") {
			text = "the module failed: " + text
		}
		c.Errorf("%s", text)
		if p.started {
			return 134 // as a process that aborted
		}
		return 126
	}
	return 0
}

// String describes m for messages.
func (m Module) String() string {
	if m.Name != "" {
		return m.Name
	}
	return fmt.Sprintf("module %.12s", m.Hash)
}
