package commands

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// runAwk runs awk with args on stdin, with a memory budget and a deadline.
func runAwk(t *testing.T, budget int, timeout time.Duration, stdin string, args ...string) (string, string, int) {
	t.Helper()
	fsys := vfs.NewMemory(vfs.MemoryOptions{})
	if err := vfs.WriteFile(fsys, "/f", []byte("a b\nc d\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code := Options{MaxSortBytes: budget}.awk(ctx, &shell.Call{
		Args:   append([]string{"awk"}, args...),
		Stdin:  strings.NewReader(stdin),
		Stdout: &stdout,
		Stderr: &stderr,
		Dir:    "/",
		FS:     fsys,
		Getenv: func(name string) string {
			if name == "HOME" {
				return "/home/user"
			}
			return ""
		},
	})
	return stdout.String(), stderr.String(), code
}

// A program that loops stops at the deadline of the script, with exit
// status 2, whatever it loops in.
func TestAwkStopsAtTheDeadline(t *testing.T) {
	for _, program := range []string{
		`BEGIN { while (1) ; }`,
		`BEGIN { for (;;) x++ }`,
		`BEGIN { do { } while (1) }`,
		`BEGIN { while (1) { a["k"] = 1; for (k in a) n++ } }`,
		`function f() { return 1 } BEGIN { while (f()) ; }`,
		`{ while (1) n++ }`,
		`BEGIN { while (1) { s = sprintf("%d", n++); sub(/1/, "x", s) } }`,
	} {
		start := time.Now()
		_, stderr, code := runAwk(t, DefaultMaxSortBytes, 200*time.Millisecond, "x\n", program)
		took := time.Since(start)
		if code != 2 || !strings.Contains(stderr, "stopped") {
			t.Errorf("%s: exit %d, %q", program, code, stderr)
		}
		if took > 2*time.Second {
			t.Errorf("%s: stopped after %s", program, took)
		}
	}
}

// Strings, arrays, fields and formats stop at their bounds with an error,
// instead of taking the memory.
func TestAwkMemoryBounds(t *testing.T) {
	for _, c := range []struct {
		program, stdin, want string
		budget               int
	}{
		{`BEGIN { s = "x"; while (1) s = s s }`, "", "longer than 16 MiB", DefaultMaxSortBytes},
		{`BEGIN { while (1) a[n++] = n }`, "", "needs more than 1 MiB", 1 << 20},
		{`BEGIN { s = sprintf("%100000s", ""); while (1) a[n++] = s }`, "", "needs more than 1 MiB", 1 << 20},
		{`BEGIN { s = sprintf("%100000s", ""); while (1) { v = v s } }`, "", "needs more than 1 MiB", 1 << 20},
		{`function f(n, local) { local[n] = sprintf("%100000s", ""); f(n + 1, local) } BEGIN { f(1) }`, "", "needs more than 1 MiB", 1 << 20},
		{`BEGIN { printf "%999999999d", 1 }`, "", "too large", DefaultMaxSortBytes},
		{`BEGIN { printf "%*d", 999999999, 1 }`, "", "too large", DefaultMaxSortBytes},
		{`BEGIN { x = sprintf("%.999999999f", 1) }`, "", "too large", DefaultMaxSortBytes},
		{`BEGIN { NF = 100000000 }`, "", "too many fields", DefaultMaxSortBytes},
		{`BEGIN { $100000000 = "x" }`, "", "too many fields", DefaultMaxSortBytes},
		{`{ $100000 = "x" }`, "a\n", "too many fields", 1 << 20},
		{`{ n = NF }`, strings.Repeat("a ", 100000) + "\n", "too many fields", 1 << 20},
		{`{ n = split($0, parts, "") }`, strings.Repeat("a", 100000) + "\n", "too many fields", 1 << 20},
		{`{ gsub(/x*/, "-") }`, strings.Repeat("a", 100000) + "\n", "too many matches", 1 << 20},
		{`{ print length($0) }`, strings.Repeat("a", MaxLineBytes+10), "longer than 16 MiB", DefaultMaxSortBytes},
		{`BEGIN { r = sprintf("%70000s", "x"); print "x" ~ r }`, "", "regex is longer", DefaultMaxSortBytes},
	} {
		_, stderr, code := runAwk(t, c.budget, 10*time.Second, c.stdin, c.program)
		if code != 2 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d, %q, want %q", c.program, code, stderr, c.want)
		}
	}
}

