package wasmhost_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/hostcmd"
	"github.com/bornholm/hardness/mcp/wasmhost"
)

// testModule is the copy of the module that make build puts next to the
// server, which embeds it. Go caches a test result until a file the test
// opened changes, but only for files of the module of the test: a test that
// read web/hardness.wasm would keep its result after the module is rebuilt.
const testModule = "../cmd/hardness-mcp/hardness.wasm"

var (
	engineOnce sync.Once
	engine     *wasmhost.Engine
	engineErr  error
)

// newInstance starts an instance of the module built by make build, in an
// engine that gives each one 64 MiB.
func newInstance(t *testing.T, opts wasmhost.InstanceOptions) *wasmhost.Instance {
	t.Helper()
	engineOnce.Do(func() {
		module, err := os.ReadFile(testModule)
		if err != nil {
			engineErr = err
			return
		}
		engine, engineErr = wasmhost.NewEngine(context.Background(), module, wasmhost.EngineOptions{MemoryBytes: 64 << 20})
	})
	if engineErr != nil {
		t.Fatalf("%v: run make build first", engineErr)
	}
	in, err := engine.NewInstance(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(context.Background()) })
	return in
}

func exec(t *testing.T, in *wasmhost.Instance, script string) api.Response {
	t.Helper()
	res, err := in.Do(context.Background(), api.Request{Op: "exec", Script: script})
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	return res
}

func TestInstanceRunsScriptsAndKeepsItsState(t *testing.T) {
	in := newInstance(t, wasmhost.InstanceOptions{})
	exec(t, in, "mkdir d && cd d && x=kept && seq 1 3 > n")
	res := exec(t, in, `echo "$x $(pwd) $(wc -l < n)"`)
	if res.Result.Stdout != "kept /home/user/d 3\n" {
		t.Fatalf("%+v", res.Result)
	}
	// A request the session refuses is an answer, not an error.
	res, err := in.Do(context.Background(), api.Request{Op: "read_file", Path: "missing"})
	if err != nil || res.OK || !strings.Contains(res.Error, "does not exist") {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	for _, op := range []string{"configure", "set_policy"} {
		if _, err := in.Do(context.Background(), api.Request{Op: op, Config: &api.Config{}}); err == nil {
			t.Fatalf("%s went through Do", op)
		}
	}
}

func TestInstancesShareNothing(t *testing.T) {
	a, b := newInstance(t, wasmhost.InstanceOptions{}), newInstance(t, wasmhost.InstanceOptions{})
	exec(t, a, "echo secret > f; x=1")
	if res := exec(t, b, `cat f; echo "[$x]"`); res.Result.Stdout != "[]\n" || res.Result.ExitCode != 0 && !strings.Contains(res.Result.Stderr, "No such file") {
		t.Fatalf("%+v", res.Result)
	}
	// They run at the same time.
	var wg sync.WaitGroup
	for i, in := range []*wasmhost.Instance{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if res := exec(t, in, "seq 1 2000 | sort -rn | head -n 1"); res.Result.Stdout != "2000\n" {
					t.Errorf("instance %d: %+v", i, res.Result)
				}
			}
		}()
	}
	wg.Wait()
}

func TestInstanceAppliesItsConfig(t *testing.T) {
	in := newInstance(t, wasmhost.InstanceOptions{Config: api.Config{TimeoutMs: 300, Deny: []string{"rm"}, MaxCommands: 2}})
	if res := exec(t, in, "rm -rf /"); !strings.Contains(res.Result.Stderr, "rm: blocked by policy") {
		t.Errorf("%+v", res.Result)
	}
	if res := exec(t, in, "seq 1; seq 1; seq 1"); !strings.Contains(res.Result.Stderr, "more than 2 commands") {
		t.Errorf("%+v", res.Result)
	}
	start := time.Now()
	if res := exec(t, in, "while :; do :; done"); !res.Result.TimedOut || time.Since(start) > 3*time.Second {
		t.Errorf("%+v after %s", res.Result, time.Since(start))
	}
}

