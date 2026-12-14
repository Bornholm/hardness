package commands

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// awkFormatSpec is one conversion of a printf format.
type awkFormatSpec struct {
	minus, plus, space, hash, zero bool
	width, prec                    int
	hasPrec                        bool
	verb                           byte
}

// errFormatArgs is the error of a format that has more conversions than
// arguments, which gawk refuses too.
var errFormatArgs = errors.New("not enough arguments to satisfy format string")

// sprintf formats values as printf does. Widths and precisions past
// MaxLineBytes are refused, and so is a result longer than MaxLineBytes.
func (in *awkInterp) sprintf(format string, args []awkValue) (string, error) {
	var out []byte
	next := 0
	arg := func() (awkValue, error) {
		if next >= len(args) {
			return awkValue{}, errFormatArgs
		}
		next++
		return args[next-1], nil
	}
	for i := 0; i < len(format); i++ {
		ch := format[i]
		if ch != '%' {
			out = append(out, ch)
			continue
		}
		start := i
		i++
		var spec awkFormatSpec
	flags:
		for ; i < len(format); i++ {
			switch format[i] {
			case '-':
				spec.minus = true
			case '+':
				spec.plus = true
			case ' ':
				spec.space = true
			case '#':
				spec.hash = true
			case '0':
				spec.zero = true
			default:
				break flags
			}
		}
		number := func() (int, bool, error) {
			if i < len(format) && format[i] == '*' {
				i++
				v, err := arg()
				if err != nil {
					return 0, false, err
				}
				n := awkToNum(v)
				if math.Abs(n) > MaxLineBytes || math.IsNaN(n) {
					return 0, false, errors.New("width or precision too large in format")
				}
				return int(n), true, nil
			}
			n, digits := 0, false
			for ; i < len(format) && format[i] >= '0' && format[i] <= '9'; i++ {
				if n = n*10 + int(format[i]-'0'); n > MaxLineBytes {
					return 0, false, errors.New("width or precision too large in format")
				}
				digits = true
			}
			return n, digits, nil
		}
		w, _, err := number()
		if err != nil {
			return "", err
		}
		if w < 0 {
			spec.minus, w = true, -w
		}
		spec.width = w
		if i < len(format) && format[i] == '.' {
			i++
			p, _, err := number()
			if err != nil {
				return "", err
			}
			spec.prec, spec.hasPrec = p, p >= 0
		}
		// Length modifiers of C mean nothing in awk.
		for i < len(format) && strings.IndexByte("hlLqjzt", format[i]) >= 0 {
			i++
		}
		if i >= len(format) {
			out = append(out, format[start:]...)
			break
		}
		spec.verb = format[i]
		var text string
		switch spec.verb {
		case '%':
			text = "%"
		case 'c':
			v, err := arg()
			if err != nil {
				return "", err
			}
			if v.kind == awkNum || v.kind == awkUninit {
				text = string([]byte{byte(int64(awkTruncate(v.n)))})
			} else if s := in.toStr(v); s != "" {
				text = s[:1]
			} else {
				text = "\x00"
			}
			text = awkPad(text, spec, false)
		case 's':
			v, err := arg()
			if err != nil {
				return "", err
			}
			text = in.toStr(v)
			if spec.hasPrec && spec.prec < len(text) {
				text = text[:spec.prec]
			}
			text = awkPad(text, spec, false)
		case 'd', 'i':
			v, err := arg()
			if err != nil {
				return "", err
			}
			text = awkFormatInteger(awkToNum(v), spec)
		case 'o', 'x', 'X', 'u':
			v, err := arg()
			if err != nil {
				return "", err
			}
			text = awkFormatUnsigned(awkToNum(v), spec)
		case 'e', 'E', 'f', 'F', 'g', 'G':
			v, err := arg()
			if err != nil {
				return "", err
			}
			text = awkFormatFloat(awkToNum(v), spec)
		default:
			// Not a conversion: printed as it is, as gawk does.
			text = format[start : i+1]
		}
		if len(out)+len(text) > MaxLineBytes {
			return "", fmt.Errorf("a formatted string is longer than %d MiB", MaxLineBytes>>20)
		}
		out = append(out, text...)
	}
	if len(out) > MaxLineBytes {
		return "", fmt.Errorf("a formatted string is longer than %d MiB", MaxLineBytes>>20)
	}
	return string(out), nil
}

// awkTruncate truncates toward zero, with 0 for what has no integer value.
func awkTruncate(n float64) float64 {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return 0
	}
	return math.Trunc(n)
}

// awkPad pads text to the width of spec, with zeros after the sign when
// numeric is set and the 0 flag is.
func awkPad(text string, spec awkFormatSpec, numeric bool) string {
	if len(text) >= spec.width {
		return text
	}
	fill := strings.Repeat(" ", spec.width-len(text))
	switch {
	case spec.minus:
		return text + fill
	case numeric && spec.zero:
		sign := ""
		if text != "" && strings.IndexByte("+- ", text[0]) >= 0 {
			sign, text = text[:1], text[1:]
		}
		if strings.HasPrefix(text, "0x") || strings.HasPrefix(text, "0X") {
			sign, text = sign+text[:2], text[2:]
		}
		return sign + strings.Repeat("0", len(fill)) + text
	}
	return fill + text
}

