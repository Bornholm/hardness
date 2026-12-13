package syntax

import (
	"errors"
	"io"
	"strings"
)

// MaxNesting bounds how deep the commands, the words and the expressions of
// a script nest. Each level takes a few Go calls, and Go on WebAssembly
// makes each a call of the engine: V8 runs out of call stack near 900
// levels of parentheses, and the module cannot be called again after that.
// Bash scripts seldom nest more than a few dozen levels. A chained ternary,
// a ? b : c ? ..., counts one level per ternary but makes two nodes: 256 of
// them still pass with half the default stack of V8.
const MaxNesting = 256

// nestingText starts the message of the error enter reports.
const nestingText = "nested more than"

// IsNestingError reports whether err is the error of a script or an
// expression nested past MaxNesting.
func IsNestingError(err error) bool {
	var pe ParseError
	return errors.As(err, &pe) && strings.HasPrefix(pe.Text, nestingText)
}

// enter counts one level of nesting, and reports an error past MaxNesting.
// Each enter is followed by a leave, whatever it returns.
func (p *Parser) enter() bool {
	p.nesting++
	if p.nesting > MaxNesting {
		p.curErr(nestingText+" %d levels deep", MaxNesting)
		return false
	}
	return true
}

func (p *Parser) leave() { p.nesting-- }

// wholeArithm parses a whole expression, as in parentheses or in the index
// of an array, two levels deeper. It goes down every level of precedence,
// some fifteen calls, where a block or an operator takes a few: measured
// once the Go stack of the module has grown, so that no call is unwound, V8
// with half its default stack holds 128 nested parentheses and 250 blocks.
func (p *Parser) wholeArithm(parse func(bool) ArithmExpr, compact bool) ArithmExpr {
	p.nesting++
	defer func() { p.nesting-- }()
	return p.nestedArithm(parse, compact)
}

// nestedArithm parses an expression one level deeper.
func (p *Parser) nestedArithm(parse func(bool) ArithmExpr, compact bool) ArithmExpr {
	defer p.leave()
	if !p.enter() {
		return nil
	}
	return parse(compact)
}

// enterChain counts one more command of a list joined by &&, || or a pipe.
// The parser builds such a list in a loop, but as a tree that leans left:
// the interpreter recurses once per command. *chain counts the levels to
// leave once the list is read.
func (p *Parser) enterChain(chain *int) bool {
	*chain++
	p.nesting++
	if p.nesting > MaxNesting {
		p.curErr(nestingText+" %d levels deep", MaxNesting)
		return false
	}
	return true
}

// ArithmChainWeight is the number of operators of a flat arithmetic chain,
// such as 1+1+...+1, that count as one level of nesting. The interpreter
// evaluates such a chain in a loop, but the tree leans left, one node per
// operator, and syntax.Walk and the printer recurse once per node: V8 runs
// out of call stack near 4000 operators once the Go stack of the module has
// grown, with half its default stack. One chain of operators of the same
// precedence, along the left spine the walkers recurse on, holds at most
// MaxNesting × ArithmChainWeight = 2048 operators; operators of a higher
// precedence form chains of their own, each counted the same way.
const ArithmChainWeight = 8

// enterArithmChain counts one operator of a flat arithmetic chain, and a
// level of nesting every ArithmChainWeight operators. *ops counts the
// operators; the caller leaves *ops / ArithmChainWeight levels once the chain
// is read.
func (p *Parser) enterArithmChain(ops *int) bool {
	if *ops++; *ops%ArithmChainWeight != 0 {
		return true
	}
	return p.enter()
}

// ArithmeticAt parses an arithmetic expression as [Parser.Arithmetic] does,
// as if it already sat depth levels deep: the interpreter evaluates the
// value of a variable at the bottom of an expression that may nest close to
// MaxNesting itself, and the two add up on the call stack.
//
// Unlike [Parser.Arithmetic], the expression must take all of r: Bash refuses
// the value "1 2", where Arithmetic stops after 1.
func (p *Parser) ArithmeticAt(r io.Reader, depth int) (ArithmExpr, error) {
	p.reset()
	p.nesting = depth
	p.f = &File{}
	p.src = r
	p.rune()
	p.quote = arithmExpr
	p.next()
	expr := p.arithmExpr(false)
	if p.err == nil && p.tok != _EOF {
		text := p.tok.String()
		if p.val != "" {
			text = p.val
		}
		p.curErr("%#q does not continue the expression", text)
	}
	return expr, p.err
}
