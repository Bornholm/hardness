// Added by hardness: arithmetic as Bash evaluates it, where upstream differs
// without an error.
//
//   - A word that expands, $a or "$a" or $(cmd), is replaced by its text
//     before the expression is parsed: a='1+2'; echo $(( $a * 2 )) prints 5.
//   - The value of a variable, or of an element of an array, is evaluated as
//     an expression of its own: x='1+2'; echo $(( x * 2 )) prints 6.
//   - Numbers are decimal, 0x hexadecimal, 0 octal or base#digits, and a
//     number that is none of these is an error.
//   - An element of an array can be assigned and incremented.
//
// Unlike Bash, the text of an expansion or of a value may not hold $ or `:
// Bash reports an error for both, except inside the index of an array, where
// it runs a command substitution it finds there. Here it is always an error.

package expand

import (
	"errors"
	"fmt"
	"maps"
	"slices"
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
// variables that arithmetic expressions read, parse and evaluate between two
// calls of [Config.ResetArithmWork]. The interpreter makes one per command,
// where it checks the deadline, so that echo $((x)) $((x)) ... shares one
// budget. The depth alone does not bound the work: v1='v0+v0'; v2='v1+v1';
// ... evaluates v0 2^n times within one command, which the deadline of the
// script, checked between commands, cannot interrupt.
const MaxArithmWork = 256 << 10

// ArithmWorkError is returned for an expression that reads more than
// MaxArithmWork bytes of operands and values. The interpreter stops the
// script there.
type ArithmWorkError struct {
	Limit int
}

func (e ArithmWorkError) Error() string {
	return fmt.Sprintf("arithmetic expression reads more than %d bytes of values", e.Limit)
}

// ArrayIndexError is returned for an element of an array assigned past
// [Config.MaxBraceWords], the bound on the length of an array. The
// interpreter stops the script there.
type ArrayIndexError struct {
	Name  string
	Limit int
}

func (e ArrayIndexError) Error() string {
	return fmt.Sprintf("array %s over the limit of %d elements", e.Name, e.Limit)
}

// ArithmError is any error of an arithmetic expression, as [Arithm] and
// [ArithmText] return it. Bash stops a script whose expansion fails this way,
// in $((...)) or in ${s:offset}; the command (( )) and let only fail.
type ArithmError struct {
	Err error
}

func (e ArithmError) Error() string { return e.Err.Error() }
func (e ArithmError) Unwrap() error { return e.Err }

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

// arithmEnter counts one more level of evaluation, unless it returns an
// error. Each arithmEnter that succeeds is followed by an arithmLeave.
func (cfg *Config) arithmEnter() error {
	if cfg.arithmDepth >= MaxArithmDepth {
		return ArithmDepthError{Limit: MaxArithmDepth}
	}
	cfg.arithmDepth++
	return nil
}

// arithmLeave counts one level less, and wraps the error of the outermost
// level in an ArithmError.
func (cfg *Config) arithmLeave(err *error) {
	cfg.arithmDepth--
	if *err != nil && cfg.arithmDepth == 0 && !errors.As(*err, &ArithmError{}) {
		*err = ArithmError{Err: *err}
	}
}

// ArithmText evaluates s as Bash does each side of [[ a -eq b ]]: a name, a
// number or an expression.
func ArithmText(cfg *Config, s string) (n int, err error) {
	if err := cfg.arithmEnter(); err != nil {
		return 0, err
	}
	defer cfg.arithmLeave(&err)
	if err := cfg.chargeArithm(len(s)); err != nil {
		return 0, err
	}
	return cfg.arithmValue(s)
}

// nakedIndex reports whether p is an element of an array named without $ in
// an expression, a[i].
func nakedIndex(p *syntax.ParamExp) bool {
	return p.Short && p.Index != nil && !p.Dollar.IsValid() && p.Param != nil
}

// hasExpansion reports whether expr holds a word that expands to text.
func hasExpansion(expr syntax.ArithmExpr) bool {
	switch x := expr.(type) {
	case *syntax.Word:
		for _, part := range x.Parts {
			switch part := part.(type) {
			case *syntax.Lit:
			case *syntax.ParamExp:
				if !nakedIndex(part) || hasExpansion(part.Index) {
					return true
				}
			default:
				return true
			}
		}
		return false
	case *syntax.ParenArithm:
		return hasExpansion(x.X)
	case *syntax.UnaryArithm:
		return hasExpansion(x.X)
	case *syntax.BinaryArithm:
		return hasExpansion(x.X) || hasExpansion(x.Y)
	}
	return false
}

// arithmExpand writes expr back as text with each word expanded, and parses
// that text: the expression Bash evaluates.
func (cfg *Config) arithmExpand(expr syntax.ArithmExpr) (syntax.ArithmExpr, error) {
	var b strings.Builder
	if err := cfg.arithmRender(&b, expr); err != nil {
		return nil, err
	}
	return cfg.arithmParse(b.String())
}

func (cfg *Config) arithmRender(b *strings.Builder, expr syntax.ArithmExpr) error {
	switch x := expr.(type) {
	case *syntax.Word:
		if len(x.Parts) == 1 {
			if p, ok := x.Parts[0].(*syntax.ParamExp); ok && nakedIndex(p) {
				b.WriteString(p.Param.Value)
				if cfg.Env.Get(p.Param.Value).Kind == Associative {
					// The key, quoted so that it parses back as one word.
					key, err := cfg.arithmKey(p.Index)
					if err != nil {
						return err
					}
					if strings.Contains(key, "'") {
						return fmt.Errorf("%s[%s]: a key with a quote is not supported in arithmetic", p.Param.Value, key)
					}
					b.WriteString("['" + key + "']")
					return nil
				}
				b.WriteByte('[')
				if err := cfg.arithmRender(b, p.Index); err != nil {
					return err
				}
				b.WriteByte(']')
				return nil
			}
		}
		s, err := Literal(cfg, x)
		if err != nil {
			return err
		}
		if err := cfg.chargeArithm(len(s)); err != nil {
			return err
		}
		b.WriteString(s)
	case *syntax.ParenArithm:
		b.WriteByte('(')
		if err := cfg.arithmRender(b, x.X); err != nil {
			return err
		}
		b.WriteByte(')')
	case *syntax.UnaryArithm:
		if !x.Post {
			// A space keeps - -1 from reading as --1.
			b.WriteString(x.Op.String() + " ")
		}
		if err := cfg.arithmRender(b, x.X); err != nil {
			return err
		}
		if x.Post {
			b.WriteString(x.Op.String())
		}
	case *syntax.BinaryArithm:
		if err := cfg.arithmRender(b, x.X); err != nil {
			return err
		}
		b.WriteString(" " + x.Op.String() + " ")
		return cfg.arithmRender(b, x.Y)
	}
	return nil
}

// arithmParse parses text as an expression that sits as deep as the current
// evaluation: the levels of both share one budget. Text that holds $ or ` is
// refused, so that what it expands to is never expanded again.
func (cfg *Config) arithmParse(text string) (syntax.ArithmExpr, error) {
	trimmed := strings.TrimSpace(text)
	if strings.ContainsAny(outsideQuotes(text), "$`") {
		return nil, fmt.Errorf("%s: arithmetic syntax error: operand expected", trimmed)
	}
	expr, err := syntax.NewParser().ArithmeticAt(strings.NewReader(text), cfg.arithmDepth)
	if syntax.IsNestingError(err) {
		// x='x+1' nests one level more each time it is evaluated.
		return nil, ArithmDepthError{Limit: MaxArithmDepth}
	}
	if err != nil {
		return nil, fmt.Errorf("%s: arithmetic syntax error: %w", trimmed, err)
	}
	return expr, nil
}

// outsideQuotes returns text without what it holds in single quotes, which
// the parser reads as it is.
func outsideQuotes(text string) string {
	var b strings.Builder
	for i, part := range strings.Split(text, "'") {
		if i%2 == 0 {
			b.WriteString(part)
		}
	}
	return b.String()
}

// ArithmKey returns the key that the index of an associative array names: as
// in Bash, its text, with the words in it expanded, and not its value.
func ArithmKey(cfg *Config, index syntax.ArithmExpr) (string, error) {
	return cfg.arithmKey(index)
}

func (cfg *Config) arithmKey(index syntax.ArithmExpr) (string, error) {
	if w, ok := index.(*syntax.Word); ok {
		return LiteralUnescaped(cfg, w)
	}
	var b strings.Builder
	if err := cfg.keyRender(&b, index); err != nil {
		return "", err
	}
	return b.String(), nil
}

// keyRender writes index back as text, as arithmRender does, but with no
// space around the operators: 1+1 names the key "1+1". The spaces of the
// script are not kept, so m[1 + 1] names the same key, where Bash names
// "1 + 1". Its words lose their unquoted backslashes, as a key made of one
// word does in arithmKey. arithmRender keeps them, since it writes text
// that is parsed again.
func (cfg *Config) keyRender(b *strings.Builder, expr syntax.ArithmExpr) error {
	switch x := expr.(type) {
	case *syntax.Word:
		if len(x.Parts) == 1 {
			if p, ok := x.Parts[0].(*syntax.ParamExp); ok && nakedIndex(p) {
				b.WriteString(p.Param.Value + "[")
				if err := cfg.keyRender(b, p.Index); err != nil {
					return err
				}
				b.WriteByte(']')
				return nil
			}
		}
		s, err := LiteralUnescaped(cfg, x)
		if err != nil {
			return err
		}
		if err := cfg.chargeArithm(len(s)); err != nil {
			return err
		}
		b.WriteString(s)
	case *syntax.ParenArithm:
		b.WriteByte('(')
		if err := cfg.keyRender(b, x.X); err != nil {
			return err
		}
		b.WriteByte(')')
	case *syntax.UnaryArithm:
		if !x.Post {
			b.WriteString(x.Op.String())
		}
		if err := cfg.keyRender(b, x.X); err != nil {
			return err
		}
		if x.Post {
			b.WriteString(x.Op.String())
		}
	case *syntax.BinaryArithm:
		if err := cfg.keyRender(b, x.X); err != nil {
			return err
		}
		b.WriteString(x.Op.String())
		return cfg.keyRender(b, x.Y)
	}
	return nil
}

// arithmWord evaluates an operand: a name, an element of an array, a number,
// or a word that expands to one of those or to an expression.
func (cfg *Config) arithmWord(w *syntax.Word) (int, error) {
	if t, ok, err := cfg.arithmTarget(w); ok || err != nil {
		if err != nil {
			return 0, err
		}
		return cfg.arithmGet(t)
	}
	if lit := w.Lit(); lit != "" {
		// Not a name: a number, or a token that is neither.
		n, isNumber, err := arithmNumber(lit)
		if !isNumber {
			return 0, fmt.Errorf("%s: arithmetic syntax error: invalid arithmetic operator", lit)
		}
		return n, err
	}
	str, err := Literal(cfg, w)
	if err != nil {
		return 0, err
	}
	// An operand such as $x may expand to 16 MiB.
	if err := cfg.chargeArithm(len(str)); err != nil {
		return 0, err
	}
	return cfg.arithmValue(str)
}

// arithmValue evaluates the text of a value: a name, a number or an
// expression.
func (cfg *Config) arithmValue(str string) (int, error) {
	trimmed := strings.TrimSpace(str)
	if syntax.ValidName(trimmed) {
		return cfg.arithmVar(trimmed)
	}
	return cfg.arithmText(str)
}

// arithmVar returns the value of the variable name. A name that holds
// another name is followed; a value that is neither a name nor a number is
// evaluated as an expression.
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
		str = strings.TrimSpace(val)
	}
	return cfg.arithmText(str)
}

