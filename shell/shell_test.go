package shell_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/leash2/commands"
	"github.com/bornholm/leash2/shell"
	"github.com/bornholm/leash2/vfs"
)

func newShell(t *testing.T, opts shell.Options) *shell.Shell {
	t.Helper()
	s, err := shell.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	commands.Register(s)
	return s
}

func TestScripts(t *testing.T) {
	cases := []struct {
		name   string
		script string
		stdout string
		code   int
	}{
		{"echo", `echo hello`, "hello\n", 0},
		{"pipeline", `echo hello | tr a-z A-Z`, "HELLO\n", 0},
		{"pipeline builtin", `echo hello | { read x; echo "got $x"; }`, "got hello\n", 0},
		{"three stages", `seq 1 20 | grep 1 | wc -l`, "11\n", 0},
		{"early exit", `seq 1 100000 | head -n 2`, "1\n2\n", 0},
		{"redirect", `echo a > f.txt; echo b >> f.txt; cat f.txt`, "a\nb\n", 0},
		{"stdin redirect", `printf 'b\na\n' > f; sort < f`, "a\nb\n", 0},
		{"heredoc", "cat <<EOF\none\ntwo\nEOF", "one\ntwo\n", 0},
		{"herestring", `tr a-z A-Z <<< abc`, "ABC\n", 0},
		{"cd and pwd", `mkdir -p a/b && cd a/b && pwd`, "/home/user/a/b\n", 0},
		{"glob", `touch x.go y.go z.txt; echo *.go`, "x.go y.go\n", 0},
		{"test file", `touch f; [ -f f ] && echo yes; [ -d f ] || echo no`, "yes\nno\n", 0},
		{"substitution", `echo "n=$(seq 1 3 | wc -l)"`, "n=3\n", 0},
		{"loop", `for i in 1 2 3; do echo $((i * 2)); done`, "2\n4\n6\n", 0},
		{"devnull", `echo x > /dev/null; echo ok`, "ok\n", 0},
		{"sed", `echo "hello world" | sed 's/o/0/g'`, "hell0 w0rld\n", 0},
		{"sed in place", `echo abc > f; sed -i 's/b/X/' f; cat f`, "aXc\n", 0},
		{"find", `mkdir -p d/e; touch d/a.txt d/e/b.txt; find d -name '*.txt'`, "d/a.txt\nd/e/b.txt\n", 0},
		{"cp mv rm", `echo 1 > a; cp a b; mv b c; rm a; ls`, "c\n", 0},
		{"grep status", `echo abc | grep -q zzz`, "", 1},
		{"unknown command", `nosuch arg; echo "status=$?"`, "status=127\n", 0},
		{"exit code", `exit 3`, "", 3},
		{"syntax error", `echo "unterminated`, "", 2},
		{"background refused", `echo a &`, "", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := newShell(t, shell.Options{}).Run(context.Background(), tc.script)
			if res.Stdout != tc.stdout || res.ExitCode != tc.code {
				t.Fatalf("stdout=%q code=%d stderr=%q, want stdout=%q code=%d",
					res.Stdout, res.ExitCode, res.Stderr, tc.stdout, tc.code)
			}
		})
	}
}

func TestSessionPersists(t *testing.T) {
	s := newShell(t, shell.Options{})
	s.Run(context.Background(), `mkdir work && cd work && export NAME=leash && greet() { echo "hi $1"; }`)
	res := s.Run(context.Background(), `pwd; echo $NAME; greet you`)
	if want := "/home/user/work\nleash\nhi you\n"; res.Stdout != want {
		t.Fatalf("stdout=%q stderr=%q, want %q", res.Stdout, res.Stderr, want)
	}
	if res.Dir != "/home/user/work" {
		t.Fatalf("cwd=%q", res.Dir)
	}
}

func TestCommandRecords(t *testing.T) {
	s := newShell(t, shell.Options{Allow: func(name string) bool { return name != "rm" }})
	res := s.Run(context.Background(), `touch f; rm f; nosuch`)
	if len(res.Commands) != 3 {
		t.Fatalf("records=%+v", res.Commands)
	}
	if r := res.Commands[0]; r.Blocked || r.ExitCode != 0 || r.Args[0] != "touch" {
		t.Errorf("touch record=%+v", r)
	}
	if r := res.Commands[1]; !r.Blocked || r.ExitCode != 126 {
		t.Errorf("rm record=%+v", r)
	}
	if r := res.Commands[2]; !r.Blocked || r.ExitCode != 127 {
		t.Errorf("nosuch record=%+v", r)
	}
	if _, err := s.FS().Stat("/home/user/f"); err != nil {
		t.Errorf("the blocked rm removed the file: %v", err)
	}
}

func TestTimeout(t *testing.T) {
	s := newShell(t, shell.Options{Timeout: 50 * time.Millisecond})
	start := time.Now()
	res := s.Run(context.Background(), `while true; do :; done`)
	if !res.TimedOut || res.ExitCode != 124 {
		t.Fatalf("res=%+v", res)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("took %s", elapsed)
	}
	if res := s.Run(context.Background(), `echo alive`); res.Stdout != "alive\n" {
		t.Fatalf("shell unusable after a timeout: %+v", res)
	}
}

func TestOutputCap(t *testing.T) {
	s := newShell(t, shell.Options{MaxOutput: 100})
	res := s.Run(context.Background(), `seq 1 1000`)
	if !res.Truncated || len(res.Stdout) != 100 {
		t.Fatalf("truncated=%v len=%d", res.Truncated, len(res.Stdout))
	}
}

func TestQuota(t *testing.T) {
	s := newShell(t, shell.Options{FS: vfs.New(vfs.Options{MaxBytes: 16})})
	res := s.Run(context.Background(), `echo 0123456789 > a; echo 0123456789 > b`)
	if res.ExitCode != 1 || !strings.Contains(res.Stderr, "quota") {
		t.Fatalf("res=%+v", res)
	}
}

func TestHelpListsCommands(t *testing.T) {
	res := newShell(t, shell.Options{}).Run(context.Background(), `help`)
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "grep") {
		t.Fatalf("res=%+v", res)
	}
}
