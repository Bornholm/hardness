package commands

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bornholm/hardness/shell"
)

// Memory costs, besides the bytes of strings: an element of an array (its
// key and value headers, its slot in the map) and a field of the record.
const (
	awkEntryOverhead = 64
	awkFieldOverhead = 24
	// awkMaxStreams bounds the files open at once for print and getline.
	awkMaxStreams = 256
	// awkRegexCache bounds the dynamic regexes kept compiled.
	awkRegexCache = 64
	// awkMaxRegexBytes bounds the source of a dynamic regex.
	awkMaxRegexBytes = 64 << 10
)

// awkCell holds a variable: a scalar or an array. A parameter given an
// untyped variable refers to it through ref until it is used: as an array,
// it becomes the array of the caller; as a scalar, it is its own.
type awkCell struct {
	v     awkValue
	arr   *awkArray
	ref   *awkCell
	owned bool // the array was made for this cell, not passed to it
}

// awkArray is an associative array. size is what it accounts for.
type awkArray struct {
	m    map[string]awkValue
	size int
	env  bool // ENVIRON: a missing name is looked up in the shell
}

func newAwkArray() *awkArray { return &awkArray{m: map[string]awkValue{}} }

// awkCtrl tells how a statement ended.
type awkCtrl uint8

const (
	ctrlNone awkCtrl = iota
	ctrlBreak
	ctrlContinue
	ctrlNext
	ctrlNextfile
	ctrlExit
	ctrlReturn
)

// awkError is a runtime error: the program stops with exit status 2.
type awkError struct {
	msg   string
	quiet bool // nobody reads the output any more: no message
}

// awkCtrlPanic carries next, nextfile and exit out of a function call.
type awkCtrlPanic struct{ ctrl awkCtrl }

// awkInterp runs a program.
type awkInterp struct {
	ctx    context.Context
	c      *shell.Call
	prog   *awkProgram
	budget int
	mem    int

	globals []awkCell
	frame   []awkCell
	retval  awkValue
	calls   int
	units   int
	steps   int

	// The current record, split into fields lazily, with the FS in force
	// when it was read.
	record    string
	fields    []string
	split     bool
	recordFS  string
	fieldsMem int

	// The main input: ARGV is read as it goes.
	argIndex int
	main     *awkReader
	sawFile  bool
	stdin    *awkReader

	stdout  *bufio.Writer
	stderr  *bufio.Writer // of print > "/dev/stderr", flushed after each print
	streams map[string]*awkStream
	regexes map[string]*regexp.Regexp
	// regexBytes is the source size of the regexes in the cache.
	regexBytes int

	// converting is set while CONVFMT or OFMT formats a number.
	converting bool

	rnd      *rand.Rand
	seed     float64
	exitCode int
}

func (in *awkInterp) fail(format string, args ...any) {
	panic(&awkError{msg: fmt.Sprintf(format, args...)})
}

// tick counts a step, and stops the program once the deadline has passed.
func (in *awkInterp) tick() {
	in.steps++
	if in.steps&1023 == 0 && in.ctx.Err() != nil {
		in.fail("stopped: %v", in.ctx.Err())
	}
}

// charge accounts for delta bytes of memory, and stops the program past its
// budget.
func (in *awkInterp) charge(delta int) {
	in.mem += delta
	if delta > 0 && in.mem > in.budget {
		in.fail("%v", in.tooLarge())
	}
}

// room is what is left of the budget.
func (in *awkInterp) room() int { return max(in.budget-in.mem, 0) }

func (in *awkInterp) checkLength(n int) {
	if n > MaxLineBytes {
		in.fail("a string is longer than %d MiB", MaxLineBytes>>20)
	}
}

// Special variables, read as strings.
func (in *awkInterp) special(idx int) string { return in.toStr(in.globals[idx].v) }
func (in *awkInterp) convfmt() string {
	v := in.globals[gCONVFMT].v
	if v.kind == awkNum {
		return "%.6g"
	}
	return v.s
}
func (in *awkInterp) ofmt() string {
	v := in.globals[gOFMT].v
	if v.kind == awkNum {
		return "%.6g"
	}
	return v.s
}

// Variables.

func (in *awkInterp) cell(ref *awkVarRef) *awkCell {
	if ref.scope == awkLocal {
		return &in.frame[ref.idx]
	}
	return &in.globals[ref.idx]
}

// isNF tells whether ref is NF, which is computed from the record.
func isNF(ref *awkVarRef) bool { return ref.scope == awkGlobal && ref.idx == gNF }

func (in *awkInterp) getVar(ref *awkVarRef) awkValue {
	if ref.scope == awkGlobal && ref.idx == gNF {
		in.ensureSplit()
		return awkNumber(float64(len(in.fields)))
	}
	c := in.cell(ref)
	if c.arr != nil {
		in.fail("can't use array %s in a scalar context", ref.name)
	}
	return c.v
}

