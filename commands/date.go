package commands

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// date prints the date. The shell has no time zone but UTC.
func date(ctx context.Context, c *shell.Call) int {
	now := time.Now().UTC()
	if clock, ok := c.FS.(vfs.Clock); ok {
		now = clock.Now().UTC()
	}
	t := now
	var format string
	hasFormat := false
	args := c.Args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		value := func(name string) (string, bool) {
			if eq := strings.IndexByte(arg, '='); strings.HasPrefix(arg, "--") && eq >= 0 {
				return arg[eq+1:], true
			}
			if len(arg) > 2 && arg[1] != '-' {
				return arg[2:], true
			}
			if i+1 == len(args) {
				c.Errorf("option requires an argument -- '%s'", name)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case strings.HasPrefix(arg, "+"):
			if hasFormat {
				c.Errorf("multiple output formats specified")
				return 1
			}
			format, hasFormat = arg[1:], true
		case arg == "-u" || arg == "--utc" || arg == "--universal":
		case arg == "-d" || strings.HasPrefix(arg, "-d") || strings.HasPrefix(arg, "--date"):
			v, ok := value("d")
			if !ok {
				return 1
			}
			parsed, ok := parseDate(v, now)
			if !ok {
				c.Errorf("invalid date '%s'", v)
				return 1
			}
			t = parsed
		case arg == "-r" || strings.HasPrefix(arg, "-r") || strings.HasPrefix(arg, "--reference"):
			v, ok := value("r")
			if !ok {
				return 1
			}
			info, err := c.FS.Stat(c.Path(v))
			if err != nil {
				c.Errorf("%s: %s", v, errText(err))
				return 1
			}
			t = info.ModTime().UTC()
		case arg == "-R" || arg == "--rfc-email":
			format, hasFormat = "%a, %d %b %Y %H:%M:%S %z", true
		case arg == "-I" || strings.HasPrefix(arg, "-I") || strings.HasPrefix(arg, "--iso-8601"):
			spec := "date"
			if strings.HasPrefix(arg, "-I") && len(arg) > 2 {
				spec = arg[2:]
			} else if eq := strings.IndexByte(arg, '='); eq >= 0 {
				spec = arg[eq+1:]
			}
			f, ok := map[string]string{
				"date":    "%Y-%m-%d",
				"hours":   "%Y-%m-%dT%H%:z",
				"minutes": "%Y-%m-%dT%H:%M%:z",
				"seconds": "%Y-%m-%dT%H:%M:%S%:z",
				"ns":      "%Y-%m-%dT%H:%M:%S,%N%:z",
			}[spec]
			if !ok {
				c.Errorf("invalid argument '%s' for '--iso-8601'", spec)
				return 1
			}
			format, hasFormat = f, true
		case strings.HasPrefix(arg, "--rfc-3339="):
			f, ok := map[string]string{
				"date":    "%Y-%m-%d",
				"seconds": "%Y-%m-%d %H:%M:%S%:z",
				"ns":      "%Y-%m-%d %H:%M:%S.%N%:z",
			}[strings.TrimPrefix(arg, "--rfc-3339=")]
			if !ok {
				c.Errorf("invalid argument '%s' for '--rfc-3339'", strings.TrimPrefix(arg, "--rfc-3339="))
				return 1
			}
			format, hasFormat = f, true
		case arg == "-s" || strings.HasPrefix(arg, "--set"):
			c.Errorf("cannot set date: Operation not permitted")
			return 1
		case len(arg) > 1 && arg[0] == '-':
			c.Errorf("invalid option -- '%c'", arg[1])
			return 1
		default:
			c.Errorf("invalid date '%s'", arg)
			return 1
		}
	}
	if !hasFormat {
		format = "%a %b %e %H:%M:%S %Z %Y"
	}
	_, err := io.WriteString(c.Stdout, strftime(format, t)+"\n")
	if err != nil {
		return 1
	}
	return 0
}

var (
	dateISO = regexp.MustCompile(`(?i)^(\d{4})-(\d{1,2})-(\d{1,2})(?:[T ](\d{1,2}):(\d{2})(?::(\d{2})(?:[.,](\d{1,9}))?)?)?\s*(Z|UTC|[+-]\d{2}:?\d{2})?$`)
	// A relative item: a number, a unit, and "ago" perhaps.
	dateRelative = regexp.MustCompile(`^([+-]?\s*\d+)?\s*(seconds?|secs?|minutes?|mins?|hours?|days?|weeks?|fortnights?|months?|years?)(\s+ago)?$`)
)

