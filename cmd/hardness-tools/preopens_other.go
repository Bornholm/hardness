//go:build !wasip1

package main

import "os"

// preopened returns nil off WASI, where every path is reachable.
func preopened() []string { return nil }

// workingDir returns the working directory of the process.
func workingDir() string {
	if dir, err := os.Getwd(); err == nil {
		return dir
	}
	return "/"
}