// grow takes more memory than an instance has, in variables that each fit
// their own limit.
const grow = `x=aaaaaaaa; while [ ${#x} -lt 4000000 ]; do x="$x$x"; done; i=0; while [ $i -lt 200 ]; do declare "v$i=$x$i"; i=$((i+1)); done`

func TestInstanceOutOfMemoryStartsAgainWithItsFiles(t *testing.T) {
	in := newInstance(t, wasmhost.InstanceOptions{})
	other := newInstance(t, wasmhost.InstanceOptions{})
	exec(t, other, "echo untouched > f; y=still")
	exec(t, in, "mkdir -p a/b && cd a && printf 'kept\\n' > b/f && chmod 600 b/f && x=lost")

	_, err := in.Do(context.Background(), api.Request{Op: "exec", Script: "echo gone > g; " + grow})
	var crash *wasmhost.CrashError
	if !errors.As(err, &crash) || !crash.FilesKept || crash.Restart != nil || !strings.Contains(crash.Reason, "out of memory") {
		t.Fatalf("err=%v", err)
	}
	res := exec(t, in, `pwd; cat b/f; ls -l b/f | cut -c1-10; ls; echo "[$x]"`)
	if res.Result.Stdout != "/home/user/a\nkept\n-rw-------\nb/\n[]\n" {
		t.Fatalf("after the crash: %+v", res.Result)
	}
	// It crashes and comes back as many times as it takes.
	if _, err := in.Do(context.Background(), api.Request{Op: "exec", Script: grow}); !errors.As(err, &crash) {
		t.Fatalf("second crash: %v", err)
	}
	if res := exec(t, in, "cat b/f"); res.Result.Stdout != "kept\n" {
		t.Fatalf("after the second crash: %+v", res.Result)
	}
	if res := exec(t, other, `cat f; echo $y`); res.Result.Stdout != "untouched\nstill\n" {
		t.Fatalf("the other instance: %+v", res.Result)
	}
}

func TestInstanceWithoutACopyStartsAgainEmpty(t *testing.T) {
	in := newInstance(t, wasmhost.InstanceOptions{ForgetFiles: true})
	exec(t, in, "echo x > f")
	_, err := in.Do(context.Background(), api.Request{Op: "exec", Script: grow})
	var crash *wasmhost.CrashError
	if !errors.As(err, &crash) || crash.FilesKept {
		t.Fatalf("err=%v", err)
	}
	if res := exec(t, in, "ls; pwd"); res.Result.Stdout != "/home/user\n" {
		t.Fatalf("%+v", res.Result)
	}
}

func TestInstanceRunsHostCommands(t *testing.T) {
	in := newInstance(t, wasmhost.InstanceOptions{
		Config: api.Config{TimeoutMs: 500},
		Commands: []wasmhost.Command{
			{Info: hostcmd.Info{Name: "upper", Description: "upper case", Stdin: true}, Run: func(ctx context.Context, call hostcmd.Call) hostcmd.Result {
				return hostcmd.Result{Stdout: []byte(strings.ToUpper(string(call.Stdin)) + strings.Join(call.Args, ","))}
			}},
			{Info: hostcmd.Info{Name: "boom"}, Run: func(ctx context.Context, call hostcmd.Call) hostcmd.Result { panic("bug") }},
			{Info: hostcmd.Info{Name: "stuck"}, Run: func(ctx context.Context, call hostcmd.Call) hostcmd.Result {
				<-ctx.Done()
				return hostcmd.Result{}
			}},
		},
	})
	if res := exec(t, in, "echo abc | upper x y"); res.Result.Stdout != "ABC\nx,y" {
		t.Errorf("%+v", res.Result)
	}
	if res := exec(t, in, "boom; echo after"); !strings.Contains(res.Result.Stderr, "the command panicked: bug") || res.Result.Stdout != "after\n" {
		t.Errorf("%+v", res.Result)
	}
	// A command that does not come back holds the script past its timeout:
	// the instance is closed under it, and starts again.
	exec(t, in, "echo kept > f")
	start := time.Now()
	_, err := in.Do(context.Background(), api.Request{Op: "exec", Script: "stuck"})
	var crash *wasmhost.CrashError
	if !errors.As(err, &crash) || !strings.Contains(crash.Reason, "deadline") {
		t.Fatalf("err=%v after %s", err, time.Since(start))
	}
	if res := exec(t, in, "cat f"); res.Result.Stdout != "kept\n" {
		t.Errorf("after the deadline: %+v", res.Result)
	}
}