func (in *awkInterp) setCell(c *awkCell, name string, v awkValue) {
	if c.arr != nil {
		in.fail("can't assign to %s: it is an array", name)
	}
	c.ref = nil
	in.charge(len(v.s) - len(c.v.s))
	c.v = v
}

func (in *awkInterp) setVar(ref *awkVarRef, v awkValue) {
	if ref.scope == awkGlobal && ref.idx == gNF {
		in.setNF(awkToNum(v))
		return
	}
	in.setCell(in.cell(ref), ref.name, v)
}

func (in *awkInterp) arrayOf(ref *awkVarRef) *awkArray {
	if ref.scope == awkGlobal && ref.idx == gNF {
		in.fail("can't use NF as an array")
	}
	return in.arrayOfCell(in.cell(ref), ref.name)
}

func (in *awkInterp) arrayOfCell(c *awkCell, name string) *awkArray {
	if c.arr != nil {
		return c.arr
	}
	if c.ref != nil {
		c.arr = in.arrayOfCell(c.ref, name)
		c.ref = nil
		return c.arr
	}
	if c.v.kind != awkUninit {
		in.fail("can't use scalar %s as an array", name)
	}
	c.arr, c.owned = newAwkArray(), true
	return c.arr
}

// Arrays.

func (in *awkInterp) subscript(subs []awkExpr) string {
	if len(subs) == 1 {
		return in.toStr(in.eval(subs[0]))
	}
	sep := in.special(gSUBSEP)
	var b strings.Builder
	for i, sub := range subs {
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(in.toStr(in.eval(sub)))
		in.checkLength(b.Len())
	}
	return b.String()
}

// lookup returns the element key of arr, and whether it exists. ENVIRON
// looks names up in the shell the first time.
func (in *awkInterp) lookup(arr *awkArray, key string) (awkValue, bool) {
	v, ok := arr.m[key]
	if !ok && arr.env && in.c.Getenv != nil {
		if value := in.c.Getenv(key); value != "" {
			v, ok = awkInput(value), true
			in.store(arr, key, v)
		}
	}
	return v, ok
}

func (in *awkInterp) store(arr *awkArray, key string, v awkValue) {
	old, ok := arr.m[key]
	delta := len(v.s) - len(old.s)
	if !ok {
		delta = len(key) + len(v.s) + awkEntryOverhead
	}
	in.charge(delta)
	arr.size += delta
	arr.m[key] = v
}

func (in *awkInterp) remove(arr *awkArray, key string) {
	if old, ok := arr.m[key]; ok {
		size := len(key) + len(old.s) + awkEntryOverhead
		in.charge(-size)
		arr.size -= size
		delete(arr.m, key)
	}
}

func (in *awkInterp) clear(arr *awkArray) {
	in.charge(-arr.size)
	arr.size = 0
	arr.m = map[string]awkValue{}
}

// sortedKeys returns the keys of an array in a stable order: numeric order
// when they are all integers, byte order otherwise. Awk leaves the order
// unspecified; a stable one makes outputs reproducible.
func sortedKeys(arr *awkArray) []string {
	keys := make([]string, 0, len(arr.m))
	for k := range arr.m {
		keys = append(keys, k)
	}
	nums := make([]int64, len(keys))
	for i, k := range keys {
		n, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			sort.Strings(keys)
			return keys
		}
		nums[i] = n
	}
	sort.Sort(awkNumericKeys{keys, nums})
	return keys
}

// awkNumericKeys sorts keys by their integer values.
type awkNumericKeys struct {
	keys []string
	nums []int64
}

func (k awkNumericKeys) Len() int           { return len(k.keys) }
func (k awkNumericKeys) Less(i, j int) bool { return k.nums[i] < k.nums[j] }
func (k awkNumericKeys) Swap(i, j int) {
	k.keys[i], k.keys[j] = k.keys[j], k.keys[i]
	k.nums[i], k.nums[j] = k.nums[j], k.nums[i]
}

// Places: what an assignment, ++ or sub can change.

type awkPlace struct {
	ref   *awkVarRef
	arr   *awkArray
	key   string
	field int
	kind  uint8 // 'v', 'a', 'f'
}

func (in *awkInterp) place(e awkExpr) awkPlace {
	switch e := e.(type) {
	case *awkVarRef:
		return awkPlace{kind: 'v', ref: e}
	case *awkIndexExpr:
		arr := in.arrayOf(e.arr)
		return awkPlace{kind: 'a', arr: arr, key: in.subscript(e.subs)}
	case *awkFieldExpr:
		return awkPlace{kind: 'f', field: in.fieldIndex(in.eval(e.index))}
	}
	in.fail("assignment to something that is not a variable")
	return awkPlace{}
}

