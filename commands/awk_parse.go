package commands

import (
	"fmt"
	"regexp"
)

// Nesting limits of awk programs. Go on WebAssembly makes each Go call a call
// of the engine, whose stack is small: the parser and the interpreter recurse
// once or a few times per level, so the levels are bounded. Measured in Node
// with half the default stack of V8, each program run three times in one
// instance: the engine ran out near 800 nested parentheses or subscripts,
// near 1600 calls of a small recursive function, and near 6000 units of
// recursion; the limits keep a margin of three or more.
const (
	// awkMaxNesting bounds how deep the parser recurses (parentheses,
	// blocks, unary operators) and how deep an expression or a statement
	// nests in the tree it builds.
	awkMaxNesting = 64
	// awkMaxCalls bounds how deep calls of user functions nest.
	awkMaxCalls = 256
	// awkMaxUnits bounds the sum of the nesting of the active functions:
	// a function costs the depth of its body when it is called.
	awkMaxUnits = 1024
)

// Expressions. Each node knows its depth, so that the parser can refuse a
// tree the interpreter would recurse too deep into, even one built by a loop
// such as a chain of +.
type awkExpr interface{ depth() int }

type awkDepth struct{ d int }

func (n *awkDepth) depth() int { return n.d }

// awkScope tells where a variable lives.
type awkScope uint8

const (
	awkGlobal awkScope = iota
	awkLocal
)

type (
	awkNumLit struct {
		awkDepth
		v float64
	}
	awkStrLit struct {
		awkDepth
		s string
	}
	// awkRegexLit is /re/: as a value, it matches $0.
	awkRegexLit struct {
		awkDepth
		re *regexp.Regexp
	}
	awkVarRef struct {
		awkDepth
		scope awkScope
		idx   int
		name  string
	}
	awkIndexExpr struct {
		awkDepth
		arr  *awkVarRef
		subs []awkExpr
	}
	awkFieldExpr struct {
		awkDepth
		index awkExpr
	}
	awkAssignExpr struct {
		awkDepth
		lhs awkExpr
		op  awkTok // tAssign or an operator assignment
		rhs awkExpr
	}
	awkCondExpr struct {
		awkDepth
		cond, yes, no awkExpr
	}
	awkBinaryExpr struct {
		awkDepth
		op   awkTok
		l, r awkExpr
	}
	awkConcatExpr struct {
		awkDepth
		parts []awkExpr
	}
	awkMatchExpr struct {
		awkDepth
		l, re  awkExpr
		negate bool
	}
	awkInExpr struct {
		awkDepth
		subs []awkExpr
		arr  *awkVarRef
	}
	awkUnaryExpr struct {
		awkDepth
		op awkTok // tSub, tAdd, tNot
		x  awkExpr
	}
	awkIncrExpr struct {
		awkDepth
		x     awkExpr
		pre   bool
		delta float64
	}
	awkBuiltinCall struct {
		awkDepth
		name string
		args []awkExpr
	}
	awkUserCall struct {
		awkDepth
		fn   int
		name string
		args []awkExpr
	}
	// awkGetline is getline, getline < file or cmd | getline, into $0
	// or into target.
	awkGetline struct {
		awkDepth
		target awkExpr
		file   awkExpr // getline < file
		cmd    awkExpr // cmd | getline
	}
	// awkGroup is (a, b), valid only as the arguments of print and printf
	// or before in.
	awkGroup struct {
		awkDepth
		exprs []awkExpr
	}
)

// Statements.
type awkStmt interface{}

type (
	awkExprStmt  struct{ x awkExpr }
	awkPrintStmt struct {
		printf bool
		args   []awkExpr
		redir  awkTok // 0, tGt, tAppend or tPipe
		dest   awkExpr
	}
	awkIfStmt struct {
		conds  []awkExpr // if, else if, ...
		bodies [][]awkStmt
		orElse []awkStmt
	}
	awkWhileStmt struct {
		cond awkExpr
		body []awkStmt
	}
	awkDoStmt struct {
		body []awkStmt
		cond awkExpr
	}
	awkForStmt struct {
		init, post awkStmt
		cond       awkExpr
		body       []awkStmt
	}
	awkForInStmt struct {
		key  awkExpr // a variable
		arr  *awkVarRef
		body []awkStmt
	}
	awkBlockStmt  struct{ body []awkStmt }
	awkSimpleStmt struct{ kind awkTok } // break, continue, next, nextfile
	awkExitStmt   struct{ code awkExpr }
	awkReturnStmt struct{ value awkExpr }
	awkDeleteStmt struct {
		arr  *awkVarRef
		subs []awkExpr // nil deletes the whole array
	}
)

