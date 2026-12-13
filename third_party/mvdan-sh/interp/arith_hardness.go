// Added by hardness: arithmetic errors and integer tests as in Bash.

package interp

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/bornholm/hardness/third_party/mvdan-sh/expand"
	"github.com/bornholm/hardness/third_party/mvdan-sh/syntax"
)

// arithmOK evaluates expr for (( )), let, for (( )) and the index of an
// array assignment. An error is printed and the command fails with 1, as in
// Bash; only a limit or an unset variable under set -u stops the script.
// Within a word, $((...)), the error goes to expandErr, which stops it.
func (r *Runner) arithmOK(expr syntax.ArithmExpr) (int, bool) {
	n, err := expand.Arithm(r.ecfg, expr)
	if err == nil {
		return n, true
	}
	if isLimitError(err) || errors.As(err, &expand.UnsetParameterError{}) {
		r.expandErr(err)
		return 0, false
	}
	r.errf("%v\n", err)
	r.exit.code = 1
	return 0, false
}

// arithmIndex evaluates the index of an array assignment, a[i]=x. As in
// Bash, an error there stops the script, as one in $((...)) does.
func (r *Runner) arithmIndex(expr syntax.ArithmExpr) (int, bool) {
	n, err := expand.Arithm(r.ecfg, expr)
	r.expandErr(err)
	return n, err == nil
}

// arrayIndex evaluates the index of an element of the indexed array name, of
// length elements. As in Bash, a negative index counts from the end, and one
// before the first element stops the script, as does one over the limit on
// the length of an array.
func (r *Runner) arrayIndex(name string, expr syntax.ArithmExpr, length int) (int, bool) {
	k, ok := r.arithmIndex(expr)
	if !ok {
		return 0, false
	}
	if k < 0 {
		if k += length; k < 0 {
			r.expandErr(expand.ArithmError{Err: fmt.Errorf("%s: bad array subscript", name)})
			return 0, false
		}
	}
	return k, !r.indexTooLarge(name, k)
}

func isIntTest(op syntax.BinTestOperator) bool {
	switch op {
	case syntax.TsEql, syntax.TsNeq, syntax.TsLeq, syntax.TsGeq, syntax.TsLss, syntax.TsGtr:
		return true
	}
	return false
}

// intTest compares x and y for -eq and the like. [[ ]] evaluates each side as
// an expression, as Bash does: [[ x -eq 3 ]] reads the variable x. test and
// [ take integers only, and fail with 2 on anything else, where upstream
// read it as 0.
func (r *Runner) intTest(op syntax.BinTestOperator, xs, ys string, classic bool) string {
	x, ok := r.testInt(xs, classic)
	if !ok {
		return ""
	}
	y, ok := r.testInt(ys, classic)
	if !ok {
		return ""
	}
	var result bool
	switch op {
	case syntax.TsEql:
		result = x == y
	case syntax.TsNeq:
		result = x != y
	case syntax.TsLeq:
		result = x <= y
	case syntax.TsGeq:
		result = x >= y
	case syntax.TsLss:
		result = x < y
	case syntax.TsGtr:
		result = x > y
	}
	if result {
		return "1"
	}
	return ""
}

func (r *Runner) testInt(s string, classic bool) (int, bool) {
	if classic {
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			r.errf("%s: integer expression expected\n", s)
			r.testFailed = true
			return 0, false
		}
		return int(n), true
	}
	n, err := expand.ArithmText(r.ecfg, s)
	if err != nil {
		if isLimitError(err) {
			r.expandErr(err)
		} else {
			r.errf("%v\n", err)
		}
		return 0, false
	}
	return n, true
}
