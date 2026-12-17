package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// maxDumpBytes bounds what base64 and xxd -r hold in memory at once.
const maxDumpBytes = 256 << 20

// readInputs reads the named files one after the other, or stdin, into one
// buffer. It reports a missing file and returns false.
func readInputs(c *Call, names []string) ([]byte, bool) {
	if len(names) == 0 {
		names = []string{"-"}
	}
	var all []byte
	ok := true
	for _, name := range names {
		r, err := openInput(c, name)
		if err != nil {
			c.Errorf("%s: %s", name, errText(err))
			ok = false
			continue
		}
		data, err := io.ReadAll(io.LimitReader(r, maxDumpBytes+1))
		_ = r.Close()
		if err != nil {
			c.Errorf("%s: %s", name, errText(err))
			ok = false
			continue
		}
		all = append(all, data...)
		if len(all) > maxDumpBytes {
			c.Errorf("the input is over %d MiB", maxDumpBytes>>20)
			return nil, false
		}
	}
	return all, ok
}

func base64Cmd(ctx context.Context, c *Call) int {
	f, err := parseFlags(c.Args[1:], "diw:", map[string]byte{"decode": 'd', "ignore-garbage": 'i', "wrap=": 'w'})
	if err != nil {
		c.Errorf("%v", err)
		return 1
	}
	if len(f.rest) > 1 {
		c.Errorf("extra operand '%s'", f.rest[1])
		return 1
	}
	wrap := 76
	if f.has('w') {
		n, err := strconv.Atoi(f.values['w'])
		if err != nil || n < 0 {
			c.Errorf("invalid wrap size: '%s'", f.values['w'])
			return 1
		}
		wrap = n
	}
	data, ok := readInputs(c, f.rest)
	if !ok {
		return 1
	}
	out := bufio.NewWriter(c.Stdout)
	defer func() { _ = out.Flush() }() // the reader is gone if this fails
	if f.has('d') {
		var clean []byte
		for _, b := range data {
			switch {
			case b == '\n':
			case f.has('i') && !isBase64Byte(b):
			default:
				clean = append(clean, b)
			}
		}
		decoded, err := decodeBase64(clean)
		out.Write(decoded)
		if err != nil {
			_ = out.Flush()
			c.Errorf("invalid input")
			return 1
		}
		return 0
	}
	text := base64.StdEncoding.EncodeToString(data)
	if wrap == 0 {
		out.WriteString(text)
	} else {
		for len(text) > wrap {
			out.WriteString(text[:wrap])
			out.WriteByte('\n')
			text = text[wrap:]
		}
		out.WriteString(text)
	}
	if len(data) > 0 && wrap > 0 {
		out.WriteByte('\n')
	}
	return 0
}

func isBase64Byte(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '+' || b == '/' || b == '='
}

// decodeBase64 decodes what it can and tells whether the input was valid:
// whole groups of four, padding only at the end.
func decodeBase64(text []byte) ([]byte, error) {
	var out []byte
	for len(text) > 0 {
		n := min(len(text), 4)
		group := text[:n]
		text = text[n:]
		if n < 4 {
			decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(string(group), "="))
			out = append(out, decoded...)
			if err != nil {
				return out, err
			}
			return out, fmt.Errorf("truncated input")
		}
		decoded, err := base64.StdEncoding.DecodeString(string(group))
		out = append(out, decoded...)
		if err != nil {
			return out, err
		}
		if bytes.IndexByte(group, '=') >= 0 && len(text) > 0 {
			return out, fmt.Errorf("data after the padding")
		}
	}
	return out, nil
}