func (in *awkInterp) get(p awkPlace) awkValue {
	switch p.kind {
	case 'v':
		return in.getVar(p.ref)
	case 'a':
		v, ok := in.lookup(p.arr, p.key)
		if !ok {
			in.store(p.arr, p.key, v)
		}
		return v
	}
	return in.getField(p.field)
}

func (in *awkInterp) set(p awkPlace, v awkValue) {
	switch p.kind {
	case 'v':
		in.setVar(p.ref, v)
	case 'a':
		in.store(p.arr, p.key, v)
	default:
		in.setField(p.field, in.toStr(v))
	}
}

// Fields.

func (in *awkInterp) fieldIndex(v awkValue) int {
	n := awkToNum(v)
	if n < 0 || math.IsNaN(n) {
		in.fail("attempt to access field %s", in.toStr(v))
	}
	if n > float64(MaxLineBytes) {
		return MaxLineBytes + 1 // past any record: read as empty, refused as a write
	}
	return int(n)
}

// setRecord sets $0, to be split with the FS in force now.
func (in *awkInterp) setRecord(s string) {
	in.checkLength(len(s))
	in.record, in.fields, in.split = s, nil, false
	in.recordFS = in.special(gFS)
	in.accountFields()
}

func (in *awkInterp) accountFields() {
	size := len(in.record) + len(in.fields)*awkFieldOverhead
	in.charge(size - in.fieldsMem)
	in.fieldsMem = size
}

func (in *awkInterp) ensureSplit() {
	if in.split {
		return
	}
	in.fields = in.splitString(in.record, in.recordFS, nil, in.paragraphMode(), in.room()/awkFieldOverhead)
	in.split = true
	in.accountFields()
}

func (in *awkInterp) paragraphMode() bool {
	v := in.globals[gRS].v
	return v.kind != awkNum && v.s == ""
}

func (in *awkInterp) getField(i int) awkValue {
	if i == 0 {
		return awkInput(in.record)
	}
	in.ensureSplit()
	if i > len(in.fields) {
		return awkValue{}
	}
	return awkInput(in.fields[i-1])
}

func (in *awkInterp) setField(i int, s string) {
	if i == 0 {
		in.setRecord(s)
		return
	}
	in.ensureSplit()
	in.growFields(i)
	in.fields[i-1] = s
	in.rebuild()
}

// growFields adds empty fields up to n, within the budget.
func (in *awkInterp) growFields(n int) {
	if n <= len(in.fields) {
		return
	}
	if n > MaxLineBytes || (n-len(in.fields))*awkFieldOverhead > in.room() {
		in.fail("too many fields: %v", in.tooLarge())
	}
	for len(in.fields) < n {
		in.fields = append(in.fields, "")
	}
}

func (in *awkInterp) setNF(n float64) {
	if n < 0 || math.IsNaN(n) {
		in.fail("NF set to a negative value")
	}
	in.ensureSplit()
	if n > float64(MaxLineBytes) {
		in.fail("too many fields: %v", in.tooLarge())
	}
	nf := int(n)
	in.growFields(nf)
	in.fields = in.fields[:nf]
	in.rebuild()
}

// rebuild joins the fields with OFS into $0.
func (in *awkInterp) rebuild() {
	ofs := in.special(gOFS)
	size := 0
	for i, f := range in.fields {
		if i > 0 {
			size += len(ofs)
		}
		size += len(f)
	}
	in.checkLength(size)
	in.record = strings.Join(in.fields, ofs)
	in.accountFields()
}

// splitString splits s as FS fs does, or as the regex re when it is set. Past
// limit fields, the program stops.
func (in *awkInterp) splitString(s, fs string, re *regexp.Regexp, paragraph bool, limit int) []string {
	if s == "" {
		return nil
	}
	tooMany := func() { in.fail("too many fields: %v", in.tooLarge()) }
	switch {
	case re != nil:
	case fs == " ":
		count, inField := 0, false
		for i := 0; i < len(s); i++ {
			blank := s[i] == ' ' || s[i] == '\t' || s[i] == '\n'
			if !blank && !inField {
				count++
			}
			inField = !blank
		}
		if count > limit {
			tooMany()
		}
		return strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' })
	case fs == "":
		if len(s) > limit {
			tooMany()
		}
		out := make([]string, len(s))
		for i := range s {
			out[i] = s[i : i+1]
		}
		return out
	case len(fs) == 1 && fs != "\\":
		if !paragraph || fs == "\n" {
			if strings.Count(s, fs)+1 > limit {
				tooMany()
			}
			return strings.Split(s, fs)
		}
		if strings.Count(s, fs)+strings.Count(s, "\n")+1 > limit {
			tooMany()
		}
		return strings.FieldsFunc(s, func(r rune) bool { return r == rune(fs[0]) || r == '\n' }) // never reached with empty fields
	default:
		pattern := fs
		if paragraph {
			pattern = "(" + fs + ")|\n"
		}
		re = in.regex(pattern)
	}
	matches := re.FindAllStringIndex(s, limit+1)
	var out []string
	start := 0
	for _, m := range matches {
		if m[0] == m[1] {
			continue // a separator that matches nothing separates nothing
		}
		out = append(out, s[start:m[0]])
		start = m[1]
	}
	out = append(out, s[start:])
	if len(out) > limit {
		tooMany()
	}
	return out
}

