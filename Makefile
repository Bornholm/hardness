WASM := web/leash.wasm
ADDR ?= 127.0.0.1:8787

.PHONY: build test test-browser demo clean

# Build the WebAssembly module with TinyGo.
build:
	tinygo build -target=wasip1 -buildmode=c-shared -no-debug -o $(WASM) ./cmd/leash-wasm

# Go tests run natively, then the built module is tested under Node.
test: build
	go test ./...
	cd demo && go test ./...
	node --test web/

# Tests the Web Worker mode in a headless Chromium (CHROMIUM=path to override).
test-browser: build
	node scripts/browser-test.mjs

# Serve the demo. Needs a .env file, see .env.dist. Change the port with ADDR=host:port.
demo: build
	cd demo && go run . -addr $(ADDR) -web ../web -env-file ../.env

clean:
	rm -f $(WASM)
