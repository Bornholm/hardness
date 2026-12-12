//go:build !wasip1

package main

import "github.com/bornholm/leash2/hostcmd"

// Only the WebAssembly build has a host to call.
var host hostcmd.Func
