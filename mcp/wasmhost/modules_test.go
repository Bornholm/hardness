package wasmhost_test

import (
	"context"
	"errors"
	"os"
	oscmd "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/mcp/wasmhost"
)

var (
	guestOnce sync.Once
	guestCode []byte
	guestErr  error

	modulesOnce   sync.Once
	modulesEngine *wasmhost.Engine
	modulesErr    error
)

// buildGuest builds testdata/guest for WASI.
func buildGuest(t *testing.T) []byte {
	t.Helper()
	guestOnce.Do(func() {
		out := filepath.Join(os.TempDir(), "hardness-wasmhost-guest.wasm")
		cmd := oscmd.Command("go", "build", "-o", out, "./testdata/guest")
		cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
		if text, err := cmd.CombinedOutput(); err != nil {
			guestErr = err
			t.Logf("%s", text)
			return
		}
		guestCode, guestErr = os.ReadFile(out)
		_ = os.Remove(out)
	})
	if guestErr != nil {
		t.Fatalf("building the guest: %v", guestErr)
	}
	return guestCode
}

// newModuleInstance starts an instance of an engine that has the guest as the
// module "guest".
func newModuleInstance(t *testing.T, config api.Config) *wasmhost.Instance {
	t.Helper()
	code := buildGuest(t)
	modulesOnce.Do(func() {
		module, err := os.ReadFile(testModule)
		if err != nil {
			modulesErr = err
			return
		}
		modulesEngine, modulesErr = wasmhost.NewEngine(context.Background(), module, wasmhost.EngineOptions{
			MemoryBytes:       64 << 20,
			ModuleMemoryBytes: 64 << 20,
			Modules:           []wasmhost.Module{{Name: "guest", Description: "test module", Code: code}},
		})
	})
	if modulesErr != nil {
		t.Fatalf("%v: run make build first", modulesErr)
	}
	in, err := modulesEngine.NewInstance(context.Background(), wasmhost.InstanceOptions{Config: config})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(context.Background()) })
	return in
}

func TestModulesSeeTheFilesOfTheShell(t *testing.T) {
	in := newModuleInstance(t, api.Config{})
	res := exec(t, in, `echo hello > input.txt && guest files && cat /tmp/sub/moved.txt`)
	want := "cwd /home/user\ninput hello\nlist dir moved.txt\nhost file true\nmade by a module\nappended\n"
	if res.Result.Stdout != want || res.Result.ExitCode != 0 {
		t.Fatalf("%+v", res.Result)
	}
	res = exec(t, in, `echo abc | guest upper | guest cat | tr B Y; export GREETING=hi; guest env "last arg"`)
	if res.Result.Stdout != "AYC\nhi 3 last arg\n" {
		t.Fatalf("%+v", res.Result)
	}
	// A large output through a pipeline of modules.
	res = exec(t, in, `guest flood | guest cat | guest cat | wc -l`)
	if strings.TrimSpace(res.Result.Stdout) != "20000" {
		t.Fatalf("%+v", res.Result)
	}
	res = exec(t, in, `guest exit 7; echo "code $?"; guest panic; echo "code $?"`)
	if !strings.Contains(res.Result.Stdout, "code 7\ncode 2\n") || !strings.Contains(res.Result.Stderr, "on purpose") {
		t.Fatalf("%+v", res.Result)
	}
	res = exec(t, in, `help | grep guest`)
	if !strings.Contains(res.Result.Stdout, "test module") {
		t.Fatalf("%+v", res.Result)
	}
}

func TestModulesStopAtTheDeadline(t *testing.T) {
	in := newModuleInstance(t, api.Config{TimeoutMs: 500})
	for _, script := range []string{"guest sleep", "guest spin"} {
		start := time.Now()
		res := exec(t, in, script+"; echo after")
		if !res.Result.TimedOut || time.Since(start) > 3*time.Second {
			t.Fatalf("%s: %+v after %s", script, res.Result, time.Since(start))
		}
		// The shell survives.
		if res := exec(t, in, "echo alive"); res.Result.Stdout != "alive\n" {
			t.Fatalf("%+v", res.Result)
		}
	}
}

func TestModuleFilesRunOnceExecutable(t *testing.T) {
	code := buildGuest(t)
	in := newModuleInstance(t, api.Config{})
	if err := writeBytes(in, "/home/user/tool.wasm", code); err != nil {
		t.Fatal(err)
	}
	res := exec(t, in, `./tool.wasm env; echo "code $?"`)
	if !strings.Contains(res.Result.Stdout, "code 126") || !strings.Contains(res.Result.Stderr, "chmod +x") {
		t.Fatalf("%+v", res.Result)
	}
	res = exec(t, in, `chmod +x tool.wasm && echo hi | ./tool.wasm upper && cd / && echo hi | /home/user/tool.wasm upper`)
	if res.Result.Stdout != "HI\nHI\n" {
		t.Fatalf("%+v", res.Result)
	}
	denied := newModuleInstance(t, api.Config{Deny: []string{"wasm"}})
	if err := writeBytes(denied, "/home/user/tool.wasm", code); err != nil {
		t.Fatal(err)
	}
	res = exec(t, denied, `chmod +x tool.wasm; ./tool.wasm env; echo "code $?"`)
	if !strings.Contains(res.Result.Stdout, "code 126") {
		t.Fatalf("%+v", res.Result)
	}
}

// writeBytes replaces the files of in with the file p, holding data.
func writeBytes(in *wasmhost.Instance, p string, data []byte) error {
	call := func(req api.Request) (api.Response, error) { return in.Do(context.Background(), req) }
	snapshot := &api.Snapshot{Dir: "/home/user", Entries: []api.SnapshotEntry{
		{Path: "/home", IsDir: true}, {Path: "/home/user", IsDir: true}, {Path: p, Size: int64(len(data))},
	}}
	res, err := api.Restore(call, snapshot, api.Contents{p: data})
	if err == nil && !res.OK {
		err = errors.New(res.Error)
	}
	return err
}

// The commands of hardness-tools.wasm, given under their names, share one
// compilation and run over the files of the shell.
func TestToolsRunUnderEachOfTheirNames(t *testing.T) {
	code, err := os.ReadFile("../../web/hardness-tools.wasm")
	if err != nil {
		t.Fatalf("%v: run make build first", err)
	}
	module, err := os.ReadFile(testModule)
	if err != nil {
		t.Fatal(err)
	}
	var modules []wasmhost.Module
	for _, name := range []string{"zip", "unzip", "file", "xxd"} {
		modules = append(modules, wasmhost.Module{Name: name, Code: code})
	}
	engine, err := wasmhost.NewEngine(context.Background(), module, wasmhost.EngineOptions{
		MemoryBytes:       64 << 20,
		ModuleMemoryBytes: 64 << 20,
		Modules:           modules,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close(context.Background()) })
	in, err := engine.NewInstance(context.Background(), wasmhost.InstanceOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(context.Background()) })
	// In a directory of its own, as a module run after cd once found the
	// files of the directory the session started in.
	res := exec(t, in, `mkdir -p w/site && cd w && echo hi > site/a && zip -qr s.zip site && rm -r site && unzip -q s.zip && cat site/a && file -b s.zip && printf hi | xxd -p`)
	if res.Result.Stdout != "hi\nZip archive data\n6869\n" || res.Result.ExitCode != 0 {
		t.Fatalf("%+v", res.Result)
	}
}
