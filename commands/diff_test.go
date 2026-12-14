package commands_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// runDiff runs the diff of this package on two files of a fresh filesystem.
func runDiff(t testing.TB, ctx context.Context, o commands.Options, a, b string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	fsys := vfs.NewMemory(vfs.MemoryOptions{})
	if err := vfs.MkdirAll(fsys, "/w", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(fsys, "/w/a", []byte(a), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(fsys, "/w/b", []byte(b), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code = commands.New(o)["diff"](ctx, &shell.Call{
		Args:   append(append([]string{"diff"}, args...), "a", "b"),
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
		Dir:    "/w",
		FS:     fsys,
	})
	return out.String(), errOut.String(), code
}

// The unified header carries the modification time as GNU prints it, in
// UTC with nanoseconds, and the context header in the ctime format.
func TestDiffHeaderFormat(t *testing.T) {
	sh, err := shell.New(shell.Options{})
	if err != nil {
		t.Fatal(err)
	}
	commands.Register(sh)
	when := time.Date(2026, 12, 14, 1, 7, 0, 123456789, time.UTC)
	if err := vfs.WriteFile(sh.FS(), "/home/user/a", []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := vfs.WriteFile(sh.FS(), "/home/user/b", []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/home/user/a", "/home/user/b"} {
		if err := sh.FS().Chtimes(p, when); err != nil {
			t.Fatal(err)
		}
	}
	res := sh.Run(context.Background(), "cd /home/user; diff -u a b; diff -c a b; diff -u --label A -L B a b")
	want := "--- a\t2026-12-14 01:07:00.123456789 +0000\n" +
		"+++ b\t2026-12-14 01:07:00.123456789 +0000\n" +
		"@@ -1 +1 @@\n-x\n+y\n" +
		"*** a\tMon Dec 14 01:07:00 2026\n" +
		"--- b\tMon Dec 14 01:07:00 2026\n" +
		"***************\n*** 1 ****\n! x\n--- 1 ----\n! y\n" +
		"--- A\n+++ B\n@@ -1 +1 @@\n-x\n+y\n"
	if res.Stdout != want {
		t.Errorf("got\n%s\nwant\n%s", res.Stdout, want)
	}
}

func hasGNUDiff() bool {
	out, err := exec.Command("diff", "--version").Output()
	return err == nil && bytes.Contains(out, []byte("GNU diffutils"))
}

// randomText builds a file of lines drawn from a small alphabet, so that
// lines repeat, as in source code.
func randomText(r *rand.Rand, lines, alphabet int) string {
	var sb strings.Builder
	for range lines {
		if r.Intn(8) == 0 {
			sb.WriteString("\n")
			continue
		}
		sb.WriteString(string(rune('a' + r.Intn(alphabet))))
		if r.Intn(5) == 0 {
			sb.WriteString(" " + strconv.Itoa(r.Intn(3)))
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// mutate edits a text a few times: lines deleted, inserted or changed.
func mutate(r *rand.Rand, text string, alphabet int) string {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for range r.Intn(6) + 1 {
		at := r.Intn(len(lines) + 1)
		n := r.Intn(4) + 1
		switch r.Intn(3) {
		case 0:
			lines = append(lines[:at], lines[min(at+n, len(lines)):]...)
		case 1:
			ins := strings.SplitAfter(randomText(r, n, alphabet), "\n")
			lines = append(lines[:at], append(ins[:len(ins)-1], lines[at:]...)...)
		default:
			for k := at; k < min(at+n, len(lines)); k++ {
				lines[k] = strings.ToUpper(lines[k])
			}
		}
	}
	return strings.Join(lines, "")
}

// The output matches GNU diff on random pairs of small files. Where GNU
// picks another of the minimal diffs, the test fails: the algorithm and its
// tie-breaking are meant to be the same.
func TestDiffMatchesGNURandom(t *testing.T) {
	if !hasGNUDiff() {
		t.Skip("GNU diff is not installed")
	}
	dir := t.TempDir()
	r := rand.New(rand.NewSource(1))
	optionSets := [][]string{nil, {"-u"}, {"-U", "1"}, {"-c"}, {"-U", "0"}, {"-i"}, {"-b"}, {"-w"}, {"-B"}, {"-uB"}, {"-d"}, {"-uw"}}
	header := regexp.MustCompile(`(?m)^(---|\+\+\+|\*\*\*) [ab]\t.*\n`)
	pairs, mismatches := 0, 0
	for i := range 400 {
		alphabet := 2 + r.Intn(6)
		var a, b string
		switch size := r.Intn(4); size {
		case 3:
			a = randomText(r, 100+r.Intn(400), alphabet)
		default:
			a = randomText(r, r.Intn(30), alphabet)
		}
		if r.Intn(4) == 0 {
			b = randomText(r, r.Intn(30), alphabet)
		} else {
			b = mutate(r, a, alphabet)
		}
		if r.Intn(6) == 0 {
			a = strings.TrimSuffix(a, "\n")
		}
		if r.Intn(6) == 0 {
			b = strings.TrimSuffix(b, "\n")
		}
		if err := os.WriteFile(filepath.Join(dir, "a"), []byte(a), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "b"), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
		args := optionSets[i%len(optionSets)]
		cmd := exec.Command("diff", append(append([]string{}, args...), "a", "b")...)
		cmd.Dir = dir
		cmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
		want, err := cmd.Output()
		wantCode := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			wantCode = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		got, _, code := runDiff(t, context.Background(), commands.Options{}, a, b, args...)
		pairs++
		g, w := header.ReplaceAllString(got, ""), header.ReplaceAllString(string(want), "")
		if g != w || code != wantCode {
			mismatches++
			if mismatches <= 3 {
				t.Errorf("diff %v on\n%q\n%q\n here: exit %d\n%s\n GNU: exit %d\n%s", args, a, b, code, g, wantCode, w)
			}
		}
	}
	t.Logf("%d of %d random pairs differ from GNU diff", mismatches, pairs)
}

// Two large files that differ everywhere stay within the deadline, and a
// file over the memory budget is refused.
func TestDiffBounds(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	var a, b strings.Builder
	for range 100_000 {
		fmt.Fprintf(&a, "%d\n", r.Intn(1000))
		fmt.Fprintf(&b, "%d\n", r.Intn(1000))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	_, stderr, code := runDiff(t, ctx, commands.Options{}, a.String(), b.String())
	took := time.Since(start)
	t.Logf("100 000 lines: exit %d in %s %s", code, took, stderr)
	if took > 4*time.Second {
		t.Errorf("took %s", took)
	}
	if code != 1 && code != 2 {
		t.Errorf("exit %d", code)
	}

	_, stderr, code = runDiff(t, context.Background(), commands.Options{MaxSortBytes: 1 << 16}, a.String(), "x\n")
	if code != 2 || !strings.Contains(stderr, "memory") {
		t.Errorf("over budget: exit %d, %q", code, stderr)
	}
	// Many short lines cost their overhead too.
	_, stderr, code = runDiff(t, context.Background(), commands.Options{MaxSortBytes: 1 << 20}, strings.Repeat("\n", 30_000), "x\n")
	if code != 2 || !strings.Contains(stderr, "memory") {
		t.Errorf("many lines: exit %d, %q", code, stderr)
	}

	// Without the cost cap (-d), the deadline stops the search.
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, _, code = runDiff(t, ctx, commands.Options{}, a.String(), b.String(), "-d")
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("-d took %s after its deadline", took)
	}
	t.Logf("-d: exit %d", code)
}

// applyNormalDiff applies the output of diff in the normal format to a, and
// checks on the way that the lines it deletes are those of a.
func applyNormalDiff(a, script string) (string, error) {
	lines := strings.SplitAfter(a, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	cmds := strings.SplitAfter(script, "\n")
	if cmds[len(cmds)-1] == "" {
		cmds = cmds[:len(cmds)-1]
	}
	var out strings.Builder
	next := 0 // the first line of a not yet copied, from zero
	parseRange := func(s string) (int, int, error) {
		from, to, found := strings.Cut(s, ",")
		f, err := strconv.Atoi(from)
		if err != nil {
			return 0, 0, err
		}
		if !found {
			return f, f, nil
		}
		t, err := strconv.Atoi(to)
		return f, t, err
	}
	command := regexp.MustCompile(`^(\d+(?:,\d+)?)([acd])(\d+(?:,\d+)?)\n$`)
	for i := 0; i < len(cmds); {
		m := command.FindStringSubmatch(cmds[i])
		if m == nil {
			return "", fmt.Errorf("line %d: not a command: %q", i, cmds[i])
		}
		i++
		from, to, err := parseRange(m[1])
		if err != nil {
			return "", err
		}
		start := from - 1 // the first deleted line, from zero
		if m[2] == "a" {
			start = from
		}
		if start < next || start > len(lines) {
			return "", fmt.Errorf("line %d: out of order", i)
		}
		for ; next < start; next++ {
			out.WriteString(lines[next])
		}
		if m[2] != "a" {
			for k := from; k <= to; k++ {
				if i >= len(cmds) || !strings.HasPrefix(cmds[i], "< ") || next >= len(lines) {
					return "", fmt.Errorf("line %d: expected a deleted line", i)
				}
				got := strings.TrimSuffix(lines[next], "\n")
				if cmds[i][2:] != got+"\n" {
					return "", fmt.Errorf("line %d: deletes %q, not %q", i, cmds[i], got)
				}
				next++
				i++
				if i < len(cmds) && cmds[i] == "\\ No newline at end of file\n" {
					i++
				}
			}
		}
		if m[2] == "c" {
			if i >= len(cmds) || cmds[i] != "---\n" {
				return "", fmt.Errorf("line %d: expected ---", i)
			}
			i++
		}
		if m[2] != "d" {
			from, to, err := parseRange(m[3])
			if err != nil {
				return "", err
			}
			for k := from; k <= to; k++ {
				if i >= len(cmds) || !strings.HasPrefix(cmds[i], "> ") {
					return "", fmt.Errorf("line %d: expected an inserted line", i)
				}
				line := cmds[i][2:]
				i++
				if i < len(cmds) && cmds[i] == "\\ No newline at end of file\n" {
					line = strings.TrimSuffix(line, "\n")
					i++
				}
				out.WriteString(line)
			}
		}
	}
	for ; next < len(lines); next++ {
		out.WriteString(lines[next])
	}
	return out.String(), nil
}
