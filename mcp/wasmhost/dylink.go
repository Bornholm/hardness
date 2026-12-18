package wasmhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tetratelabs/wazero"
	wasm "github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/sys"
)

// A module that a script runs may load libraries with dlopen: side modules
// as the WebAssembly dynamic linking convention describes them,
// https://github.com/WebAssembly/tool-conventions/blob/main/DynamicLinking.md.
// The module reads a library from the files of the shell and hands it to the
// host through the imports of dlModule; the host instantiates it in the
// memory and the table of the module, and resolves its symbols against the
// module and the libraries loaded before.
//
// wazero has no host API for tables or globals: the linker makes small
// modules that hold them, one that grows the table, one per library for its
// globals, and one that places functions in the table.

// dlModule is the module of the imports through which a module loads
// libraries, as scripts/dylink/dl.c declares them.
const dlModule = "hardness_dl"

// The imports of a library are renamed to these modules, and the linker gives
// each import the module that provides it through an import resolver. The
// names depend on the library only: it compiles once for all the runs that
// load it.
const (
	dlMain = "hardness_dl:main"  // memory, table and stack pointer of the module
	dlGlue = "hardness_dl:glue"  // __memory_base, __table_base and the GOT
	dlFunc = "hardness_dl:func:" // followed by the name of a function
	dlTag  = "hardness_dl:tag:"  // followed by the name of a tag
)

// Bounds on what libraries take outside the memory of the module.
const (
	// dlMaxNeeded bounds the number of libraries one library needs, and
	// dlMaxNeededBytes their names, as scripts/dylink/dl.c takes them.
	dlMaxNeeded      = 4096
	dlMaxNeededBytes = 65536
	// dlMaxLibraries bounds the libraries of one run.
	dlMaxLibraries = 1024
	// dlMaxLoads bounds the loads of one run, failed or not: a failed load
	// keeps what the host made for it until the run ends.
	dlMaxLoads = 4096
	// dlMaxCodeBytes bounds the code of the libraries of one run, failed or
	// not: the host keeps each compiled until the run ends. numpy, pandas
	// and their C++ runtime take 29 MB.
	dlMaxCodeBytes = 256 << 20
	// dlMaxTable bounds the table of functions of a module that loads
	// libraries: numpy and pandas take some 40 000 entries.
	dlMaxTable = 1 << 20
	// dlMaxMemory bounds the data of one library.
	dlMaxMemory = 1 << 30
)

var wasmHeader = []byte{0, 'a', 's', 'm', 1, 0, 0, 0}

// dylinkInfo is what the dylink.0 section of a library says.
type dylinkInfo struct {
	memSize, memAlign, tableSize uint32
	needed                       []string
	weak                         map[string]bool
}

// libImport is an import of a library that the linker provides.
type libImport struct {
	module, name string
	kind         byte
	params       []wasm.ValueType
	results      []wasm.ValueType
}

// libInfo is what the linker keeps of a compiled library.
type libInfo struct {
	dylink  dylinkInfo
	imports []libImport
}

// wasmReader reads a module, and fails rather than going past its end.
type wasmReader struct {
	b   []byte
	p   int
	err error
}

func (r *wasmReader) fail() {
	if r.err == nil {
		r.err = errors.New("the library is truncated")
	}
	r.p = len(r.b)
}

func (r *wasmReader) byte() byte {
	if r.p >= len(r.b) {
		r.fail()
		return 0
	}
	c := r.b[r.p]
	r.p++
	return c
}

func (r *wasmReader) uleb() uint32 {
	var n uint64
	for shift := 0; shift < 35; shift += 7 {
		c := r.byte()
		n |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			if n > 1<<32-1 {
				break
			}
			return uint32(n)
		}
	}
	if r.err == nil {
		r.err = errors.New("the library holds a number that is not valid")
	}
	r.p = len(r.b)
	return 0
}

func (r *wasmReader) bytes(n uint32) []byte {
	if uint64(r.p)+uint64(n) > uint64(len(r.b)) {
		r.fail()
		return nil
	}
	b := r.b[r.p : r.p+int(n)]
	r.p += int(n)
	return b
}

func (r *wasmReader) str() string { return string(r.bytes(r.uleb())) }

