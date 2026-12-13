package shell_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/bornholm/hardness/shell"
)

type arithmCase struct {
	script, stdout string
	code           int
}

// arithmCases reads testdata/arithmetic.tsv.
func arithmCases(t *testing.T) []arithmCase {
	t.Helper()
	data, err := os.ReadFile("testdata/arithmetic.tsv")
	if err != nil {
		t.Fatal(err)
	}
	var cases []arithmCase
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			t.Fatalf("not three fields: %q", line)
		}
		code, err := strconv.Atoi(fields[2])
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		cases = append(cases, arithmCase{fields[0], fields[1], code})
	}
	return cases
}

// TestArithmeticMatchesBash runs scripts of arithmetic and compares what
// they print and how they end with what bash does.
func TestArithmeticMatchesBash(t *testing.T) {
	for _, c := range arithmCases(t) {
		sh := newShell(t, shell.Options{})
		res := sh.Run(context.Background(), c.script)
		stdout := strings.ReplaceAll(strings.TrimSuffix(res.Stdout, "\n"), "\n", "|")
		if stdout != c.stdout || res.ExitCode != c.code {
			t.Errorf("%s\n got %q, exit %d, stderr %q\nwant %q, exit %d", c.script, stdout, res.ExitCode, res.Stderr, c.stdout, c.code)
		}
	}
}

// TestArithmeticExpectationsMatchBash checks testdata/arithmetic.tsv against
// bash, where there is one.
func TestArithmeticExpectationsMatchBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	for _, c := range arithmCases(t) {
		var stdout bytes.Buffer
		cmd := exec.Command(bash, "-c", c.script)
		cmd.Env = []string{"LC_ALL=C", "PATH=" + os.Getenv("PATH")}
		cmd.Stdout = &stdout
		code := 0
		var exit *exec.ExitError
		if err := cmd.Run(); errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		got := strings.ReplaceAll(strings.TrimSuffix(stdout.String(), "\n"), "\n", "|")
		if got != c.stdout || code != c.code {
			t.Errorf("%s\nbash prints %q, exit %d; the file says %q, exit %d", c.script, got, code, c.stdout, c.code)
		}
	}
}

// TestArithmeticRunsNoCommandFromAValue checks that the text of a value,
// expanded into an expression and parsed again, cannot run a command, where
// Bash runs the command substitution it finds in the index of an array.
func TestArithmeticRunsNoCommandFromAValue(t *testing.T) {
	for _, script := range []string{
		`v='$(echo PWNED)'; echo $(( $v ))`,
		`v='a[$(echo PWNED)]'; a=(1); echo $(( $v ))`,
		"v='`echo PWNED`'; echo $(( $v + 1 ))",
		`i='0]+a[$(echo PWNED)'; a=(1); echo $(( a[$i] ))`,
		`k='$(echo PWNED)'; declare -A m; m[x]=1; echo $(( m[$k] ))`,
		`v='x=$(echo PWNED)'; let "$v"; echo $?`,
		`v='1"$(echo PWNED)"'; echo $(( $v ))`,
		`v='$(echo PWNED)'; [[ $v -eq 1 ]]; echo $?`,
		`v='a[$(echo PWNED)]'; a=(1); (( $v = 2 )); echo $?`,
		`v='$(echo PWNED)'; a=(1); a[$v]=2; echo $?`,
		`v='$(echo PWNED)'; echo ${s:$v}`,
	} {
		sh := newShell(t, shell.Options{})
		res := sh.Run(context.Background(), script)
		if strings.Contains(res.Stdout, "PWNED") || strings.Contains(res.Stderr, "PWNED\n") {
			t.Errorf("%s ran a command: %q, %q", script, res.Stdout, res.Stderr)
		}
	}
}

// TestArrayIndexIsBoundedBeforeTheArrayGrows checks that an index past the
// limit on the length of an array stops the script before the interpreter
// allocates the array, however the element is assigned.
func TestArrayIndexIsBoundedBeforeTheArrayGrows(t *testing.T) {
	for _, script := range []string{
		`a=([100000000]=x); echo never`,
		`a=(1); a+=([100000000]=x); echo never`,
		`a[100000000]=x; echo never`,
		`(( a[100000000] = 1 )); echo never`,
		`(( a[100000000]++ )); echo never`,
	} {
		sh := newShell(t, shell.Options{})
		res := sh.Run(context.Background(), script)
		if res.ExitCode == 0 || strings.Contains(res.Stdout, "never") || !strings.Contains(res.Stderr, "over the limit") {
			t.Errorf("%s: exit %d, %q, %q", script, res.ExitCode, res.Stdout, res.Stderr)
		}
	}
}
