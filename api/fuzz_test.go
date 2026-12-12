package api_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/shell"
)

// FuzzHandleJSON sends arbitrary bytes as a request: the session answers each
// with a response of its protocol version, in bounded time, and stays usable.
func FuzzHandleJSON(f *testing.F) {
	for _, seed := range []string{
		`{"op":"exec","script":"echo a | tr a b > f; cat f"}`,
		`{"op":"write_file","path":"a/../b","content":"x"}`,
		`{"op":"read_bytes","path":"/home/user"}`,
		`{"op":"restore","snapshot":{"cwd":"/nowhere","entries":[{"path":"/a","data":"eA=="},{"path":"/a/b","is_dir":true,"mode":0}]}}`,
		`{"op":"restore","snapshot":{"entries":[{"path":"/","data":"eA=="},{"path":"../../x","mod_time":"never"}]}}`,
		`{"op":"changes","since":18446744073709551615}`,
		`{"op":"remove","path":"/","recursive":true}`,
		`{"op":"register_commands","commands":[{"name":"echo"},{"name":""}]}`,
		`{"v":2,"op":"snapshot"}`,
		`{"op":"mkdir","path":""}`,
		`[]`, `null`, `{"op":1}`, ``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := api.NewSession(api.Options{
			MaxBytes: 4096,
			Timeout:  200 * time.Millisecond,
			Shell:    shell.Options{MaxValueBytes: 4096, MaxWords: 200, MaxDepth: 20, MaxOutput: 4096},
		})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		out := s.HandleJSON(data)
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("the request took %s", took)
		}
		var res api.Response
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatalf("the response is not JSON: %v: %s", err, out)
		}
		if res.Version != api.ProtocolVersion || res.OK == (res.Error != "") {
			t.Fatalf("malformed response: %s", out)
		}
		after := call(t, s, api.Request{Op: "snapshot"})
		if !after.OK {
			t.Fatalf("the session is unusable afterwards: %s", after.Error)
		}
		// What a snapshot holds can be restored.
		if res := call(t, s, api.Request{Op: "restore", Snapshot: after.Snapshot}); !res.OK {
			t.Fatalf("the snapshot of the session cannot be restored: %s", res.Error)
		}
	})
}