// awkRule is a pattern and its action.
type awkRule struct {
	pattern, end awkExpr // end is set for a range
	body         []awkStmt
	hasBody      bool
	inRange      bool
}

// awkFunc is a user function.
type awkFunc struct {
	name    string
	params  []string
	nlocals int
	body    []awkStmt
	units   int
	defined bool
}

// awkProgram is a parsed program.
type awkProgram struct {
	begin, end []awkStmt
	rules      []*awkRule
	funcs      []*awkFunc
	globals    map[string]int
	nglobals   int
}

// The variables awk defines, at fixed indexes.
const (
	gNR = iota
	gNF
	gFNR
	gFS
	gOFS
	gORS
	gRS
	gFILENAME
	gSUBSEP
	gRSTART
	gRLENGTH
	gCONVFMT
	gOFMT
	gENVIRON
	gARGC
	gARGV
	gSpecials
)

var awkSpecialNames = []string{"NR", "NF", "FNR", "FS", "OFS", "ORS", "RS", "FILENAME", "SUBSEP", "RSTART", "RLENGTH", "CONVFMT", "OFMT", "ENVIRON", "ARGC", "ARGV"}

// awkParser builds a program from tokens.
type awkParser struct {
	lex  awkLexer
	tok  awkToken
	prev awkTok // the kind of the token before tok
	prog *awkProgram
	// Parsing a function: its parameters, by name.
	fn     *awkFunc
	locals map[string]int
	funcs  map[string]int
	// calls lists the calls to check once every function is known.
	calls []*awkUserCall
	// nesting counts the levels the parser is in; stmts the statements
	// the current one is in; units the deepest statement and expression
	// of the current body.
	nesting, stmts, units int
	// noIn is set in the first clause of a for, where "in" is not an
	// operator; noGt in the arguments of print, where ">" redirects.
	noIn, noGt bool
	inLoop     int
	inAction   bool // in a rule, not in BEGIN or END
	inBeginEnd bool
}

// awkParse parses a program.
func awkParse(src string) (prog *awkProgram, err error) {
	p := &awkParser{
		lex:   awkLexer{src: src, line: 1},
		prog:  &awkProgram{globals: map[string]int{}},
		funcs: map[string]int{},
	}
	for i, name := range awkSpecialNames {
		p.prog.globals[name] = i
	}
	p.prog.nglobals = gSpecials
	defer func() {
		if r := recover(); r != nil {
			se, ok := r.(*awkSyntaxError)
			if !ok {
				panic(r)
			}
			prog, err = nil, se
		}
	}()
	p.advance()
	p.program()
	for _, call := range p.calls {
		f := p.prog.funcs[call.fn]
		if !f.defined {
			panic(&awkSyntaxError{line: p.tok.line, msg: fmt.Sprintf("function %s is never defined", call.name), fatal: true})
		}
	}
	return p.prog, nil
}

func (p *awkParser) failAt(line int, format string, args ...any) {
	if line == 0 {
		line = p.tok.line
	}
	panic(&awkSyntaxError{line: line, msg: fmt.Sprintf(format, args...)})
}

func (p *awkParser) fail(format string, args ...any) { p.failAt(0, format, args...) }

func (p *awkParser) advance() {
	p.prev = p.tok.kind
	tok, err := p.lex.next()
	if err != nil {
		panic(err)
	}
	p.tok = tok
}

func (p *awkParser) expect(kind awkTok, what string) awkToken {
	if p.tok.kind != kind {
		p.unexpected(what)
	}
	tok := p.tok
	p.advance()
	return tok
}

func (p *awkParser) unexpected(what string) {
	switch p.tok.kind {
	case tEOF:
		p.fail("unexpected end of program, expected %s", what)
	case tNewline:
		p.fail("unexpected newline, expected %s", what)
	}
	text := p.tok.text
	if text == "" {
		text = p.lex.src[max(0, p.lex.pos-1):p.lex.pos]
	}
	p.fail("unexpected %q, expected %s", text, what)
}

