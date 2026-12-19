package wasmhost_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/mcp/wasmhost"
)

// dylinkData holds the module and the libraries of scripts/dylink/test.
const dylinkData = "../../testdata/dylink"

var (
	dylinkOnce   sync.Once
	dylinkEngine *wasmhost.Engine
	dylinkErr    error
)

// newDylinkInstance starts an instance that has the module of the tests of
// dynamic linking as "dltest", and its libraries in /usr/local/lib.
func newDylinkInstance(t *testing.T) *wasmhost.Instance {
	t.Helper()
	dylinkOnce.Do(func() { dylinkEngine, dylinkErr = newDylinkEngine() })
	if dylinkErr != nil {
		t.Fatal(dylinkErr)
	}
	in, err := dylinkEngine.NewInstance(context.Background(), wasmhost.InstanceOptions{Config: api.Config{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(context.Background()) })
	return in
}

func newDylinkEngine() (*wasmhost.Engine, error) {
	module, err := os.ReadFile(testModule)
	if err != nil {
		return nil, fmt.Errorf("%w: run make build first", err)
	}
	main, err := os.ReadFile(filepath.Join(dylinkData, "main.wasm"))
	if err != nil {
		return nil, err
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	add := func(name string, data []byte) {
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))})
		_, _ = tw.Write(data)
	}
	libs, _ := filepath.Glob(filepath.Join(dylinkData, "*.so"))
	if len(libs) == 0 {
		return nil, errors.New("no libraries in " + dylinkData)
	}
	for _, lib := range libs {
		data, err := os.ReadFile(lib)
		if err != nil {
			return nil, err
		}
		add(filepath.Base(lib), data)
	}
	add("notlib.so", []byte("not a library\n"))
	// _initialize is a global, not a constructor.
	add("globalinit.so", []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x00, 0x0f, 0x08, 'd', 'y', 'l', 'i', 'n', 'k', '.', '0', 0x01, 0x04, 0x00, 0x00, 0x00, 0x00, 0x06, 0x06, 0x01, 0x7f, 0x00, 0x41, 0x00, 0x0b, 0x07, 0x0f, 0x01, 0x0b, '_', 'i', 'n', 'i', 't', 'i', 'a', 'l', 'i', 'z', 'e', 0x03, 0x00})
	// A name of the libraries it needs runs past its subsection.
	add("badneeded.so", []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x00, 0x13, 0x08, 'd', 'y', 'l', 'i', 'n', 'k', '.', '0', 0x02, 0x02, 0x01, 0x05, 0x01, 0x04, 0x00, 0x00, 0x00, 0x00})
	_ = tw.Close()
	return wasmhost.NewEngine(context.Background(), module, wasmhost.EngineOptions{
		MemoryBytes:       64 << 20,
		ModuleMemoryBytes: 64 << 20,
		Modules:           []wasmhost.Module{{Name: "dltest", Code: main}},
		Base:              []wasmhost.BaseArchive{{Path: "/usr/local/lib", Archive: archive.Bytes()}},
	})
}

func TestModulesLoadLibraries(t *testing.T) {
	in := newDylinkInstance(t)
	want := "hello hardness, counter 1, hook 10, started 1\n" +
		"hello again, counter 2, hook 20, started 1\n" +
		"greeting hello, same handle 1\n" +
		"dlsym: absent: undefined symbol absent\n"
	// Twice: the second run finds the libraries compiled.
	for range 2 {
		res := exec(t, in, "dltest greet")
		if res.Result.Stdout != want || res.Result.ExitCode != 0 {
			t.Fatalf("%+v", res.Result)
		}
	}
}

func TestExceptionsCrossLibraries(t *testing.T) {
	in := newDylinkInstance(t)
	res := exec(t, in, "dltest throw")
	if res.Result.Stdout != "caught -1, not thrown 0\n" || res.Result.ExitCode != 0 {
		t.Fatalf("%+v", res.Result)
	}
	// An exception that nothing catches ends the module, not the shell.
	res = exec(t, in, `dltest uncaught; echo "code $?"`)
	if strings.Contains(res.Result.Stdout, "not reached") || !strings.Contains(res.Result.Stdout, "code ") ||
		strings.Contains(res.Result.Stdout, "code 0") {
		t.Fatalf("%+v", res.Result)
	}
}

func TestLibrariesThatNeedEachOther(t *testing.T) {
	in := newDylinkInstance(t)
	res := exec(t, in, "dltest cycle")
	if res.Result.Stdout != "ping 22, pong loaded 1\n" || res.Result.ExitCode != 0 {
		t.Fatalf("%+v", res.Result)
	}
}

func TestConstructorsThatLoadLibraries(t *testing.T) {
	in := newDylinkInstance(t)
	res := exec(t, in, "dltest nest")
	if res.Result.Stdout != "nest 42, own handle 1\n" || res.Result.ExitCode != 0 {
		t.Fatalf("%+v", res.Result)
	}
}

func TestConstructorsThatFailEndTheModule(t *testing.T) {
	in := newDylinkInstance(t)
	res := exec(t, in, `dltest /usr/local/lib/libctorfail.so; echo "code $?"`)
	if strings.Contains(res.Result.Stdout, "dlopen:") || strings.Contains(res.Result.Stdout, "code 0") ||
		!strings.Contains(res.Result.Stdout, "code ") {
		t.Fatalf("%+v", res.Result)
	}
	if res := exec(t, in, "dltest greet"); res.Result.ExitCode != 0 {
		t.Fatalf("after: %+v", res.Result)
	}
}

func TestLoadsAreBounded(t *testing.T) {
	in := newDylinkInstance(t)
	res := exec(t, in, "dltest loads")
	if res.Result.Stdout != "failed 4096, then /usr/local/lib/libbase.so: the module has tried to load too many libraries\n" {
		t.Fatalf("%+v", res.Result)
	}
	// The bound is per run.
	if res := exec(t, in, "dltest greet"); res.Result.ExitCode != 0 {
		t.Fatalf("after: %+v", res.Result)
	}
}

func TestReservedNamesThatAreNotFunctions(t *testing.T) {
	in := newDylinkInstance(t)
	res := exec(t, in, `dltest /usr/local/lib/globalinit.so; echo "code $?"`)
	if res.Result.Stdout != "code 0\n" {
		t.Fatalf("%+v", res.Result)
	}
}

func TestLibrariesThatFailToLoad(t *testing.T) {
	in := newDylinkInstance(t)
	for script, want := range map[string]string{
		"dltest /usr/local/lib/libundefined.so": "dlopen: /usr/local/lib/libundefined.so: undefined symbol nowhere\n",
		"dltest /usr/local/lib/notlib.so":       "dlopen: /usr/local/lib/notlib.so: not a WebAssembly module\n",
		"dltest /usr/local/lib/badneeded.so":    "dlopen: /usr/local/lib/badneeded.so: the library is truncated\n",
		"dltest /nowhere.so":                    "dlopen: /nowhere.so: No such file or directory\n",
	} {
		res := exec(t, in, script)
		if res.Result.Stdout != want || res.Result.ExitCode != 1 {
			t.Fatalf("%s: %+v", script, res.Result)
		}
	}
	// The libraries that loaded before still work.
	if res := exec(t, in, "dltest greet"); res.Result.ExitCode != 0 {
		t.Fatalf("%+v", res.Result)
	}
}
