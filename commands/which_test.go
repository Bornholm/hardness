package commands_test

import (
	"context"
	"testing"

	"github.com/bornholm/hardness/commands"
	"github.com/bornholm/hardness/shell"
)

// A file is found by its path when it would run.
func TestCommandFindsFilesThatRun(t *testing.T) {
	sh, err := shell.New(shell.Options{Blocked: []string{"forbidden"}})
	if err != nil {
		t.Fatal(err)
	}
	commands.Register(sh)
	for _, tc := range []struct{ script, want string }{
		{"echo true > s.sh; command -v ./s.sh; echo $?; chmod +x s.sh; command -v ./s.sh", "1\n./s.sh\n"},
		{"printf '#!/usr/bin/env bash\\ntrue\\n' > b; chmod +x b; command -v ./b", "./b\n"},
		{"printf '#!/usr/bin/env python3\\nprint(1)\\n' > p.py; chmod +x p.py; command -v ./p.py; echo $?", "1\n"},
		// The policy on the text of a script applies to a file too.
		{"printf 'echo forbid%sn\\n' den > x.sh; chmod +x x.sh; command -v ./x.sh; echo $?", "1\n"},
		{"mkdir -p a/b; cd a/b; rmdir ../b; echo $?; cd /; ls $HOME/a", "1\nb/\n"},
	} {
		res := sh.Run(context.Background(), tc.script)
		if res.Stdout != tc.want {
			t.Errorf("%s: %q, stderr %q, want %q", tc.script, res.Stdout, res.Stderr, tc.want)
		}
	}
}

// which, type and command -v find the registered commands and the
// executable files, and not what the policy refuses.
func TestWhichTypeAndCommandFindCommands(t *testing.T) {
	sh, err := shell.New(shell.Options{Allow: func(name string) bool { return name != "cat" && name != "sh" }})
	if err != nil {
		t.Fatal(err)
	}
	commands.Register(sh)
	for _, tc := range []struct{ script, want string }{
		{"which ls echo; echo $?", "ls\necho\n0\n"},
		{"which ls nope cat; echo $?", "ls\n1\n"},
		{"which -s ls && echo yes", "yes\n"},
		{"command -v ls; command -v cd; command -v nope; echo $?", "ls\ncd\n1\n"},
		{"command -v cat; echo $?", "1\n"},
		{"type ls cd", "ls is a command\ncd is a shell builtin\n"},
		{"type -t ls; type -t cd", "file\nbuiltin\n"},
		{"command -V ls", "ls is a command\n"},
		{"if command -v python3 >/dev/null; then echo yes; else echo no; fi", "no\n"},
		{"command -v nope ls; echo $?", "ls\n1\n"},
		// A file is found once it would run: this shell runs no module, and a
		// script runs as sh, refused here.
		{"printf '\\0asm' > m.wasm; chmod +x m.wasm; command -v ./m.wasm; echo $?", "1\n"},
		{"echo true > s.sh; chmod +x s.sh; command -v ./s.sh; echo $?", "1\n"},
		{"mkdir dir; command -v ./dir; echo $?", "1\n"},
		// The builtins this interpreter does not implement are not found.
		{"command -v kill; which jobs; type umask; echo $?", "1\n"},
		// A command with no file has no path.
		{"type -p ls; echo $?; type -P cd; echo $?", "0\n1\n"},
		{"f() { :; }; command -v f; which f; echo $?", "f\n1\n"},
	} {
		res := sh.Run(context.Background(), tc.script)
		if res.Stdout != tc.want {
			t.Errorf("%s: %q, stderr %q, want %q", tc.script, res.Stdout, res.Stderr, tc.want)
		}
	}
}