func (p *awkParser) optNewlines() {
	for p.tok.kind == tNewline {
		p.advance()
	}
}

// enter counts one level of recursion of the parser.
func (p *awkParser) enter() {
	if p.nesting++; p.nesting > awkMaxNesting {
		p.fail("the program nests more than %d levels deep", awkMaxNesting)
	}
}

func (p *awkParser) leave() { p.nesting-- }

// node sets the depth of a new node from its children, and refuses one too
// deep.
func (p *awkParser) node(n awkExpr, d *awkDepth, children ...awkExpr) awkExpr {
	depth := 0
	for _, c := range children {
		if c != nil {
			depth = max(depth, c.depth())
		}
	}
	d.d = depth + 1
	if d.d > awkMaxNesting {
		p.fail("an expression nests more than %d levels deep", awkMaxNesting)
	}
	if p.stmts+d.d > p.units {
		p.units = p.stmts + d.d
	}
	return n
}

func (p *awkParser) program() {
	for {
		for p.tok.kind == tNewline || p.tok.kind == tSemi {
			p.advance()
		}
		switch p.tok.kind {
		case tEOF:
			return
		case tBegin:
			p.advance()
			p.optNewlines()
			p.inBeginEnd = true
			p.prog.begin = append(p.prog.begin, p.action()...)
			p.inBeginEnd = false
		case tEnd:
			p.advance()
			p.optNewlines()
			p.inBeginEnd = true
			p.prog.end = append(p.prog.end, p.action()...)
			p.inBeginEnd = false
		case tFunction:
			p.function()
		default:
			rule := &awkRule{}
			p.inAction = true
			if p.tok.kind != tLbrace {
				rule.pattern = p.expr()
				if p.tok.kind == tComma {
					p.advance()
					p.optNewlines()
					rule.end = p.expr()
				}
			}
			if p.tok.kind == tLbrace {
				rule.body, rule.hasBody = p.action(), true
			}
			p.inAction = false
			p.prog.rules = append(p.prog.rules, rule)
		}
		// After a closing brace, the next item may follow on the same line.
		if p.prev == tRbrace {
			continue
		}
		switch p.tok.kind {
		case tNewline, tSemi, tEOF:
		default:
			p.unexpected("a newline or ';' after a rule")
		}
	}
}

// action parses { statements }.
func (p *awkParser) action() []awkStmt {
	if p.tok.kind != tLbrace {
		p.unexpected("'{'")
	}
	return p.block()
}

func (p *awkParser) function() {
	p.advance()
	var name string
	switch p.tok.kind {
	case tName, tFuncName:
		name = p.tok.text
	default:
		p.unexpected("a function name")
	}
	if _, ok := p.prog.globals[name]; ok {
		p.fail("function name %s is already the name of a variable", name)
	}
	idx := p.funcIndex(name)
	f := p.prog.funcs[idx]
	if f.defined {
		p.fail("function %s is defined twice", name)
	}
	f.defined = true
	p.advance()
	p.expect(tLparen, "'('")
	p.locals = map[string]int{}
	for p.tok.kind != tRparen {
		if p.tok.kind != tName {
			p.unexpected("a parameter name")
		}
		param := p.tok.text
		if _, ok := p.locals[param]; ok {
			p.fail("parameter %s appears twice", param)
		}
		if param == name {
			p.fail("parameter %s has the name of its function", param)
		}
		if _, ok := p.funcs[param]; ok {
			p.fail("parameter %s has the name of a function", param)
		}
		if i, ok := p.prog.globals[param]; ok && i < gSpecials {
			p.fail("%s cannot be a parameter", param)
		}
		p.locals[param] = len(f.params)
		f.params = append(f.params, param)
		p.advance()
		if p.tok.kind == tComma {
			p.advance()
			p.optNewlines()
		} else if p.tok.kind != tRparen {
			p.unexpected("',' or ')'")
		}
	}
	p.advance()
	p.optNewlines()
	p.fn, p.units = f, 0
	f.body = p.action()
	f.nlocals = len(f.params)
	f.units = p.units + 2
	p.fn, p.locals = nil, nil
}

