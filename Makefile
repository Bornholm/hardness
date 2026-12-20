WASM := web/hardness.wasm
# unzip, tar, file, od, xxd... as one WASI module, loaded on first use.
TOOLS_WASM := web/hardness-tools.wasm
# The MCP server embeds the module: go:embed only reaches its own directory.
MCP_WASM := mcp/cmd/hardness-mcp/hardness.wasm
# TinyGo builds hardness-tools.wasm: a quarter of the size the Go compiler
# gives. The CI installs the version in .github/actions/setup-tinygo.
TINYGO ?= tinygo
# Where make demo serves the demo.
ADDR ?= 127.0.0.1:8787

.PHONY: build build-mcp modules test test-browser check-types check-size check-fork lint fuzz demo clean

# Build the WebAssembly module with Go, as a WASI reactor. The Go linker does
# not declare a maximum memory: wasm-max-memory writes one into the module, so
# that it cannot grow past it in any runtime. Keep it in step with
# maxMemoryBytes in cmd/hardness-wasm.
build:
	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -trimpath -ldflags="-s -w" -o $(WASM) ./cmd/hardness-wasm
	go run ./scripts/wasm-max-memory -max 512MiB $(WASM)
	cp -f $(WASM) $(MCP_WASM)
	$(TINYGO) build -target=wasip1 -opt=z -no-debug -o $(TOOLS_WASM) ./cmd/hardness-tools

# Build the MCP server → ./hardness-mcp, with the module inside.
build-mcp: build
	cd mcp && go build -trimpath -o ../hardness-mcp ./cmd/hardness-mcp

# Build CPython, SQLite and jq for WASI into dist/modules, then run them in
# hardness. See scripts/wasi-modules.sh for what it needs.
modules: build
	scripts/wasi-modules.sh dist/modules
	node scripts/wasi-modules-test.mjs dist/modules

# Go tests run natively, then the built module is tested under Node.
test: build
	go test -race ./...
	cd mcp && go test -race ./...
	node --test web/

# Tests the Web Worker mode in a headless Chromium (CHROMIUM=path to override).
test-browser: build
	node scripts/browser-test.mjs

# Compiles scripts/types/usage.ts against the TypeScript declarations of the
# package. Needs the TypeScript compiler: TSC="npx -p typescript tsc" fetches it.
TSC ?= tsc
check-types:
	cd scripts/types && $(TSC) -p .

# Fails when the module is over its size budget, see the script.
check-size: build
	scripts/check-size.sh

# Fails unless third_party/mvdan-sh is upstream with third_party/mvdan-sh.patch.
check-fork:
	scripts/fork-mvdan.sh check

# Needs golangci-lint. The MCP server only compiles with the module built.
lint: build
	go vet ./...
	golangci-lint run ./...
	cd mcp && go vet ./... && golangci-lint run ./...

# Runs each fuzzer for FUZZTIME. What one finds lands in the testdata/fuzz
# directory of its package, and is then part of go test.
FUZZTIME ?= 30s
fuzz:
	go test -run '^$$' -fuzz '^FuzzMemory$$' -fuzztime $(FUZZTIME) ./vfs
	go test -run '^$$' -fuzz '^FuzzClean$$' -fuzztime $(FUZZTIME) ./vfs
	go test -run '^$$' -fuzz '^FuzzCommands$$' -fuzztime $(FUZZTIME) ./commands
	go test -run '^$$' -fuzz '^FuzzAwk$$' -fuzztime $(FUZZTIME) ./commands
	go test -run '^$$' -fuzz '^FuzzDiff$$' -fuzztime $(FUZZTIME) ./commands
	go test -run '^$$' -fuzz '^FuzzFunctions$$' -fuzztime $(FUZZTIME) ./wasi
	go test -run '^$$' -fuzz '^FuzzHandleJSON$$' -fuzztime $(FUZZTIME) ./api
	go test -run '^$$' -fuzz '^FuzzRun$$' -fuzztime $(FUZZTIME) ./shell

# Serve the demo as GitHub Pages does, with the modules of RELEASE, or of
# MODULES when it names a directory that holds them. Needs gh and python3.
RELEASE ?= $(shell git describe --tags --abbrev=0)
demo: build
	TAG=$(RELEASE) scripts/pages.sh dist/site
	python3 -m http.server --bind $(subst :, ,$(ADDR)) --directory dist/site

clean:
	rm -f $(WASM) $(TOOLS_WASM) $(MCP_WASM) hardness-mcp
