package api_test

import (
	"encoding/json"
	"testing"

	"github.com/bornholm/leash2/api"
)

func call(t *testing.T, s *api.Session, req api.Request) api.Response {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var res api.Response
	if err := json.Unmarshal(s.HandleJSON(data), &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func newSession(t *testing.T) *api.Session {
	t.Helper()
	s, err := api.NewSession(api.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSnapshotAndRestore(t *testing.T) {
	first := newSession(t)
	call(t, first, api.Request{Op: "write_file", Path: "notes/a.txt", Content: "alpha\n"})
	call(t, first, api.Request{Op: "exec", Script: `mkdir -p work/empty && cd work && printf '\x00\xff' > bin`})

	snap := call(t, first, api.Request{Op: "snapshot"})
	if !snap.OK || snap.Snapshot == nil {
		t.Fatalf("snapshot failed: %+v", snap)
	}

	second := newSession(t)
	if res := call(t, second, api.Request{Op: "restore", Snapshot: snap.Snapshot}); !res.OK {
		t.Fatalf("restore failed: %s", res.Error)
	}
	res := call(t, second, api.Request{Op: "exec", Script: `pwd; cat ../notes/a.txt; wc -c < bin; ls -a ..`})
	if want := "/home/user/work\nalpha\n2\nnotes/\nwork/\n"; res.Result.Stdout != want {
		t.Fatalf("stdout=%q stderr=%q, want %q", res.Result.Stdout, res.Result.Stderr, want)
	}
	if res := call(t, second, api.Request{Op: "stat", Path: "/home/user/work/empty"}); !res.OK || !res.Entry.IsDir {
		t.Fatalf("empty directory not restored: %+v", res)
	}
}

func TestGenerationTracksChanges(t *testing.T) {
	s := newSession(t)
	start := call(t, s, api.Request{Op: "exec", Script: `echo hello; ls; pwd`}).Generation
	if again := call(t, s, api.Request{Op: "read_file", Path: "/nope"}).Generation; again != start {
		t.Fatalf("a failed read changed the generation: %d -> %d", start, again)
	}
	if again := call(t, s, api.Request{Op: "exec", Script: `cd /tmp; X=1; echo $X`}).Generation; again != start {
		t.Fatalf("a script without writes changed the generation: %d -> %d", start, again)
	}
	steps := []api.Request{
		{Op: "exec", Script: `echo x > f`},
		{Op: "exec", Script: `echo y >> f`},
		{Op: "exec", Script: `mv f g`},
		{Op: "mkdir", Path: "d"},
		{Op: "remove", Path: "d"},
		{Op: "write_file", Path: "g", Content: "z"},
	}
	last := start
	for _, req := range steps {
		got := call(t, s, req).Generation
		if got <= last {
			t.Fatalf("%+v did not advance the generation (%d -> %d)", req, last, got)
		}
		last = got
	}
}

func TestReadBytes(t *testing.T) {
	s := newSession(t)
	call(t, s, api.Request{Op: "exec", Script: `printf '\x00\xffab' > bin; touch empty`})
	if res := call(t, s, api.Request{Op: "read_file", Path: "bin"}); res.OK {
		t.Fatalf("read_file accepted a binary file")
	}
	res := call(t, s, api.Request{Op: "read_bytes", Path: "bin"})
	if !res.OK || res.Data == nil || string(*res.Data) != "\x00\xffab" {
		t.Fatalf("read_bytes: %+v", res)
	}
	if res := call(t, s, api.Request{Op: "read_bytes", Path: "empty"}); !res.OK || res.Data == nil || len(*res.Data) != 0 {
		t.Fatalf("read_bytes of an empty file: %+v", res)
	}
}
