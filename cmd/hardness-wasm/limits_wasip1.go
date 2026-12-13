//go:build wasip1

package main

import "runtime/debug"

// maxMemoryBytes is the memory the module may have, which the build writes
// into the module: see the Makefile.
const maxMemoryBytes = 512 << 20

func init() {
	// A goroutine that recurses past this ends the module with a stack
	// overflow, which the host sees as a crash, before it takes the memory
	// of everything else. shell.DefaultMaxDepth stays far below.
	debug.SetMaxStack(64 << 20)
	// The collector works harder as the heap nears the cap, instead of
	// letting it grow until the module runs out of memory.
	debug.SetMemoryLimit(maxMemoryBytes * 7 / 8)
	// A crash prints its reason, not the stack of every goroutine.
	debug.SetTraceback("none")
}