// What a function holds is given back when it returns: a loop of calls
// does not go over the budget.
func TestAwkFunctionsGiveTheirMemoryBack(t *testing.T) {
	program := `function f(s, local) { local[1] = s; local[2] = s s; return length(local[2]) }
BEGIN { s = sprintf("%10000s", ""); for (i = 0; i < 1000; i++) n += f(s); print n }`
	stdout, stderr, code := runAwk(t, 1<<20, 10*time.Second, "", program)
	if code != 0 || stdout != "20000000\n" {
		t.Errorf("exit %d, %q, %q", code, stdout, stderr)
	}
}

// Nesting is bounded in the parser and in calls: a program nested too deep
// is a syntax error, a recursion too deep a runtime error.
func TestAwkNestingBounds(t *testing.T) {
	deep := func(open, middle, close string, n int) string {
		return strings.Repeat(open, n) + middle + strings.Repeat(close, n)
	}
	for _, c := range []struct {
		program string
		code    int
		want    string
	}{
		{"BEGIN { print " + deep("(", "1", ")", awkMaxNesting) + " }", 1, "nests more than"},
		{"BEGIN { print " + deep("- ", "1", "", awkMaxNesting+1) + " }", 1, "nests more than"},
		{"BEGIN { print " + deep("$", "1", "", awkMaxNesting+1) + " }", 1, "nests more than"},
		{"BEGIN { " + deep("if (1) { ", "x = 1", " }", awkMaxNesting/2) + " }", 1, "nests more than"},
		{"BEGIN { " + deep("{ ", "x = 1", " }", awkMaxNesting) + " }", 1, "nests more than"},
		{"BEGIN { print 1" + strings.Repeat(" + 1", awkMaxNesting) + " }", 1, "nests more than"},
		{"BEGIN { a[0]; print " + deep("a[", "0", "]", awkMaxNesting) + " }", 1, "nests more than"},
		{"BEGIN { print " + strings.Repeat("0 ? 1 : ", awkMaxNesting) + "2 }", 1, "nests more than"},
		{"function f(n) { return f(n + 1) } BEGIN { f(1) }", 2, "nest too deep"},
		{"function f(n) { return g(n) } function g(n) { return f(n) } BEGIN { f(1) }", 2, "nest too deep"},
	} {
		_, stderr, code := runAwk(t, DefaultMaxSortBytes, 10*time.Second, "", c.program)
		if code != c.code || !strings.Contains(stderr, c.want) {
			t.Errorf("%.60s: exit %d, %q, want %d %q", c.program, code, stderr, c.code, c.want)
		}
	}
	// Just under the limits, the programs run. A long concatenation is
	// flat: it is no nesting.
	for _, program := range []string{
		"BEGIN { print " + deep("(", "1", ")", awkMaxNesting-3) + " }",
		"function f(n) { if (n > 0) return f(n - 1) + 1; return 0 } BEGIN { print f(100) }",
		"BEGIN { print " + strings.Repeat(`"a" `, 10000) + " }",
	} {
		if _, stderr, code := runAwk(t, DefaultMaxSortBytes, 10*time.Second, "", program); code != 0 {
			t.Errorf("%.60s: exit %d, %q", program, code, stderr)
		}
	}
}