// regex compiles a dynamic regex, through a cache bounded in entries and in
// bytes of source. A compiled regex takes some tens of bytes per byte of its
// source: a dynamic one is bounded too.
func (in *awkInterp) regex(src string) *regexp.Regexp {
	if re, ok := in.regexes[src]; ok {
		return re
	}
	if len(src) > awkMaxRegexBytes {
		in.fail("a regex is longer than %d KiB", awkMaxRegexBytes>>10)
	}
	re, err := awkCompile(src)
	if err != nil {
		in.fail("invalid regex %q: %v", src, err)
	}
	if len(in.regexes) >= awkRegexCache || in.regexBytes+len(src) > 4*awkMaxRegexBytes {
		in.regexes, in.regexBytes = map[string]*regexp.Regexp{}, 0
	}
	in.regexes[src] = re
	in.regexBytes += len(src)
	return re
}

// awkCompile compiles an extended regex, matching the leftmost longest text
// as POSIX asks.
func awkCompile(src string) (*regexp.Regexp, error) {
	re, err := compileRegex(src, true, false)
	if err != nil {
		return nil, err
	}
	re.Longest()
	return re, nil
}

func (in *awkInterp) regexOf(e awkExpr) *regexp.Regexp {
	if lit, ok := e.(*awkRegexLit); ok {
		return lit.re
	}
	return in.regex(in.toStr(in.eval(e)))
}

// Statements.

func (in *awkInterp) execBlock(body []awkStmt) awkCtrl {
	for _, s := range body {
		if ctrl := in.exec(s); ctrl != ctrlNone {
			return ctrl
		}
	}
	return ctrlNone
}

// loopCtrl tells whether a loop stops after its body ended with ctrl, and
// with what.
func loopCtrl(ctrl awkCtrl) (stop bool, out awkCtrl) {
	switch ctrl {
	case ctrlNone, ctrlContinue:
		return false, ctrlNone
	case ctrlBreak:
		return true, ctrlNone
	}
	return true, ctrl
}

func (in *awkInterp) exec(s awkStmt) awkCtrl {
	in.tick()
	switch s := s.(type) {
	case *awkExprStmt:
		in.eval(s.x)
	case *awkPrintStmt:
		in.print(s)
	case *awkIfStmt:
		for i, cond := range s.conds {
			if awkToBool(in.eval(cond)) {
				return in.execBlock(s.bodies[i])
			}
		}
		return in.execBlock(s.orElse)
	case *awkWhileStmt:
		for awkToBool(in.eval(s.cond)) {
			in.tick()
			if stop, ctrl := loopCtrl(in.execBlock(s.body)); stop {
				return ctrl
			}
		}
	case *awkDoStmt:
		for {
			in.tick()
			if stop, ctrl := loopCtrl(in.execBlock(s.body)); stop {
				return ctrl
			}
			if !awkToBool(in.eval(s.cond)) {
				break
			}
		}
	case *awkForStmt:
		if s.init != nil {
			in.exec(s.init)
		}
		for s.cond == nil || awkToBool(in.eval(s.cond)) {
			in.tick()
			if stop, ctrl := loopCtrl(in.execBlock(s.body)); stop {
				return ctrl
			}
			if s.post != nil {
				in.exec(s.post)
			}
		}
	case *awkForInStmt:
		arr := in.arrayOf(s.arr)
		keys := sortedKeys(arr)
		for _, key := range keys {
			in.tick()
			if _, ok := arr.m[key]; !ok {
				continue // deleted by the loop
			}
			in.set(in.place(s.key), awkInput(key))
			if stop, ctrl := loopCtrl(in.execBlock(s.body)); stop {
				return ctrl
			}
		}
	case *awkBlockStmt:
		return in.execBlock(s.body)
	case *awkSimpleStmt:
		switch s.kind {
		case tBreak:
			return ctrlBreak
		case tContinue:
			return ctrlContinue
		case tNext:
			return ctrlNext
		case tNextfile:
			return ctrlNextfile
		}
	case *awkExitStmt:
		if s.code != nil {
			in.exitCode = int(int64(awkTruncate(awkToNum(in.eval(s.code))))) & 0xff
		}
		return ctrlExit
	case *awkReturnStmt:
		in.retval = awkValue{}
		if s.value != nil {
			in.retval = in.eval(s.value)
		}
		return ctrlReturn
	case *awkDeleteStmt:
		arr := in.arrayOf(s.arr)
		if s.subs == nil {
			in.clear(arr)
		} else {
			in.remove(arr, in.subscript(s.subs))
		}
	}
	return ctrlNone
}