func TestClosedInstanceRefusesRequests(t *testing.T) {
	in := newInstance(t, wasmhost.InstanceOptions{})
	_ = in.Close(context.Background())
	if _, err := in.Do(context.Background(), api.Request{Op: "exec", Script: "echo"}); err == nil {
		t.Fatal("a closed instance answered")
	}
}

func TestCacheDirMustBePrivate(t *testing.T) {
	module, err := os.ReadFile(testModule)
	if err != nil {
		t.Skip(err)
	}
	ctx := context.Background()
	shared := t.TempDir() + "/shared"
	if err := os.Mkdir(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o777); err != nil { // past the umask
		t.Fatal(err)
	}
	if _, err := wasmhost.NewEngine(ctx, module, wasmhost.EngineOptions{CacheDir: shared + "/cache"}); err == nil || !strings.Contains(err.Error(), "other users") {
		t.Fatalf("a cache under a directory others write to: %v", err)
	}

	// A private cache is filled at the first start and used at the next.
	private := t.TempDir() + "/cache"
	for i := range 2 {
		start := time.Now()
		e, err := wasmhost.NewEngine(ctx, module, wasmhost.EngineOptions{CacheDir: private})
		if err != nil {
			t.Fatal(err)
		}
		in, err := e.NewInstance(ctx, wasmhost.InstanceOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if res := exec(t, in, "echo ok"); res.Result.Stdout != "ok\n" {
			t.Fatalf("start %d: %+v", i, res.Result)
		}
		_ = e.Close(ctx)
		t.Logf("start %d took %s", i, time.Since(start).Round(time.Millisecond))
	}
	if info, err := os.Stat(private); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("cache directory: %v %v", info.Mode(), err)
	}
}

// The copy of the files reaches the quota of the session without taking the
// memory of the module: a session near its quota still gets its files back
// after a crash.
func TestFilesNearTheQuotaSurviveACrash(t *testing.T) {
	if testing.Short() {
		t.Skip("writes and restores 48 MiB")
	}
	module, err := os.ReadFile(testModule)
	if err != nil {
		t.Skip(err)
	}
	ctx := context.Background()
	e, err := wasmhost.NewEngine(ctx, module, wasmhost.EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close(ctx) }()
	in, err := e.NewInstance(ctx, wasmhost.InstanceOptions{Config: api.Config{TimeoutMs: 60_000}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	const files = 48
	res := exec(t, in, `seq 1 160000 | head -c 1048576 > b0; i=1; while [ $i -lt 48 ]; do cp b0 b$i; i=$((i+1)); done; ls | wc -l`)
	if res.Result.Stdout != fmt.Sprintf("%d\n", files) {
		t.Fatalf("writing: %+v", res.Result)
	}
	t.Logf("written and copied in %s", time.Since(start).Round(time.Millisecond))
	const look = `ls | wc -l; cat b0 b47 | wc -c; tail -n 1 b0; tail -n 1 b47; ls -l b23`
	before := exec(t, in, look).Result.Stdout

	start = time.Now()
	_, err = in.Do(ctx, api.Request{Op: "exec", Script: grow})
	var crash *wasmhost.CrashError
	if !errors.As(err, &crash) || !crash.FilesKept || crash.Restart != nil {
		t.Fatalf("the crash: %v", err)
	}
	t.Logf("crashed and restored in %s", time.Since(start).Round(time.Millisecond))
	if after := exec(t, in, look).Result.Stdout; after != before {
		t.Fatalf("after the restore: %q, want %q", after, before)
	}
}
