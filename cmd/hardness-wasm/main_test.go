package main

import (
	"encoding/json"
	"testing"

	"github.com/bornholm/hardness/api"
)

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
		"unknown pointer":   answer(ptr+1, uint32(len(request))),
		"size too large":    answer(ptr, uint32(len(request))+1),
		"size of 4 GiB":     answer(ptr, ^uint32(0)),
		"freed then called": func() []byte { p := hardnessAlloc(8); hardnessFree(p); return answer(p, 8) }(),
	} {
		if res := decode(t, out); res.OK || res.Error == "" || res.Version != api.ProtocolVersion {
			t.Errorf("%s: %s", name, out)
		}
	}
	if res := decode(t, answer(ptr, uint32(len(request)))); !res.OK || res.Result.Stdout != "ok\n" {
		t.Errorf("the session does not answer afterwards: %+v", res)
	}
	// An empty request is a request the session refuses, in its own words.
	if res := decode(t, answer(hardnessAlloc(0), 0)); res.OK || res.Error == "" {
		t.Errorf("empty request: %+v", res)
	}
}