func (in *awkInterp) print(s *awkPrintStmt) {
	w := in.output(s)
	if s.printf {
		format := in.toStr(in.eval(s.args[0]))
		args := in.evalArgs(s.args[1:])
		text, err := in.sprintf(format, args)
		if err != nil {
			in.fail("%v", err)
		}
		in.write(w, text)
		in.flushStderr(w)
		return
	}
	if len(s.args) == 0 {
		in.write(w, in.record)
	} else {
		ofs := in.special(gOFS)
		args := in.evalArgs(s.args)
		for i, v := range args {
			if i > 0 {
				in.write(w, ofs)
			}
			in.write(w, in.toOutput(v))
		}
	}
	in.write(w, in.special(gORS))
	in.flushStderr(w)
}

func (in *awkInterp) flushStderr(w *bufio.Writer) {
	if w == in.stderr {
		_ = w.Flush() // as for the messages of the command, an error is ignored
	}
}

// evalArgs evaluates the arguments of print or printf, refusing more than
// the budget.
func (in *awkInterp) evalArgs(exprs []awkExpr) []awkValue {
	args := make([]awkValue, len(exprs))
	total := 0
	for i, e := range exprs {
		args[i] = in.eval(e)
		if total += len(args[i].s); total > in.room() {
			in.fail("%v", in.tooLarge())
		}
	}
	return args
}

// Expressions.

func (in *awkInterp) eval(e awkExpr) awkValue {
	switch e := e.(type) {
	case *awkNumLit:
		return awkNumber(e.v)
	case *awkStrLit:
		return awkString(e.s)
	case *awkRegexLit:
		return awkBool(e.re.MatchString(in.record))
	case *awkVarRef:
		return in.getVar(e)
	case *awkIndexExpr:
		arr := in.arrayOf(e.arr)
		key := in.subscript(e.subs)
		v, ok := in.lookup(arr, key)
		if !ok {
			in.store(arr, key, v)
		}
		return v
	case *awkFieldExpr:
		return in.getField(in.fieldIndex(in.eval(e.index)))
	case *awkAssignExpr:
		return in.assign(e)
	case *awkCondExpr:
		if awkToBool(in.eval(e.cond)) {
			return in.eval(e.yes)
		}
		return in.eval(e.no)
	case *awkBinaryExpr:
		return in.binary(e)
	case *awkConcatExpr:
		var b []byte
		for _, part := range e.parts {
			s := in.toStr(in.eval(part))
			in.checkLength(len(b) + len(s))
			b = append(b, s...)
		}
		return awkString(string(b))
	case *awkMatchExpr:
		s := in.toStr(in.eval(e.l))
		return awkBool(in.regexOf(e.re).MatchString(s) != e.negate)
	case *awkInExpr:
		arr := in.arrayOf(e.arr)
		_, ok := in.lookup(arr, in.subscript(e.subs))
		return awkBool(ok)
	case *awkUnaryExpr:
		v := in.eval(e.x)
		switch e.op {
		case tNot:
			return awkBool(!awkToBool(v))
		case tSub:
			return awkNumber(-awkToNum(v))
		}
		return awkNumber(awkToNum(v))
	case *awkIncrExpr:
		p := in.place(e.x)
		old := awkToNum(in.get(p))
		in.set(p, awkNumber(old+e.delta))
		if e.pre {
			return awkNumber(old + e.delta)
		}
		return awkNumber(old)
	case *awkBuiltinCall:
		return in.builtin(e)
	case *awkUserCall:
		return in.call(e)
	case *awkGetline:
		return in.getline(e)
	}
	in.fail("unexpected list in parentheses")
	return awkValue{}
}

