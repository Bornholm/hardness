package main

import (
	"encoding/json"
	"testing"

	"github.com/bornholm/hardness/api"
)

func first(out, _ []byte) []byte { return out }

// The content of a restore_write request travels in a buffer of its own, and
// the one of a read_chunk response comes back through hardnessPayload.
func TestPayloadsTravelOutsideTheJSON(t *testing.T) {
	session = nil
	defer func() { session = nil }()
	send := func(request string, content []byte) api.Response {
		t.Helper()
		ptr := hardnessAlloc(uint32(len(request)))
		defer hardnessFree(ptr)
		copy(buffers[ptr], request)
		var pptr uint32
		if len(content) > 0 {
			pptr = hardnessAlloc(uint32(len(content)))
			defer hardnessFree(pptr)
			copy(buffers[pptr], content)
		}
		response, payload = answer(ptr, uint32(len(request)), pptr, uint32(len(content)))
		return decode(t, response)
	}
	for _, step := range []struct {
		request string
		content string
	}{
		{`{"op":"restore_begin","snapshot":{"entries":[{"path":"/f","size":5}]}}`, ""},
		{`{"op":"restore_write","path":"/f"}`, "hello"},
		{`{"op":"restore_commit"}`, ""},
	} {
		if res := send(step.request, []byte(step.content)); !res.OK {
			t.Fatalf("%s: %s", step.request, res.Error)
		}
	}
	if res := send(`{"op":"read_chunk","path":"/f","offset":1}`, nil); !res.OK || string(payload) != "ello" || hardnessPayload() == 0 {
		t.Fatalf("read_chunk: %+v %q", res, payload)
	}
	if send(`{"op":"stat","path":"/f"}`, nil); hardnessPayload() != 0 {
		t.Fatal("a response without payload gives one")
	}
}

func decode(t *testing.T, out []byte) api.Response {
	t.Helper()
	var res api.Response
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return res
}

// A host that passes a wrong pointer or size gets an error, not a trap that
// would leave the module unusable.
func TestAnswerRefusesWhatIsNotARequestBuffer(t *testing.T) {
	request := []byte(`{"op":"exec","script":"echo ok"}`)
	ptr := hardnessAlloc(uint32(len(request)))
	copy(buffers[ptr], request)

	for name, out := range map[string][]byte{
		"unknown pointer":   first(answer(ptr+1, uint32(len(request)), 0, 0)),
		"size too large":    first(answer(ptr, uint32(len(request))+1, 0, 0)),
		"size of 4 GiB":     first(answer(ptr, ^uint32(0), 0, 0)),
		"freed then called": func() []byte { p := hardnessAlloc(8); hardnessFree(p); return first(answer(p, 8, 0, 0)) }(),
		"unknown payload":   first(answer(ptr, uint32(len(request)), ptr+1, 1)),
		"payload too large": first(answer(ptr, uint32(len(request)), ptr, uint32(len(request))+1)),
	} {
		if res := decode(t, out); res.OK || res.Error == "" || res.Version != api.ProtocolVersion {
			t.Errorf("%s: %s", name, out)
		}
	}
	if res := decode(t, first(answer(ptr, uint32(len(request)), 0, 0))); !res.OK || res.Result.Stdout != "ok\n" {
		t.Errorf("the session does not answer afterwards: %+v", res)
	}
	// An empty request is a request the session refuses, in its own words.
	if res := decode(t, first(answer(hardnessAlloc(0), 0, 0, 0))); res.OK || res.Error == "" {
		t.Errorf("empty request: %+v", res)
	}
}

// The first request may configure the session; later ones cannot.
func TestConfigureIsTheFirstRequestOrNone(t *testing.T) {
	call := func(request string) api.Response {
		t.Helper()
		ptr := hardnessAlloc(uint32(len(request)))
		defer hardnessFree(ptr)
		copy(buffers[ptr], request)
		return decode(t, first(answer(ptr, uint32(len(request)), 0, 0)))
	}
	session = nil
	defer func() { session = nil }()
	if res := call(`{"v":3,"op":"configure","config":{"deny":["ls"]}}`); !res.OK || res.Dir == "" {
		t.Fatalf("configure: %+v", res)
	}
	if res := call(`{"op":"exec","script":"ls; echo ok"}`); res.Result.Stdout != "ok\n" || !res.Result.Commands[0].Blocked {
		t.Fatalf("the policy does not apply: %+v", res.Result)
	}
	if res := call(`{"op":"configure","config":{}}`); res.OK {
		t.Fatalf("configured twice")
	}

	// A configure of another protocol version creates nothing with it.
	session = nil
	if res := call(`{"v":99,"op":"configure","config":{"deny":["ls"]}}`); res.OK || session != nil {
		t.Fatalf("configured by another version: %+v, session created: %v", res, session != nil)
	}
	if res := call(`{"op":"configure","config":{"deny":["ls"]}}`); !res.OK {
		t.Fatalf("configure after a refused one: %+v", res)
	}
}
