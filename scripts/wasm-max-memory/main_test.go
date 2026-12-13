package main

import (
	"bytes"
	"testing"
)

func TestSetMaxMemory(t *testing.T) {
	header := []byte("\x00asm\x01\x00\x00\x00")
	custom := []byte{0, 3, 1, 'x', 9}
	module := append(append(append([]byte{}, header...), custom...), 5, 3, 1, 0, 2)

	out, err := SetMaxMemory(module, 8192)
	if err != nil {
		t.Fatal(err)
	}
	// 8192 is 0x80 0x40 in LEB128.
	want := append(append(append([]byte{}, header...), custom...), 5, 5, 1, 1, 2, 0x80, 0x40)
	if !bytes.Equal(out, want) {
		t.Fatalf("got % x\nwant % x", out, want)
	}
	// A maximum already there is replaced.
	again, err := SetMaxMemory(out, 16)
	if want := append(append(append([]byte{}, header...), custom...), 5, 4, 1, 1, 2, 16); err != nil || !bytes.Equal(again, want) {
		t.Fatalf("got % x %v\nwant % x", again, err, want)
	}

	for name, bad := range map[string][]byte{
		"not wasm":         []byte("hello world"),
		"no memory":        append(append([]byte{}, header...), custom...),
		"minimum too high": append(append([]byte{}, header...), 5, 4, 1, 0, 0x80, 0x01),
		"two memories":     append(append([]byte{}, header...), 5, 5, 2, 0, 1, 0, 1),
		"truncated":        append(append([]byte{}, header...), 5, 9, 1),
	} {
		if _, err := SetMaxMemory(bad, 100); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
