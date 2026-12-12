package commands_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/shell"
)

// run runs a script with the commands of this package, after setup.sh.
func run(t *testing.T, setup, script string) (string, int) {
	t.Helper()
	sh, err := shell.New(shell.Options{})
	if err != nil {
		t.Fatal(err)
	}
	commands.Register(sh)
	if res := sh.Run(context.Background(), setup); res.ExitCode != 0 {
		t.Fatalf("setup: %s", res.Stderr)
	}
	res := sh.Run(context.Background(), script)
	return res.Stdout, res.ExitCode
}

// runSystem runs a script with sh and the commands of the system.
func runSystem(t *testing.T, setup, script string) (string, int) {
	t.Helper()
	dir := t.TempDir()
	var stdout bytes.Buffer
	cmd := exec.Command("sh", "-c", setup+"\n"+script)
	cmd.Dir = dir
	cmd.Env = []string{"LC_ALL=C", "PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TZ=UTC"}
	cmd.Stdout = &stdout
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		return stdout.String(), exit.ExitCode()
	case err != nil:
		t.Fatal(err)
	}
	return stdout.String(), 0
}

var update = flag.Bool("update", false, "rewrite testdata/expected.json from the commands of the system")

// expectation is what the system printed for one line of scripts.txt.
type expectation struct {
	Script string `json:"script"`
	Stdout string `json:"stdout"`
	Code   int    `json:"code"`
}

// scripts returns the lines of testdata/scripts.txt: what to run here, and
// what to run on the system.
func scripts(t *testing.T) (ours, theirs []string) {
	t.Helper()
	data, err := os.ReadFile("testdata/scripts.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		here, there, found := strings.Cut(line, " ## ")
		if !found {
			there = here
		}
		ours, theirs = append(ours, here), append(theirs, there)
	}
	return ours, theirs
}

func hasGNU() bool {
	out, err := exec.Command("sort", "--version").Output()
	return err == nil && bytes.Contains(out, []byte("GNU coreutils"))
}

// The commands print and exit as GNU coreutils, grep, sed and findutils do,
// for the options they support. testdata/expected.json holds what those
// printed, so that the test runs where they are not installed; go test
// -update rewrites it, and TestExpectationsMatchTheSystem tells when it no
// longer matches the system.
func TestCommandsMatchGNU(t *testing.T) {
	setup, err := os.ReadFile("testdata/setup.sh")
	if err != nil {
		t.Fatal(err)
	}
	ours, theirs := scripts(t)
	if *update {
		if !hasGNU() {
			t.Fatal("-update needs GNU coreutils")
		}
		expected := make([]expectation, len(ours))
		for i, script := range ours {
			stdout, code := runSystem(t, string(setup), theirs[i])
			expected[i] = expectation{Script: script, Stdout: stdout, Code: code}
		}
		data, err := json.MarshalIndent(expected, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("testdata/expected.json", append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var expected []expectation
	data, err := os.ReadFile("testdata/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &expected); err != nil {
		t.Fatal(err)
	}
	if len(expected) != len(ours) {
		t.Fatalf("expected.json has %d scripts and scripts.txt %d: run go test -update", len(expected), len(ours))
	}
	for i, script := range ours {
		if expected[i].Script != script {
			t.Fatalf("expected.json is out of date at %q: run go test -update", script)
		}
		got, code := run(t, string(setup), script)
		if got != expected[i].Stdout || code != expected[i].Code {
			t.Errorf("%s\n here: exit %d, %q\n  GNU: exit %d, %q", script, code, got, expected[i].Code, expected[i].Stdout)
		}
	}
}

func TestExpectationsMatchTheSystem(t *testing.T) {
	if !hasGNU() {
		t.Skip("the system has no GNU coreutils to compare with")
	}
	setup, err := os.ReadFile("testdata/setup.sh")
	if err != nil {
		t.Fatal(err)
	}
	var expected []expectation
	data, err := os.ReadFile("testdata/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &expected); err != nil {
		t.Fatal(err)
	}
	_, theirs := scripts(t)
	for i, script := range theirs {
		if i >= len(expected) {
			break
		}
		stdout, code := runSystem(t, string(setup), script)
		if stdout != expected[i].Stdout || code != expected[i].Code {
			t.Errorf("%s\n expected.json: exit %d, %q\n        system: exit %d, %q", script, expected[i].Code, expected[i].Stdout, code, stdout)
		}
	}
}