// parseDate reads the dates of date -d: @seconds, ISO dates and times, now,
// today, yesterday, tomorrow, and relative items such as "3 days ago" or
// "+1 month", alone or after a date.
func parseDate(s string, now time.Time) (time.Time, bool) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return now.Truncate(24 * time.Hour), true
	}
	if strings.HasPrefix(s, "@") {
		v := s[1:]
		secs, frac, _ := strings.Cut(v, ".")
		n, err := strconv.ParseInt(secs, 10, 64)
		if err != nil {
			return time.Time{}, false
		}
		var ns int64
		if frac != "" {
			if len(frac) > 9 {
				frac = frac[:9]
			}
			f, err := strconv.ParseInt(frac+strings.Repeat("0", 9-len(frac)), 10, 64)
			if err != nil {
				return time.Time{}, false
			}
			ns = f
		}
		return time.Unix(n, ns).UTC(), true
	}
	// A date first, then relative items.
	base := now
	rest := s
	words := strings.Fields(s)
	for n := len(words); n > 0; n-- {
		head := strings.Join(words[:n], " ")
		if t, ok := parseAbsolute(head, now); ok {
			base, rest = t, strings.Join(words[n:], " ")
			break
		}
	}
	return applyRelative(base, rest)
}

func parseAbsolute(s string, now time.Time) (time.Time, bool) {
	switch s {
	case "now":
		return now, true
	case "today":
		return now, true
	case "yesterday":
		return now.AddDate(0, 0, -1), true
	case "tomorrow":
		return now.AddDate(0, 0, 1), true
	}
	m := dateISO.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, false
	}
	atoi := func(v string) int { n, _ := strconv.Atoi(v); return n }
	year, month, day := atoi(m[1]), atoi(m[2]), atoi(m[3])
	hour, minute, second, ns := atoi(m[4]), atoi(m[5]), atoi(m[6]), 0
	if m[7] != "" {
		ns = atoi(m[7] + strings.Repeat("0", 9-len(m[7])))
	}
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 60 {
		return time.Time{}, false
	}
	t := time.Date(year, time.Month(month), day, hour, minute, second, ns, time.UTC)
	if t.Day() != day {
		return time.Time{}, false // February 30
	}
	if zone := m[8]; zone != "" && zone != "z" && zone != "utc" {
		sign := 1
		if zone[0] == '-' {
			sign = -1
		}
		digits := strings.ReplaceAll(zone[1:], ":", "")
		offset := (atoi(digits[:2])*60 + atoi(digits[2:])) * 60 * sign
		t = t.Add(-time.Duration(offset) * time.Second)
	}
	return t, true
}

func applyRelative(t time.Time, s string) (time.Time, bool) {
	words := strings.Fields(s)
	for len(words) > 0 {
		// The longest run of words that is one item.
		matched := 0
		var m []string
		for n := min(len(words), 4); n > 0; n-- {
			if m = dateRelative.FindStringSubmatch(strings.Join(words[:n], " ")); m != nil {
				matched = n
				break
			}
		}
		if matched == 0 {
			return time.Time{}, false
		}
		words = words[matched:]
		n := 1
		if v := strings.ReplaceAll(m[1], " ", ""); v != "" {
			parsed, err := strconv.Atoi(v)
			if err != nil {
				return time.Time{}, false
			}
			n = parsed
		}
		if m[3] != "" {
			n = -n
		}
		unit := strings.TrimSuffix(m[2], "s")
		switch unit {
		case "second", "sec":
			t = t.Add(time.Duration(n) * time.Second)
		case "minute", "min":
			t = t.Add(time.Duration(n) * time.Minute)
		case "hour":
			t = t.Add(time.Duration(n) * time.Hour)
		case "day":
			t = t.AddDate(0, 0, n)
		case "week":
			t = t.AddDate(0, 0, 7*n)
		case "fortnight":
			t = t.AddDate(0, 0, 14*n)
		case "month":
			t = t.AddDate(0, n, 0)
		case "year":
			t = t.AddDate(n, 0, 0)
		}
	}
	return t, true
}

// strftime formats t as date +FORMAT does, with the flags - _ 0 ^ # and a
// width.
func strftime(format string, t time.Time) string {
	var b strings.Builder
	for i := 0; i < len(format); i++ {
		if format[i] != '%' || i+1 == len(format) {
			b.WriteByte(format[i])
			continue
		}
		i++
		var flag byte
		for i < len(format) && strings.IndexByte("-_0^#", format[i]) >= 0 {
			flag = format[i]
			i++
		}
		width := 0
		for i < len(format) && format[i] >= '0' && format[i] <= '9' {
			if width < 1024 {
				width = width*10 + int(format[i]-'0')
			}
			i++
		}
		colons := 0
		for i < len(format) && format[i] == ':' {
			colons++
			i++
		}
		if i == len(format) {
			b.WriteString(format[strings.LastIndexByte(format[:i], '%'):])
			break
		}
		text, numeric, pad := strftimeDirective(format[i], colons, t, flag, width)
		if text == "\x00" {
			b.WriteString(format[strings.LastIndexByte(format[:i], '%') : i+1])
			continue
		}
		b.WriteString(applyPad(text, numeric, pad, flag, width))
	}
	return b.String()
}

