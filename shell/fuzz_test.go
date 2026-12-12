package shell_test

import (
	"context"
	"testing"
	"time"

	"github.com/bornholm/hardness/shell"
)

// FuzzRun runs arbitrary text as a script: the shell answers in bounded time,
// with an output within its limit, and runs the next script.
func FuzzRun(f *testing.F) {
	for _, seed := range []string{
		`echo a | tr a b > f; cat f`,
		`for i in 1 2 3; do echo $i; done | sort -r | head -n 1`,
		`x=$(seq 1 5); echo "${x//[0-9]/n} ${#x}"`,
		`f() { f | f; }; f`,
		`while :; do :; done`,
		`cat <<EOF | sed 's/a/b/'` + "\naaa\nEOF",
		`echo {1..5}{a,b} $((1 << 70)) ${x:-$(echo y)}`,
		`a[5]=x; a+=(y z); echo ${a[@]} ${#a[@]}; declare -A m; m[k]=v; echo ${!m[@]}`,
		`sh -c 'echo $0 $1' name arg; . ./missing; eval 'echo "$('`,
		`cd /; rm -rf *; echo x > /home/user/../../y; ls -l /`,
		`read a b <<< "1 2 3"; printf '%s|%5.2f|%d\n' "$a" 1.5 "$b"`,
		`case x in x|y) echo m;; *) ;; esac; [[ a == a* && -n b ]] && echo t`,
		`trap 'echo bye' EXIT; set -e; false; echo no`,
		`echo $(( 1 / 0 )); echo ${x?unset}; echo "$((`,
		"echo a &", "cat <(echo a)", "`echo \\`echo x\\``",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, script string) {
		const maxOutput = 4096
		sh := newShell(t, shell.Options{
			Timeout:       200 * time.Millisecond,
			MaxOutput:     maxOutput,
			MaxValueBytes: 4096,
			MaxWords:      200,
			MaxDepth:      20,
		})
		start := time.Now()
		res := sh.Run(context.Background(), script)
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("the script took %s", took)
		}
		// The limit is on what is kept; the notices of the shell come after.
		if len(res.Stdout) > maxOutput+256 || len(res.Stderr) > maxOutput+256 {
			t.Fatalf("output of %d and %d bytes, over the limit of %d", len(res.Stdout), len(res.Stderr), maxOutput)
		}
		if res.TimedOut != (res.ExitCode == 124 && res.TimedOut) {
			t.Fatalf("timed out with exit code %d", res.ExitCode)
		}
		if after := sh.Run(context.Background(), "echo ok"); after.Stdout != "ok\n" && !res.TimedOut {
			t.Fatalf("the shell is unusable afterwards: %+v", after)
		}
	})
}