// awkSign returns the sign to print in front of a number.
func awkSign(negative bool, spec awkFormatSpec) string {
	switch {
	case negative:
		return "-"
	case spec.plus:
		return "+"
	case spec.space:
		return " "
	}
	return ""
}

// awkSpecialFormat prints an infinity or a NaN for any numeric conversion.
func awkSpecialFormat(n float64, spec awkFormatSpec) string {
	text := awkSpecialText(n)
	if text[0] == '+' && !spec.plus {
		text = text[1:]
		if spec.space {
			text = " " + text
		}
	}
	spec.zero = false
	return awkPad(text, spec, false)
}

// awkDigits applies a precision, the minimum number of digits, to digits.
func awkDigits(digits string, spec awkFormatSpec) string {
	if spec.hasPrec {
		if spec.prec == 0 && digits == "0" {
			return ""
		}
		if len(digits) < spec.prec {
			digits = strings.Repeat("0", spec.prec-len(digits)) + digits
		}
	}
	return digits
}

func awkFormatInteger(n float64, spec awkFormatSpec) string {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return awkSpecialFormat(n, spec)
	}
	n = math.Trunc(n)
	digits := awkFormatInt(math.Abs(n))
	text := awkSign(n < 0, spec) + awkDigits(digits, spec)
	if spec.hasPrec {
		spec.zero = false
	}
	return awkPad(text, spec, true)
}

func awkFormatUnsigned(n float64, spec awkFormatSpec) string {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return awkSpecialFormat(n, spec)
	}
	n = math.Trunc(n)
	if n >= 1<<64 || n < -(1<<63) {
		// Out of range of a C unsigned long: gawk prints it with %g.
		spec.verb = 'g'
		return awkFormatFloat(n, spec)
	}
	var u uint64
	if n < 0 {
		u = uint64(int64(n))
	} else {
		u = uint64(n)
	}
	var digits string
	switch spec.verb {
	case 'o':
		digits = strconv.FormatUint(u, 8)
	case 'x':
		digits = strconv.FormatUint(u, 16)
	case 'X':
		digits = strings.ToUpper(strconv.FormatUint(u, 16))
	default:
		digits = strconv.FormatUint(u, 10)
	}
	digits = awkDigits(digits, spec)
	if spec.hash {
		switch {
		case spec.verb == 'o' && !strings.HasPrefix(digits, "0"):
			digits = "0" + digits
		case spec.verb == 'x' && u != 0:
			digits = "0x" + digits
		case spec.verb == 'X' && u != 0:
			digits = "0X" + digits
		}
	}
	if spec.hasPrec {
		spec.zero = false
	}
	return awkPad(digits, spec, true)
}

func awkFormatFloat(n float64, spec awkFormatSpec) string {
	if math.IsNaN(n) || math.IsInf(n, 0) {
		return awkSpecialFormat(n, spec)
	}
	prec := 6
	if spec.hasPrec {
		prec = spec.prec
	}
	verb := spec.verb
	var text string
	switch verb {
	case 'f', 'F':
		text = strconv.FormatFloat(math.Abs(n), 'f', prec, 64)
		if spec.hash && prec == 0 {
			text += "."
		}
	case 'e', 'E':
		text = strconv.FormatFloat(math.Abs(n), 'e', prec, 64)
		if spec.hash && prec == 0 {
			text = strings.Replace(text, "e", ".e", 1)
		}
	default:
		text = awkFormatG(math.Abs(n), prec, spec.hash)
	}
	if verb == 'E' || verb == 'G' {
		text = strings.ToUpper(text)
	}
	return awkPad(awkSign(math.Signbit(n), spec)+text, spec, true)
}

// awkFormatG prints n >= 0 as C's %g does: %e when the exponent is below -4
// or at least the precision, %f otherwise, without trailing zeros unless
// hash is set.
func awkFormatG(n float64, prec int, hash bool) string {
	if prec == 0 {
		prec = 1
	}
	e := strconv.FormatFloat(n, 'e', prec-1, 64)
	mark := strings.LastIndexByte(e, 'e')
	exp, _ := strconv.Atoi(e[mark+1:])
	var text string
	if exp < -4 || exp >= prec {
		text = e
	} else {
		text = strconv.FormatFloat(n, 'f', prec-1-exp, 64)
	}
	if hash {
		if !strings.Contains(text, ".") {
			if mark := strings.IndexByte(text, 'e'); mark >= 0 {
				text = text[:mark] + "." + text[mark:]
			} else {
				text += "."
			}
		}
		return text
	}
	mantissa, exponent := text, ""
	if mark := strings.IndexByte(text, 'e'); mark >= 0 {
		mantissa, exponent = text[:mark], text[mark:]
	}
	if strings.Contains(mantissa, ".") {
		mantissa = strings.TrimRight(mantissa, "0")
		mantissa = strings.TrimSuffix(mantissa, ".")
	}
	return mantissa + exponent
}