// Without a shell to run them, the commands of a program stop it with exit
// status 2 when they run, not before.
func TestAwkNeedsAShellForCommands(t *testing.T) {
	for _, program := range []string{
		`BEGIN { print "a"; system("true") }`,
		`BEGIN { print "a"; print "x" | "cat" }`,
		`BEGIN { print "a"; "date" | getline d }`,
		`BEGIN { print "a"; "date" | getline }`,
	} {
		stdout, stderr, code := runAwk(t, DefaultMaxSortBytes, 10*time.Second, "", program)
		if code != 2 || stdout != "a\n" || strings.Count(stderr, "cannot run commands") != 1 {
			t.Errorf("%s: exit %d, %q, %q", program, code, stdout, stderr)
		}
	}
}

// The cache of dynamic regexes stays bounded.
func TestAwkRegexCacheIsBounded(t *testing.T) {
	prog, err := awkParse(`BEGIN { for (i = 0; i < 1000; i++) n += ("a" i ~ ("^a" i "$")); print n }`)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	c := &shell.Call{Args: []string{"awk"}, Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr, Dir: "/", FS: vfs.NewMemory(vfs.MemoryOptions{})}
	in := newAwkInterp(context.Background(), c, prog, DefaultMaxSortBytes)
	if code := in.start("", false, nil, nil); code != 0 || stdout.String() != "1000\n" {
		t.Fatalf("exit %d, %q, %q", code, stdout.String(), stderr.String())
	}
	if len(in.regexes) > awkRegexCache {
		t.Errorf("%d regexes cached", len(in.regexes))
	}
}

// ENVIRON holds the usual names, and looks others up when asked.
func TestAwkEnviron(t *testing.T) {
	stdout, _, code := runAwk(t, DefaultMaxSortBytes, 10*time.Second, "",
		`BEGIN { for (k in ENVIRON) n++; print n, ENVIRON["HOME"], ("HOME" in ENVIRON), ("NOPE" in ENVIRON) }`)
	if code != 0 || stdout != "1 /home/user 1 0\n" {
		t.Errorf("exit %d, %q", code, stdout)
	}
}

// Files written by print are flushed at the end, and close lets the program
// read them back.
func TestAwkFiles(t *testing.T) {
	stdout, stderr, code := runAwk(t, DefaultMaxSortBytes, 10*time.Second, "",
		`BEGIN { for (i = 0; i < 300; i++) print i > ("/out" i % 3); close("/out1"); while ((getline l < "/out1") > 0) n++; print n }`)
	if code != 0 || stdout != "100\n" {
		t.Errorf("exit %d, %q, %q", code, stdout, stderr)
	}
	_, stderr, code = runAwk(t, DefaultMaxSortBytes, 10*time.Second, "",
		`BEGIN { for (i = 0; i < 1000; i++) print i > ("/f" i) }`)
	if code != 2 || !strings.Contains(stderr, "too many open files") {
		t.Errorf("exit %d, %q", code, stderr)
	}
}

// Odd inputs make no program fail with an internal error, the message of a
// recovered panic.
func TestAwkNoPanicOnOddInputs(t *testing.T) {
	inputs := []string{"", "\n", "\x00\xff", "a b c\n\n\nd", strings.Repeat("x ", 1000), "1e309 -0 nan +inf 0x10\n"}
	programs := []string{
		`{ print $NF, NF, $1 + 0, length() }`,
		`{ $0 = $0 $0; NF = NF + 1; print }`,
		`BEGIN { RS = "" } { print NR ": " $1 }`,
		`{ printf "%d %x %c %e %s\n", $1, $1, $1, $1, $1 }`,
		`{ n = split($0, a, /[^a-z]*/); for (k in a) s = s a[k]; print n, s }`,
		`{ gsub(/(x|)/, "&&"); print }`,
	}
	for _, p := range programs {
		for _, in := range inputs {
			_, stderr, code := runAwk(t, DefaultMaxSortBytes, 5*time.Second, in, p)
			if strings.Contains(stderr, "internal error") {
				t.Errorf("%s on %q: exit %d, %s", p, in, code, stderr)
			}
		}
	}
}
