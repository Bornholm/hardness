package commands

import (
	"math"
	"strconv"
	"strings"
)

// awkKind tells what an awk value holds. A string that comes from the input
// (a field, a getline variable, an element of split, an assignment of -v)
// and looks like a number is a strnum: it compares as a number but prints as
// it was read.
type awkKind uint8

const (
	awkUninit awkKind = iota
	awkNum
	awkStr
	awkStrnum
)

// awkValue is the value of an expression or of a variable.
type awkValue struct {
	s    string
	n    float64
	kind awkKind
}

func awkNumber(n float64) awkValue { return awkValue{n: n, kind: awkNum} }
func awkString(s string) awkValue  { return awkValue{s: s, kind: awkStr} }

// awkInput makes the value of a string read from the input: a strnum when it
// looks like a number, a string otherwise.
func awkInput(s string) awkValue {
	if n, ok := awkLooksNumeric(s); ok {
		return awkValue{s: s, n: n, kind: awkStrnum}
	}
	return awkValue{s: s, kind: awkStr}
}

func awkBool(b bool) awkValue {
	if b {
		return awkNumber(1)
	}
	return awkNumber(0)
}

// isSpace tells whether ch is a blank as C's isspace sees it.
func awkIsSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v'
}

// awkNumberPrefix returns the length of the decimal number at the start of s,
// as strtod reads it, without hexadecimal or infinities: 0 if there is none.
func awkNumberPrefix(s string) int {
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return 0
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		if j < len(s) && s[j] >= '0' && s[j] <= '9' {
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			i = j
		}
	}
	return i
}

// awkSpecial reads the signed infinities and NaNs that gawk reads in input:
// "+inf", "-nan" and the like, with their sign.
func awkSpecial(s string) (float64, bool) {
	if len(s) != 4 || (s[0] != '+' && s[0] != '-') {
		return 0, false
	}
	switch strings.ToLower(s[1:]) {
	case "inf":
		if s[0] == '-' {
			return math.Inf(-1), true
		}
		return math.Inf(1), true
	case "nan":
		if s[0] == '-' {
			return math.Copysign(math.NaN(), -1), true
		}
		return math.NaN(), true
	}
	return 0, false
}

// awkStrToNum converts a string to a number as awk does: the longest decimal
// prefix after leading blanks, 0 if there is none.
func awkStrToNum(s string) float64 {
	i := 0
	for i < len(s) && awkIsSpace(s[i]) {
		i++
	}
	s = s[i:]
	if len(s) >= 4 {
		if n, ok := awkSpecial(s[:4]); ok && (len(s) == 4 || !isWordByte(s[4])) {
			return n
		}
	}
	end := awkNumberPrefix(s)
	if end == 0 {
		return 0
	}
	n, _ := strconv.ParseFloat(s[:end], 64) // out of range gives ±Inf, as strtod
	return n
}

// awkLooksNumeric tells whether the whole of s, blanks aside, is a number.
func awkLooksNumeric(s string) (float64, bool) {
	start, end := 0, len(s)
	for start < end && awkIsSpace(s[start]) {
		start++
	}
	for end > start && awkIsSpace(s[end-1]) {
		end--
	}
	s = s[start:end]
	if s == "" {
		return 0, false
	}
	if n, ok := awkSpecial(s); ok {
		return n, true
	}
	if awkNumberPrefix(s) != len(s) {
		return 0, false
	}
	n, _ := strconv.ParseFloat(s, 64)
	return n, true
}

// awkIntegral tells whether n prints as an integer.
func awkIntegral(n float64) bool {
	return n == math.Trunc(n) && !math.IsInf(n, 0)
}

// awkFormatInt prints an integral number in full, as gawk does for those
// past the range of a C long too.
func awkFormatInt(n float64) string {
	if n == 0 {
		return "0" // and not -0
	}
	if math.Abs(n) < 1<<63 {
		return strconv.FormatInt(int64(n), 10)
	}
	return strconv.FormatFloat(n, 'f', 0, 64)
}

// awkSpecialText prints an infinity or a NaN as gawk does.
func awkSpecialText(n float64) string {
	switch {
	case math.IsInf(n, 1):
		return "+inf"
	case math.IsInf(n, -1):
		return "-inf"
	case math.Signbit(n):
		return "-nan"
	}
	return "+nan"
}

// numToStr converts a number to a string with format, CONVFMT or OFMT: an
// integral value prints as an integer whatever the format.
func (in *awkInterp) numToStr(n float64, format string) string {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return awkSpecialText(n)
	}
	if awkIntegral(n) {
		return awkFormatInt(n)
	}
	// A format whose %s converts the number again, such as CONVFMT = "%s",
	// would recurse without end: the inner conversion uses %.6g.
	if format == "%.6g" || in.converting {
		return strconv.FormatFloat(n, 'g', 6, 64)
	}
	in.converting = true
	defer func() { in.converting = false }()
	s, err := in.sprintf(format, []awkValue{awkNumber(n)})
	if err != nil {
		in.fail("%v", err)
	}
	return s
}

// toStr converts a value to a string with CONVFMT.
func (in *awkInterp) toStr(v awkValue) string {
	if v.kind == awkNum {
		return in.numToStr(v.n, in.convfmt())
	}
	return v.s
}

// toOutput converts a value to a string with OFMT, as print does.
func (in *awkInterp) toOutput(v awkValue) string {
	if v.kind == awkNum {
		return in.numToStr(v.n, in.ofmt())
	}
	return v.s
}

func awkToNum(v awkValue) float64 {
	switch v.kind {
	case awkNum, awkStrnum:
		return v.n
	case awkStr:
		return awkStrToNum(v.s)
	}
	return 0
}

func awkToBool(v awkValue) bool {
	switch v.kind {
	case awkNum, awkStrnum:
		return v.n != 0
	case awkStr:
		return v.s != ""
	}
	return false
}

// compare compares two values as numbers when both are numeric (numbers,
// strnums or uninitialized), as strings otherwise. It returns -1, 0 or 1,
// and 2 when a NaN makes them unordered.
func (in *awkInterp) compare(a, b awkValue) int {
	if a.kind != awkStr && b.kind != awkStr {
		x, y := awkToNum(a), awkToNum(b)
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		case x == y:
			return 0
		}
		return 2
	}
	return strings.Compare(in.toStr(a), in.toStr(b))
}

// awkLower and awkUpper change the case of ASCII letters only, as in the C
// locale.
func awkLower(s string) string {
	b := []byte(s)
	for i, ch := range b {
		if ch >= 'A' && ch <= 'Z' {
			b[i] = ch + 'a' - 'A'
		}
	}
	return string(b)
}

func awkUpper(s string) string {
	b := []byte(s)
	for i, ch := range b {
		if ch >= 'a' && ch <= 'z' {
			b[i] = ch - 'a' + 'A'
		}
	}
	return string(b)
}