// arithmText evaluates text that is not a name: a number, or an expression.
func (cfg *Config) arithmText(str string) (int, error) {
	trimmed := strings.TrimSpace(str)
	if trimmed == "" {
		return 0, nil
	}
	if n, isNumber, err := arithmNumber(trimmed); isNumber {
		return n, err
	}
	expr, err := cfg.arithmParse(str)
	if err != nil || expr == nil {
		return 0, err
	}
	return Arithm(cfg, expr)
}

// arithmNumber reads s as Bash reads a number in an expression: decimal, 0x
// hexadecimal, 0 octal, or base#digits with a base from 2 to 64, whose digits
// are 0-9, a-z, A-Z, @ and _, letters of either case being the same up to
// base 36. Like Bash, it wraps around past 64 bits. isNumber is false when s
// is not a single token that starts with a digit: a name, or an expression.
func arithmNumber(s string) (n int, isNumber bool, err error) {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return 0, false, nil
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '#' || c == '@' || c == '_') {
			return 0, false, nil
		}
	}
	base, digits := uint64(10), s
	switch {
	case strings.Contains(s, "#"):
		i := strings.IndexByte(s, '#')
		b, err := strconv.Atoi(s[:i])
		if err != nil || b < 2 || b > 64 {
			return 0, true, fmt.Errorf("%s: invalid arithmetic base", s)
		}
		base, digits = uint64(b), s[i+1:]
	case len(s) > 1 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X'):
		base, digits = 16, s[2:]
	case len(s) > 1 && s[0] == '0':
		base, digits = 8, s[1:]
	}
	if digits == "" && base != 16 { // Bash reads 0x as 0
		return 0, true, fmt.Errorf("%s: invalid number", s)
	}
	var v uint64
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case c >= 'a' && c <= 'z':
			d = uint64(c-'a') + 10
		case c >= 'A' && c <= 'Z':
			d = uint64(c-'A') + 10
			if base > 36 {
				d += 26
			}
		case c == '@':
			d = 62
		case c == '_':
			d = 63
		default: // a second #
			return 0, true, fmt.Errorf("%s: invalid number", s)
		}
		if d >= base {
			return 0, true, fmt.Errorf("%s: value too great for base", s)
		}
		v = v*base + d
	}
	return int(int64(v)), true, nil
}

