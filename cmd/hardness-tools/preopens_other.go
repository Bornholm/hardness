//go:build !wasip1

package main

// preopened returns nil off WASI, where every path is reachable.
func preopened() []string { return nil }
