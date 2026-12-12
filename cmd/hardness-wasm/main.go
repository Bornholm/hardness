// Command hardness-wasm is the WebAssembly build of the shell. It is a reactor
// module: the host instantiates it, calls _initialize once, then calls the
// exported functions below. See web/hardness.js for a host.
//
// Build it with make build: the stack size and the memory cap it passes to
// TinyGo are part of what bounds a script.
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
	// response pins the last response until the next call.
	response []byte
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
//go:wasmexport hardness_call
func hardnessCall(ptr, size uint32) uint64 {
	response = answer(ptr, size)
	return locate(response)
}

func answer(ptr, size uint32) []byte {
	buf, ok := buffers[ptr]
	switch {
	case !ok:
		return failure("the request is not in a buffer of hardness_alloc")
	case uint64(size) > uint64(len(buf)):
		return failure("the request is longer than its buffer")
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
			return failure(fmt.Sprintf("unsupported protocol version %d: this module speaks version %d", first.Version, api.ProtocolVersion))
		}
		opts := api.Options{}
		if configure && first.Config != nil {
			opts = first.Config.Options()
		}
		opts.Host = host
		s, err := api.NewSession(opts)
		if err != nil {
			return failure("could not create the session: " + err.Error())
		}
		session = s
		if configure {
			out, _ := json.Marshal(api.Response{Version: api.ProtocolVersion, OK: true, Dir: s.Shell().Dir()})
			return out
		}
	}
	return session.HandleJSON(buf[:size])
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