// arithmTarget is a variable an expression reads or writes: a name, or an
// element of an array whose index or key is already evaluated.
type arithmTarget struct {
	name  string
	elem  bool
	assoc bool
	index int
	key   string
}

// arithmTargetOf returns the variable x names, for an assignment or ++.
func (cfg *Config) arithmTargetOf(x syntax.ArithmExpr) (arithmTarget, error) {
	if w, ok := x.(*syntax.Word); ok {
		t, ok, err := cfg.arithmTarget(w)
		if ok || err != nil {
			return t, err
		}
		s, _ := Literal(cfg, w)
		return arithmTarget{}, fmt.Errorf("%s: attempted assignment to non-variable", s)
	}
	return arithmTarget{}, fmt.Errorf("attempted assignment to non-variable")
}

// arithmTarget returns the variable w names, if it is a name or a[i]. The
// index is evaluated now, once.
func (cfg *Config) arithmTarget(w *syntax.Word) (arithmTarget, bool, error) {
	if len(w.Parts) != 1 {
		return arithmTarget{}, false, nil
	}
	switch p := w.Parts[0].(type) {
	case *syntax.Lit:
		if syntax.ValidName(p.Value) {
			return arithmTarget{name: p.Value}, true, nil
		}
	case *syntax.ParamExp:
		if !nakedIndex(p) {
			break
		}
		t := arithmTarget{name: p.Param.Value, elem: true}
		vr := cfg.Env.Get(t.name)
		if vr.Kind == Associative {
			key, err := cfg.arithmKey(p.Index)
			t.assoc, t.key = true, key
			return t, true, err
		}
		i, err := Arithm(cfg, p.Index)
		if err != nil {
			return t, true, err
		}
		if i < 0 && vr.Kind == Indexed {
			// As in Bash, a negative index counts from the end.
			i += len(vr.List)
		}
		// Still negative, the index names no element: as in Bash, it reads
		// as 0 and an assignment to it is lost, without the message.
		t.index = i
		return t, true, nil
	}
	return arithmTarget{}, false, nil
}

