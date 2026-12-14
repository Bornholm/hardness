package commands

import (
	"fmt"
	"strconv"
	"strings"
)

// awkTok is the kind of a token of an awk program.
type awkTok int

const (
	tEOF awkTok = iota
	tNewline
	tLbrace
	tRbrace
	tLparen
	tRparen
	tLbracket
	tRbracket
	tSemi
	tComma
	tAdd
	tSub
	tMul
	tDiv
	tMod
	tPow
	tNot
	tGt
	tGe
	tLt
	tLe
	tEq
	tNe
	tMatch
	tNoMatch
	tAnd
	tOr
	tQuestion
	tColon
	tAssign
	tAddAssign
	tSubAssign
	tMulAssign
	tDivAssign
	tModAssign
	tPowAssign
	tIncr
	tDecr
	tDollar
	tAppend
	tPipe
	tNumber
	tString
	tRegex
	tName
	tFuncName // a name followed right away by "(": a call
	tBuiltin
	tBegin
	tEnd
	tFunction
	tIf
	tElse
	tWhile
	tFor
	tDo
	tBreak
	tContinue
	tNext
	tNextfile
	tExit
	tReturn
	tDelete
	tIn
	tGetline
	tPrint
	tPrintf
)

var awkKeywords = map[string]awkTok{
	"BEGIN": tBegin, "END": tEnd, "function": tFunction, "func": tFunction,
	"if": tIf, "else": tElse, "while": tWhile, "for": tFor, "do": tDo,
	"break": tBreak, "continue": tContinue, "next": tNext, "nextfile": tNextfile,
	"exit": tExit, "return": tReturn, "delete": tDelete, "in": tIn,
	"getline": tGetline, "print": tPrint, "printf": tPrintf,
}

var awkBuiltins = map[string]bool{
	"length": true, "substr": true, "index": true, "split": true, "sub": true,
	"gsub": true, "match": true, "sprintf": true, "sin": true, "cos": true,
	"atan2": true, "exp": true, "log": true, "sqrt": true, "int": true,
	"rand": true, "srand": true, "tolower": true, "toupper": true,
	"close": true, "system": true, "fflush": true,
}

// awkToken is one token, with its text (a name, the value of a string, the
// source of a regex) or its number.
type awkToken struct {
	kind awkTok
	text string
	num  float64
	line int
}

// awkLexer splits a program into tokens. Whether a "/" starts a regex or
// divides depends on the token before it, as in other awk implementations.
type awkLexer struct {
	src  string
	pos  int
	line int
	last awkTok
}

// awkSyntaxError is an error in the text of the program.
type awkSyntaxError struct {
	line  int
	msg   string
	fatal bool // an error gawk finds once the program is read: exit 2
}

func (e *awkSyntaxError) Error() string {
	return fmt.Sprintf("syntax error at line %d: %s", e.line, e.msg)
}

func (l *awkLexer) errorf(format string, args ...any) *awkSyntaxError {
	return &awkSyntaxError{line: l.line, msg: fmt.Sprintf(format, args...)}
}

// divides tells whether a "/" after the token kind divides.
func divides(kind awkTok) bool {
	switch kind {
	case tName, tNumber, tString, tRegex, tRparen, tRbracket, tDollar, tIncr, tDecr, tBuiltin:
		return true
	}
	return false
}

func (l *awkLexer) next() (awkToken, error) {
	tok, err := l.scan()
	l.last = tok.kind
	return tok, err
}

func (l *awkLexer) scan() (awkToken, error) {
	// Blanks, comments and escaped line breaks.
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\r':
			l.pos++
		case ch == '\\' && strings.HasPrefix(l.src[l.pos+1:], "\n"):
			l.pos += 2
			l.line++
		case ch == '\\' && strings.HasPrefix(l.src[l.pos+1:], "\r\n"):
			l.pos += 3
			l.line++
		case ch == '#':
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
		default:
			goto token
		}
	}
