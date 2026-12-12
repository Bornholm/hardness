WASM := web/hardness.wasm
ADDR ?= 127.0.0.1:8787
# Host names the demo is reached by, besides localhost: HOSTS=my-tunnel.example
HOSTS ?=

.PHONY: build test test-browser check-types demo clean

# Build the WebAssembly module with TinyGo.
build:
	tinygo build -target=wasip1 -buildmode=c-shared -no-debug -o $(WASM) ./cmd/hardness-wasm

# Go tests run natively, then the built module is tested under Node.
test: build
	go test ./...
	cd demo && go test ./...
	node --test web/

# Tests the Web Worker mode in a headless Chromium (CHROMIUM=path to override).
test-browser: build
	node scripts/browser-test.mjs

# Compiles scripts/types/usage.ts against the TypeScript declarations of the
# package. Needs the TypeScript compiler: TSC="npx -p typescript tsc" fetches it.
TSC ?= tsc
check-types:
	cd scripts/types && $(TSC) -p .

# Serve the demo. Needs a .env file, see .env.dist. Change the port with
# ADDR=host:port. Behind a tunnel or a proxy, name its host with HOSTS=.
demo: build
	cd demo && go run . -addr $(ADDR) -hosts "$(HOSTS)" -web ../web -env-file ../.env

clean:
	rm -f $(WASM)