func (p *awkParser) funcIndex(name string) int {
	if i, ok := p.funcs[name]; ok {
		return i
	}
	p.funcs[name] = len(p.prog.funcs)
	p.prog.funcs = append(p.prog.funcs, &awkFunc{name: name})
	return len(p.prog.funcs) - 1
}

// block parses { statements } and the newlines after it.
func (p *awkParser) block() []awkStmt {
	p.enter()
	defer p.leave()
	p.expect(tLbrace, "'{'")
	var body []awkStmt
	for {
		for p.tok.kind == tNewline || p.tok.kind == tSemi {
			p.advance()
		}
		if p.tok.kind == tRbrace {
			p.advance()
			return body
		}
		if p.tok.kind == tEOF {
			p.unexpected("'}'")
		}
		if s := p.stmt(); s != nil {
			body = append(body, s)
		}
	}
}

// endSimple ends a simple statement: a newline, a ';' or a '}' (left to
// the block).
func (p *awkParser) endSimple() {
	switch p.tok.kind {
	case tNewline, tSemi:
		p.advance()
	case tRbrace, tEOF:
	default:
		p.unexpected("a newline or ';'")
	}
}

// body parses the statement of an if, a loop or an else, as a list.
func (p *awkParser) body() []awkStmt {
	p.optNewlines()
	if p.tok.kind == tSemi {
		p.advance()
		return nil
	}
	if p.tok.kind == tLbrace {
		return p.block()
	}
	s := p.stmt()
	if s == nil {
		return nil
	}
	return []awkStmt{s}
}

func (p *awkParser) stmt() awkStmt {
	p.enter()
	p.stmts++
	defer func() { p.leave(); p.stmts-- }()
	switch p.tok.kind {
	case tLbrace:
		return &awkBlockStmt{body: p.block()}
	case tIf:
		s := &awkIfStmt{}
		for {
			p.advance()
			p.expect(tLparen, "'('")
			s.conds = append(s.conds, p.expr())
			p.expect(tRparen, "')'")
			s.bodies = append(s.bodies, p.body())
			// The else may come after newlines or a ';'.
			save := p.lex
			saved := p.tok
			for p.tok.kind == tNewline || p.tok.kind == tSemi {
				p.advance()
			}
			if p.tok.kind != tElse {
				p.lex, p.tok = save, saved
				return s
			}
			p.advance()
			p.optNewlines()
			if p.tok.kind != tIf {
				s.orElse = p.body()
				return s
			}
		}
	case tWhile:
		p.advance()
		p.expect(tLparen, "'('")
		cond := p.expr()
		p.expect(tRparen, "')'")
		if p.tok.kind == tSemi {
			p.advance()
			return &awkWhileStmt{cond: cond}
		}
		return &awkWhileStmt{cond: cond, body: p.loopBody()}
	case tDo:
		p.advance()
		body := p.loopBody()
		for p.tok.kind == tNewline || p.tok.kind == tSemi {
			p.advance()
		}
		p.expect(tWhile, "'while'")
		p.expect(tLparen, "'('")
		cond := p.expr()
		p.expect(tRparen, "')'")
		p.endSimple()
		return &awkDoStmt{body: body, cond: cond}
	case tFor:
		return p.forStmt()
	case tSemi:
		p.advance()
		return nil
	}
	s := p.simpleStmt()
	p.endSimple()
	return s
}

func (p *awkParser) loopBody() []awkStmt {
	p.inLoop++
	defer func() { p.inLoop-- }()
	return p.body()
}

func (p *awkParser) forStmt() awkStmt {
	p.advance()
	p.expect(tLparen, "'('")
	// for (name in array)
	if p.tok.kind == tName {
		save, saved := p.lex, p.tok
		name := p.tok.text
		p.advance()
		if p.tok.kind == tIn {
			p.advance()
			if p.tok.kind == tName {
				arrName := p.tok.text
				p.advance()
				if p.tok.kind == tRparen {
					p.advance()
					key := p.variable(name)
					arr := p.variable(arrName).(*awkVarRef)
					return &awkForInStmt{key: key, arr: arr, body: p.loopBody()}
				}
			}
		}
		p.lex, p.tok = save, saved
	}
	s := &awkForStmt{}
	if p.tok.kind != tSemi {
		p.noIn = true
		s.init = p.simpleStmt()
		p.noIn = false
	}
	p.expect(tSemi, "';'")
	p.optNewlines()
	if p.tok.kind != tSemi {
		s.cond = p.expr()
	}
	p.expect(tSemi, "';'")
	p.optNewlines()
	if p.tok.kind != tRparen {
		s.post = p.simpleStmt()
	}
	p.expect(tRparen, "')'")
	if p.tok.kind == tSemi {
		p.advance()
		return s
	}
	s.body = p.loopBody()
	return s
}

