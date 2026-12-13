// Added by hardness: Bash expands the words of an arithmetic expression as
// text before it parses the expression, so that n=x; echo $(( $n = 4 ))
// assigns x. The parser accepts a word that expands where a name is
// expected; the interpreter checks the text it expands to.

package syntax

// wordExpands reports whether w holds an expansion, such as $n, "$n" or
// $(cmd), other than the index of an array named without $, a[i].
func wordExpands(w *Word) bool {
	for _, part := range w.Parts {
		switch part := part.(type) {
		case *Lit:
		case *ParamExp:
			if !part.nakedIndex() {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// expandsInArithm reports whether tok starts a word that expands, after ++
// or -- in an arithmetic expression: ++$n increments the variable n names.
func expandsInArithm(tok token) bool {
	switch tok {
	case dollar, dollBrace, dollParen, dollDblParen, dblQuote, bckQuote:
		return true
	}
	return false
}