// readDylink reads the dylink.0 section, which comes first in a library.
func readDylink(code []byte) (dylinkInfo, error) {
	info := dylinkInfo{weak: map[string]bool{}}
	if !bytes.HasPrefix(code, wasmHeader) {
		return info, errors.New("not a WebAssembly module")
	}
	r := &wasmReader{b: code, p: len(wasmHeader)}
	if r.byte() != 0 {
		return info, errors.New("not a library: it has no dylink.0 section")
	}
	size := r.uleb()
	end := r.p + int(size)
	if r.err != nil || end > len(code) {
		return info, errors.New("the library is truncated")
	}
	r.b = code[:end]
	if r.str() != "dylink.0" {
		return info, errors.New("not a library: it has no dylink.0 section")
	}
	for r.p < end && r.err == nil {
		kind := r.byte()
		sub := &wasmReader{b: r.bytes(r.uleb())}
		switch kind {
		case 1: // memory and table
			info.memSize, info.memAlign = sub.uleb(), sub.uleb()
			info.tableSize, _ = sub.uleb(), sub.uleb()
		case 2: // needed libraries
			n := sub.uleb()
			if n > dlMaxNeeded {
				return info, errors.New("the library needs too many libraries")
			}
			size := 0
			for ; n > 0 && sub.err == nil; n-- {
				name := sub.str()
				if size += len(name) + 1; size > dlMaxNeededBytes {
					return info, fmt.Errorf("the names of the libraries it needs take more than %d bytes", dlMaxNeededBytes)
				}
				info.needed = append(info.needed, name)
			}
		case 4: // import info: module, field, flags (WEAK = 1)
			for n := sub.uleb(); n > 0 && sub.err == nil; n-- {
				sub.str()
				field := sub.str()
				if sub.uleb()&1 != 0 {
					info.weak[field] = true
				}
			}
		}
		if sub.err != nil {
			return info, sub.err
		}
	}
	if info.memAlign > 16 {
		return info, errors.New("the library asks for an alignment that is not valid")
	}
	if info.memSize > dlMaxMemory || info.tableSize > dlMaxTable {
		return info, errors.New("the library asks for more memory than a module may have")
	}
	return info, r.err
}

// readLibrary reads a library, and returns what the linker needs and the
// library with its imports renamed.
func readLibrary(code []byte) (*libInfo, []byte, error) {
	dylink, err := readDylink(code)
	if err != nil {
		return nil, nil, err
	}
	info := &libInfo{dylink: dylink}
	type funcType struct{ params, results []wasm.ValueType }
	var types []funcType
	r := &wasmReader{b: code, p: len(wasmHeader)}
	var renamed []byte
	for r.p < len(code) && r.err == nil {
		start := r.p
		id := r.byte()
		size := r.uleb()
		body := &wasmReader{b: r.bytes(size)}
		if r.err != nil {
			break
		}
		switch id {
		case 1:
			for n := body.uleb(); n > 0 && body.err == nil; n-- {
				if body.byte() != 0x60 {
					return nil, nil, errors.New("the library has a type it cannot link")
				}
				var t funcType
				for k := body.uleb(); k > 0 && body.err == nil; k-- {
					t.params = append(t.params, body.byte())
				}
				for k := body.uleb(); k > 0 && body.err == nil; k-- {
					t.results = append(t.results, body.byte())
				}
				types = append(types, t)
			}
		case 2:
			var entries [][]byte
			for n := body.uleb(); n > 0 && body.err == nil; n-- {
				module, name := body.str(), body.str()
				kind := body.byte()
				desc := body.p
				var t funcType
				switch kind {
				case 0: // function
					i := body.uleb()
					if int(i) >= len(types) {
						return nil, nil, errors.New("the library imports a function of an unknown type")
					}
					t = types[i]
				case 1, 2: // table, memory
					if kind == 1 {
						body.byte()
					}
					flags := body.byte()
					body.uleb()
					if flags&1 != 0 {
						body.uleb()
					}
				case 3: // global
					body.bytes(2)
				case 4: // tag
					body.byte()
					body.uleb()
				default:
					return nil, nil, fmt.Errorf("the library has an import of kind %d", kind)
				}
				if body.err != nil {
					break
				}
				newModule, newName, err := renameImport(module, name, kind)
				if err != nil {
					return nil, nil, err
				}
				if newModule != "wasi_snapshot_preview1" {
					info.imports = append(info.imports, libImport{module: module, name: name, kind: kind, params: t.params, results: t.results})
				}
				entries = append(entries, wasmConcat(wasmName(newModule), wasmName(newName), []byte{kind}, body.b[desc:body.p]))
			}
			renamed = wasmConcat(code[:start], wasmSection(2, wasmVec(entries...)), code[r.p:])
		}
		if body.err != nil {
			return nil, nil, body.err
		}
	}
	if r.err != nil {
		return nil, nil, r.err
	}
	if renamed == nil {
		renamed = code
	}
	return info, renamed, nil
}

