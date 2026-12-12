// Added by hardness: a bound on brace expansion, which upstream lets grow
// with the numbers written in the script.

package expand

import (
	"fmt"
	"strconv"

	"github.com/bornholm/hardness/third_party/mvdan-sh/syntax"
)

// BraceLimitError is returned for a word whose brace expansion would yield
// more words than [Config.MaxBraceWords].
type BraceLimitError struct {
	Limit int
}

func (e BraceLimitError) Error() string {
	return fmt.Sprintf("brace expansion over the limit of %d words", e.Limit)
}

// braceWords counts the words [Braces] would return for parts, stopping
// above limit.
func braceWords(parts []syntax.WordPart, limit int) int {
	for i, wp := range parts {
		br, ok := wp.(*syntax.BraceExp)
		if !ok {
			continue
		}
		rest := parts[i+1:]
		if br.Sequence {
			n := sequenceLen(br)
			if n == 0 {
				return 0
			}
			each := braceWords(rest, limit)
			if n > limit || each > limit || n*each > limit {
				return limit + 1
			}
			return n * each
		}
		total := 0
		for _, elem := range br.Elems {
			next := append(append([]syntax.WordPart{}, elem.Parts...), rest...)
			if total += braceWords(next, limit); total > limit {
				return limit + 1
			}
		}
		return total
	}
	return 1
}

// sequenceLen mirrors the loop of [Braces] over a {from..to..incr} sequence.
func sequenceLen(br *syntax.BraceExp) int {
	from, err1 := strconv.Atoi(br.Elems[0].Lit())
	to, err2 := strconv.Atoi(br.Elems[1].Lit())
	if err1 != nil || err2 != nil {
		from = int(br.Elems[0].Lit()[0])
		to = int(br.Elems[1].Lit()[0])
	}
	upward := from <= to
	incr := 1
	if !upward {
		incr = -1
	}
	if len(br.Elems) > 2 {
		n, _ := strconv.Atoi(br.Elems[2].Lit())
		if n != 0 && n > 0 == upward {
			incr = n
		}
	}
	span := to - from
	if !upward {
		span, incr = -span, -incr
	}
	if span < 0 || incr <= 0 {
		// The difference overflowed: more words than any limit.
		return int(^uint(0) >> 1)
	}
	return span/incr + 1
}
