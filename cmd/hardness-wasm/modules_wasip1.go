//go:build wasip1

package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
	"unsafe"

	"github.com/bornholm/hardness/wasi"
)

// moduleRun asks the host to run a module: the one it holds under the name
// of the JSON request, or the one whose content is at code. During the run,
// the host passes each call of the module to hardness_wasi with run, the
// number of this run. It returns the status of the run in its high 32 bits
// and the length of the message it wrote at msg in the low ones.
//
//go:wasmimport hardness module_run
func moduleRun(run uint32, req unsafe.Pointer, reqLen uint32, code unsafe.Pointer, codeLen uint32, msg unsafe.Pointer, msgCap uint32) uint64

// guestRead copies length bytes of the memory of the module of run, at
// offset, to dst. It returns 0, or 1 when the range is outside that memory.
//
//go:wasmimport hardness guest_read
func guestRead(run, offset, length uint32, dst unsafe.Pointer) uint32

// guestWrite copies length bytes at src into the memory of the module of
// run, at offset. It returns 0, or 1 when the range is outside that memory.
//
//go:wasmimport hardness guest_write
func guestWrite(run uint32, src unsafe.Pointer, length, offset uint32) uint32

// The status of a run, as module_run returns it.
const (
	runEnded   = 0 // _start returned, or the module exited
	runRefused = 1 // the module could not start: unknown, invalid, or it imports what the host lacks
	runTrapped = 2 // the module trapped
	runStopped = 3 // the host stopped it at its deadline
)

// stopFlag, in a result of hardness_wasi, tells the host to stop the module.
const stopFlag = 1 << 16

var (
	runsMu  sync.Mutex
	runs    = map[uint32]*wasi.Process{}
	nextRun uint32
	// functions pins the JSON of hardness_wasi_functions.
	functions []byte
)

type moduleHost struct{}

var modules wasi.Host = moduleHost{}

func (moduleHost) RunModule(ctx context.Context, m wasi.Module, p *wasi.Process) error {
	runsMu.Lock()
	nextRun++
	run := nextRun
	runs[run] = p
	runsMu.Unlock()
	defer func() {
		runsMu.Lock()
		delete(runs, run)
		runsMu.Unlock()
	}()
	timeout := int64(0)
	if deadline, ok := ctx.Deadline(); ok {
		// Rounded up: a host that stopped the module a fraction of a
		// millisecond before the deadline would leave the shell unaware of it.
		timeout = max((time.Until(deadline) + time.Millisecond - 1).Milliseconds(), 1)
	}
	request, err := json.Marshal(struct {
		Name      string `json:"name,omitempty"`
		Hash      string `json:"hash,omitempty"`
		TimeoutMs int64  `json:"timeout_ms,omitempty"`
	}{m.Name, m.Hash, timeout})
	if err != nil {
		return err
	}
	var code unsafe.Pointer
	if len(m.Code) > 0 {
		code = unsafe.Pointer(&m.Code[0])
	}
	msg := make([]byte, 1024)
	result := moduleRun(run, unsafe.Pointer(&request[0]), uint32(len(request)), code, uint32(len(m.Code)), unsafe.Pointer(&msg[0]), uint32(len(msg)))
	status, n := uint32(result>>32), min(int(uint32(result)), len(msg))
	text := string(msg[:n])
	switch status {
	case runEnded:
		return nil
	case runStopped:
		return wasi.ErrStopped
	case runRefused:
		if text == "" {
			text = "the host could not start the module"
		}
		return errors.New(text)
	}
	if text == "" {
		text = "the module trapped"
	}
	return errors.New(text)
}

type guestMemory struct{ run uint32 }

// maxGuestRead bounds one read of the memory of a module.
const maxGuestRead = 4 << 20

func (g guestMemory) Read(offset, length uint32) ([]byte, bool) {
	if length == 0 {
		return []byte{}, true
	}
	// No call of wasi reads more at once: a larger length is a bug, not a
	// reason to allocate.
	if length > maxGuestRead {
		return nil, false
	}
	buf := make([]byte, length)
	return buf, guestRead(g.run, offset, length, unsafe.Pointer(&buf[0])) == 0
}

func (g guestMemory) Write(offset uint32, data []byte) bool {
	if len(data) == 0 {
		return true
	}
	return guestWrite(g.run, unsafe.Pointer(&data[0]), uint32(len(data)), offset) == 0
}

// hardnessWasi runs the function fn of wasi.Functions that the module of run
// called, with its arguments widened to 64 bits. It returns the errno, with
// stopFlag set when the host is to stop the module.
//
//go:wasmexport hardness_wasi
func hardnessWasi(run, fn uint32, a0, a1, a2, a3, a4, a5, a6, a7, a8 uint64) uint32 {
	runsMu.Lock()
	p := runs[run]
	runsMu.Unlock()
	if p == nil {
		return stopFlag | 8 // EBADF: no such run
	}
	errno, stop := p.Call(guestMemory{run}, fn, []uint64{a0, a1, a2, a3, a4, a5, a6, a7, a8})
	if stop {
		return stopFlag | errno
	}
	return errno
}

// hardnessWasiFunctions returns the location of the JSON list of
// wasi.Functions, as (pointer << 32) | length: the functions the host
// imports into a module, in the order of their numbers.
//
//go:wasmexport hardness_wasi_functions
func hardnessWasiFunctions() uint64 {
	if functions == nil {
		functions, _ = json.Marshal(wasi.Functions)
	}
	return locate(functions)
}
