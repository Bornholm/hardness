package commands

import (
	"bufio"
	"bytes"
	"errors"
	"sync"
)

// The three ways awk runs other commands live here: system(cmd),
// print | "cmd" and "cmd" | getline. Each runs sh -c cmd through
// shell.Call.Exec: the policy of the shell applies to the commands of cmd,
// which count against its limit of commands, and the deadline holds.
//
// None runs at the same time as awk. print | "cmd" keeps what it is given
// until the stream is closed, or awk ends, then runs cmd on it; "cmd" |
// getline runs cmd at once and reads what it wrote. Both count against the
// memory of awk. For sort, the usual case, the output is the one of a real
// pipe; a command that writes as it reads shows its output at the close,
// not as awk prints.

// errAwkPipeFull is the error of a write past the memory of awk.
var errAwkPipeFull = errors.New("the output of the pipe is larger than the memory awk may use")

// runCommand runs cmd with sh -c and returns its exit status. stdout nil
// writes to the output of awk.
func (in *awkInterp) runCommand(cmd string, stdin []byte, stdout *awkCapped) int {
	if in.c.Exec == nil {
		in.fail("%q: this shell cannot run commands from awk", cmd)
	}
	// What awk printed comes before what the command prints.
	_ = in.stdout.Flush()
	if in.stderr != nil {
		_ = in.stderr.Flush()
	}
	out := in.c.Stdout
	if stdout != nil {
		out = stdout
	}
	code := in.c.Exec(in.ctx, []string{"sh", "-c", cmd}, bytes.NewReader(stdin), out, in.c.Stderr)
	if in.ctx.Err() != nil {
		in.fail("%q: the deadline passed", cmd)
	}
	return code
}

// system runs cmd and returns its exit status.
func (in *awkInterp) system(cmd string) int {
	return in.runCommand(cmd, nil, nil)
}

// pipeOutput returns the writer of print | cmd.
func (in *awkInterp) pipeOutput(cmd string) *bufio.Writer {
	if s, ok := in.streams[cmd]; ok {
		if s.w == nil {
			in.fail("'%s' is open for reading, not for writing", cmd)
		}
		return s.w
	}
	p := &awkPipeOut{in: in, cmd: cmd}
	p.out = awkCapped{in: in}
	w := bufio.NewWriter(&p.out)
	in.addStream(cmd, &awkStream{w: w, closer: p})
	return w
}

// pipeInput returns the reader of cmd | getline, or nil when cmd cannot
// start.
func (in *awkInterp) pipeInput(cmd string) *awkReader {
	if s, ok := in.streams[cmd]; ok {
		return s.r // nil if the command is open for output
	}
	out := &awkCapped{in: in}
	in.runCommand(cmd, nil, out)
	r := newAwkReader(bytes.NewReader(out.buf.Bytes()), awkRelease{in: in, n: out.buf.Len()})
	in.addStream(cmd, &awkStream{r: r})
	return r
}

// awkPipeOut runs its command on what print gave it, when closed.
type awkPipeOut struct {
	in  *awkInterp
	cmd string
	out awkCapped
}

func (p *awkPipeOut) Close() error {
	data := p.out.buf.Bytes()
	defer p.in.charge(-len(data))
	if p.in.runCommand(p.cmd, data, nil) != 0 {
		return errors.New("the command failed")
	}
	return nil
}

// awkCapped is a buffer that charges what it holds to the memory of awk.
// The commands of a pipeline write from goroutines of their own, while awk
// waits for them: hence the lock.
type awkCapped struct {
	in  *awkInterp
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *awkCapped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(p) > c.in.room() {
		return 0, errAwkPipeFull
	}
	c.in.charge(len(p))
	return c.buf.Write(p)
}

// awkRelease gives back the memory of the output of a command once read.
type awkRelease struct {
	in *awkInterp
	n  int
}

func (r awkRelease) Close() error {
	r.in.charge(-r.n)
	return nil
}
