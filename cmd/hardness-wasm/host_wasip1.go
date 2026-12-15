//go:build wasip1

package main

import (
	"context"
	"encoding/json"
	"unsafe"

	"github.com/bornholm/hardness/hostcmd"
)

// hostCall hands the JSON of a hostcmd.Call to the host, which runs the
// command before returning. It returns the size of the JSON result, which
// hostRead then copies into the module.
//
//go:wasmimport hardness host_call
func hostCall(ptr unsafe.Pointer, size uint32) uint32

//go:wasmimport hardness host_read
func hostRead(ptr unsafe.Pointer)

// hostOutput hands the host what a script prints while it runs, for an exec
// request that asks for it: stream is 1 for the standard output, 2 for the
// standard error.
//
//go:wasmimport hardness output
func hostOutput(stream uint32, ptr unsafe.Pointer, size uint32)

func output(stream int, p []byte) {
	if len(p) == 0 {
		return
	}
	hostOutput(uint32(stream), unsafe.Pointer(&p[0]), uint32(len(p)))
}

func host(ctx context.Context, call hostcmd.Call) hostcmd.Result {
	request, err := json.Marshal(call)
	if err != nil {
		return hostcmd.Result{Error: "could not encode the call: " + err.Error()}
	}
	size := hostCall(unsafe.Pointer(&request[0]), uint32(len(request)))
	if size == 0 {
		return hostcmd.Result{Error: "the host returned nothing"}
	}
	answer := make([]byte, size)
	hostRead(unsafe.Pointer(&answer[0]))
	var result hostcmd.Result
	if err := json.Unmarshal(answer, &result); err != nil {
		return hostcmd.Result{Error: "could not decode the result: " + err.Error()}
	}
	return result
}