func xxd(ctx context.Context, c *Call) (code int) {
	f, err := parseFlags(c.Args[1:], "rpuaic:g:l:s:", nil)
	if err != nil {
		c.Errorf("%v", err)
		return 1
	}
	number := func(flag byte) (int64, bool) {
		v := f.values[flag]
		n, err := strconv.ParseInt(v, 0, 64)
		if err != nil || n < 0 {
			c.Errorf("invalid number for -%c: '%s'", flag, v)
			return 0, false
		}
		return n, true
	}
	if len(f.rest) > 2 {
		c.Errorf("too many arguments")
		return 1
	}
	inName := "-"
	if len(f.rest) > 0 {
		inName = f.rest[0]
	}
	out := c.Stdout
	if len(f.rest) == 2 {
		file, err := c.FS.OpenFile(c.Path(f.rest[1]), writeFlags, 0o644)
		if err != nil {
			c.Errorf("%s: %s", f.rest[1], errText(err))
			return 2
		}
		// The dump is checked once written: a full quota fails xxd.
		defer func() {
			if err := file.Close(); err != nil && code == 0 {
				c.Errorf("%s: %s", f.rest[1], errText(err))
				code = 2
			}
		}()
		out = file
	}
	r, err := openInput(c, inName)
	if err != nil {
		c.Errorf("%s: %s", inName, errText(err))
		return 2
	}
	defer func() { _ = r.Close() }()
	w := bufio.NewWriter(out)
	defer func() {
		if err := w.Flush(); err != nil && code == 0 && !isClosedPipe(err) {
			c.Errorf("%s", errText(err))
			code = 2
		}
	}()

	if f.has('r') {
		return xxdReverse(c, r, w, f.has('p'))
	}
	var skip, limit int64 = 0, -1
	if f.has('s') {
		n, ok := number('s')
		if !ok {
			return 1
		}
		skip = n
	}
	if f.has('l') {
		n, ok := number('l')
		if !ok {
			return 1
		}
		limit = n
	}
	if skip > 0 {
		if _, err := io.CopyN(io.Discard, r, skip); err != nil && err != io.EOF {
			c.Errorf("%s: %s", inName, errText(err))
			return 2
		}
	}
	var in io.Reader = bufio.NewReader(r)
	if limit >= 0 {
		in = io.LimitReader(in, limit)
	}
	cols, group := 16, 2
	if f.has('p') {
		cols = 30
	}
	if f.has('i') {
		cols = 12
	}
	if f.has('c') {
		n, ok := number('c')
		if !ok {
			return 1
		}
		if n < 1 || n > 256 {
			c.Errorf("invalid number of columns (max. 256)")
			return 1
		}
		cols = int(n)
	}
	if f.has('g') {
		n, ok := number('g')
		if !ok {
			return 1
		}
		group = int(n)
	}
	if group < 1 {
		group = cols
	}
	hexDigits := "0123456789abcdef"
	if f.has('u') {
		hexDigits = "0123456789ABCDEF"
	}
	switch {
	case f.has('p'):
		return xxdPlain(c, in, w, cols, hexDigits)
	case f.has('i'):
		return xxdInclude(c, in, w, cols, inName, f.has('u'))
	}
	width := 2*cols + (cols+group-1)/group
	format := func(offset int64, chunk []byte) string {
		var hex strings.Builder
		for i, b := range chunk {
			hex.WriteByte(hexDigits[b>>4])
			hex.WriteByte(hexDigits[b&15])
			if (i+1)%group == 0 {
				hex.WriteByte(' ')
			}
		}
		return fmt.Sprintf("%08x: %-*s %s\n", offset, width, hex.String(), printable(chunk))
	}
	// With -a, a run of lines of zeros shows as its first line and "*", as
	// xxd does: a run of two shows whole, and so does one of three at the end
	// of the input, which ends with its last line.
	var run []string
	flush := func(last bool) {
		switch {
		case len(run) == 0:
		case len(run) <= 2 || last && len(run) == 3:
			for _, l := range run {
				w.WriteString(l)
			}
		case last:
			w.WriteString(run[0])
			w.WriteString("*\n")
			w.WriteString(run[len(run)-1])
		default:
			w.WriteString(run[0])
			w.WriteString("*\n")
		}
		run = run[:0]
	}
	line := make([]byte, cols)
	offset := skip
	for {
		n, err := io.ReadFull(in, line)
		if n > 0 {
			chunk := line[:n]
			text := format(offset, chunk)
			if f.has('a') && n == cols && bytes.Count(chunk, []byte{0}) == n {
				run = append(run, text)
			} else {
				flush(false)
				w.WriteString(text)
			}
			offset += int64(n)
		}
		if err != nil {
			if err != io.EOF && err != io.ErrUnexpectedEOF {
				c.Errorf("%s: %s", inName, errText(err))
				return 2
			}
			break
		}
	}
	flush(true)
	return 0
}