func (in *awkInterp) assign(e *awkAssignExpr) awkValue {
	if e.op == tAssign {
		// The right side first: in a[i] = i++, gawk uses the new i.
		v := in.eval(e.rhs)
		in.set(in.place(e.lhs), v)
		return v
	}
	p := in.place(e.lhs)
	left := awkToNum(in.get(p))
	right := awkToNum(in.eval(e.rhs))
	var n float64
	switch e.op {
	case tAddAssign:
		n = left + right
	case tSubAssign:
		n = left - right
	case tMulAssign:
		n = left * right
	case tDivAssign:
		if right == 0 {
			in.fail("division by zero in /=")
		}
		n = left / right
	case tModAssign:
		if right == 0 {
			in.fail("division by zero in %%=")
		}
		n = math.Mod(left, right)
	case tPowAssign:
		n = math.Pow(left, right)
	}
	v := awkNumber(n)
	in.set(p, v)
	return v
}

func (in *awkInterp) binary(e *awkBinaryExpr) awkValue {
	switch e.op {
	case tAnd:
		return awkBool(awkToBool(in.eval(e.l)) && awkToBool(in.eval(e.r)))
	case tOr:
		return awkBool(awkToBool(in.eval(e.l)) || awkToBool(in.eval(e.r)))
	}
	l, r := in.eval(e.l), in.eval(e.r)
	switch e.op {
	case tLt:
		return awkBool(in.compare(l, r) == -1)
	case tLe:
		c := in.compare(l, r)
		return awkBool(c == -1 || c == 0)
	case tGt:
		return awkBool(in.compare(l, r) == 1)
	case tGe:
		c := in.compare(l, r)
		return awkBool(c == 1 || c == 0)
	case tEq:
		return awkBool(in.compare(l, r) == 0)
	case tNe:
		return awkBool(in.compare(l, r) != 0)
	}
	x, y := awkToNum(l), awkToNum(r)
	switch e.op {
	case tAdd:
		return awkNumber(x + y)
	case tSub:
		return awkNumber(x - y)
	case tMul:
		return awkNumber(x * y)
	case tDiv:
		if y == 0 {
			in.fail("division by zero")
		}
		return awkNumber(x / y)
	case tMod:
		if y == 0 {
			in.fail("division by zero in %%")
		}
		return awkNumber(math.Mod(x, y))
	}
	return awkNumber(math.Pow(x, y))
}

// call calls a user function. Arrays and untyped variables pass by
// reference, scalars by value.
func (in *awkInterp) call(e *awkUserCall) awkValue {
	f := in.prog.funcs[e.fn]
	if in.calls >= awkMaxCalls || in.units+f.units > awkMaxUnits {
		in.fail("function calls nest too deep, in %s", f.name)
	}
	frame := make([]awkCell, len(f.params))
	for i, arg := range e.args {
		if i >= len(frame) {
			in.eval(arg) // more arguments than parameters: gawk only warns
			continue
		}
		if ref, ok := arg.(*awkVarRef); ok && !isNF(ref) {
			c := in.cell(ref)
			for c.ref != nil {
				c = c.ref
			}
			switch {
			case c.arr != nil:
				frame[i].arr = c.arr
				continue
			case c.v.kind == awkUninit:
				frame[i].ref = c
				continue
			}
			frame[i].v = c.v
		} else {
			frame[i].v = in.eval(arg)
		}
		in.charge(len(frame[i].v.s))
	}
	saved := in.frame
	in.frame = frame
	in.calls++
	in.units += f.units
	defer func() {
		in.frame = saved
		in.calls--
		in.units -= f.units
		for i := range frame {
			c := &frame[i]
			in.mem -= len(c.v.s)
			if c.arr != nil && c.owned {
				in.mem -= c.arr.size
			}
		}
	}()
	switch ctrl := in.execBlock(f.body); ctrl {
	case ctrlNext, ctrlNextfile, ctrlExit:
		panic(awkCtrlPanic{ctrl: ctrl})
	case ctrlReturn:
		v := in.retval
		in.retval = awkValue{}
		return v
	}
	return awkValue{}
}

// Builtin functions.