// terminates tells whether the token ends a simple statement.
func (p *awkParser) terminates() bool {
	switch p.tok.kind {
	case tNewline, tSemi, tRbrace, tEOF:
		return true
	}
	return false
}

func (p *awkParser) simpleStmt() awkStmt {
	switch p.tok.kind {
	case tPrint, tPrintf:
		return p.printStmt()
	case tBreak, tContinue:
		kind := p.tok.kind
		if p.inLoop == 0 {
			p.fail("%s outside a loop", p.tok.text)
		}
		p.advance()
		return &awkSimpleStmt{kind: kind}
	case tNext, tNextfile:
		kind := p.tok.kind
		if p.inBeginEnd {
			p.fail("%s used in BEGIN or END", p.tok.text)
		}
		p.advance()
		return &awkSimpleStmt{kind: kind}
	case tExit:
		p.advance()
		s := &awkExitStmt{}
		if !p.terminates() {
			s.code = p.expr()
		}
		return s
	case tReturn:
		if p.fn == nil {
			p.fail("return outside a function")
		}
		p.advance()
		s := &awkReturnStmt{}
		if !p.terminates() {
			s.value = p.expr()
		}
		return s
	case tDelete:
		p.advance()
		if p.tok.kind != tName {
			p.unexpected("an array name")
		}
		arr := p.variable(p.tok.text).(*awkVarRef)
		p.advance()
		s := &awkDeleteStmt{arr: arr}
		if p.tok.kind == tLbracket {
			p.advance()
			s.subs = p.exprList(tRbracket)
			p.advance()
		}
		return s
	}
	return &awkExprStmt{x: p.expr()}
}

func (p *awkParser) printStmt() awkStmt {
	s := &awkPrintStmt{printf: p.tok.kind == tPrintf}
	p.advance()
	if !p.terminates() && p.tok.kind != tGt && p.tok.kind != tAppend && p.tok.kind != tPipe {
		p.noGt = true
		s.args = []awkExpr{p.expr()}
		for p.tok.kind == tComma {
			p.advance()
			p.optNewlines()
			s.args = append(s.args, p.expr())
		}
		p.noGt = false
		if len(s.args) == 1 {
			if g, ok := s.args[0].(*awkGroup); ok {
				s.args = g.exprs
			}
		}
	}
	for _, arg := range s.args {
		if _, ok := arg.(*awkGroup); ok {
			p.fail("unexpected list in parentheses")
		}
	}
	if s.printf && len(s.args) == 0 {
		p.fail("printf needs a format")
	}
	switch p.tok.kind {
	case tGt, tAppend, tPipe:
		s.redir = p.tok.kind
		p.advance()
		p.noGt = true
		s.dest = p.binary(precConcat)
		p.noGt = false
	}
	return s
}

// exprList parses expressions separated by commas, up to end (not consumed).
func (p *awkParser) exprList(end awkTok) []awkExpr {
	var list []awkExpr
	p.optNewlines()
	for p.tok.kind != end {
		list = append(list, p.expr())
		p.optNewlines()
		if p.tok.kind == tComma {
			p.advance()
			p.optNewlines()
			continue
		}
		if p.tok.kind != end {
			p.unexpected("',' or a closing bracket")
		}
	}
	return list
}

// variable resolves a name to a parameter or a global.
func (p *awkParser) variable(name string) awkExpr {
	if _, ok := p.funcs[name]; ok {
		p.fail("function %s used as a variable", name)
	}
	if i, ok := p.locals[name]; ok {
		return p.node(&awkVarRef{scope: awkLocal, idx: i, name: name}, &awkDepth{})
	}
	i, ok := p.prog.globals[name]
	if !ok {
		i = p.prog.nglobals
		p.prog.globals[name] = i
		p.prog.nglobals++
	}
	ref := &awkVarRef{scope: awkGlobal, idx: i, name: name}
	return p.node(ref, &ref.awkDepth)
}

