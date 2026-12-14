package wasmhost_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/mcp/wasmhost"
)

func TestBaseComesWithEveryInstance(t *testing.T) {
	var archive bytes.Buffer
	zw := gzip.NewWriter(&archive)
	tw := tar.NewWriter(zw)
	data := "print('hi')\n"
	_ = tw.WriteHeader(&tar.Header{Name: "python3.15/os.py", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))})
	_, _ = tw.Write([]byte(data))
	_ = tw.Close()
	_ = zw.Close()
	module, err := os.ReadFile(testModule)
	if err != nil {
		t.Fatalf("%v: run make build first", err)
	}
	engine, err := wasmhost.NewEngine(context.Background(), module, wasmhost.EngineOptions{
		MemoryBytes: 64 << 20,
		Base:        []wasmhost.BaseArchive{{Path: "/usr/local/lib", Archive: archive.Bytes()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close(context.Background()) })
	in, err := engine.NewInstance(context.Background(), wasmhost.InstanceOptions{Config: api.Config{MaxFileBytes: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(context.Background()) })
	res := exec(t, in, "cat /usr/local/lib/python3.15/os.py; rm /usr/local/lib/python3.15/os.py; echo code $?; echo mine > f")
	if res.Result.Stdout != "print('hi')\ncode 1\n" {
		t.Fatalf("%+v", res.Result)
	}
	// A client cannot add to the base.
	if _, err := in.Do(context.Background(), api.Request{Op: "add_base", Path: "/x"}); err == nil {
		t.Error("add_base went through")
	}
	snapshot, err := in.Do(context.Background(), api.Request{Op: "snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range snapshot.Snapshot.Entries {
		if strings.HasPrefix(e.Path, "/usr") {
			t.Errorf("the snapshot holds %s", e.Path)
		}
	}
	// After a crash, the instance starts again with its base and its files.
	_, err = in.Do(context.Background(), api.Request{Op: "exec", Script: grow})
	var crash *wasmhost.CrashError
	if !errors.As(err, &crash) {
		t.Fatalf("no crash: %v", err)
	}
	if res := exec(t, in, "cat /usr/local/lib/python3.15/os.py f"); res.Result.Stdout != "print('hi')\nmine\n" {
		t.Errorf("after the crash: %+v", res.Result)
	}
}