func (in *awkInterp) builtin(e *awkBuiltinCall) awkValue {
	args := e.args
	num := func(i int) float64 { return awkToNum(in.eval(args[i])) }
	str := func(i int) string { return in.toStr(in.eval(args[i])) }
	switch e.name {
	case "length":
		if len(args) == 0 {
			return awkNumber(float64(len(in.record)))
		}
		if ref, ok := args[0].(*awkVarRef); ok && !isNF(ref) {
			c := in.cell(ref)
			for c.ref != nil {
				c = c.ref
			}
			if c.arr != nil {
				return awkNumber(float64(len(c.arr.m)))
			}
		}
		return awkNumber(float64(len(str(0))))
	case "substr":
		s := str(0)
		start := num(1)
		length := math.Inf(1)
		if len(args) == 3 {
			length = num(2)
		}
		return awkString(awkSubstr(s, start, length))
	case "index":
		s, t := str(0), str(1)
		if t == "" {
			return awkNumber(1) // as gawk does
		}
		return awkNumber(float64(strings.Index(s, t) + 1))
	case "split":
		return in.splitBuiltin(args)
	case "sub", "gsub":
		return in.substitute(args, e.name == "gsub")
	case "match":
		s := str(0)
		re := in.regexOf(args[1])
		start, length := 0, -1
		if m := re.FindStringIndex(s); m != nil {
			start, length = m[0]+1, m[1]-m[0]
		}
		in.setCell(&in.globals[gRSTART], "RSTART", awkNumber(float64(start)))
		in.setCell(&in.globals[gRLENGTH], "RLENGTH", awkNumber(float64(length)))
		return awkNumber(float64(start))
	case "sprintf":
		format := str(0)
		text, err := in.sprintf(format, in.evalArgs(args[1:]))
		if err != nil {
			in.fail("%v", err)
		}
		return awkString(text)
	case "sin":
		return awkNumber(math.Sin(num(0)))
	case "cos":
		return awkNumber(math.Cos(num(0)))
	case "atan2":
		y := num(0)
		return awkNumber(math.Atan2(y, num(1)))
	case "exp":
		return awkNumber(math.Exp(num(0)))
	case "log":
		return awkNumber(math.Log(num(0)))
	case "sqrt":
		return awkNumber(math.Sqrt(num(0)))
	case "int":
		return awkNumber(math.Trunc(num(0)))
	case "rand":
		return awkNumber(in.rnd.Float64())
	case "srand":
		prev := in.seed
		if len(args) == 0 {
			in.seed = float64(time.Now().Unix())
		} else {
			in.seed = num(0)
		}
		in.rnd = rand.New(rand.NewSource(int64(awkTruncate(in.seed))))
		return awkNumber(prev)
	case "tolower":
		return awkString(awkLower(str(0)))
	case "toupper":
		return awkString(awkUpper(str(0)))
	case "close":
		return awkNumber(float64(in.closeStream(str(0))))
	case "fflush":
		if len(args) == 0 {
			return awkNumber(float64(in.flushAll()))
		}
		return awkNumber(float64(in.flushStream(str(0))))
	case "system":
		return awkNumber(float64(in.system(str(0))))
	}
	in.fail("unknown function %s", e.name)
	return awkValue{}
}

// awkSubstr follows gawk: a start before 1 counts from 1 without shortening
// the length, and both are truncated.
func awkSubstr(s string, start, length float64) string {
	if math.IsNaN(start) || math.IsNaN(length) || !(length >= 1) {
		return ""
	}
	if !(start >= 1) {
		start = 1
	}
	start = math.Trunc(start)
	if start > float64(len(s)) {
		return ""
	}
	from := int(start) - 1
	if length = math.Trunc(length); length >= float64(len(s)-from) {
		return s[from:]
	}
	return s[from : from+int(length)]
}

func (in *awkInterp) splitBuiltin(args []awkExpr) awkValue {
	s := in.toStr(in.eval(args[0]))
	ref := args[1].(*awkVarRef)
	var re *regexp.Regexp
	fs := ""
	switch {
	case len(args) < 3:
		fs = in.special(gFS)
	default:
		if lit, ok := args[2].(*awkRegexLit); ok {
			re = lit.re
		} else {
			fs = in.toStr(in.eval(args[2]))
		}
	}
	arr := in.arrayOf(ref)
	in.clear(arr)
	parts := in.splitString(s, fs, re, false, in.room()/awkEntryOverhead)
	for i, part := range parts {
		in.tick()
		in.store(arr, strconv.Itoa(i+1), awkInput(part))
	}
	return awkNumber(float64(len(parts)))
}

// substitute runs sub or gsub. In the replacement, & is the matched text,
// \& a literal &, and \\& a backslash followed by the matched text.
func (in *awkInterp) substitute(args []awkExpr, global bool) awkValue {
	re := in.regexOf(args[0])
	repl := in.toStr(in.eval(args[1]))
	var target awkPlace
	if len(args) == 3 {
		target = in.place(args[2])
	} else {
		target = awkPlace{kind: 'f'}
	}
	s := in.toStr(in.get(target))
	limit := 1
	if global {
		// A match costs some 40 bytes: bound how many are found.
		limit = in.room()/48 + 1
	}
	matches := re.FindAllStringIndex(s, limit)
	if len(matches) == 0 {
		return awkNumber(0)
	}
	if global && len(matches) == limit {
		in.fail("too many matches: %v", in.tooLarge())
	}
	var out []byte
	done := 0
	for _, m := range matches {
		out = append(out, s[done:m[0]]...)
		for i := 0; i < len(repl); i++ {
			switch ch := repl[i]; {
			case ch == '\\' && i+1 < len(repl) && repl[i+1] == '&':
				out = append(out, '&')
				i++
			case ch == '\\' && i+2 < len(repl) && repl[i+1] == '\\' && repl[i+2] == '&':
				out = append(out, '\\')
				out = append(out, s[m[0]:m[1]]...)
				i += 2
			case ch == '&':
				out = append(out, s[m[0]:m[1]]...)
			default:
				out = append(out, ch)
			}
		}
		in.checkLength(len(out))
		done = m[1]
	}
	out = append(out, s[done:]...)
	in.checkLength(len(out))
	in.set(target, awkString(string(out)))
	return awkNumber(float64(len(matches)))
}