// expr parses an expression, assignments included.
func (p *awkParser) expr() awkExpr {
	p.enter()
	defer p.leave()
	left := p.ternary()
	switch op := p.tok.kind; op {
	case tAssign, tAddAssign, tSubAssign, tMulAssign, tDivAssign, tModAssign, tPowAssign:
		if !isLvalue(left) {
			if op == tDivAssign {
				return left // "/=" reached as a division cannot happen: the lexer reads a regex
			}
			p.fail("assignment to something that is not a variable")
		}
		p.advance()
		p.optNewlines()
		right := p.expr()
		n := &awkAssignExpr{lhs: left, op: op, rhs: right}
		return p.node(n, &n.awkDepth, left, right)
	}
	return left
}

func isLvalue(e awkExpr) bool {
	switch e.(type) {
	case *awkVarRef, *awkIndexExpr, *awkFieldExpr:
		return true
	}
	return false
}

func (p *awkParser) ternary() awkExpr {
	cond := p.binary(0)
	if p.tok.kind != tQuestion {
		return cond
	}
	p.advance()
	p.optNewlines()
	p.enter()
	defer p.leave()
	yes := p.expr()
	p.optNewlines()
	p.expect(tColon, "':'")
	p.optNewlines()
	no := p.expr()
	n := &awkCondExpr{cond: cond, yes: yes, no: no}
	return p.node(n, &n.awkDepth, cond, yes, no)
}

// Precedences of the binary operators, from the loosest.
const (
	precOr = iota + 1
	precAnd
	precIn
	precMatch
	precCompare
	precConcat
	precAdd
	precMul
)

func (p *awkParser) binaryPrec(kind awkTok) int {
	switch kind {
	case tOr:
		return precOr
	case tAnd:
		return precAnd
	case tIn:
		if p.noIn {
			return 0
		}
		return precIn
	case tMatch, tNoMatch:
		return precMatch
	case tLt, tLe, tNe, tEq, tGe:
		return precCompare
	case tGt:
		if p.noGt {
			return 0
		}
		return precCompare
	case tPipe:
		return precCompare // cmd | getline
	case tAdd, tSub:
		return precAdd
	case tMul, tDiv, tMod:
		return precMul
	}
	return 0
}

// startsConcat tells whether the token can start the right side of a
// concatenation.
func (p *awkParser) startsConcat() bool {
	switch p.tok.kind {
	case tNumber, tString, tRegex, tName, tFuncName, tBuiltin, tDollar, tNot, tLparen, tIncr, tDecr, tSub, tAdd:
		return true
	case tGetline:
		return true
	case tIn:
		return false
	}
	return false
}

// binary parses binary operators of precedence minPrec or tighter, by
// precedence climbing: one loop instead of one function per level.
func (p *awkParser) binary(minPrec int) awkExpr {
	left := p.unary()
	for {
		kind := p.tok.kind
		prec := p.binaryPrec(kind)
		// Concatenation has no operator: an operand that follows.
		if prec == 0 && precConcat >= minPrec && kind != tSub && kind != tAdd && p.startsConcat() {
			parts := []awkExpr{left}
			for p.startsConcat() && p.tok.kind != tSub && p.tok.kind != tAdd {
				parts = append(parts, p.binary(precConcat+1))
			}
			n := &awkConcatExpr{parts: parts}
			left = p.node(n, &n.awkDepth, parts...)
			continue
		}
		if prec == 0 || prec < minPrec {
			return left
		}
		if kind == tPipe {
			// cmd | getline [var]; in print, "|" sends the output to a command.
			save, saved := p.lex, p.tok
			p.advance()
			if p.tok.kind != tGetline {
				p.lex, p.tok = save, saved
				if p.noGt {
					return left
				}
				p.fail("'|' must be followed by getline")
			}
			p.advance()
			g := &awkGetline{cmd: left}
			g.target = p.optLvalue()
			left = p.node(g, &g.awkDepth, left, g.target)
			continue
		}
		p.advance()
		switch kind {
		case tAnd, tOr:
			p.optNewlines()
		}
		if kind == tIn {
			if p.tok.kind != tName {
				p.unexpected("an array name after in")
			}
			arr := p.variable(p.tok.text).(*awkVarRef)
			p.advance()
			subs := []awkExpr{left}
			if g, ok := left.(*awkGroup); ok {
				subs = g.exprs
			}
			n := &awkInExpr{subs: subs, arr: arr}
			left = p.node(n, &n.awkDepth, subs...)
			continue
		}
		right := p.binary(prec + 1)
		switch kind {
		case tMatch, tNoMatch:
			n := &awkMatchExpr{l: left, re: right, negate: kind == tNoMatch}
			left = p.node(n, &n.awkDepth, left, right)
		default:
			n := &awkBinaryExpr{op: kind, l: left, r: right}
			left = p.node(n, &n.awkDepth, left, right)
		}
	}
}

