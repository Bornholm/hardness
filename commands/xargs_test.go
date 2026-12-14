package commands_test

import (
	"context"
	"strings"
	"testing"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/shell"
)

// The commands xargs runs go through the policy of the shell and count
// against its limit on commands, as those of the script do.
func TestXargsRunsCommandsUnderThePolicy(t *testing.T) {
	newShell := func(opts shell.Options) *shell.Shell {
		sh, err := shell.New(opts)
		if err != nil {
			t.Fatal(err)
		}
		commands.Register(sh)
		return sh
	}

	sh := newShell(shell.Options{MaxCommands: 10})
	res := sh.Run(context.Background(), "seq 1 100 | xargs -n 1 echo; echo never")
	if res.ExitCode != 126 || strings.Contains(res.Stdout, "never") || !strings.Contains(res.Stderr, "more than 10 commands") {
		t.Errorf("over the limit: exit %d, %q, %q", res.ExitCode, res.Stdout, res.Stderr)
	}

	sh = newShell(shell.Options{Allow: func(name string) bool { return name != "cat" }})
	res = sh.Run(context.Background(), "echo fruits | xargs cat")
	if res.ExitCode != 126 || !strings.Contains(res.Stderr, "cat: blocked by policy") {
		t.Errorf("blocked: exit %d, %q", res.ExitCode, res.Stderr)
	}
	var ran []string
	for _, record := range res.Commands {
		ran = append(ran, strings.Join(record.Args, " "))
	}
	if strings.Join(ran, ",") != "echo fruits,cat fruits,xargs cat" && strings.Join(ran, ",") != "cat fruits,xargs cat" {
		t.Errorf("records: %q", ran)
	}

	sh = newShell(shell.Options{})
	res = sh.Run(context.Background(), "printf 'a b\\n' | xargs -n 1 sh -c 'echo [$0]'")
	if res.Stdout != "[a]\n[b]\n" {
		t.Errorf("sh -c: %q, %q", res.Stdout, res.Stderr)
	}
}

// awk runs its commands through the shell too: under its policy, within its
// limit of commands, and its pipes give what a shell pipe gives.
func TestAwkRunsCommandsThroughTheShell(t *testing.T) {
	sh, err := shell.New(shell.Options{Allow: func(name string) bool { return name != "rm" }})
	if err != nil {
		t.Fatal(err)
	}
	commands.Register(sh)
	res := sh.Run(context.Background(), `printf 'b\na\nc\n' > f
awk 'BEGIN { print "first"; r = system("echo sys; exit 3"); print "r=" r
  while (("sort f" | getline line) > 0) got = got line; print got
  print "z" | "sort"; print "y" | "sort"; close("sort"); print "after"
  system("rm f") }'`)
	want := "first\nsys\nr=3\nabc\ny\nz\nafter\n"
	if res.Stdout != want || !strings.Contains(res.Stderr, "rm: blocked by policy") {
		t.Errorf("exit %d, %q, %q", res.ExitCode, res.Stdout, res.Stderr)
	}
	sh, err = shell.New(shell.Options{MaxCommands: 20})
	if err != nil {
		t.Fatal(err)
	}
	commands.Register(sh)
	res = sh.Run(context.Background(), `awk 'BEGIN { for (i = 0; i < 100; i++) system("true") }'; echo "code $?"`)
	if !strings.Contains(res.Stderr, "more than 20 commands") {
		t.Errorf("over the limit: exit %d, %q, %q", res.ExitCode, res.Stdout, res.Stderr)
	}
}