// renameImport returns the module and the name an import of a library is
// renamed to.
func renameImport(module, name string, kind byte) (string, string, error) {
	switch {
	case module == "wasi_snapshot_preview1":
		return module, name, nil
	case module == "env" && (name == "memory" || name == "__indirect_function_table" || name == "__stack_pointer"):
		return dlMain, name, nil
	case module == "env" && (name == "__memory_base" || name == "__table_base") && kind == 3:
		return dlGlue, name, nil
	case (module == "GOT.mem" || module == "GOT.func") && kind == 3:
		return dlGlue, module + "." + name, nil
	case module == "env" && kind == 0:
		return dlFunc + name, name, nil
	case module == "env" && kind == 4:
		return dlTag + name, name, nil
	}
	return "", "", fmt.Errorf("the library imports %s.%s, which the host does not provide", module, name)
}

// --- encoding of the modules the linker makes ---

func wasmUleb(n uint64) []byte {
	var b []byte
	for {
		c := byte(n & 0x7f)
		n >>= 7
		if n == 0 {
			return append(b, c)
		}
		b = append(b, c|0x80)
	}
}

func wasmSleb(n int64) []byte {
	var b []byte
	for {
		c := byte(n & 0x7f)
		n >>= 7
		if (n == 0 && c&0x40 == 0) || (n == -1 && c&0x40 != 0) {
			return append(b, c)
		}
		b = append(b, c|0x80)
	}
}

func wasmName(s string) []byte { return append(wasmUleb(uint64(len(s))), s...) }

func wasmVec(items ...[]byte) []byte {
	return wasmConcat(append([][]byte{wasmUleb(uint64(len(items)))}, items...)...)
}

func wasmSection(id byte, body []byte) []byte {
	return wasmConcat([]byte{id}, wasmUleb(uint64(len(body))), body)
}

func wasmConcat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func wasmFuncType(params, results []wasm.ValueType) []byte {
	return wasmConcat([]byte{0x60}, wasmUleb(uint64(len(params))), params, wasmUleb(uint64(len(results))), results)
}

// tableImport imports the table of the module, from dlMain.
var tableImport = wasmConcat(wasmName(dlMain), wasmName("__indirect_function_table"), []byte{1, 0x70, 0, 0})

// growerCode is a module whose function grow(n) grows the table of the
// module by n and returns the first new index, or -1.
var growerCode = wasmConcat(wasmHeader,
	wasmSection(1, wasmVec(wasmFuncType([]wasm.ValueType{wasm.ValueTypeI32}, []wasm.ValueType{wasm.ValueTypeI32}))),
	wasmSection(2, wasmVec(tableImport)),
	wasmSection(3, wasmVec(wasmUleb(0))),
	wasmSection(7, wasmVec(wasmConcat(wasmName("grow"), []byte{0, 0}))),
	// ref.null func, local.get 0, table.grow 0
	wasmSection(10, wasmVec(wasmConcat([]byte{9, 0, 0xd0, 0x70, 0x20, 0, 0xfc, 0x0f, 0, 0x0b}))),
)

// tagCode is a module that defines the tag name, of a C++ exception: one
// i32, the pointer to the exception.
func tagCode(name string) []byte {
	return wasmConcat(wasmHeader,
		wasmSection(1, wasmVec(wasmFuncType([]wasm.ValueType{wasm.ValueTypeI32}, nil))),
		wasmSection(13, wasmVec([]byte{0, 0})),
		wasmSection(7, wasmVec(wasmConcat(wasmName(name), []byte{4, 0}))),
	)
}

// --- the linker of one run ---

// funcRef is a function a module exports.
type funcRef struct {
	module wasm.Module
	name   string
}

type library struct {
	path       string
	module     wasm.Module
	functions  map[string]wasm.FunctionDefinition
	memoryBase uint32
}

type gotEntry struct {
	data    bool // GOT.mem rather than GOT.func
	symbol  string
	weak    bool
	library *library
	global  wasm.MutableGlobal
}