token:
	tok := awkToken{line: l.line}
	if l.pos >= len(l.src) {
		tok.kind = tEOF
		return tok, nil
	}
	ch := l.src[l.pos]
	rest := l.src[l.pos:]
	switch {
	case ch == '\n':
		l.pos++
		l.line++
		tok.kind = tNewline
		return tok, nil
	case isAwkNameStart(ch):
		end := l.pos
		for end < len(l.src) && isWordByte(l.src[end]) {
			end++
		}
		word := l.src[l.pos:end]
		l.pos = end
		tok.text = word
		if kind, ok := awkKeywords[word]; ok {
			tok.kind = kind
			return tok, nil
		}
		if awkBuiltins[word] {
			tok.kind = tBuiltin
			return tok, nil
		}
		if l.pos < len(l.src) && l.src[l.pos] == '(' {
			tok.kind = tFuncName
			return tok, nil
		}
		tok.kind = tName
		return tok, nil
	case ch >= '0' && ch <= '9' || ch == '.' && len(rest) > 1 && rest[1] >= '0' && rest[1] <= '9':
		return l.number()
	case ch == '"':
		l.pos++
		s, err := l.stringLiteral()
		tok.kind, tok.text = tString, s
		return tok, err
	case ch == '/' && !divides(l.last):
		l.pos++
		s, err := l.regexLiteral()
		tok.kind, tok.text = tRegex, s
		return tok, err
	}
	for _, op := range awkOperators {
		if strings.HasPrefix(rest, op.text) {
			l.pos += len(op.text)
			tok.kind = op.kind
			return tok, nil
		}
	}
	return tok, l.errorf("unexpected character %q", ch)
}

// awkOperators lists the operators, the longest first.
var awkOperators = []struct {
	text string
	kind awkTok
}{
	{"**=", tPowAssign},
	{"&&", tAnd}, {"||", tOr}, {"==", tEq}, {"!=", tNe}, {"<=", tLe}, {">=", tGe},
	{"!~", tNoMatch}, {"++", tIncr}, {"--", tDecr}, {"+=", tAddAssign}, {"-=", tSubAssign},
	{"*=", tMulAssign}, {"/=", tDivAssign}, {"%=", tModAssign}, {"^=", tPowAssign},
	{"**", tPow}, {">>", tAppend},
	{"{", tLbrace}, {"}", tRbrace}, {"(", tLparen}, {")", tRparen}, {"[", tLbracket},
	{"]", tRbracket}, {";", tSemi}, {",", tComma}, {"+", tAdd}, {"-", tSub}, {"*", tMul},
	{"/", tDiv}, {"%", tMod}, {"^", tPow}, {"!", tNot}, {">", tGt}, {"<", tLt},
	{"~", tMatch}, {"?", tQuestion}, {":", tColon}, {"=", tAssign}, {"$", tDollar}, {"|", tPipe},
}

func isAwkNameStart(ch byte) bool {
	return ch == '_' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
}

// number reads a numeric constant. As gawk does, 0x1F is hexadecimal and
// 017 octal when all its digits are.
func (l *awkLexer) number() (awkToken, error) {
	tok := awkToken{kind: tNumber, line: l.line}
	rest := l.src[l.pos:]
	if len(rest) > 2 && rest[0] == '0' && (rest[1] == 'x' || rest[1] == 'X') && isHexDigit(rest[2]) {
		end := 2
		for end < len(rest) && isHexDigit(rest[end]) {
			end++
		}
		n, _ := strconv.ParseUint(rest[2:end], 16, 64)
		if end-2 > 16 {
			f, _ := strconv.ParseFloat("0x"+rest[2:end]+"p0", 64)
			tok.num = f
		} else {
			tok.num = float64(n)
		}
		l.pos += end
		return tok, nil
	}
	end := awkNumberPrefix(rest)
	if end == 0 {
		return tok, l.errorf("invalid number")
	}
	text := rest[:end]
	if len(text) > 1 && text[0] == '0' && strings.Trim(text, "01234567") == "" {
		n, err := strconv.ParseUint(text, 8, 64)
		if err == nil {
			tok.num = float64(n)
			l.pos += end
			return tok, nil
		}
	}
	tok.num, _ = strconv.ParseFloat(text, 64)
	l.pos += end
	return tok, nil
}

