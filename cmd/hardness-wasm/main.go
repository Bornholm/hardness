// Command hardness-wasm is the WebAssembly build of the shell. It is a reactor
// module: the host instantiates it, calls _initialize once, then calls the
// exported functions below. See web/hardness.js for a host.
//
// Build it with make build: the memory cap it writes into the module, and
// the limits of limits_wasip1.go, are part of what bounds a script.
package main

import (
	"encoding/json"
	"fmt"
	"unsafe"

	"github.com/bornholm/hardness/api"
)

var (
	session *api.Session
	// buffers pins the memory handed to the host until it frees it.
	buffers = map[uint32][]byte{}
	// response pins the last response until the next call, payload its
	// payload.
	response []byte
	payload  []byte
)

// hardnessAlloc reserves size bytes the host can write a request into.
//
//go:wasmexport hardness_alloc
func hardnessAlloc(size uint32) uint32 {
	if size == 0 {
		size = 1
	}
	buf := make([]byte, size)
	ptr := uint32(uintptr(unsafe.Pointer(&buf[0])))
	buffers[ptr] = buf
	return ptr
}

// hardnessFree releases a buffer returned by hardnessAlloc.
//
//go:wasmexport hardness_free
func hardnessFree(ptr uint32) {
	delete(buffers, ptr)
}

// hardnessVersion returns api.ProtocolVersion, so that a host can refuse a
// module it was not written for before sending it anything.
//
//go:wasmexport hardness_version
func hardnessVersion() uint32 { return api.ProtocolVersion }

// hardnessCall runs the JSON request stored in the size first bytes of the
// buffer at ptr, which hardnessAlloc returned, and returns the location of the
// JSON response as (pointer << 32) | length. The response stays valid until
// the next call.
//
// The content a restore_write request writes is in the payloadSize first
// bytes of the buffer at payloadPtr, another buffer of hardnessAlloc; both are
// 0 for the other requests. Content in JSON would take several times its size
// in the memory of the module.
//
//go:wasmexport hardness_call
func hardnessCall(ptr, size, payloadPtr, payloadSize uint32) uint64 {
	response, payload = answer(ptr, size, payloadPtr, payloadSize)
	return locate(response)
}

// hardnessPayload returns the location of the content the last response
// carries besides its JSON, such as the one of a read_chunk request, as
// (pointer << 32) | length, or 0 when there is none. It stays valid until
// the next call.
//
//go:wasmexport hardness_payload
func hardnessPayload() uint64 {
	if len(payload) == 0 {
		return 0
	}
	return locate(payload)
}

func answer(ptr, size, payloadPtr, payloadSize uint32) ([]byte, []byte) {
	buf, ok := buffers[ptr]
	switch {
	case !ok:
		return failure("the request is not in a buffer of hardness_alloc"), nil
	case uint64(size) > uint64(len(buf)):
		return failure("the request is longer than its buffer"), nil
	}
	var in []byte
	if payloadSize > 0 {
		pbuf, ok := buffers[payloadPtr]
		switch {
		case !ok:
			return failure("the payload is not in a buffer of hardness_alloc"), nil
		case uint64(payloadSize) > uint64(len(pbuf)):
			return failure("the payload is longer than its buffer"), nil
		}
		in = pbuf[:payloadSize]
	}
	if session == nil {
		// The first request may configure the session, which then exists
		// with these limits until the module is dropped.
		var first struct {
			Op      string      `json:"op"`
			Version int         `json:"v"`
			Config  *api.Config `json:"config"`
		}
		configure := json.Unmarshal(buf[:size], &first) == nil && first.Op == "configure"
		if configure && first.Version != 0 && first.Version != api.ProtocolVersion {
			// Creating the session here would leave it with the default
			// limits for a host that asked for others.
			return failure(fmt.Sprintf("unsupported protocol version %d: this module speaks version %d", first.Version, api.ProtocolVersion)), nil
		}
		opts := api.Options{}
		if configure && first.Config != nil {
			opts = first.Config.Options()
		}
		opts.Host = host
		opts.Modules = modules
		opts.Output = output
		s, err := api.NewSession(opts)
		if err != nil {
			return failure("could not create the session: " + err.Error()), nil
		}
		session = s
		if configure {
			out, _ := json.Marshal(api.Response{Version: api.ProtocolVersion, OK: true, Dir: s.Shell().Dir()})
			return out, nil
		}
	}
	return session.HandleJSONWithPayload(buf[:size], in)
}

// failure is the response to a request that did not reach the session.
func failure(message string) []byte {
	out, _ := json.Marshal(api.Response{Version: api.ProtocolVersion, Error: message})
	return out
}

func locate(b []byte) uint64 {
	return uint64(uintptr(unsafe.Pointer(&b[0])))<<32 | uint64(len(b))
}

func main() {}
