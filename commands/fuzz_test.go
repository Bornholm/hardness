package commands_test

import (
	"context"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// cappedWriter fails after a number of bytes, as a closed pipe would.
type cappedWriter struct{ left int }

func (w *cappedWriter) Write(p []byte) (int, error) {
	if w.left -= len(p); w.left < 0 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

// FuzzCommands calls each command with arbitrary arguments and input: it
// returns in bounded time, without a panic, and leaves the files within the
// quota.
func FuzzCommands(f *testing.F) {
	all := commands.All()
	var names []string
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)
	for i := range names {
		f.Add(uint8(i), "-n", "2", "f", "a\nb\nc\n")
	}
	for _, seed := range [][3]string{
		{"-n", "2,+1p;$!d", "f"}, {"s/\\(a\\)*/[\\1&]/3gp", "f", "g"}, {"-E", "(a|b){2,}", "f"},
		{"-c", "1-3,7-", "f"}, {"-cs", "[:alpha:]", "\\n"}, {"-d:", "-f-2,4", "f"}, {"-rn", "x", "/"},
		{"-A1", "-B2", "a"}, {"1", "-1", "9"}, {"-r", "d", "d/sub"}, {"u+x,go-w", "f", "d"}, {"-name", "*.txt", "-type"},
		{"-9223372036854775808", "1", "9223372036854775807"}, {"-c", "+0", "f"}, {"y/abc/\\n\\\\x/", "", ""},
	} {
		for i := range names {
			f.Add(uint8(i), seed[0], seed[1], seed[2], "banana\napple\n\xff\x00no newline")
		}
	}
	f.Fuzz(func(t *testing.T, which uint8, a, b, c, stdin string) {
		const quota = 1 << 16
		fsys := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: quota})
		vfs.MkdirAll(fsys, "/w/d/sub", 0o755)
		vfs.WriteFile(fsys, "/w/f", []byte("banana\napple\ncherry\napple\n"), 0o644)
		vfs.WriteFile(fsys, "/w/g", []byte("no newline"), 0o644)
		vfs.WriteFile(fsys, "/w/d/sub/h", []byte("x\n"), 0o644)
		name := names[int(which)%len(names)]
		args := []string{name}
		for _, arg := range []string{a, b, c} {
			if arg != "" {
				args = append(args, arg)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		code := all[name](ctx, &shell.Call{
			Args:   args,
			Stdin:  strings.NewReader(stdin),
			Stdout: &cappedWriter{left: 1 << 20},
			Stderr: io.Discard,
			Dir:    "/w",
			FS:     fsys,
		})
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("%q took %s", args, took)
		}
		if code < 0 || code > 255 {
			t.Fatalf("%q exited with %d", args, code)
		}
		if fsys.Used() > quota {
			t.Fatalf("%q left %d bytes in a filesystem of %d", args, fsys.Used(), quota)
		}
	})
}

// FuzzDiff compares two arbitrary inputs: diff returns in bounded time,
// without a panic, exits 0 or 1, and in the normal format its output turns
// the first input into the second.
func FuzzDiff(f *testing.F) {
	for _, seed := range [][2]string{
		{"a\nb\nc\n", "a\nB\nc\nd\n"}, {"", "x"}, {"x", ""}, {"a\na\na\n", "a\na\n"},
		{"no newline", "no newline\n"}, {"x\na\nb\na\nb\ny\n", "x\na\nb\ny\n"},
		{"a\x00b\n", "a\x00c\n"}, {"\n\n\n", "\n \n\t\n"}, {"A b\n", "a  B \n"},
	} {
		for which := range uint8(len(diffFuzzOptions)) {
			f.Add(which, seed[0], seed[1])
		}
	}
	f.Fuzz(func(t *testing.T, which uint8, a, b string) {
		args := diffFuzzOptions[int(which)%len(diffFuzzOptions)]
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		out, stderr, code := runDiff(t, ctx, commands.Options{MaxSortBytes: 1 << 20}, a, b, args...)
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("diff %q took %s", args, took)
		}
		if code != 0 && code != 1 {
			if code == 2 && strings.Contains(stderr, "memory") {
				return
			}
			t.Fatalf("diff %q exited with %d: %s", args, code, stderr)
		}
		normal := len(args) > 0 && args[0] == "-a" && len(args) <= 2
		if !normal {
			return
		}
		if (code == 0) != (out == "") {
			t.Fatalf("diff %q exited with %d and printed %q", args, code, out)
		}
		got, err := applyNormalDiff(a, out)
		if err != nil {
			t.Fatalf("diff %q printed a bad script: %v\n%s", args, err, out)
		}
		if got != b {
			t.Fatalf("diff %q: applying\n%s\ngives %q, not %q", args, out, got, b)
		}
	})
}

// diffFuzzOptions are the option sets of FuzzDiff. The output of the first
// two, in the normal format and without options that hide changes, is
// applied back.
var diffFuzzOptions = [][]string{
	{"-a"}, {"-a", "-d"}, {"-u"}, {"-c", "-B"}, {"-U0", "-i"}, {"-b", "-B"}, {"-w", "-u"},
	{"-q"}, {"-Z", "-C", "1"}, {}, {"-s", "-a", "-B", "-U", "2"},
}