func isHexDigit(ch byte) bool {
	return ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f' || ch >= 'A' && ch <= 'F'
}

// stringLiteral reads a string up to its closing quote, with its escapes.
func (l *awkLexer) stringLiteral() (string, error) {
	var out []byte
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		switch {
		case ch == '"':
			l.pos++
			return string(out), nil
		case ch == '\n':
			return "", l.errorf("unterminated string")
		case ch == '\\' && l.pos+1 < len(l.src):
			if l.src[l.pos+1] == '\n' {
				l.pos += 2
				l.line++
				continue
			}
			var n int
			out, n = awkEscape(out, l.src[l.pos+1:])
			l.pos += 1 + n
		default:
			out = append(out, ch)
			l.pos++
		}
	}
	return "", l.errorf("unterminated string")
}

// awkEscape appends what the escape sequence at the start of s (after its
// backslash) stands for, and returns how many bytes of s it took. An unknown
// sequence keeps its backslash, so that "\." still means a literal dot as a
// regex; "\/" and "\"" lose it.
func awkEscape(out []byte, s string) ([]byte, int) {
	switch ch := s[0]; ch {
	case 'n':
		return append(out, '\n'), 1
	case 't':
		return append(out, '\t'), 1
	case 'r':
		return append(out, '\r'), 1
	case '\\':
		return append(out, '\\'), 1
	case '"':
		return append(out, '"'), 1
	case '/':
		return append(out, '/'), 1
	case 'a':
		return append(out, 7), 1
	case 'b':
		return append(out, 8), 1
	case 'f':
		return append(out, 12), 1
	case 'v':
		return append(out, 11), 1
	case '0', '1', '2', '3', '4', '5', '6', '7':
		n, i := 0, 0
		for ; i < 3 && i < len(s) && s[i] >= '0' && s[i] <= '7'; i++ {
			n = n*8 + int(s[i]-'0')
		}
		return append(out, byte(n)), i
	default:
		return append(out, '\\', ch), 1
	}
}

// awkUnescape processes the escapes of a string given on the command line,
// such as the value of -v or -F.
func awkUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var out []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			var n int
			out, n = awkEscape(out, s[i+1:])
			i += n
			continue
		}
		out = append(out, s[i])
	}
	return string(out)
}

// regexLiteral reads a regex up to its closing slash. A slash in a bracket
// expression or after a backslash does not close it; "\/" becomes "/".
func (l *awkLexer) regexLiteral() (string, error) {
	var out []byte
	inBracket := false
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		switch {
		case ch == '\n':
			return "", l.errorf("unterminated regular expression")
		case ch == '\\' && l.pos+1 < len(l.src):
			if l.src[l.pos+1] == '/' {
				out = append(out, '/')
			} else {
				out = append(out, ch, l.src[l.pos+1])
			}
			l.pos += 2
			continue
		case ch == '[' && !inBracket:
			inBracket = true
			out = append(out, ch)
			l.pos++
			// A ] right after [ or [^ is a member of the set.
			if l.pos < len(l.src) && l.src[l.pos] == '^' {
				out = append(out, '^')
				l.pos++
			}
			if l.pos < len(l.src) && l.src[l.pos] == ']' {
				out = append(out, ']')
				l.pos++
			}
			continue
		case ch == '[' && inBracket && strings.HasPrefix(l.src[l.pos:], "[:"):
			if end := strings.Index(l.src[l.pos+2:], ":]"); end >= 0 && !strings.Contains(l.src[l.pos:l.pos+2+end], "\n") {
				out = append(out, l.src[l.pos:l.pos+end+4]...)
				l.pos += end + 4
				continue
			}
		case ch == ']' && inBracket:
			inBracket = false
		case ch == '/' && !inBracket:
			l.pos++
			return string(out), nil
		}
		out = append(out, ch)
		l.pos++
	}
	return "", l.errorf("unterminated regular expression")
}
