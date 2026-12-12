package commands

import (
	"regexp"
	"strings"
)

// compileRegex compiles a POSIX regular expression, basic or extended, as
// grep and sed read them. Go has no backreferences: a pattern that uses one
// is refused.
func compileRegex(pattern string, extended, ignoreCase bool) (*regexp.Regexp, error) {
	expr := posixToGo(pattern, extended)
	if ignoreCase {
		expr = "(?i)" + expr
	}
	return regexp.Compile(expr)
}

// posixToGo rewrites a POSIX regular expression in the syntax of package
// regexp. In a basic expression, ( ) { } | + ? are ordinary characters and
// become operators when escaped; in an extended one it is the reverse, which
// is also what Go does. \< and \> become \b.
func posixToGo(pattern string, extended bool) string {
	var out strings.Builder
	// A * that has nothing before it to repeat is an ordinary character.
	atStart := true
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		switch {
		case ch == '[':
			end := bracketEnd(pattern, i)
			if end < 0 {
				out.WriteString(`\[`)
				break
			}
			out.WriteString(pattern[i : end+1])
			i = end
		case ch == '\\' && i+1 < len(pattern):
			i++
			next := pattern[i]
			switch {
			case next == '<' || next == '>':
				out.WriteString(`\b`)
			case strings.IndexByte("(){}|+?", next) >= 0 && !extended:
				out.WriteByte(next)
				atStart = next == '(' || next == '|'
				continue
			default:
				out.WriteByte('\\')
				out.WriteByte(next)
			}
		case !extended && strings.IndexByte("(){}|+?", ch) >= 0:
			out.WriteByte('\\')
			out.WriteByte(ch)
		case !extended && ch == '*' && atStart:
			out.WriteString(`\*`)
		case !extended && ch == '^' && !atStart:
			// In a basic expression ^ anchors at the start only, and $ at
			// the end only: elsewhere they are ordinary characters.
			out.WriteString(`\^`)
		case !extended && ch == '^':
			out.WriteByte(ch)
			continue // a * after the anchor is still an ordinary character
		case !extended && ch == '$' && !basicEnd(pattern[i+1:]):
			out.WriteString(`\$`)
		default:
			out.WriteByte(ch)
			if extended && (ch == '(' || ch == '|') {
				atStart = true
				continue
			}
		}
		atStart = false
	}
	return out.String()
}

// basicEnd reports whether a basic expression ends where rest starts, or one
// of its alternatives or groups does.
func basicEnd(rest string) bool {
	return rest == "" || strings.HasPrefix(rest, `\)`) || strings.HasPrefix(rest, `\|`)
}

// bracketEnd returns the index of the ] that closes the bracket expression
// starting at start, or -1.
func bracketEnd(pattern string, start int) int {
	i := start + 1
	if i < len(pattern) && pattern[i] == '^' {
		i++
	}
	// A ] right after the opening is a member of the set.
	if i < len(pattern) && pattern[i] == ']' {
		i++
	}
	for ; i < len(pattern); i++ {
		switch {
		case pattern[i] == '[' && i+1 < len(pattern) && pattern[i+1] == ':':
			if end := strings.Index(pattern[i+2:], ":]"); end >= 0 {
				i += end + 3
			}
		case pattern[i] == '\\' && i+1 < len(pattern):
			i++
		case pattern[i] == ']':
			return i
		}
	}
	return -1
}
