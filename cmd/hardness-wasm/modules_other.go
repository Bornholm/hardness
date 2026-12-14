//go:build !wasip1

package main

import "github.com/bornholm/hardness/wasi"

// Only the WebAssembly build has a host to run modules.
var modules wasi.Host
