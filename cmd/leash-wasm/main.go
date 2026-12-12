// Command leash-wasm is the WebAssembly build of the shell. It is a reactor
// module: the host instantiates it, calls _initialize once, then calls the
// exported functions below. See web/leash.js for a host.
//
// Build it with:
//
//	tinygo build -target=wasip1 -buildmode=c-shared -no-debug -o web/leash.wasm ./cmd/leash-wasm
package main

import (
	"unsafe"

	"github.com/bornholm/leash2/api"
)

var (
	session *api.Session
	// buffers pins the memory handed to the host until it frees it.
	buffers = map[uint32][]byte{}
	// response pins the last response until the next call.
	response []byte
)

// leashAlloc reserves size bytes the host can write a request into.
//
//go:wasmexport leash_alloc
func leashAlloc(size uint32) uint32 {
	if size == 0 {
		size = 1
	}
	buf := make([]byte, size)
	ptr := uint32(uintptr(unsafe.Pointer(&buf[0])))
	buffers[ptr] = buf
	return ptr
}

// leashFree releases a buffer returned by leashAlloc.
//
//go:wasmexport leash_free
func leashFree(ptr uint32) {
	delete(buffers, ptr)
}

// leashCall runs the JSON request stored at ptr and returns the location of
// the JSON response as (pointer << 32) | length. The response stays valid
// until the next call.
//
//go:wasmexport leash_call
func leashCall(ptr, size uint32) uint64 {
	if session == nil {
		s, err := api.NewSession(api.Options{Host: host})
		if err != nil {
			response = []byte(`{"ok":false,"error":"could not create the session"}`)
			return locate(response)
		}
		session = s
	}
	response = session.HandleJSON(buffers[ptr][:size])
	return locate(response)
}

func locate(b []byte) uint64 {
	return uint64(uintptr(unsafe.Pointer(&b[0])))<<32 | uint64(len(b))
}

func main() {}
