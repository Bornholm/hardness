package shell_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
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
		// As bash: a backslash outside quotes goes, in a here-string and the
		// arguments of declare as elsewhere; scripts.txt of commands has the
		// POSIX cases.
		{"herestring keeps no backslash", `cat <<< a\ 1; cat <<< \'q\'"e"\ 2`, "a 1\n'q'e 2\n", 0},
		{"declare keeps no backslash", `declare y=b\ 2; local_z=c\\d; echo "$y $local_z"`, "b 2 c\\d\n", 0},
		{"local keeps no backslash", `f() { local z=a\ b; echo "$z"; }; f`, "a b\n", 0},
		{"arrays keep no backslash", `a=(x\ y); a[1]=z\ w; declare -A m=([k]=v\ w); echo "${a[0]}|${a[1]}|${m[k]}"`, "x y|z w|v w\n", 0},
		{"file substitution keeps no backslash", `echo in > f\ 1; echo "$(< f\ 1)"`, "in\n", 0},
		{"[[ ]] keeps no backslash", `[[ a\ b == "a b" ]] && echo eq; [[ -n a\ b ]] && echo n`, "eq\nn\n", 0},
		{"a backslash that ends the script stays", `echo a\`, "a\\\n", 0},
		{"keys of an associative array keep no backslash", `declare -A m=([a\ b]=x); m[c\ d]=y; echo "${m["a b"]}|${m[c\ d]}"`, "x|y\n", 0},
		{"composed keys of an associative array keep no backslash", `declare -A m=([a\ b+1]=x); m[c\ d+1]=y; echo "${m["a b+1"]}|${m["c d+1"]}|${m[a\ b+1]}"`, "x|y|x\n", 0},
		{"composed keys keep no backslash in arithmetic", `declare -A m=([a\ b+1]=3); (( m[a\ b+1] *= 2 )); echo "${m["a b+1"]}|$(( m[a\ b+1] ))"`, "6|6\n", 0},
		// Not as Bash, which prints a\b|a\ b: these words keep every
		// backslash, as upstream. See docs/mvdan-sh.md.
		{"a default word keeps its backslashes", `u=; echo "${u:-a\\b}|${u:-a\ b}"`, "a\\\\b|a\\ b\n", 0},
		{"a heredoc delimiter keeps no backslash", "cat <<E\\OF\nhi\nEOF", "hi\n", 0},
		{"a tilde keeps the backslashes of the home", `HOME='/h\x'; x=~; y=~/a\ b; echo "$x|$y"`, "/h\\x|/h\\x/a b\n", 0},
		{"test reads its arguments as they are", `x='a\\b'; touch "$x"; [ -f "$x" ] && echo f; HOME=/h; [ '~' = "$HOME" ] && echo expanded || echo kept`, "f\nkept\n", 0},
		{"[[ =~ ]] keeps the backslashes of the regexp", `[[ abc =~ a\.c ]] || echo no; [[ "[" =~ \[ ]] && echo bracket`, "no\nbracket\n", 0},
		{"child script sees the variables of the script", `export A=old B=kept; mkdir -p d; ( cd d; A=new; unset B; sh -c 'echo "$A [$B] $PWD"' )`, "new [] /home/user/d\n", 0},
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
		{"grep -q stops at the first match", `echo a > f; grep -q a f missing; echo $?`, "0\n", 0},
		{"sort prints nothing when an input is missing", `echo a > f; sort f missing; echo $?`, "2\n", 0},
		{"grep missing file", `echo a > f; grep a f missing`, "f:a\n", 2},
		{"sed keeps a missing final newline", `printf 'abc' > f; sed -i 's/b/X/' f; wc -c < f; printf 'abc' | sed 's/b/X/'`, "3\naXc", 0},
		{"cp onto one file", `echo 1 > a; echo 2 > b; echo 3 > dst; cp a b dst; echo $?; cat dst`, "1\n3\n", 0},
		{"mv onto one file", `echo 1 > a; echo 2 > b; echo 3 > dst; mv a b dst; echo $?; cat dst a`, "1\n3\n1\n", 0},
		{"cp into a directory", `echo 1 > a; echo 2 > b; mkdir d; cp a b d; ls d`, "a\nb\n", 0},
		{"process substitution", `cat <(echo x)`, "", 2},
		{"wc", `printf 'one two\n three\n' | wc; printf 'a b' | wc -w`, "2 3 15\n2\n", 0},
		{"tr bytes", `printf 'a\xffb' | tr a-b A-B | wc -c; echo abc | tr -d b`, "3\nac\n", 0},
		{"uniq", `printf 'a\na\nb\na\n' | uniq -c; printf 'a\na\nb\n' | uniq -d`, "      2 a\n      1 b\n      1 a\na\n", 0},
		{"sh -c names the script", `sh -c 'echo "$0 $1"' myname arg; sh -c 'echo "$0"'`, "myname arg\nsh\n", 0},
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
	s.Run(context.Background(), `mkdir work && cd work && export NAME=hardness && greet() { echo "hi $1"; }`)
	res := s.Run(context.Background(), `pwd; echo $NAME; greet you`)
	if want := "/home/user/work\nhardness\nhi you\n"; res.Stdout != want {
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

func TestCommandDurations(t *testing.T) {
	s := newShell(t, shell.Options{})
	s.Register("slow", func(ctx context.Context, c *shell.Call) int {
		time.Sleep(50 * time.Millisecond)
		return 0
	})
	res := s.Run(context.Background(), `true; slow | cat`)
	if len(res.Commands) != 2 {
		t.Fatalf("records=%+v", res.Commands)
	}
	for _, r := range res.Commands {
		if r.DurationMs < 0 || r.DurationMs > res.DurationMs {
			t.Errorf("record=%+v, script took %d ms", r, res.DurationMs)
		}
		if r.Args[0] == "slow" && r.DurationMs < 50 {
			t.Errorf("slow took %d ms, want at least 50", r.DurationMs)
		}
	}
	if res.DurationMs < 50 {
		t.Errorf("the script took %d ms, want at least 50", res.DurationMs)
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
	s := newShell(t, shell.Options{FS: vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 16})})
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

func TestScriptFiles(t *testing.T) {
	cases := []struct {
		name, script, stdout, stderr string
		code                         int
	}{
		{"sh file with arguments", `printf 'echo "$1-$2 ($#)"\n' > s.sh; sh s.sh a "b c"`, "a-b c (2)\n", "", 0},
		{"bash is the same shell", `echo 'echo hi' > s.sh; bash s.sh`, "hi\n", "", 0},
		{"sh -c", `sh -c 'echo "$1"' name arg`, "arg\n", "", 0},
		{"script on stdin", `echo 'echo piped' | sh`, "piped\n", "", 0},
		{"exit code", `echo 'exit 7' > s.sh; sh s.sh; echo "code=$?"`, "code=7\n", "", 0},
		{"sh -e stops at the first failure", `printf 'false\necho not reached\n' > s.sh; sh -e s.sh; echo "code=$?"`, "code=1\n", "", 0},
		{"a script does not change its parent", `printf 'cd /tmp\nx=changed\n' > s.sh; x=kept; sh s.sh; echo "$x $PWD"`, "kept /home/user\n", "", 0},
		{"only exported variables are inherited", `echo 'echo "[$a][$b]"' > s.sh; a=1; export b=2; sh s.sh`, "[][2]\n", "", 0},
		{"functions are not inherited", `f() { echo f; }; echo 'f' > s.sh; sh s.sh 2>/dev/null; echo "code=$?"`, "code=127\n", "", 0},
		{"by path, once executable", `printf '#!/bin/bash\necho "ran $1"\n' > s.sh; chmod +x s.sh; ./s.sh x; /home/user/s.sh y`, "ran x\nran y\n", "", 0},
		{"by path, not executable", `echo 'echo no' > s.sh; ./s.sh`, "", "hardness: ./s.sh: permission denied (run chmod +x ./s.sh, or sh ./s.sh)\n", 126},
		{"by path, missing", `./nope.sh`, "", "hardness: ./nope.sh: no such file or directory\n", 127},
		{"by path, other interpreter", `printf '#!/usr/bin/env python3\nprint(1)\n' > s.py; chmod 755 s.py; ./s.py`, "", "hardness: ./s.py: there is no python3 here, only shell scripts can run\n", 126},
		{"in a pipeline", `printf 'while read l; do echo "<$l>"; done\n' > s.sh; seq 1 2 | sh s.sh | tr '<' '['`, "[1>\n[2>\n", "", 0},
		{"a script runs another", `echo 'sh inner.sh' > outer.sh; echo 'echo inner' > inner.sh; sh outer.sh`, "inner\n", "", 0},
		{"missing file", `sh nope.sh`, "", "sh: nope.sh: cannot open the script\n", 127},
		{"syntax error", `echo 'if then' > s.sh; sh s.sh >/dev/null 2>&1; echo "code=$?"`, "code=2\n", "", 0},
		{"chmod modes", `touch f; chmod 600 f; ls -l f | sed 's/ .*//'; chmod u+x,go+r f; ls -l f | sed 's/ .*//'; chmod a-x f; ls -l f | sed 's/ .*//'`, "-rw-------\n-rwxr--r--\n-rw-r--r--\n", "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sh := newShell(t, shell.Options{})
			res := sh.Run(context.Background(), c.script)
			if res.Stdout != c.stdout || res.Stderr != c.stderr || res.ExitCode != c.code {
				t.Fatalf("stdout=%q stderr=%q code=%d", res.Stdout, res.Stderr, res.ExitCode)
			}
		})
	}
}

func TestScriptCallingItselfEnds(t *testing.T) {
	sh := newShell(t, shell.Options{})
	res := sh.Run(context.Background(), `echo 'sh loop.sh' > loop.sh; sh loop.sh`)
	if res.ExitCode != 126 || !strings.Contains(res.Stderr, "calls nested over the limit of 64") {
		t.Fatalf("stderr=%q code=%d", res.Stderr, res.ExitCode)
	}
}

// A pipeline whose last stages finish with what they got before the deadline
// must not pass for one that ran to its end.
func TestTimeoutInAPipelineIsNotASuccess(t *testing.T) {
	s := newShell(t, shell.Options{Timeout: 100 * time.Millisecond})
	for _, script := range []string{
		`seq 1 1000000000 | sort | tail -n 1`,
		`seq 1 1000000000 | wc -l`,
		`seq 1 1000000000 | tr 0 1 | uniq | tail -n 1`,
	} {
		start := time.Now()
		res := s.Run(context.Background(), script)
		if !res.TimedOut || res.ExitCode != 124 {
			t.Errorf("%s: timed_out=%v code=%d stdout=%q", script, res.TimedOut, res.ExitCode, res.Stdout)
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("%s: took %s for a timeout of 100ms", script, took)
		}
	}
}

func TestSortBoundsItsMemory(t *testing.T) {
	s := newShell(t, shell.Options{FS: vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1 << 30}), Timeout: time.Minute})
	// 40 MiB of lines, read 64 times from one 640 KiB file.
	res := s.Run(context.Background(), `i=0; while [ $i -lt 10000 ]; do echo 000000000000000000000000000000000000000000000000000000000000000; i=$((i+1)); done > f
i=0; while [ $i -lt 64 ]; do cat f; i=$((i+1)); done | sort | wc -l`)
	if !strings.Contains(res.Stderr, "more than 64 MiB of memory") || res.Stdout != "0\n" {
		t.Fatalf("stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
}

func TestScriptsFollowThePolicyAndTheTimeout(t *testing.T) {
	sh, err := shell.New(shell.Options{Allow: func(name string) bool { return name != "sh" && name != "rm" }, Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	commands.Register(sh)
	res := sh.Run(context.Background(), `echo 'echo ran' > s.sh; chmod +x s.sh; ./s.sh; sh s.sh`)
	if res.Stdout != "" || strings.Count(res.Stderr, "blocked by policy") != 2 {
		t.Fatalf("a blocked sh still ran: stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
	// A command blocked for the shell is blocked inside a script too.
	res = sh.Run(context.Background(), `touch f; echo 'rm f' > s.sh; bash s.sh; ls f`)
	if res.Stdout != "f\n" || !strings.Contains(res.Stderr, "rm: blocked by policy") {
		t.Fatalf("stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
	res = sh.Run(context.Background(), `echo 'while true; do :; done' > s.sh; bash s.sh`)
	if !res.TimedOut {
		t.Fatalf("a script that loops was not stopped: %+v", res)
	}
}

// Each of these scripts would otherwise take memory until the timeout, or
// until the process dies.
func TestScriptsOverAMemoryLimitAreStopped(t *testing.T) {
	for name, tc := range map[string]struct{ script, want string }{
		"a variable that doubles":      {`x=aaaaaaaa; while :; do x="$x$x"; done`, "variable x over the limit of 4096 bytes"},
		"a large command substitution": {`x=$(seq 1 100000); echo done`, "command substitution over the limit of 4096 bytes"},
		"a file read into a variable":  {`seq 1 100000 > f; x=$(<f); echo done`, "command substitution over the limit of 4096 bytes"},
		"a large brace expansion":      {`echo {1..1000000000}`, "brace expansion over the limit of 500 words"},
		"brace expansions multiplied":  {`echo {1..100}{1..100}{a,b,c}`, "brace expansion over the limit of 500 words"},
		"nested brace expansions":      {`echo {a,{1..300},{1..300}}`, "brace expansion over the limit of 500 words"},
		"a sequence that overflows":    {`echo {-9223372036854775808..9223372036854775807}`, "brace expansion over the limit of 500 words"},
		"an array index":               {`a[1000000000]=x; echo done`, "array a over the limit of 500 elements"},
		"an array that grows":          {`while :; do a+=(xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx); done`, "variable a over the limit of 4096 bytes"},
		"endless recursion":            {`f() { f; }; f`, "calls of f over the limit of 50 nested calls"},
		"recursion through a pipe":     {`f() { f | cat; }; f`, "calls of f over the limit of 50 nested calls"},
		"recursion in a subshell":      {`f() { (f); }; f`, "calls of f over the limit of 50 nested calls"},
		"eval of itself":               {`x='eval "$x"'; eval "$x"`, "calls of eval over the limit of 50 nested calls"},
		"a file that sources itself":   {`echo '. ./f' > f; . ./f`, "calls of source over the limit of 50 nested calls"},
		"a function that runs sh":      {`f() { sh -c f; }; export -f f 2>/dev/null; echo 'sh s' > s; g() { sh s; }; echo g >> s; g`, "over the limit"},
		"a script that runs itself":    {`echo 'sh s' > s; sh s`, "calls nested over the limit of 50"},
	} {
		sh := newShell(t, shell.Options{Timeout: 5 * time.Second, MaxValueBytes: 4096, MaxWords: 500, MaxDepth: 50})
		start := time.Now()
		res := sh.Run(context.Background(), tc.script)
		if res.ExitCode == 0 || res.TimedOut || !strings.Contains(res.Stderr, tc.want) || strings.Contains(res.Stdout, "done") {
			t.Errorf("%s: exit=%d timed_out=%v after %s stdout=%.80q stderr=%.200q", name, res.ExitCode, res.TimedOut, time.Since(start).Round(time.Millisecond), res.Stdout, res.Stderr)
		}
		// The shell is still usable, and what fits still works.
		res = sh.Run(context.Background(), `x=$(seq 1 100); f() { [ $1 -gt 40 ] || f $(($1 + 1)); }; f 1; b[100]=x; echo {1..5}{a,b} ${#x} ${#b[@]}`)
		if want := "1a 1b 2a 2b 3a 3b 4a 4b 5a 5b 291 101\n"; res.Stdout != want {
			t.Errorf("%s: afterwards stdout=%q stderr=%q, want %q", name, res.Stdout, res.Stderr, want)
		}
	}
}

// Found by FuzzRun: these made the interpreter panic, on the goroutine of the
// caller or on the one of a pipe.
func TestUnsupportedRedirectionsAreErrors(t *testing.T) {
	sh := newShell(t, shell.Options{})
	for _, script := range []string{`echo a >&7`, `echo a | tr a b >&00000000`, `echo a >&7 | cat`, `cat <&5`, `echo a 5>f`} {
		res := sh.Run(context.Background(), script+"; echo after")
		if res.ExitCode == 0 && !strings.Contains(res.Stderr, "redirect") {
			t.Errorf("%s: exit=%d stdout=%q stderr=%q", script, res.ExitCode, res.Stdout, res.Stderr)
		}
		if res := sh.Run(context.Background(), "echo ok"); res.Stdout != "ok\n" {
			t.Errorf("%s: the shell is unusable afterwards: %+v", script, res)
		}
	}
}

func TestPanicOfACommandEndsTheScriptOnly(t *testing.T) {
	sh := newShell(t, shell.Options{})
	sh.Register("boom", func(ctx context.Context, c *shell.Call) int { panic("bug in a command") })
	for _, script := range []string{`boom`, `boom | cat`, `echo a | boom`, `x=$(boom); echo $x`, `(boom)`} {
		res := sh.Run(context.Background(), script)
		if res.ExitCode == 0 || !strings.Contains(res.Stderr, "internal error: bug in a command") {
			t.Errorf("%s: exit=%d stderr=%q", script, res.ExitCode, res.Stderr)
		}
		if res := sh.Run(context.Background(), "echo ok"); res.Stdout != "ok\n" {
			t.Errorf("%s: the shell is unusable afterwards: %+v", script, res)
		}
	}
}

// A panic unwinds through the calls of the script: the next script must not
// find itself in the function, the eval or the sourced file that panicked.
func TestPanicLeavesNoCallBehind(t *testing.T) {
	sh := newShell(t, shell.Options{MaxDepth: 8})
	sh.Register("boom", func(ctx context.Context, c *shell.Call) int { panic("bug in a command") })
	sh.Run(context.Background(), `set -- kept; echo 'boom' > lib; f() { local v=inside; boom; }; g() { eval 'source lib a b'; }`)
	for i := 0; i < 20; i++ {
		sh.Run(context.Background(), `f x y`)
		sh.Run(context.Background(), `g`)
		sh.Run(context.Background(), `eval boom`)
	}
	res := sh.Run(context.Background(), `h() { echo "depth ok"; }; h; echo "$# $1 [$v]"; return 2>/dev/null; echo "not in a function"`)
	if res.Stdout != "depth ok\n1 kept []\nnot in a function\n" {
		t.Fatalf("stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
}

// Found by FuzzRun: the trap ran again at the end of every later script.
func TestTrapsEndWithTheirScript(t *testing.T) {
	sh := newShell(t, shell.Options{})
	if res := sh.Run(context.Background(), `trap 'echo bye' EXIT; echo hi`); res.Stdout != "hi\nbye\n" {
		t.Fatalf("stdout=%q", res.Stdout)
	}
	if res := sh.Run(context.Background(), `echo next; trap`); res.Stdout != "next\n" {
		t.Fatalf("the trap outlived its script: stdout=%q", res.Stdout)
	}
}

// Found by FuzzRun: after set -n, the shell ran nothing, set +n included.
func TestOptionsEndWithTheirScript(t *testing.T) {
	sh := newShell(t, shell.Options{})
	sh.Run(context.Background(), `x=kept; set -n`)
	sh.Run(context.Background(), `set -eu`)
	if res := sh.Run(context.Background(), `false; echo "$x $unset."`); res.Stdout != "kept .\n" {
		t.Fatalf("stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
}

func TestPolicyBoundsAScript(t *testing.T) {
	sh := newShell(t, shell.Options{MaxScriptBytes: 200, MaxCommands: 5, Blocked: []string{"/etc/passwd", ""}})
	for name, c := range map[string]struct{ script, stderr string }{
		"a long script":            {"echo " + strings.Repeat("a", 200), "the script is longer than 200 bytes"},
		"a blocked text":           {"echo hi; cat /etc/passwd", `the script contains "/etc/passwd"`},
		"too many commands":        {"for i in 1 2 3 4 5 6 7; do seq 1; done; echo not reached", "started more than 5 commands"},
		"too many through scripts": {"echo 'seq 1; seq 1; seq 1' > s; sh s; sh s; echo not reached", "started more than 5 commands"},
	} {
		res := sh.Run(context.Background(), c.script)
		if res.ExitCode != 126 || !strings.Contains(res.Stderr, c.stderr) || strings.Contains(res.Stdout, "not reached") {
			t.Errorf("%s: exit=%d stdout=%q stderr=%q", name, res.ExitCode, res.Stdout, res.Stderr)
		}
	}
	// A script run with sh is held to the same text rules.
	for name, script := range map[string]string{
		"sh FILE":     `printf 'echo ran; cat /etc/%s\n' passwd > s; sh s`,
		"./FILE":      `printf 'echo ran; cat /etc/%s\n' passwd > s; chmod +x s; ./s`,
		"sh -c":       `p=/etc/; sh -c "echo ran; cat ${p}passwd"`,
		"sh on stdin": `printf 'echo ran; cat /etc/%s\n' passwd | sh`,
		"a long file": `seq 1 100 > s; sh s`,
	} {
		res := sh.Run(context.Background(), script)
		if res.ExitCode != 126 || strings.Contains(res.Stdout, "ran") || !strings.Contains(res.Stderr, "hardness: ") {
			t.Errorf("%s: exit=%d stdout=%q stderr=%q", name, res.ExitCode, res.Stdout, res.Stderr)
		}
	}
	// The count is per script.
	if res := sh.Run(context.Background(), "seq 1; seq 1; echo ok"); res.ExitCode != 0 || res.Stdout != "1\n1\nok\n" {
		t.Errorf("a short script after a refused one: %+v", res)
	}
}

// A script nested deeper than syntax.MaxNesting is a syntax error, whatever
// nests: on WebAssembly, deeper would run out of the call stack of the
// engine.
func TestNestingIsBounded(t *testing.T) {
	r := strings.Repeat
	deep := map[string]func(n int) string{
		"parentheses":            func(n int) string { return `echo $(( ` + r("(", n) + "1" + r(")", n) + ` ))` },
		"command substitutions":  func(n int) string { return `echo ` + r("$(echo ", n) + "x" + r(")", n) },
		"blocks":                 func(n int) string { return r("{ ", n) + "echo x" + r("; }", n) },
		"pipes":                  func(n int) string { return "echo x" + r(" | cat", n) },
		"and lists":              func(n int) string { return "true" + r(" && true", n) + " && echo x" },
		"test expressions":       func(n int) string { return `[[ ` + r("( ", n) + "a == a" + r(" )", n) + ` ]] && echo x` },
		"array indexes":          func(n int) string { return `a=(1); echo ${a[` + r("a[", n) + "0" + r("]", n) + `]}` },
		"unary operators":        func(n int) string { return `echo $(( ` + r("- ", n) + "1 ))" },
		"powers":                 func(n int) string { return `echo $(( 1` + r("**1", n) + " ))" },
		"nested in an evaluated": func(n int) string { return `eval 'echo $(( ` + r("(", n) + "1" + r(")", n) + ` ))'` },
	}
	sh := newShell(t, shell.Options{})
	for name, script := range deep {
		// A parenthesis of a test expression counts two levels.
		if res := sh.Run(context.Background(), script(60)); res.ExitCode != 0 {
			t.Errorf("%s, 60 levels: exit %d, %s", name, res.ExitCode, res.Stderr)
		}
		res := sh.Run(context.Background(), script(300))
		if res.ExitCode == 0 || !strings.Contains(res.Stderr, "nested more than 256 levels deep") {
			t.Errorf("%s, 300 levels: exit %d, %q", name, res.ExitCode, res.Stderr)
		}
	}
}

func TestArithmeticEvaluatesTheValuesOfVariables(t *testing.T) {
	// As in Bash, an error in $((...)) stops the script with 1.
	cases := []struct {
		script, stdout, stderr string
		fatal                  bool
	}{
		{`x='1+2'; echo $((x))`, "3\n", "", false},
		{`y=5; x='y*2'; echo $((x))`, "10\n", "", false},
		{`x=' 4 '; echo $((x*2))`, "8\n", "", false},
		{`x='b=9'; echo $((x)) $b`, "9 9\n", "", false},
		{`x='1+2'; ((x+=1)); echo $x`, "4\n", "", false},
		{`x='1+2'; ((x++)); echo $x`, "4\n", "", false},
		{`x='1 +'; x=3; echo $((x))`, "3\n", "", false},
		{`x=y; y=z; z=7; echo $((x))`, "7\n", "", false},
		{`echo $(( 2 ? 5 : 6 ))`, "5\n", "", false},
		{`x='x+1'; echo $((x)); echo after`, "", "expression recursion level exceeded", true},
		{`x='1 +'; echo $((x))`, "", "arithmetic syntax error", true},
		{`x='1 2'; echo $((x))`, "", "does not continue the expression", true},
		{`x='$(echo 7)'; echo $((x))`, "", "operand expected", true},
		{"x='`echo 7`'; echo $((x))", "", "operand expected", true},
		{`a=(1 2); x='a[$(echo ran >&2; echo 1)]'; echo $((x))`, "", "operand expected", true},
	}
	sh := newShell(t, shell.Options{})
	for _, c := range cases {
		res := sh.Run(context.Background(), c.script)
		if res.Stdout != c.stdout {
			t.Errorf("%s: stdout %q, want %q", c.script, res.Stdout, c.stdout)
		}
		if (res.ExitCode != 0) != c.fatal || !strings.Contains(res.Stderr, c.stderr) || c.stderr == "" && res.Stderr != "" {
			t.Errorf("%s: exit %d, stderr %q, want %q", c.script, res.ExitCode, res.Stderr, c.stderr)
		}
		if strings.Contains(res.Stderr, "ran\n") {
			t.Errorf("%s ran a command substitution: %q", c.script, res.Stderr)
		}
	} // The levels of the expression and of the value it evaluates add up.
	r := strings.Repeat
	deep := func(n int) string {
		return `y='` + r("(", n) + "1" + r(")", n) + `'; echo $(( ` + r("(", n) + "y" + r(")", n) + " ))"
	}
	// A parenthesis counts two levels of the parser.
	if res := sh.Run(context.Background(), deep(50)); res.ExitCode != 0 || res.Stdout != "1\n" {
		t.Errorf("50 parentheses and 50 more in a value: exit %d, %q, %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if res := sh.Run(context.Background(), deep(100)); res.ExitCode == 0 || !strings.Contains(res.Stderr, "expression recursion level exceeded") {
		t.Errorf("100 parentheses and 100 more in a value: exit %d, %q", res.ExitCode, res.Stderr)
	}
	// Each value names the one below twice: 2^30 evaluations of v0 within
	// one command, which the deadline cannot interrupt. The work is bounded.
	doubling := "v0=1; "
	for i := 1; i <= 30; i++ {
		doubling += fmt.Sprintf("v%d='v%d+v%d'; ", i, i-1, i-1)
	}
	start := time.Now()
	res := sh.Run(context.Background(), doubling+"echo $((v30)); echo after")
	if res.ExitCode == 0 || !strings.Contains(res.Stderr, "reads more than") || res.Stdout != "" {
		t.Errorf("doubling values: exit %d, %q, %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("doubling values took %v", elapsed)
	}
	// The budget is per command, not per expansion.
	res = sh.Run(context.Background(), doubling+"echo"+strings.Repeat(" $((v12))", 20)+"; echo after")
	if res.ExitCode == 0 || !strings.Contains(res.Stderr, "reads more than") || res.Stdout != "" {
		t.Errorf("20 expansions of v12 in one command: exit %d, %q, %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if res := sh.Run(context.Background(), doubling+strings.Repeat("echo $((v12)) >/dev/null; ", 20)+"echo after"); res.Stdout != "after\n" {
		t.Errorf("20 commands each expanding v12: exit %d, %q, %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	// A long value is charged each time it is read: as a name, or as the
	// expansion of an operand.
	long := `x=a; for i in $(seq 1 18); do x=$x$x; done; `
	for _, expr := range []string{"x" + strings.Repeat("+x", 10), "$x" + strings.Repeat("+$x", 10)} {
		res := sh.Run(context.Background(), long+"echo $(( "+expr+" )); echo after")
		if res.ExitCode == 0 || !strings.Contains(res.Stderr, "reads more than") {
			t.Errorf("%.6s... with a value of 256 KiB: exit %d, %q", expr, res.ExitCode, res.Stderr)
		}
	}
}

func TestFlatArithmeticChains(t *testing.T) {
	sh := newShell(t, shell.Options{})
	chain := func(n int) string { return `echo $(( 1` + strings.Repeat("+1", n) + ` ))` }
	// Evaluated in a loop: no level of nesting, nor of recursion, per term.
	if res := sh.Run(context.Background(), chain(2000)); res.ExitCode != 0 || res.Stdout != "2001\n" {
		t.Errorf("2000 operators: exit %d, %q, %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	// syntax.Walk and the printer still recurse once per operator.
	if res := sh.Run(context.Background(), chain(2100)); res.ExitCode == 0 || !strings.Contains(res.Stderr, "nested more than 256 levels deep") {
		t.Errorf("2100 operators: exit %d, %q", res.ExitCode, res.Stderr)
	}
	// The false branch of a ternary nests one level each.
	ternaries := func(n int) string { return `echo $(( ` + strings.Repeat("0?1:", n) + `7 ))` }
	if res := sh.Run(context.Background(), ternaries(60)); res.Stdout != "7\n" {
		t.Errorf("60 ternaries: exit %d, %q, %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if res := sh.Run(context.Background(), ternaries(300)); res.ExitCode == 0 || !strings.Contains(res.Stderr, "nested more than 256 levels deep") {
		t.Errorf("300 ternaries: exit %d, %q", res.ExitCode, res.Stderr)
	}
	if res := sh.Run(context.Background(), `echo $(( 10 - 2 - 3 )) $(( 2 * 3 + 4 * 5 )) $(( 1 - 1 - 1 ))`); res.Stdout != "5 26 -1\n" {
		t.Errorf("associativity and precedence: %q, %q", res.Stdout, res.Stderr)
	}
}

func TestRunWithOutput(t *testing.T) {
	sh := newShell(t, shell.Options{MaxOutput: 8})
	var got strings.Builder
	last := 0
	res := sh.RunWith(context.Background(), "echo one; echo two >&2; echo three", shell.RunOptions{
		Output: func(stream int, p []byte) {
			if stream != last {
				fmt.Fprintf(&got, "%d:", stream)
				last = stream
			}
			got.Write(p)
		},
	})
	// The same bytes as the result, in the order of the writes.
	if want := "1:one\n2:two\n1:thre"; got.String() != want {
		t.Errorf("output %q, want %q", got.String(), want)
	}
	if res.Stdout != "one\nthre" || res.Stderr != "two\n" || !res.Truncated {
		t.Errorf("result %+v", res)
	}
}

// A command sees each exported variable once, with the value the script
// gave it last, and none it unset: a subshell or a function sees its
// variables over those of the script. PWD is the directory it runs in.
func TestCommandsSeeTheLastValueOfAVariable(t *testing.T) {
	s := newShell(t, shell.Options{})
	var seen []string
	s.Register("env", func(ctx context.Context, c *shell.Call) int {
		var keep []string
		for _, kv := range c.Environ() {
			if strings.HasPrefix(kv, "A=") || strings.HasPrefix(kv, "B=") || strings.HasPrefix(kv, "PWD=") {
				keep = append(keep, kv)
			}
		}
		sort.Strings(keep) // in no order of their own
		seen = append(seen, strings.Join(keep, " "))
		return 0
	})
	s.Run(context.Background(), `export A=old B=kept; ( A=new; env ); ( unset B; env ); f() { local A=local; env; }; f; mkdir d && cd d && env`)
	want := []string{"A=new B=kept PWD=/home/user", "A=old PWD=/home/user", "A=local B=kept PWD=/home/user", "A=old B=kept PWD=/home/user/d"}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Errorf("seen %q, want %q", seen, want)
	}
}
