package syntax

// MaxNesting bounds how deep the commands, the words and the expressions of
// a script nest. Each level takes a few Go calls, and Go on WebAssembly
// makes each a call of the engine: V8 runs out of call stack near 900
// levels of parentheses, and the module cannot be called again after that.
// Bash scripts seldom nest more than a few dozen levels.
const MaxNesting = 256

// enter counts one level of nesting, and reports an error past MaxNesting.
// Each enter is followed by a leave, whatever it returns.
func (p *Parser) enter() bool {
	p.nesting++
	if p.nesting > MaxNesting {
		p.curErr("nested more than %d levels deep", MaxNesting)
		return false
	}
	return true
}

func (p *Parser) leave() { p.nesting-- }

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
		p.curErr("nested more than %d levels deep", MaxNesting)
		return false
	}
	return true
}
