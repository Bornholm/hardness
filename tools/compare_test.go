package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/tools"
)

// setupTime is the date of every file of setup.sh, so that listings match.
var setupTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// newShell returns a shell with the commands of the commands package and
// those of this one, run directly rather than as a module.
func newShell(t *testing.T) *shell.Shell {
	t.Helper()
	sh, err := shell.New(shell.Options{})
	if err != nil {
		t.Fatal(err)
	}
	commands.Register(sh)
	for _, info := range tools.List() {
		sh.Register(info.Name, func(ctx context.Context, c *shell.Call) int {
			return tools.Run(ctx, &tools.Call{Args: c.Args, Stdin: c.Stdin, Stdout: c.Stdout, Stderr: c.Stderr, Dir: c.Dir, FS: c.FS})
		})
	}
	return sh
}

// run runs a script after setup.sh, with every file of setup dated setupTime.
func run(t *testing.T, setup, script string) (string, int) {
	t.Helper()
	sh := newShell(t)
	if res := sh.Run(context.Background(), setup); res.ExitCode != 0 {
		t.Fatalf("setup: %s", res.Stderr)
	}
	home := sh.Run(context.Background(), "pwd").Stdout
	home = strings.TrimSpace(home)
	var walk func(p string)
	walk = func(p string) {
		_ = sh.FS().Chtimes(p, setupTime)
		entries, err := sh.FS().ReadDir(p)
		if err != nil {
			return
		}
		for _, e := range entries {
			walk(path.Join(p, e.Name()))
		}
	}
	walk(home)
	res := sh.Run(context.Background(), script)
	return res.Stdout, res.ExitCode
}

// runSystem runs a script with sh and the commands of the system.
func runSystem(t *testing.T, setup, script string) (string, int) {
	t.Helper()
	dir := t.TempDir()
	var stdout bytes.Buffer
	touch := "\nfind . -exec touch -d '2026-01-02 03:04:05' {} +\n"
	cmd := exec.Command("sh", "-c", setup+touch+script)
	cmd.Dir = dir
	cmd.Env = []string{"LC_ALL=C", "PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TZ=UTC"}
	cmd.Stdout = &stdout
	cmd.Stdin = strings.NewReader("")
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

type expectation struct {
	Script string `json:"script"`
	Stdout string `json:"stdout"`
	Code   int    `json:"code"`
}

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

// The commands print and exit as Info-ZIP zip and unzip, GNU tar, gzip and
// coreutils, xxd and file do, for the options they support.
// testdata/expected.json holds what those printed: go test -update rewrites
// it, on a system that has them all.
func TestToolsMatchTheSystem(t *testing.T) {
	setup, err := os.ReadFile("testdata/setup.sh")
	if err != nil {
		t.Fatal(err)
	}
	ours, theirs := scripts(t)
	if *update {
		for _, name := range []string{"zip", "unzip", "tar", "gzip", "xxd", "file", "od", "base64"} {
			if _, err := exec.LookPath(name); err != nil {
				t.Fatalf("-update needs %s", name)
			}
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
			t.Errorf("%s\n here:   exit %d, %q\n system: exit %d, %q", script, code, got, expected[i].Code, expected[i].Stdout)
		}
	}
}