func (p *awkParser) unary() awkExpr {
	switch kind := p.tok.kind; kind {
	case tNot, tSub, tAdd:
		p.advance()
		p.enter()
		defer p.leave()
		// As in gawk, ! binds as tightly as unary minus: !x ~ y is (!x) ~ y.
		x := p.unary()
		n := &awkUnaryExpr{op: kind, x: x}
		return p.node(n, &n.awkDepth, x)
	}
	return p.power()
}

// power parses x ^ y, right associative, where y may have a unary minus.
func (p *awkParser) power() awkExpr {
	base := p.postfix()
	if p.tok.kind != tPow {
		return base
	}
	p.advance()
	p.enter()
	defer p.leave()
	var exp awkExpr
	switch p.tok.kind {
	case tSub, tAdd, tNot:
		exp = p.unary()
	default:
		exp = p.power()
	}
	n := &awkBinaryExpr{op: tPow, l: base, r: exp}
	return p.node(n, &n.awkDepth, base, exp)
}

func (p *awkParser) postfix() awkExpr {
	x := p.primary()
	if (p.tok.kind == tIncr || p.tok.kind == tDecr) && isLvalue(x) {
		delta := 1.0
		if p.tok.kind == tDecr {
			delta = -1
		}
		p.advance()
		n := &awkIncrExpr{x: x, delta: delta}
		return p.node(n, &n.awkDepth, x)
	}
	return x
}

// optLvalue parses the variable of getline, if there is one.
func (p *awkParser) optLvalue() awkExpr {
	switch p.tok.kind {
	case tName:
		return p.nameExpr()
	case tDollar:
		return p.field()
	}
	return nil
}

func (p *awkParser) field() awkExpr {
	p.advance()
	p.enter()
	defer p.leave()
	var x awkExpr
	switch p.tok.kind {
	case tIncr, tDecr, tSub, tAdd, tNot:
		x = p.unary()
	default:
		x = p.primary()
	}
	n := &awkFieldExpr{index: x}
	return p.node(n, &n.awkDepth, x)
}

// nameExpr parses a variable or an element of an array.
func (p *awkParser) nameExpr() awkExpr {
	name := p.tok.text
	p.advance()
	if p.tok.kind != tLbracket {
		return p.variable(name)
	}
	p.advance()
	arr := p.variable(name).(*awkVarRef)
	subs := p.exprList(tRbracket)
	if len(subs) == 0 {
		p.fail("empty subscript")
	}
	p.advance()
	n := &awkIndexExpr{arr: arr, subs: subs}
	return p.node(n, &n.awkDepth, subs...)
}