// awkFuzzSeeds are programs that go through most of awk.
var awkFuzzSeeds = []string{
	`{ print $1, NF }`,
	`BEGIN { FS = ":" } { $2 = "x"; print; print NF }`,
	`NR == 2, /c/ { print NR ": " $0 }`,
	`!seen[$0]++`,
	`{ a[$1] += $2 } END { for (k in a) print k, a[k] }`,
	`BEGIN { n = split("a:b:c", p, ":"); delete p[2]; print n, length(p), (2 in p) }`,
	`{ s = $0; n = gsub(/[aeiou]/, "<&>", s); sub(/^/, "\\&", s); print n, s }`,
	`BEGIN { print match("foobar", /o+b/), RSTART, RLENGTH, substr("hello", 0, 2), index("ab", "b") }`,
	`BEGIN { printf "%5.2f|%-5d|%x|%c|%s|%e|%g|%*d\n", 3.14159, 42, 255, 65, "s", 12345.6789, 0.0001, 4, 7 }`,
	`BEGIN { CONVFMT = "%.2g"; OFMT = "%.3f"; x = 3.14159; y = x ""; print x, y, 1e300 * 1e300, -0 }`,
	`function f(n) { return n <= 1 ? 1 : n * f(n - 1) } { print f($1) }`,
	`function fill(arr, n,   i) { for (i = 1; i <= n; i++) arr[i] = i } BEGIN { fill(a, 3); print length(a) }`,
	`{ while ((getline line < FILENAME) > 0) n++; close(FILENAME) } END { print n }`,
	`NR == 1 { getline; print; getline x; print x }`,
	`BEGIN { RS = "" } { print NR, NF, $NF }`,
	`BEGIN { RS = ";" } { print }`,
	`{ NF = 2; $5 = "e"; $0 = $0 " z"; print NF, $0 }`,
	`{ print > "out"; print "x" >> "out" } END { close("out"); while ((getline l < "out") > 0) print "r", l }`,
	`BEGIN { x = "10"; y = 9; print (x < y), ($1 < $2), (x + 0 < y), !x, -x, x ^ 2, x % 3 }`,
	`BEGIN { while (i < 5) { if (i++ == 3) break; continue }; do i--; while (i > 0); print i }`,
	`{ for (i = NF; i > 0; i--) printf "%s%s", $i, (i > 1 ? OFS : ORS) }`,
	`$1 ~ "^[0-9]+$" && $2 !~ /x/ || NR > 3 { exit NR }`,
	`BEGIN { a[1, "b"] = 3; for (k in a) { split(k, p, SUBSEP); print p[1], p[2] }; if ((1, "b") in a) print "in" }`,
	`BEGIN { s = toupper("abc") tolower("DEF"); print s, length(s), int(-3.7), sqrt(2), exp(1), log(2), sin(1), cos(1), atan2(1, 2) }`,
	`BEGIN { srand(1); print rand() < 1, srand(2) }`,
	`function g(a) { a["k"] = 1 } BEGIN { g(x); print length(x); next }`,
	`BEGIN { system("x") }`,
	`BEGIN { "cmd" | getline; print | "cat" }`,
	`BEGIN { s = "x"; while (1) s = s s }`,
	`BEGIN { while (1) a[n++] = n }`,
	`BEGIN { NF = 100000000; $100000000 = 1 }`,
	`BEGIN { printf "%999999999d %.99999999f", 1, 2 }`,
	`function f(n) { return f(n + 1) } BEGIN { f(1) }`,
	`BEGIN { print ((((((((((1)))))))))) }`,
	`BEGIN { getline; print "first:", $0; print (getline x < "nope") }`,
	`BEGIN { print length(), length, ENVIRON["HOME"], ARGC, ARGV[0] }`,
	`{ $3 = ""; print; print NF } END { print NR, FNR, FILENAME }`,
	`BEGIN { printf "%d %i %o %X %u %5% %c", "3x", -2.5, 8, 255, -1, 256 }`,
	`BEGIN { x[1] = 1; x = 2 }`,
	`BEGIN { print substr("hello", -1, 3) substr("hello", 2) substr("x", 1.5, 1e10) }`,
	"BEGIN {\n  if (1)\n    print \"a\"\n  else\n    print \"b\"\n}\n# comment\nEND { print NR }",
}

// FuzzAwk runs arbitrary programs on arbitrary input: awk returns in bounded
// time, without a panic (which it would report as an internal error), and
// leaves the files within the quota.
func FuzzAwk(f *testing.F) {
	for _, program := range awkFuzzSeeds {
		f.Add(program, "banana 3\napple 10\n\ncherry 2 x\n")
	}
	f.Add(`{ print }`, "\xff\x00 1e309 -nan +inf\n")
	awk := commands.New(commands.Options{MaxSortBytes: 1 << 20})["awk"]
	f.Fuzz(func(t *testing.T, program, stdin string) {
		const quota = 1 << 16
		fsys := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: quota})
		vfs.MkdirAll(fsys, "/w/d", 0o755)
		vfs.WriteFile(fsys, "/w/f", []byte("banana 1\napple 2\n"), 0o644)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		var stderr strings.Builder
		start := time.Now()
		code := awk(ctx, &shell.Call{
			Args:   []string{"awk", program, "-", "f", "v=1", "f"},
			Stdin:  strings.NewReader(stdin),
			Stdout: &cappedWriter{left: 1 << 20},
			Stderr: &stderr,
			Dir:    "/w",
			FS:     fsys,
			Getenv: func(string) string { return "" },
		})
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("%q took %s", program, took)
		}
		if code < 0 || code > 255 {
			t.Fatalf("%q exited with %d", program, code)
		}
		if strings.Contains(stderr.String(), "internal error") {
			t.Fatalf("%q: %s", program, stderr.String())
		}
		if fsys.Used() > quota {
			t.Fatalf("%q left %d bytes in a filesystem of %d", program, fsys.Used(), quota)
		}
	})
}