func printable(b []byte) string {
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 0x20 && c < 0x7f {
			out[i] = c
		} else {
			out[i] = '.'
		}
	}
	return string(out)
}

func xxdPlain(c *Call, in io.Reader, w *bufio.Writer, cols int, hexDigits string) int {
	buf := make([]byte, cols)
	for {
		n, err := io.ReadFull(in, buf)
		if n > 0 {
			for _, b := range buf[:n] {
				w.WriteByte(hexDigits[b>>4])
				w.WriteByte(hexDigits[b&15])
			}
			w.WriteByte('\n')
		}
		if err != nil {
			if err != io.EOF && err != io.ErrUnexpectedEOF {
				c.Errorf("%s", errText(err))
				return 2
			}
			return 0
		}
	}
}

func xxdInclude(c *Call, in io.Reader, w *bufio.Writer, cols int, name string, upper bool) int {
	data, err := io.ReadAll(io.LimitReader(in, maxDumpBytes))
	if err != nil {
		c.Errorf("%s", errText(err))
		return 2
	}
	varName := ""
	if name != "-" {
		varName = cName(name)
		fmt.Fprintf(w, "unsigned char %s[] = {\n", varName)
	}
	format := "0x%02x"
	if upper {
		format = "0X%02X"
	}
	for i, b := range data {
		if i%cols == 0 {
			w.WriteString("  ")
		} else {
			w.WriteByte(' ')
		}
		fmt.Fprintf(w, format, b)
		if i < len(data)-1 {
			w.WriteByte(',')
		}
		if i%cols == cols-1 || i == len(data)-1 {
			w.WriteByte('\n')
		}
	}
	if name != "-" {
		fmt.Fprintf(w, "};\nunsigned int %s_len = %d;\n", varName, len(data))
	}
	return 0
}