// linker links the libraries of one run into its module. It runs on the
// goroutine of the run only.
type linker struct {
	g         *guests
	main      wasm.Module
	functions map[string]wasm.FunctionDefinition // exported by main
	malloc    wasm.Function
	grow      wasm.Function
	libraries []*library
	// loads counts the loads of the run, failed or not, and codeBytes their
	// code.
	loads     int
	codeBytes int
	indexes   map[funcRef]uint32
	pending   []*gotEntry
	tags      map[string]wasm.Module
	// owned are closed at the end of the run, releases called.
	owned    []wasm.Module
	releases []func()
}

func newLinker(ctx context.Context, g *guests, main wasm.Module) (*linker, error) {
	l := &linker{g: g, main: main, functions: main.ExportedFunctionDefinitions(),
		indexes: map[funcRef]uint32{}, tags: map[string]wasm.Module{}}
	for _, name := range []string{"memory", "__indirect_function_table", "__stack_pointer", "malloc"} {
		if !l.exports(name) {
			return nil, fmt.Errorf("the module cannot load libraries: it does not export %s", name)
		}
	}
	l.malloc = main.ExportedFunction("malloc")
	grower, err := l.instantiate(ctx, g.grower, nil)
	if err != nil {
		return nil, fmt.Errorf("the module cannot load libraries: %w", err)
	}
	l.grow = grower.ExportedFunction("grow")
	// Index 0 of the table is the null function: dlsym returns 0 for a
	// failure. wasm-ld reserves it; a module that does not gets it reserved.
	if size, err := l.grow.Call(ctx, 0); err != nil {
		return nil, err
	} else if size[0] == 0 {
		if _, err := l.growTable(ctx, 1); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// exports tells whether the module exports name.
func (l *linker) exports(name string) bool {
	if _, ok := l.functions[name]; ok {
		return true
	}
	if l.main.ExportedGlobal(name) != nil || l.main.ExportedMemory(name) != nil {
		return true
	}
	// wazero has no lookup of exported tables: the table is checked when the
	// grower imports it.
	return name == "__indirect_function_table"
}

// close closes the modules of the run, the last made first.
func (l *linker) close(ctx context.Context) {
	for i := len(l.owned) - 1; i >= 0; i-- {
		_ = l.owned[i].Close(ctx)
	}
	for _, release := range l.releases {
		release()
	}
	l.owned, l.releases = nil, nil
}

// instantiate instantiates compiled, anonymous, its imports resolved by
// resolve, and keeps it to close at the end of the run.
func (l *linker) instantiate(ctx context.Context, compiled wazero.CompiledModule, resolve map[string]wasm.Module) (wasm.Module, error) {
	ctx = experimental.WithImportResolver(ctx, func(name string) wasm.Module {
		if name == dlMain {
			return l.main
		}
		return resolve[name]
	})
	m, err := l.g.runtime.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return nil, err
	}
	l.owned = append(l.owned, m)
	return m, nil
}

// instantiateCode compiles and instantiates code made by the linker.
func (l *linker) instantiateCode(ctx context.Context, code []byte, resolve map[string]wasm.Module) (wasm.Module, error) {
	compiled, err := l.g.runtime.CompileModule(ctx, code)
	if err != nil {
		return nil, err
	}
	defer func() { _ = compiled.Close(ctx) }()
	return l.instantiate(ctx, compiled, resolve)
}

// symbol is a symbol a module or a library defines: a function or the
// address of data.
type symbol struct {
	function funcRef
	addr     uint32
	data     bool
}

// lookup finds a symbol in the module, then in the libraries in the order
// they were loaded.
func (l *linker) lookup(name string) (symbol, bool) {
	if _, ok := l.functions[name]; ok {
		return symbol{function: funcRef{l.main, name}}, true
	}
	if g := l.main.ExportedGlobal(name); g != nil {
		return symbol{addr: uint32(g.Get()), data: true}, true
	}
	for _, lib := range l.libraries {
		if _, ok := lib.functions[name]; ok {
			return symbol{function: funcRef{lib.module, name}}, true
		}
		if g := lib.module.ExportedGlobal(name); g != nil {
			return symbol{addr: uint32(g.Get()) + lib.memoryBase, data: true}, true
		}
	}
	return symbol{}, false
}

// growTable adds n slots to the table and returns the first.
func (l *linker) growTable(ctx context.Context, n uint32) (uint32, error) {
	size, err := l.grow.Call(ctx, 0)
	if err != nil {
		return 0, err
	}
	if uint64(size[0])+uint64(n) > dlMaxTable {
		return 0, errors.New("the table of functions cannot grow")
	}
	res, err := l.grow.Call(ctx, uint64(n))
	if err != nil {
		return 0, err
	}
	if int32(res[0]) == -1 {
		return 0, errors.New("the table of functions cannot grow")
	}
	return uint32(res[0]), nil
}

// tableIndexes returns the indexes of functions in the table, placing those
// that are not there yet.
func (l *linker) tableIndexes(ctx context.Context, functions []funcRef) ([]uint32, error) {
	out := make([]uint32, len(functions))
	var todo []int
	placed := map[funcRef]int{}
	for i, f := range functions {
		if _, ok := l.indexes[f]; ok {
			continue
		} else if _, dup := placed[f]; !dup {
			placed[f] = len(todo)
			todo = append(todo, i)
		}
	}
	if len(todo) > 0 {
		base, err := l.growTable(ctx, uint32(len(todo)))
		if err != nil {
			return nil, err
		}
		// A module that imports the table and the functions, and sets them
		// in the table when it starts.
		types := [][]byte{wasmFuncType(nil, nil)}
		imports := [][]byte{tableImport}
		resolve := map[string]wasm.Module{}
		var body, declared []byte
		for k, i := range todo {
			f := functions[i]
			def := f.module.ExportedFunctionDefinitions()[f.name]
			types = append(types, wasmFuncType(def.ParamTypes(), def.ResultTypes()))
			module := fmt.Sprintf("f%d", k)
			resolve[module] = f.module
			imports = append(imports, wasmConcat(wasmName(module), wasmName(f.name), []byte{0}, wasmUleb(uint64(k+1))))
			// i32.const base+k, ref.func k, table.set 0
			body = wasmConcat(body, []byte{0x41}, wasmSleb(int64(int32(base+uint32(k)))), []byte{0xd2}, wasmUleb(uint64(k)), []byte{0x26, 0})
			declared = append(declared, wasmUleb(uint64(k))...)
			l.indexes[f] = base + uint32(k)
		}
		// Its start section runs whatever the configuration says.
		code := wasmConcat(wasmUleb(0), body, []byte{0x0b})
		placer := wasmConcat(wasmHeader,
			wasmSection(1, wasmVec(types...)),
			wasmSection(2, wasmVec(imports...)),
			wasmSection(3, wasmVec(wasmUleb(0))),
			wasmSection(8, wasmUleb(uint64(len(todo)))),
			// a declarative segment, for ref.func
			wasmSection(9, wasmVec(wasmConcat([]byte{3, 0}, wasmUleb(uint64(len(todo))), declared))),
			wasmSection(10, wasmVec(wasmConcat(wasmUleb(uint64(len(code))), code))),
		)
		m, err := l.instantiateCode(ctx, placer, resolve)
		if err != nil {
			// The table grew for the start section of the placer and cannot
			// shrink: its slots stay empty, within dlMaxTable. Only an error
			// of the engine gets here.
			for _, i := range todo {
				delete(l.indexes, functions[i])
			}
			return nil, fmt.Errorf("placing functions in the table: %w", err)
		}
		// Its work is done: the table keeps the functions.
		l.owned = l.owned[:len(l.owned)-1]
		_ = m.Close(ctx)
	}
	for i, f := range functions {
		out[i] = l.indexes[f]
	}
	return out, nil
}

// resolve fills the entries of the GOT whose symbols are defined, and returns
// the others. On an error it returns all the entries, filled or not.
func (l *linker) resolve(ctx context.Context, entries []*gotEntry) ([]*gotEntry, error) {
	var functions []funcRef
	var targets, unresolved []*gotEntry
	for _, e := range entries {
		s, ok := l.lookup(e.symbol)
		switch {
		case !ok:
			unresolved = append(unresolved, e)
		case s.data:
			e.global.Set(uint64(s.addr))
		default:
			functions = append(functions, s.function)
			targets = append(targets, e)
		}
	}
	indexes, err := l.tableIndexes(ctx, functions)
	if err != nil {
		return entries, err
	}
	for i, e := range targets {
		e.global.Set(uint64(indexes[i]))
	}
	return unresolved, nil
}

// load links the library code, read from path, and returns its handle.
func (l *linker) load(ctx context.Context, path string, code []byte) (int, error) {
	if len(l.libraries) >= dlMaxLibraries {
		return 0, errors.New("the module has loaded too many libraries")
	}
	if l.loads >= dlMaxLoads {
		return 0, errors.New("the module has tried to load too many libraries")
	}
	if l.codeBytes+len(code) > dlMaxCodeBytes {
		return 0, fmt.Errorf("the libraries of the module take more than %d MiB of code", dlMaxCodeBytes>>20)
	}
	l.loads++
	l.codeBytes += len(code)
	compiled, info, release, err := l.g.library(ctx, code)
	if err != nil {
		return 0, err
	}
	l.releases = append(l.releases, release)
	dylink := info.dylink

	var memoryBase uint32
	if dylink.memSize > 0 {
		align := uint32(1) << dylink.memAlign
		align = max(align, 16)
		res, err := l.malloc.Call(ctx, uint64(dylink.memSize)+uint64(align))
		if err != nil {
			return 0, err
		}
		if res[0] == 0 || uint64(uint32(res[0]))+uint64(dylink.memSize)+uint64(align) > uint64(l.main.Memory().Size()) {
			return 0, errors.New("out of memory")
		}
		memoryBase = (uint32(res[0]) + align - 1) &^ (align - 1)
		if !l.main.Memory().Write(memoryBase, make([]byte, dylink.memSize)) {
			return 0, errors.New("out of memory")
		}
	}
	tableBase, err := l.growTable(ctx, dylink.tableSize)
	if err != nil {
		return 0, err
	}

	// The globals of the library: its bases, then one per entry of its GOT.
	globals := [][]byte{
		wasmConcat([]byte{0x7f, 0, 0x41}, wasmSleb(int64(int32(memoryBase))), []byte{0x0b}),
		wasmConcat([]byte{0x7f, 0, 0x41}, wasmSleb(int64(int32(tableBase))), []byte{0x0b}),
	}
	exports := [][]byte{
		wasmConcat(wasmName("__memory_base"), []byte{3, 0}),
		wasmConcat(wasmName("__table_base"), []byte{3, 1}),
	}
	resolve := map[string]wasm.Module{}
	var gots []libImport
	var stubs wazero.HostModuleBuilder
	var stubbed []string
	for _, im := range info.imports {
		switch {
		case im.module == "GOT.mem" || im.module == "GOT.func":
			field := im.module + "." + im.name
			exports = append(exports, wasmConcat(wasmName(field), []byte{3}, wasmUleb(uint64(len(globals)))))
			globals = append(globals, []byte{0x7f, 1, 0x41, 0, 0x0b})
			gots = append(gots, im)
		case im.kind == 0:
			if s, ok := l.lookup(im.name); ok && !s.data {
				resolve[dlFunc+im.name] = s.function.module
				break
			}
			// Resolved at the first call: two libraries may need each other.
			if stubs == nil {
				// Compiled under a name, instantiated anonymous.
				stubs = l.g.runtime.NewHostModuleBuilder("hardness_dl:stubs")
			}
			stubs.NewFunctionBuilder().
				WithGoModuleFunction(l.stub(im.name), im.params, im.results).
				Export(im.name)
			stubbed = append(stubbed, im.name)
		case im.kind == 4:
			tag, err := l.tag(ctx, im.name)
			if err != nil {
				return 0, err
			}
			resolve[dlTag+im.name] = tag
		}
	}
	glue, err := l.instantiateCode(ctx, wasmConcat(wasmHeader, wasmSection(6, wasmVec(globals...)), wasmSection(7, wasmVec(exports...))), nil)
	if err != nil {
		return 0, fmt.Errorf("the globals of the library: %w", err)
	}
	resolve[dlGlue] = glue
	if stubs != nil {
		compiledStubs, err := stubs.Compile(ctx)
		if err != nil {
			return 0, err
		}
		m, err := l.g.runtime.InstantiateModule(ctx, compiledStubs, wazero.NewModuleConfig().WithName(""))
		_ = compiledStubs.Close(ctx)
		if err != nil {
			return 0, err
		}
		l.owned = append(l.owned, m)
		for _, name := range stubbed {
			resolve[dlFunc+name] = m
		}
	}
	module, err := l.instantiate(ctx, compiled, resolve)
	if err != nil {
		return 0, firstLineError(err)
	}
	lib := &library{path: path, module: module, functions: module.ExportedFunctionDefinitions(), memoryBase: memoryBase}
	// The handle is fixed now: a constructor may load other libraries.
	l.libraries = append(l.libraries, lib)
	handle := len(l.libraries)
	// The GOT of the library is filled now, or after a later load for the
	// weak symbols no library defines yet. Nothing of the libraries loaded
	// before changes until the library is linked: a library that fails to
	// load leaves them as they were.
	own := make([]*gotEntry, 0, len(gots))
	for _, im := range gots {
		g, _ := glue.ExportedGlobal(im.module + "." + im.name).(wasm.MutableGlobal)
		own = append(own, &gotEntry{data: im.module == "GOT.mem", symbol: im.name,
			weak: dylink.weak[im.name], library: lib, global: g})
	}
	unresolved, err := l.resolve(ctx, own)
	if err == nil {
		for _, e := range unresolved {
			if !e.weak {
				err = fmt.Errorf("undefined symbol %s", e.symbol)
				break
			}
		}
	}
	if err != nil {
		l.forget(lib)
		return 0, err
	}
	// The libraries loaded before may wait for symbols it defines, which its
	// constructors may need through them. When the table cannot take them,
	// they wait still, to be retried at the next load, and the error is not
	// this load's: the library itself is linked. An entry that never resolves
	// stays 0, the null function or address, as for a weak symbol.
	if pending, err := l.resolve(ctx, l.pending); err == nil {
		l.pending = pending
	}
	l.pending = append(l.pending, unresolved...)
	// A constructor that fails ends the module, as it would end a process:
	// it may have loaded other libraries that use this one.
	for _, name := range []string{"__wasm_apply_data_relocs", "_initialize"} {
		if _, ok := lib.functions[name]; !ok {
			continue
		}
		if _, err := module.ExportedFunction(name).Call(ctx); err != nil {
			return 0, constructorError{fmt.Errorf("%s: %s: %w", path, name, err)}
		}
	}
	return handle, nil
}

// forget takes back a library that failed to load before its constructors
// ran: the last one loaded.
func (l *linker) forget(lib *library) {
	if n := len(l.libraries); n > 0 && l.libraries[n-1] == lib {
		l.libraries = l.libraries[:n-1]
	}
}

// constructorError is the failure of a constructor of a library, which ends
// the module.
type constructorError struct{ err error }

func (e constructorError) Error() string { return e.err.Error() }
func (e constructorError) Unwrap() error { return e.err }

// stub returns a function that calls the function name, which no library
// defined when the library calling it was loaded.
func (l *linker) stub(name string) wasm.GoModuleFunction {
	var target wasm.Module
	// A wazero function must not be called again while it runs: a call
	// through the stub that comes back to it, as when two libraries call
	// each other, takes a function of its own.
	var free []wasm.Function
	return wasm.GoModuleFunc(func(ctx context.Context, _ wasm.Module, stack []uint64) {
		if target == nil {
			s, ok := l.lookup(name)
			if !ok || s.data {
				panic(fmt.Errorf("undefined function %s", name))
			}
			target = s.function.module
		}
		var fn wasm.Function
		if n := len(free); n > 0 {
			fn, free = free[n-1], free[:n-1]
		} else {
			fn = target.ExportedFunction(name)
		}
		err := fn.CallWithStack(ctx, stack)
		free = append(free, fn)
		if err != nil {
			panic(err)
		}
	})
}

// tag returns the module that defines the tag name for the run: one for all
// its libraries, so that an exception thrown in one is caught in another.
func (l *linker) tag(ctx context.Context, name string) (wasm.Module, error) {
	if m, ok := l.tags[name]; ok {
		return m, nil
	}
	m, err := l.instantiateCode(ctx, tagCode(name), nil)
	if err != nil {
		return nil, fmt.Errorf("tag %s: %w", name, err)
	}
	l.tags[name] = m
	return m, nil
}

// sym returns the address of the symbol name of the library handle: the
// index of a function in the table, or the address of data.
func (l *linker) sym(ctx context.Context, handle int32, name string) (uint32, error) {
	if handle < 1 || int(handle) > len(l.libraries) {
		return 0, errors.New("not a handle of a library")
	}
	lib := l.libraries[handle-1]
	if _, ok := lib.functions[name]; ok {
		idx, err := l.tableIndexes(ctx, []funcRef{{lib.module, name}})
		if err != nil {
			return 0, err
		}
		return idx[0], nil
	}
	if g := lib.module.ExportedGlobal(name); g != nil {
		return uint32(g.Get()) + lib.memoryBase, nil
	}
	return 0, fmt.Errorf("undefined symbol %s", name)
}

func firstLineError(err error) error { return errors.New(firstLine(err.Error())) }

// --- the imports of dlModule ---

// runLinker returns the run that calls and its linker, made at its first
// call. The linker is nil when the run cannot load libraries: run.dlErr says
// why.
func runLinker(ctx context.Context, m wasm.Module) (*guestRun, *linker) {
	run, _ := ctx.Value(guestKey{}).(*guestRun)
	if run == nil {
		return nil, nil
	}
	if run.linker == nil {
		l, err := newLinker(ctx, run.in.engine.guests, m)
		if err != nil {
			run.dlErr = err.Error()
			return run, nil
		}
		run.linker = l
	}
	return run, run.linker
}

// unwind ends the module when hardness.wasm stopped it, or failed, during a
// call the linker made into it: the constructor of a library may write.
func (run *guestRun) unwind() {
	switch {
	case run.failure != nil:
		panic(sys.NewExitError(1))
	case run.stopped:
		panic(sys.NewExitError(0))
	}
}

// readGuest returns a copy of the memory of m from ptr to ptr+n: what the
// linker runs in the module may move its memory.
func readGuest(m wasm.Module, ptr, n uint32) ([]byte, bool) {
	b, ok := m.Memory().Read(ptr, n)
	return bytes.Clone(b), ok
}

// dlNeeded is needed(code, len, buf, cap): it writes the names of the
// libraries the library needs into buf, each ended by a 0, and returns their
// length, or -1.
func dlNeeded(ctx context.Context, m wasm.Module, code, codeLen, buf, capacity uint32) int32 {
	run, l := runLinker(ctx, m)
	if l == nil {
		return -1
	}
	view, ok := m.Memory().Read(code, codeLen)
	if !ok {
		run.dlErr = "the library is outside the memory"
		return -1
	}
	info, err := readDylink(view)
	if err != nil {
		run.dlErr = err.Error()
		return -1
	}
	var out []byte
	seen := map[string]bool{"libc.so": true, "libdl.so": true}
	for _, name := range info.needed {
		if !seen[name] && name != "" && !strings.ContainsRune(name, 0) {
			seen[name] = true
			out = append(append(out, name...), 0)
		}
	}
	if uint32(len(out)) > capacity {
		run.dlErr = fmt.Sprintf("the names of the libraries it needs take more than %d bytes", capacity)
		return -1
	}
	if !m.Memory().Write(buf, out) {
		run.dlErr = "the buffer is outside the memory"
		return -1
	}
	return int32(len(out))
}

// dlLoad is load(code, len, path, pathLen): it links the library and returns
// its handle, or 0.
func dlLoad(ctx context.Context, m wasm.Module, code, codeLen, path, pathLen uint32) int32 {
	run, l := runLinker(ctx, m)
	if l == nil {
		return 0
	}
	name, ok1 := readGuest(m, path, pathLen)
	data, ok2 := readGuest(m, code, codeLen)
	if !ok1 || !ok2 {
		run.dlErr = "the library is outside the memory"
		return 0
	}
	handle, err := l.load(ctx, string(name), data)
	if err != nil {
		run.unwind()
		var failed constructorError
		if errors.As(err, &failed) {
			panic(failed.err)
		}
		run.dlErr = err.Error()
		return 0
	}
	return int32(handle)
}

// dlSym is sym(handle, name, len): the address of a symbol, or 0.
func dlSym(ctx context.Context, m wasm.Module, handle int32, name, nameLen uint32) uint32 {
	run, l := runLinker(ctx, m)
	if l == nil {
		return 0
	}
	symbol, ok := readGuest(m, name, nameLen)
	if !ok {
		run.dlErr = "the name is outside the memory"
		return 0
	}
	addr, err := l.sym(ctx, handle, string(symbol))
	if err != nil {
		run.unwind()
		run.dlErr = err.Error()
		return 0
	}
	return addr
}

// dlError is error(buf, cap): it writes the last error into buf and returns
// its length.
func dlError(ctx context.Context, m wasm.Module, buf, capacity uint32) uint32 {
	text := "this host loads no libraries"
	if run, _ := ctx.Value(guestKey{}).(*guestRun); run != nil {
		text = run.dlErr
	}
	text = text[:min(len(text), int(capacity))]
	if !m.Memory().WriteString(buf, text) {
		return 0
	}
	return uint32(len(text))
}