// strftimeDirective returns the text of one directive, whether it is a number
// and its default padding: the width and the character.
func strftimeDirective(ch byte, colons int, t time.Time, flag byte, width int) (string, bool, string) {
	num := func(n, digits int) (string, bool, string) {
		return strconv.Itoa(n), true, strings.Repeat("0", digits)
	}
	spaced := func(n, digits int) (string, bool, string) {
		return strconv.Itoa(n), true, strings.Repeat(" ", digits)
	}
	hour12 := t.Hour() % 12
	if hour12 == 0 {
		hour12 = 12
	}
	isoYear, isoWeek := t.ISOWeek()
	switch ch {
	case '%':
		return "%", false, ""
	case 'n':
		return "\n", false, ""
	case 't':
		return "\t", false, ""
	case 'a':
		return t.Format("Mon"), false, ""
	case 'A':
		return t.Format("Monday"), false, ""
	case 'b', 'h':
		return t.Format("Jan"), false, ""
	case 'B':
		return t.Format("January"), false, ""
	case 'c':
		return strftime("%a %b %e %H:%M:%S %Y", t), false, ""
	case 'C':
		return num(t.Year()/100, 2)
	case 'd':
		return num(t.Day(), 2)
	case 'D', 'x':
		return strftime("%m/%d/%y", t), false, ""
	case 'e':
		return spaced(t.Day(), 2)
	case 'F':
		return strftime("%Y-%m-%d", t), false, ""
	case 'g':
		return num(isoYear%100, 2)
	case 'G':
		return num(isoYear, 0)
	case 'H':
		return num(t.Hour(), 2)
	case 'I':
		return num(hour12, 2)
	case 'j':
		return num(t.YearDay(), 3)
	case 'k':
		return spaced(t.Hour(), 2)
	case 'l':
		return spaced(hour12, 2)
	case 'm':
		return num(int(t.Month()), 2)
	case 'M':
		return num(t.Minute(), 2)
	case 'N':
		digits := 9
		if width > 0 && width < 9 {
			digits = width
		}
		s := fmt.Sprintf("%09d", t.Nanosecond())[:digits]
		return s, false, ""
	case 'p':
		if t.Hour() < 12 {
			return "AM", false, ""
		}
		return "PM", false, ""
	case 'P':
		if t.Hour() < 12 {
			return "am", false, ""
		}
		return "pm", false, ""
	case 'r':
		return strftime("%I:%M:%S %p", t), false, ""
	case 'R':
		return strftime("%H:%M", t), false, ""
	case 's':
		return strconv.FormatInt(t.Unix(), 10), true, ""
	case 'S':
		return num(t.Second(), 2)
	case 'T', 'X':
		return strftime("%H:%M:%S", t), false, ""
	case 'u':
		wd := int(t.Weekday())
		if wd == 0 {
			wd = 7
		}
		return num(wd, 1)
	case 'U':
		return num((t.YearDay()+6-int(t.Weekday()))/7, 2)
	case 'V':
		return num(isoWeek, 2)
	case 'w':
		return num(int(t.Weekday()), 1)
	case 'W':
		return num((t.YearDay()+6-(int(t.Weekday())+6)%7)/7, 2)
	case 'y':
		return num(t.Year()%100, 2)
	case 'Y':
		return num(t.Year(), 0)
	case 'z':
		switch colons {
		case 1:
			return "+00:00", false, ""
		case 2:
			return "+00:00:00", false, ""
		}
		return "+0000", false, ""
	case 'Z':
		if flag == '#' {
			return "utc", false, ""
		}
		return "UTC", false, ""
	}
	return "\x00", false, ""
}

func applyPad(text string, numeric bool, pad string, flag byte, width int) string {
	switch flag {
	case '^':
		text = strings.ToUpper(text)
	case '-':
		return text
	}
	char := byte('0')
	if !numeric {
		char = ' '
	}
	if pad != "" {
		char = pad[0]
		if width == 0 {
			width = len(pad)
		}
	}
	switch flag {
	case '_':
		char = ' '
	case '0':
		char = '0'
	}
	if len(text) < width {
		if char == '0' && strings.HasPrefix(text, "-") {
			return "-" + strings.Repeat("0", width-len(text)) + text[1:]
		}
		return strings.Repeat(string(char), width-len(text)) + text
	}
	return text
}
