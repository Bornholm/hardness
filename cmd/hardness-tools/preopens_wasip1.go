//go:build wasip1

package main

import (
	"os"
	"strings"
	"unsafe"
)

// workingDir returns the working directory, which the host says in PWD:
// TinyGo's Getwd asks wasi-libc, which says "/" whatever it is.
func workingDir() string {
	if dir := os.Getenv("PWD"); strings.HasPrefix(dir, "/") {
		return dir
	}
	return "/"
}

//go:wasmimport wasi_snapshot_preview1 fd_prestat_get
func fdPrestatGet(fd int32, buf unsafe.Pointer) int32

//go:wasmimport wasi_snapshot_preview1 fd_prestat_dir_name
func fdPrestatDirName(fd int32, buf unsafe.Pointer, n int32) int32

// preopened returns the names of the directories the host preopened, from
// file descriptor 3 up to the first that is not one.
func preopened() []string {
	names := []string{}
	for fd := int32(3); fd < 1<<16; fd++ {
		// A prestat: a tag, 0 for a directory, then the length of its name.
		var st [8]byte
		if fdPrestatGet(fd, unsafe.Pointer(&st[0])) != 0 {
			break
		}
		if st[0] != 0 {
			continue
		}
		n := uint32(st[4]) | uint32(st[5])<<8 | uint32(st[6])<<16 | uint32(st[7])<<24
		name := make([]byte, n+1)
		if fdPrestatDirName(fd, unsafe.Pointer(&name[0]), int32(n)) != 0 {
			continue
		}
		names = append(names, string(name[:n]))
	}
	return names
}
