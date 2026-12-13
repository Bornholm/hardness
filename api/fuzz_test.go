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
		`{"op":"restore_begin","snapshot":{"cwd":"/nowhere","entries":[{"path":"/a","size":1},{"path":"/a/b","is_dir":true,"mode":0}]}}`,
		`{"op":"restore_begin","snapshot":{"entries":[{"path":"/","size":-1},{"path":"../../x","mod_time":"never","size":99999}]}}`,
		`{"op":"restore_commit"}`,
		`{"op":"restore_write","path":"/a","offset":3}`,
		`{"op":"read_chunk","path":"/home","offset":-1,"length":99999999}`,
		`{"op":"changes","since":18446744073709551615}`,
		`{"op":"remove","path":"/","recursive":true}`,
		`{"op":"register_commands","commands":[{"name":"echo"},{"name":""}]}`,
		`{"v":1,"op":"snapshot"}`,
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
		after, contents, err := api.ReadSnapshot(caller(s))
		if err != nil {
			t.Fatalf("the session is unusable afterwards: %v", err)
		}
		// What a snapshot holds can be restored.
		if res := restore(s, after, contents); !res.OK {
			t.Fatalf("the snapshot of the session cannot be restored: %s", res.Error)
		}
	})
}