// cName turns a file name into a C identifier, as xxd -i does.
func cName(name string) string {
	var b strings.Builder
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			if i == 0 {
				b.WriteString("__")
			}
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// xxdReverse turns a dump back into bytes: a hexdump with offsets, or with
// -p a plain run of hexadecimal digits.
func xxdReverse(c *Call, r io.Reader, w *bufio.Writer, plain bool) int {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	if plain {
		high := -1
		for sc.Scan() {
			for _, ch := range sc.Bytes() {
				v := hexValue(ch)
				if v < 0 {
					continue
				}
				if high < 0 {
					high = v
					continue
				}
				w.WriteByte(byte(high<<4 | v))
				high = -1
			}
		}
		return 0
	}
	// The output is built in memory: offsets may go back, as in a dump
	// edited by hand.
	var out []byte
	for sc.Scan() {
		line := sc.Text()
		head, rest, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		offset, err := strconv.ParseInt(strings.TrimSpace(head), 16, 64)
		if err != nil || offset < 0 || offset > maxDumpBytes {
			continue
		}
		// The text column starts after two spaces in a row.
		if i := strings.Index(rest, "  "); i >= 0 {
			rest = rest[:i]
		}
		var data []byte
		high := -1
		for i := 0; i < len(rest); i++ {
			v := hexValue(rest[i])
			if v < 0 {
				if rest[i] != ' ' {
					break
				}
				continue
			}
			if high < 0 {
				high = v
				continue
			}
			data = append(data, byte(high<<4|v))
			high = -1
		}
		end := int(offset) + len(data)
		if end > len(out) {
			out = append(out, make([]byte, end-len(out))...)
		}
		copy(out[offset:], data)
	}
	w.Write(out)
	return 0
}

func hexValue(ch byte) int {
	switch {
	case ch >= '0' && ch <= '9':
		return int(ch - '0')
	case ch >= 'a' && ch <= 'f':
		return int(ch-'a') + 10
	case ch >= 'A' && ch <= 'F':
		return int(ch-'A') + 10
	}
	return -1
}

// odType is one output format of od: -t c, a, or a number of size bytes.
type odType struct {
	kind  byte // 'c', 'a', 'o', 'x', 'd', 'u'
	size  int
	width int // of a field, without the space before it
	text  bool
	// pad is how much wider than width its fields get in all, to line up
	// with the other types of the line.
	pad int
}

var odWidths = map[byte]map[int]int{
	'o': {1: 3, 2: 6, 4: 11, 8: 22},
	'x': {1: 2, 2: 4, 4: 8, 8: 16},
	'u': {1: 3, 2: 5, 4: 10, 8: 20},
	'd': {1: 4, 2: 6, 4: 11, 8: 20},
}

// parseODType parses one argument of -t, which may hold several types.
func parseODType(spec string) ([]odType, error) {
	var types []odType
	for len(spec) > 0 {
		kind := spec[0]
		spec = spec[1:]
		switch kind {
		case 'c', 'a':
			t := odType{kind: kind, size: 1, width: 3}
			if strings.HasPrefix(spec, "z") {
				spec = spec[1:]
				t.text = true
			}
			types = append(types, t)
			continue
		case 'o', 'x', 'd', 'u':
		default:
			return nil, fmt.Errorf("invalid character '%c' in type string", kind)
		}
		size := 4
		if kind == 'd' || kind == 'u' || kind == 'o' || kind == 'x' {
			switch {
			case len(spec) > 0 && spec[0] >= '0' && spec[0] <= '9':
				n := 0
				for len(spec) > 0 && spec[0] >= '0' && spec[0] <= '9' {
					n = n*10 + int(spec[0]-'0')
					spec = spec[1:]
				}
				size = n
			case strings.HasPrefix(spec, "C"):
				size, spec = 1, spec[1:]
			case strings.HasPrefix(spec, "S"):
				size, spec = 2, spec[1:]
			case strings.HasPrefix(spec, "I"):
				size, spec = 4, spec[1:]
			case strings.HasPrefix(spec, "L"):
				size, spec = 8, spec[1:]
			}
		}
		width, ok := odWidths[kind][size]
		if !ok {
			return nil, fmt.Errorf("invalid type string '%c%d': this system doesn't provide a %d-byte integral type", kind, size, size)
		}
		t := odType{kind: kind, size: size, width: width}
		if strings.HasPrefix(spec, "z") {
			spec = spec[1:]
			t.text = true
		}
		types = append(types, t)
	}
	return types, nil
}

var odNames = [...]string{
	"nul", "soh", "stx", "etx", "eot", "enq", "ack", "bel", "bs", "ht", "nl", "vt", "ff", "cr", "so", "si",
	"dle", "dc1", "dc2", "dc3", "dc4", "nak", "syn", "etb", "can", "em", "sub", "esc", "fs", "gs", "rs", "us",
	"sp",
}

// field formats the value of t at the start of b, which holds t.size bytes.
func (t odType) field(b []byte) string {
	switch t.kind {
	case 'c':
		switch c := b[0]; c {
		case 0:
			return `\0`
		case '\a':
			return `\a`
		case '\b':
			return `\b`
		case '\f':
			return `\f`
		case '\n':
			return `\n`
		case '\r':
			return `\r`
		case '\t':
			return `\t`
		case '\v':
			return `\v`
		default:
			if c >= 0x20 && c < 0x7f {
				return string(c)
			}
			return fmt.Sprintf("%03o", c)
		}
	case 'a':
		c := b[0] & 0x7f
		switch {
		case int(c) < len(odNames):
			return odNames[c]
		case c == 0x7f:
			return "del"
		}
		return string(c)
	}
	var v uint64
	switch t.size {
	case 1:
		v = uint64(b[0])
	case 2:
		v = uint64(binary.LittleEndian.Uint16(b))
	case 4:
		v = uint64(binary.LittleEndian.Uint32(b))
	case 8:
		v = binary.LittleEndian.Uint64(b)
	}
	switch t.kind {
	case 'o':
		return fmt.Sprintf("%0*o", t.width, v)
	case 'x':
		return fmt.Sprintf("%0*x", t.size*2, v)
	case 'u':
		return strconv.FormatUint(v, 10)
	}
	// d: sign-extend.
	shift := 64 - 8*t.size
	return strconv.FormatInt(int64(v<<shift)>>shift, 10)
}

func od(ctx context.Context, c *Call) int {
	f, err := parseFlags(c.Args[1:], "A:t:j:N:w:vbcdox", map[string]byte{
		"address-radix=": 'A', "format=": 't', "skip-bytes=": 'j', "read-bytes=": 'N', "width=": 'w', "output-duplicates": 'v',
	})
	if err != nil {
		c.Errorf("%v", err)
		return 1
	}
	radix := byte('o')
	if f.has('A') {
		v := f.values['A']
		if len(v) != 1 || !strings.Contains("doxn", v) {
			c.Errorf("invalid output address radix '%s'; it must be one character from [doxn]", v)
			return 1
		}
		radix = v[0]
	}
	// The types, in the order of the options that give them.
	var types []odType
	tValues := tValuesOf(c.Args[1:])
	for _, flag := range f.order {
		spec := map[byte]string{'b': "o1", 'c': "c", 'd': "u2", 'o': "o2", 'x': "x2"}[flag]
		if flag == 't' {
			if len(tValues) == 0 {
				continue
			}
			spec, tValues = tValues[0], tValues[1:]
		}
		if spec == "" {
			continue
		}
		t, err := parseODType(spec)
		if err != nil {
			c.Errorf("%v", err)
			return 1
		}
		types = append(types, t...)
	}
	if len(types) == 0 {
		types = []odType{{kind: 'o', size: 2, width: 6}}
	}
	parseSize := func(flag byte) (int64, bool) {
		v := f.values[flag]
		n, err := parseODSize(v)
		if err != nil {
			c.Errorf("invalid argument '%s'", v)
			return 0, false
		}
		return n, true
	}
	var skip, limit int64 = 0, -1
	if f.has('j') {
		n, ok := parseSize('j')
		if !ok {
			return 1
		}
		skip = n
	}
	if f.has('N') {
		n, ok := parseSize('N')
		if !ok {
			return 1
		}
		limit = n
	}
	// Each line holds a whole number of fields of every type.
	unit := 1
	for _, t := range types {
		unit = lcm(unit, t.size)
	}
	perLine := 16
	if f.has('w') {
		n, err := strconv.Atoi(f.values['w'])
		if err != nil || n <= 0 {
			c.Errorf("invalid -w argument '%s'", f.values['w'])
			return 1
		}
		perLine = n
	}
	if perLine%unit != 0 {
		c.Errorf("warning: invalid width %d; using %d instead", perLine, unit)
		perLine = unit
	}
	// The lines of the types line up: each takes the width of the widest,
	// the difference spread over its fields, as GNU od does.
	lineWidth := 0
	for _, t := range types {
		lineWidth = max(lineWidth, (perLine/t.size)*(t.width+1))
	}
	for i := range types {
		types[i].pad = lineWidth - (perLine/types[i].size)*types[i].width
	}

	inputs := f.rest
	if len(inputs) == 0 {
		inputs = []string{"-"}
	}
	var readers []io.Reader
	code := 0
	for _, name := range inputs {
		r, err := openInput(c, name)
		if err != nil {
			c.Errorf("%s: %s", name, errText(err))
			code = 1
			continue
		}
		defer func() { _ = r.Close() }()
		readers = append(readers, r)
	}
	if len(readers) == 0 {
		return code
	}
	var in io.Reader = bufio.NewReader(io.MultiReader(readers...))
	if skip > 0 {
		n, _ := io.CopyN(io.Discard, in, skip)
		if n < skip {
			c.Errorf("cannot skip past end of combined input")
			return 1
		}
	}
	if limit >= 0 {
		in = io.LimitReader(in, limit)
	}
	w := bufio.NewWriter(c.Stdout)
	defer func() { _ = w.Flush() }() // the reader is gone if this fails
	address := func(n int64) string {
		switch radix {
		case 'd':
			return fmt.Sprintf("%07d", n)
		case 'x':
			return fmt.Sprintf("%06x", n)
		case 'n':
			return ""
		}
		return fmt.Sprintf("%07o", n)
	}
	offset := skip
	line := make([]byte, perLine)
	var last []byte
	starred := false
	for {
		n, err := io.ReadFull(in, line)
		if n > 0 {
			chunk := line[:n]
			if !f.has('v') && n == perLine && last != nil && bytes.Equal(chunk, last) {
				if !starred {
					w.WriteString("*\n")
					starred = true
				}
			} else {
				starred = false
				addr := address(offset)
				for i, t := range types {
					if i == 0 {
						w.WriteString(addr)
					} else {
						w.WriteString(strings.Repeat(" ", len(addr)))
					}
					t.write(w, chunk, perLine)
					w.WriteByte('\n')
				}
			}
			last = append(last[:0], chunk...)
			offset += int64(n)
		}
		if err != nil {
			if err != io.EOF && err != io.ErrUnexpectedEOF {
				c.Errorf("%s", errText(err))
				return 1
			}
			break
		}
	}
	if radix != 'n' {
		w.WriteString(address(offset))
		w.WriteByte('\n')
	}
	return code
}

// write writes the fields of t for chunk, a line of perLine bytes at most.
func (t odType) write(w *bufio.Writer, chunk []byte, perLine int) {
	fields := perLine / t.size
	blank := (perLine - len(chunk)) / t.size
	padLeft := t.pad
	b := make([]byte, t.size)
	for i := fields; i > blank; i-- {
		k := fields - i
		clear(b)
		copy(b, chunk[min(k*t.size, len(chunk)):])
		next := t.pad * (i - 1) / fields
		fmt.Fprintf(w, "%*s", padLeft-next+t.width, t.field(b))
		padLeft = next
	}
	if t.text {
		fmt.Fprintf(w, "%*s", blank*t.width+t.pad*blank/fields, "")
		w.WriteString("  >")
		w.WriteString(printable(chunk))
		w.WriteString("<")
	}
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func lcm(a, b int) int { return a / gcd(a, b) * b }

// tValuesOf returns the values given to -t, in order.
func tValuesOf(args []string) []string {
	var values []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "--format=") {
			values = append(values, strings.TrimPrefix(arg, "--format="))
			continue
		}
		if arg == "--format" && i+1 < len(args) {
			values = append(values, args[i+1])
			i++
			continue
		}
		if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
			continue
		}
		for j := 1; j < len(arg); j++ {
			switch arg[j] {
			case 't':
				if j+1 < len(arg) {
					values = append(values, arg[j+1:])
				} else if i+1 < len(args) {
					values = append(values, args[i+1])
					i++
				}
				j = len(arg)
			case 'A', 'j', 'N', 'w':
				if j+1 == len(arg) {
					i++
				}
				j = len(arg)
			}
		}
	}
	return values
}

// parseODSize parses a byte count, with an optional suffix: b for 512, k or
// K for 1024, m or M for 1024*1024, and 0x for hexadecimal.
func parseODSize(v string) (int64, error) {
	mult := int64(1)
	switch {
	case strings.HasSuffix(v, "b"):
		mult, v = 512, strings.TrimSuffix(v, "b")
	case strings.HasSuffix(v, "k"), strings.HasSuffix(v, "K"):
		mult, v = 1024, v[:len(v)-1]
	case strings.HasSuffix(v, "m"), strings.HasSuffix(v, "M"):
		mult, v = 1<<20, v[:len(v)-1]
	}
	n, err := strconv.ParseInt(v, 0, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size")
	}
	return n * mult, nil
}
