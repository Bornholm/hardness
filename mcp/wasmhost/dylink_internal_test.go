package wasmhost

import (
	"context"
	"testing"

	"github.com/tetratelabs/wazero"
	wasm "github.com/tetratelabs/wazero/api"
)

// A module whose table is empty gets index 0 reserved: dlsym returns 0 for a
// failure, so no function may sit there.
func TestLinkerReservesTheNullFunction(t *testing.T) {
	ctx := context.Background()
	g, err := newGuests(ctx, nil, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.close(ctx) }()
	i32 := []wasm.ValueType{wasm.ValueTypeI32}
	code := wasmConcat(wasmHeader,
		wasmSection(1, wasmVec(wasmFuncType(i32, i32))),
		wasmSection(3, wasmVec([]byte{0})),
		wasmSection(4, wasmVec([]byte{0x70, 0, 0})),
		wasmSection(5, wasmVec([]byte{0, 1})),
		wasmSection(6, wasmVec([]byte{0x7f, 1, 0x41, 0, 0x0b})),
		wasmSection(7, wasmVec(
			wasmConcat(wasmName("memory"), []byte{2, 0}),
			wasmConcat(wasmName("__indirect_function_table"), []byte{1, 0}),
			wasmConcat(wasmName("__stack_pointer"), []byte{3, 0}),
			wasmConcat(wasmName("malloc"), []byte{0, 0}),
		)),
		wasmSection(10, wasmVec(wasmConcat(wasmUleb(4), []byte{0, 0x41, 0, 0x0b}))),
	)
	main, err := g.runtime.InstantiateWithConfig(ctx, code, wazero.NewModuleConfig().WithName("empty-table"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := newLinker(ctx, g, main)
	if err != nil {
		t.Fatal(err)
	}
	defer l.close(ctx)
	idx, err := l.tableIndexes(ctx, []funcRef{{main, "malloc"}})
	if err != nil {
		t.Fatal(err)
	}
	if idx[0] == 0 {
		t.Fatalf("malloc placed at index 0")
	}
}
