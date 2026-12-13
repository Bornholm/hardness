// Added by hardness: Bash evaluates the value of a variable named in an
// arithmetic expression as an expression of its own, where upstream reads
// only a number. x='1+2'; echo $((x)) prints 3.

package expand

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bornholm/hardness/third_party/mvdan-sh/syntax"
)

// MaxArithmDepth bounds how deep an arithmetic expression nests, through the
// values of the variables it names as well: x='x+1'; echo $((x)) stops there,
// as Bash does at its own limit. It matches syntax.MaxNesting, for the same
// reason: each level is a few calls of the engine under WebAssembly.
const MaxArithmDepth = syntax.MaxNesting

// ArithmDepthError is returned for an expression that nests deeper than
// MaxArithmDepth. The interpreter stops the script there, as it does for the
// other limits, and as Bash does.
type ArithmDepthError struct {
	Limit int
}

func (e ArithmDepthError) Error() string {
	return fmt.Sprintf("expression recursion level exceeded (%d levels)", e.Limit)
}

// MaxArithmWork bounds the bytes of the operands and of the values of
// variables that arithmetic expressions read, parses and evaluate between two
// calls of [Config.ResetArithmWork]: the interpreter makes one per command,
// where it checks the deadline, so that echo $((x)) $((x)) ... shares one
// budget. The depth alone does not bound
// the work: v1='v0+v0'; v2='v1+v1'; ... evaluates v0 2^n times within one
// command, which the deadline of the script, checked between commands, cannot
// interrupt.
const MaxArithmWork = 256 << 10

// ArithmWorkError is returned for an expression that reads more than
// MaxArithmWork bytes of operands and values. The interpreter stops the script there.
type ArithmWorkError struct {
	Limit int
}

func (e ArithmWorkError) Error() string {
	return fmt.Sprintf("arithmetic expression reads more than %d bytes of values", e.Limit)
}

// ResetArithmWork starts a new budget of MaxArithmWork bytes.
func (cfg *Config) ResetArithmWork() { cfg.arithmWork = 0 }

// chargeArithm counts n more bytes read by the current expression, and
// returns ArithmWorkError past MaxArithmWork.
func (cfg *Config) chargeArithm(n int) error {
	if cfg.arithmWork += n; cfg.arithmWork > MaxArithmWork {
		return ArithmWorkError{Limit: MaxArithmWork}
	}
	return nil
}

// arithmChain evaluates a binary operation. A flat chain such as 1+1+...+1
// is a tree that leans left, one node per operator: it is walked with a loop,
// so that its length takes neither the call stack nor MaxArithmDepth, as it
// takes no level of nesting from the parser. Operands are evaluated left to
// right, as upstream does.
func (cfg *Config) arithmChain(expr *syntax.BinaryArithm) (int, error) {
	spine := []*syntax.BinaryArithm{expr}
	for {
		x, ok := spine[len(spine)-1].X.(*syntax.BinaryArithm)
		if !ok || !plainBinary(x.Op) {
			break
		}
		spine = append(spine, x)
	}
	left, err := Arithm(cfg, spine[len(spine)-1].X)
	if err != nil {
		return 0, err
	}
	for i := len(spine) - 1; i >= 0; i-- {
		right, err := Arithm(cfg, spine[i].Y)
		if err != nil {
			return 0, err
		}
		if left, err = binArit(spine[i].Op, left, right); err != nil {
			return 0, err
		}
	}
	return left, nil
}

// plainBinary reports whether Arithm evaluates op by evaluating both
// operands, then binArit: not an assignment nor the ternary operator.
func plainBinary(op syntax.BinAritOperator) bool {
	switch op {
	case syntax.Assgn, syntax.AddAssgn, syntax.SubAssgn,
		syntax.MulAssgn, syntax.QuoAssgn, syntax.RemAssgn,
		syntax.AndAssgn, syntax.OrAssgn, syntax.XorAssgn,
		syntax.ShlAssgn, syntax.ShrAssgn,
		syntax.TernQuest, syntax.TernColon:
		return false
	}
	return true
}

// arithmVar returns the value of the variable name in an arithmetic
// expression. A name that holds another name is followed, as upstream does; a
// value that is neither a name nor a number is evaluated as an expression.
//
// Unlike Bash, a value may not hold $ or `: Bash reports an error for both,
// except inside the index of an array, where it runs a command substitution
// it finds there. Here it is always an error.
func (cfg *Config) arithmVar(name string) (int, error) {
	str := name
	for i := 0; syntax.ValidName(str); i++ {
		val := cfg.envGet(str)
		if val == "" || i >= maxNameRefDepth {
			// An unset variable, or a chain too long to follow, counts as 0.
			return 0, nil
		}
		// Every value read is scanned, as a name, a number or an
		// expression: a value of 16 MiB named by each of 4096 operands
		// would otherwise be read 4096 times within one command.
		if err := cfg.chargeArithm(len(val)); err != nil {
			return 0, err
		}
		str = val
	}
	trimmed := strings.TrimSpace(str)
	if trimmed == "" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return int(n), nil
	}
	if strings.ContainsAny(str, "$`") {
		return 0, fmt.Errorf("%s: arithmetic syntax error: operand expected", trimmed)
	}
	// The levels of the expression and of the value share one budget.
	expr, err := syntax.NewParser().ArithmeticAt(strings.NewReader(str), cfg.arithmDepth)
	if syntax.IsNestingError(err) {
		// x='x+1' nests one level more each time it is evaluated.
		return 0, ArithmDepthError{Limit: MaxArithmDepth}
	}
	if err != nil {
		return 0, fmt.Errorf("%s: arithmetic syntax error: %w", trimmed, err)
	}
	if expr == nil {
		return 0, nil
	}
	return Arithm(cfg, expr)
}
