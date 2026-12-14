package wasi

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/bornholm/hardness/vfs"
)

// FuzzFunctions makes calls with arbitrary arguments over a small memory that
// holds arbitrary bytes, without the recover of Process.Call: a call must
// fail with an errno, never panic, and the files stay within their quota.
func FuzzFunctions(f *testing.F) {
	f.Add([]byte("\x1f\x03\x00\x00\x00\x08\x00\x00\x00\x04\x00\x00\x00\x09\x00\x00\x00hello"))
	f.Add([]byte("\x18\x05\x00\x00\x00\x00\x01\x00\x00\x10\x00\x00\x00../../x/y"))
	f.Add([]byte("\x15\x04\x00\x00\x00\x00\x00\x00\x00\x02"))
	f.Fuzz(func(t *testing.T, data []byte) {
		fsys := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1 << 16, MaxFiles: 64})
		_ = vfs.MkdirAll(fsys, "/home/user/d", 0o755)
		_ = vfs.WriteFile(fsys, "/home/user/f", []byte("content"), 0o644)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		g := &guest{t: t, mem: make([]byte, 4096)}
		copy(g.mem, data)
		g.p = NewProcess(ctx, ProcessOptions{FS: fsys, Dir: "/home/user", Args: []string{"x"}, Env: []string{"A=1"}})
		defer g.p.closeAll()
		for len(data) > 0 && !g.p.exited {
			fn := int(data[0]) % len(Functions)
			data = data[1:]
			args := make([]uint64, 9)
			for i := range Functions[fn].Params {
				if len(data) < 4 {
					break
				}
				v := uint64(binary.LittleEndian.Uint32(data))
				// Small values reach the memory and the descriptors.
				if v&0x8000_0000 == 0 {
					v %= 5000
				}
				args[i] = v
				data = data[4:]
			}
			c := &call{p: g.p, mem: g, args: args}
			Functions[fn].impl(c)
		}
	})
}