func (p *awkParser) primary() awkExpr {
	switch tok := p.tok; tok.kind {
	case tNumber:
		p.advance()
		n := &awkNumLit{v: tok.num}
		return p.node(n, &n.awkDepth)
	case tString:
		p.advance()
		n := &awkStrLit{s: tok.text}
		return p.node(n, &n.awkDepth)
	case tRegex:
		p.advance()
		re, err := awkCompile(tok.text)
		if err != nil {
			p.failAt(tok.line, "invalid regex /%s/: %v", tok.text, err)
		}
		n := &awkRegexLit{re: re}
		return p.node(n, &n.awkDepth)
	case tDollar:
		return p.field()
	case tIncr, tDecr:
		p.advance()
		p.enter()
		defer p.leave()
		var x awkExpr
		switch p.tok.kind {
		case tName:
			x = p.nameExpr()
		case tDollar:
			x = p.field()
		default:
			p.unexpected("a variable after " + map[awkTok]string{tIncr: "++", tDecr: "--"}[tok.kind])
		}
		delta := 1.0
		if tok.kind == tDecr {
			delta = -1
		}
		n := &awkIncrExpr{x: x, pre: true, delta: delta}
		return p.node(n, &n.awkDepth, x)
	case tLparen:
		p.advance()
		p.optNewlines()
		saveGt, saveIn := p.noGt, p.noIn
		p.noGt, p.noIn = false, false
		first := p.expr()
		p.optNewlines()
		if p.tok.kind == tComma {
			exprs := []awkExpr{first}
			for p.tok.kind == tComma {
				p.advance()
				p.optNewlines()
				exprs = append(exprs, p.expr())
				p.optNewlines()
			}
			p.expect(tRparen, "')'")
			p.noGt, p.noIn = saveGt, saveIn
			if p.tok.kind != tIn {
				// Only print (a, b) takes it; printStmt refuses it elsewhere.
				n := &awkGroup{exprs: exprs}
				return p.node(n, &n.awkDepth, exprs...)
			}
			p.advance()
			if p.tok.kind != tName {
				p.unexpected("an array name after in")
			}
			arr := p.variable(p.tok.text).(*awkVarRef)
			p.advance()
			n := &awkInExpr{subs: exprs, arr: arr}
			return p.node(n, &n.awkDepth, exprs...)
		}
		p.expect(tRparen, "')'")
		p.noGt, p.noIn = saveGt, saveIn
		return first
	case tGetline:
		p.advance()
		g := &awkGetline{}
		g.target = p.optLvalue()
		if p.tok.kind == tLt {
			p.advance()
			p.enter()
			defer p.leave()
			switch p.tok.kind {
			case tIncr, tDecr, tSub, tAdd, tNot:
				g.file = p.unary()
			default:
				g.file = p.primary()
			}
		}
		return p.node(g, &g.awkDepth, g.target, g.file)
	case tName:
		return p.nameExpr()
	case tFuncName:
		name := tok.text
		if _, ok := p.prog.globals[name]; ok {
			p.fail("variable %s used as a function", name)
		}
		if p.locals != nil {
			if _, ok := p.locals[name]; ok {
				p.fail("parameter %s used as a function", name)
			}
		}
		p.advance()
		p.advance() // (
		args := p.exprList(tRparen)
		p.advance()
		n := &awkUserCall{fn: p.funcIndex(name), name: name, args: args}
		p.calls = append(p.calls, n)
		return p.node(n, &n.awkDepth, args...)
	case tBuiltin:
		return p.builtin()
	}
	p.unexpected("an expression")
	return nil
}

func (p *awkParser) builtin() awkExpr {
	name := p.tok.text
	p.advance()
	var args []awkExpr
	switch {
	case p.tok.kind == tLparen:
		p.advance()
		args = p.exprList(tRparen)
		p.advance()
	case name == "length":
		// length without parentheses is length($0).
	default:
		p.unexpected("'(' after " + name)
	}
	lo, hi := awkArity(name)
	if len(args) < lo || len(args) > hi {
		p.fail("%s takes %s", name, awkArityText(lo, hi))
	}
	switch name {
	case "split":
		if _, ok := args[1].(*awkVarRef); !ok {
			p.fail("split needs an array as its second argument")
		}
	case "sub", "gsub":
		if len(args) == 3 && !isLvalue(args[2]) {
			p.fail("%s needs a variable as its third argument", name)
		}
	}
	n := &awkBuiltinCall{name: name, args: args}
	return p.node(n, &n.awkDepth, args...)
}

func awkArity(name string) (int, int) {
	switch name {
	case "length":
		return 0, 1
	case "substr":
		return 2, 3
	case "index", "atan2":
		return 2, 2
	case "split", "sub", "gsub":
		return 2, 3
	case "match":
		return 2, 2
	case "sprintf":
		return 1, 1 << 20
	case "rand":
		return 0, 0
	case "srand", "fflush":
		return 0, 1
	}
	return 1, 1
}

func awkArityText(lo, hi int) string {
	switch {
	case lo == hi && lo == 0:
		return "no argument"
	case lo == hi && lo == 1:
		return "one argument"
	case lo == hi:
		return fmt.Sprintf("%d arguments", lo)
	case hi > 1000:
		return fmt.Sprintf("at least %d argument", lo)
	}
	return fmt.Sprintf("%d to %d arguments", lo, hi)
}