// Running.

// protect runs fn, turning next, nextfile and exit thrown out of a function
// into the control they carry.
func (in *awkInterp) protect(fn func() awkCtrl) (ctrl awkCtrl) {
	defer func() {
		if r := recover(); r != nil {
			p, ok := r.(awkCtrlPanic)
			if !ok {
				panic(r)
			}
			ctrl = p.ctrl
		}
	}()
	return fn()
}

func (in *awkInterp) run() (code int) {
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(*awkError)
			if !ok {
				e = &awkError{msg: fmt.Sprintf("internal error: %v", r)}
			}
			if !e.quiet {
				in.c.Errorf("%s", e.msg)
			}
			_ = in.closeAll() // the program failed already: its error is the one to report
			code = 2
		}
	}()
	exited := in.protect(func() awkCtrl { return in.execBlock(in.prog.begin) }) == ctrlExit
	if !exited && (len(in.prog.rules) > 0 || len(in.prog.end) > 0) {
		in.mainLoop()
	}
	// exit in BEGIN or in a rule still runs END; exit in END stops it.
	in.protect(func() awkCtrl { return in.execBlock(in.prog.end) })
	if err := in.closeAll(); err != nil {
		if !errors.Is(err, io.ErrClosedPipe) {
			in.c.Errorf("%s", errText(err))
		}
		return 2
	}
	return in.exitCode
}

// mainLoop runs the rules on each record, up to the end of the input or an
// exit.
func (in *awkInterp) mainLoop() {
	for {
		in.tick()
		if in.ctx.Err() != nil {
			in.fail("stopped: %v", in.ctx.Err())
		}
		rec, ok := in.nextMain()
		if !ok {
			return
		}
		in.countRecord()
		in.setRecord(rec)
		switch in.protect(in.rules) {
		case ctrlExit:
			return
		case ctrlNextfile:
			in.closeMain()
		}
	}
}

func (in *awkInterp) countRecord() {
	for _, idx := range []int{gNR, gFNR} {
		c := &in.globals[idx]
		in.setCell(c, awkSpecialNames[idx], awkNumber(awkToNum(c.v)+1))
	}
}

// rules runs the rules on the current record.
func (in *awkInterp) rules() awkCtrl {
	for _, r := range in.prog.rules {
		matched := true
		switch {
		case r.pattern == nil:
		case r.end == nil:
			matched = awkToBool(in.eval(r.pattern))
		case r.inRange:
			if awkToBool(in.eval(r.end)) {
				r.inRange = false
			}
		default:
			matched = awkToBool(in.eval(r.pattern))
			if matched && !awkToBool(in.eval(r.end)) {
				r.inRange = true
			}
		}
		if !matched {
			continue
		}
		if !r.hasBody {
			in.write(in.stdout, in.record)
			in.write(in.stdout, in.special(gORS))
			continue
		}
		switch ctrl := in.execBlock(r.body); ctrl {
		case ctrlNext:
			return ctrlNone
		case ctrlNextfile, ctrlExit:
			return ctrl
		}
	}
	return ctrlNone
}

// assignOperand runs an assignment given as an operand or with -v. It tells
// whether arg is one.
func (in *awkInterp) assignOperand(arg string) bool {
	name, value, ok := strings.Cut(arg, "=")
	if !ok || name == "" || !isAwkNameStart(name[0]) {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isWordByte(name[i]) {
			return false
		}
	}
	if _, kw := awkKeywords[name]; kw || awkBuiltins[name] {
		return false
	}
	idx, ok := in.prog.globals[name]
	if !ok {
		return true // a variable the program does not use
	}
	value = awkUnescape(value)
	ref := &awkVarRef{scope: awkGlobal, idx: idx, name: name}
	in.setVar(ref, awkInput(value))
	return true
}

// tooLarge is the error of a program past its memory budget.
func (in *awkInterp) tooLarge() error {
	if in.budget < 1<<20 {
		return fmt.Errorf("the program needs more than %d bytes of memory", in.budget)
	}
	return fmt.Errorf("the program needs more than %d MiB of memory", in.budget>>20)
}
