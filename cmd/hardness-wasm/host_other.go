//go:build !wasip1

package main

import "github.com/bornholm/hardness/hostcmd"

// Only the WebAssembly build has a host to call.
var (
	host   hostcmd.Func
	output func(stream int, p []byte)
)
