// Added by hardness: bounds on what a script can make the interpreter hold in
// memory. Upstream has none, since a real shell leaves that to the system.

package interp

import (
	"errors"
	"fmt"
	"io"

	"github.com/bornholm/hardness/third_party/mvdan-sh/expand"
)

// limits bounds what one script can make the runner hold. A zero field means
// no bound.
type limits struct {
	// valueBytes bounds the size of one variable, array included, and the
	// output of one command substitution.
	valueBytes int
	// words bounds the words of one brace expansion and the length of an
	// indexed array.
	words int
	// depth bounds how deep calls of functions, eval and source nest.
	depth int
}

// Limits bounds the memory a script can take: valueBytes for one variable or
// one command substitution, words for one brace expansion or one indexed
// array, depth for nested calls of functions, eval and source. A script that goes over one of them
// stops with an error. Zero means no bound.
func Limits(valueBytes, words, depth int) RunnerOption {
	return func(r *Runner) error {
		r.limits = limits{valueBytes: valueBytes, words: words, depth: depth}
		return nil
	}
}

// LimitError is the error of a script stopped by one of the [Limits].
type LimitError struct {
	What  string
	Limit int
	Unit  string
}

func (e LimitError) Error() string {
	return fmt.Sprintf("%s over the limit of %d %s", e.What, e.Limit, e.Unit)
}

func varSize(vr expand.Variable) int {
	size := len(vr.Str)
	for _, s := range vr.List {
		size += len(s) + 16
	}
	for k, s := range vr.Map {
		size += len(k) + len(s) + 32
	}
	return size
}

// valueTooLarge stops the script when vr is over the limit on values.
func (r *Runner) valueTooLarge(name string, vr expand.Variable) bool {
	if r.limits.valueBytes <= 0 || varSize(vr) <= r.limits.valueBytes {
		return false
	}
	r.exit.fatal(LimitError{What: "variable " + name, Limit: r.limits.valueBytes, Unit: "bytes"})
	return true
}

// indexTooLarge stops the script when index is over the limit on words.
func (r *Runner) indexTooLarge(name string, index int) bool {
	if r.limits.words <= 0 || index < r.limits.words {
		return false
	}
	r.exit.fatal(LimitError{What: "array " + name, Limit: r.limits.words, Unit: "elements"})
	return true
}

// tooDeep stops the script when calls of functions, eval and source nest over
// the limit.
func (r *Runner) tooDeep(name string) bool {
	if r.limits.depth <= 0 || r.funcDepth < r.limits.depth {
		return false
	}
	r.exit.fatal(LimitError{What: "calls of " + name, Limit: r.limits.depth, Unit: "nested calls"})
	return true
}

// FuncDepth tells how deep the calls of functions, eval and source are nested
// around the command being run.
func (hc HandlerContext) FuncDepth() int {
	return hc.runner.funcDepth
}

// substWriter fails once a command substitution has printed more than the
// limit on values.
type substWriter struct {
	w     io.Writer
	left  int
	limit int
	over  bool
}

func (r *Runner) limitSubst(w io.Writer) *substWriter {
	return &substWriter{w: w, left: r.limits.valueBytes, limit: r.limits.valueBytes}
}

func (s *substWriter) Write(p []byte) (int, error) {
	if s.limit > 0 {
		if len(p) > s.left {
			s.over = true
			return 0, s.err()
		}
		s.left -= len(p)
	}
	return s.w.Write(p)
}

func (s *substWriter) err() error {
	return LimitError{What: "command substitution", Limit: s.limit, Unit: "bytes"}
}

func isLimitError(err error) bool {
	return errors.As(err, &LimitError{}) || errors.As(err, &expand.BraceLimitError{}) || errors.As(err, &expand.ArithmDepthError{}) ||
		errors.As(err, &expand.ArithmWorkError{}) || errors.As(err, &expand.ArrayIndexError{})
}

// PanicError is the fatal error of a script whose left side of a pipe
// panicked, in the interpreter or in a command.
type PanicError struct {
	Value any
}

func (e PanicError) Error() string {
	return fmt.Sprintf("internal error: %v", e.Value)
}

// EndScript forgets what upstream keeps from one Run to the next and that
// belongs to one script: the EXIT and ERR traps, and the options changed
// with set, among which -n would leave a runner that runs nothing. It also
// puts back what a script ended by a panic did not: the depth of calls, and
// being in a function or a sourced file.
func (r *Runner) EndScript() {
	r.callbackExit, r.callbackErr = "", ""
	r.opts = r.origOpts
	r.funcDepth, r.inFunc, r.inSource = 0, false, false
}

// redirErr prints and returns the error of a redirection the interpreter does
// not support.
func (r *Runner) redirErr(format string, a ...any) error {
	err := fmt.Errorf(format, a...)
	r.errf("%v\n", err)
	return err
}