// arithmGet returns the value of t, evaluated as an expression.
func (cfg *Config) arithmGet(t arithmTarget) (int, error) {
	if !t.elem {
		return cfg.arithmVar(t.name)
	}
	vr := cfg.Env.Get(t.name)
	var val string
	switch {
	case t.assoc:
		val = vr.Map[t.key]
	case t.index < 0:
	case vr.Kind == Indexed && t.index < len(vr.List):
		val = vr.List[t.index]
	case vr.Kind == String && t.index == 0:
		val = vr.Str
	}
	if err := cfg.chargeArithm(len(val)); err != nil {
		return 0, err
	}
	return cfg.arithmValue(val)
}

// arithmSet assigns n to t.
func (cfg *Config) arithmSet(t arithmTarget, n int) error {
	s := strconv.Itoa(n)
	if !t.elem {
		return cfg.envSet(t.name, s)
	}
	wenv, ok := cfg.Env.(WriteEnviron)
	if !ok {
		return fmt.Errorf("environment is read-only")
	}
	vr := cfg.Env.Get(t.name)
	vr.Set = true
	if t.assoc {
		m := maps.Clone(vr.Map)
		if m == nil {
			m = map[string]string{}
		}
		m[t.key] = s
		vr.Map = m
		return wenv.Set(t.name, vr)
	}
	if t.index < 0 {
		return nil
	}
	// Bound the index before the list grows to it.
	if cfg.MaxBraceWords > 0 && t.index >= cfg.MaxBraceWords {
		return ArrayIndexError{Name: t.name, Limit: cfg.MaxBraceWords}
	}
	var list []string
	switch vr.Kind {
	case String:
		if vr.IsSet() {
			list = []string{vr.Str}
		}
	case Indexed:
		list = slices.Clone(vr.List)
	}
	for len(list) <= t.index {
		list = append(list, "")
	}
	list[t.index] = s
	vr.Kind, vr.List, vr.Str = Indexed, list, ""
	return wenv.Set(t.name, vr)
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
		// As in Bash, && and || do not evaluate an operand that cannot
		// change their result: n && total/n is 0 when n is.
		switch op := spine[i].Op; {
		case op == syntax.AndArit && left == 0:
			continue
		case op == syntax.OrArit && left != 0:
			left = 1
			continue
		}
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
