// Command wasm-max-memory gives the memory a WebAssembly module defines a
// maximum size, which the Go linker cannot declare:
//
//	go run ./scripts/wasm-max-memory -max 512MiB web/hardness.wasm
//
// The module then cannot grow past it, in a browser as in any runtime: a
// script that takes memory without end crashes the module instead of the tab.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const pageBytes = 64 << 10

func main() {
	max := flag.String("max", "512MiB", "largest memory, a multiple of 64KiB, with a KiB, MiB or GiB suffix")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: wasm-max-memory -max 512MiB module.wasm")
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *max); err != nil {
		fmt.Fprintln(os.Stderr, "wasm-max-memory:", err)
		os.Exit(1)
	}
}

func run(path, max string) error {
	bytesMax, err := parseSize(max)
	if err != nil {
		return err
	}
	if bytesMax%pageBytes != 0 || bytesMax/pageBytes > 65536 {
		return fmt.Errorf("%s is not a whole number of 64KiB pages, at most 4GiB", max)
	}
	module, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	out, err := SetMaxMemory(module, uint32(bytesMax/pageBytes))
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return os.WriteFile(path, out, 0o644)
}

func parseSize(s string) (uint64, error) {
	for suffix, unit := range map[string]uint64{"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30} {
		if number, ok := strings.CutSuffix(s, suffix); ok {
			n, err := strconv.ParseUint(number, 10, 32)
			return n * unit, err
		}
	}
	return 0, fmt.Errorf("size %q needs a KiB, MiB or GiB suffix", s)
}

// SetMaxMemory returns module with the maximum of the memory it defines set
// to pages. The module must define exactly one 32-bit memory.
func SetMaxMemory(module []byte, pages uint32) ([]byte, error) {
	if len(module) < 8 || !bytes.Equal(module[:4], []byte("\x00asm")) {
		return nil, errors.New("not a WebAssembly module")
	}
	out := bytes.NewBuffer(append([]byte(nil), module[:8]...))
	found := false
	for rest := module[8:]; len(rest) > 0; {
		id := rest[0]
		size, n, err := readU32(rest[1:])
		if err != nil {
			return nil, err
		}
		start := 1 + n
		if uint64(start)+uint64(size) > uint64(len(rest)) {
			return nil, errors.New("a section runs past the end of the module")
		}
		content := rest[start : start+int(size)]
		rest = rest[start+int(size):]
		if id != 5 {
			out.WriteByte(id)
			out.Write(appendU32(nil, size))
			out.Write(content)
			continue
		}
		section, err := memorySection(content, pages)
		if err != nil {
			return nil, err
		}
		found = true
		out.WriteByte(id)
		out.Write(appendU32(nil, uint32(len(section))))
		out.Write(section)
	}
	if !found {
		return nil, errors.New("the module defines no memory")
	}
	return out.Bytes(), nil
}

// memorySection rewrites the content of a memory section.
func memorySection(content []byte, pages uint32) ([]byte, error) {
	count, n, err := readU32(content)
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, fmt.Errorf("the module defines %d memories, not one", count)
	}
	limits := content[n:]
	if len(limits) == 0 || limits[0] > 1 {
		return nil, errors.New("the memory is shared or 64-bit")
	}
	min, m, err := readU32(limits[1:])
	if err != nil {
		return nil, err
	}
	used := 1 + m
	if limits[0] == 1 {
		_, k, err := readU32(limits[used:])
		if err != nil {
			return nil, err
		}
		used += k
	}
	if used != len(limits) {
		return nil, errors.New("unexpected bytes after the memory")
	}
	if min > pages {
		return nil, fmt.Errorf("the memory starts at %d pages, more than the maximum of %d", min, pages)
	}
	section := appendU32(nil, 1)
	section = append(section, 1)
	section = appendU32(section, min)
	return appendU32(section, pages), nil
}

func readU32(b []byte) (uint32, int, error) {
	var v uint32
	for i := 0; i < 5 && i < len(b); i++ {
		v |= uint32(b[i]&0x7f) << (7 * i)
		if b[i]&0x80 == 0 {
			return v, i + 1, nil
		}
	}
	return 0, 0, errors.New("malformed LEB128 number")
}

func appendU32(b []byte, v uint32) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b = append(b, c|0x80)
			continue
		}
		return append(b, c)
	}
}
