# hardness

A shell and a virtual filesystem for LLM agents, small enough to run in a
browser tab. Prototype.

The shell is written in Go and compiled to WebAssembly. It never touches its
host. Files live in memory, and a command is a shell builtin, a Go function
registered by the host or a WebAssembly module. The shell refuses anything
else.

The same module runs in a page, in Node and in an MCP server, one instance per
session.

## Quick start

In a page, with the module in a Web Worker:

```js
import { HardnessWorker } from "./hardness-async.js";

const hardness = await HardnessWorker.start({ opfs: "my-workspace" });
await hardness.writeFile("data.txt", "b\na\n");
const result = await hardness.exec("sort data.txt | head -n 1");
// { stdout: "a\n", stderr: "", exit_code: 0, cwd: "/home/user", commands: [...], duration_ms: 3 }
```

The `opfs` option keeps the files across reloads.

As an MCP server, one shell per client:

```bash
docker run -i --rm ghcr.io/bornholm/hardness-mcp
```

From Go:

```go
sh, _ := shell.New(shell.Options{})
commands.Register(sh)
res := sh.Run(ctx, `echo hello | tr a-z A-Z`)
```

## Documentation

| Page | Covers |
|---|---|
| [docs/browser.md](docs/browser.md) | `HardnessWorker` and `Hardness`, interrupting a script, keeping the files in a store or in OPFS |
| [docs/mcp.md](docs/mcp.md) | The MCP server: running it, the policy file, HTTP and its token |
| [docs/commands.md](docs/commands.md) | Built-in commands and what they cover, host commands, commands served over HTTP |
| [docs/wasi-modules.md](docs/wasi-modules.md) | WebAssembly modules as commands, loaded at start or on first use, the read-only base for their files, the libraries they load with dlopen, the tools module, CPython with numpy and pandas, SQLite and jq |
| [docs/limits.md](docs/limits.md) | What the shell enforces, and the known limits |
| [docs/embedding.md](docs/embedding.md) | Go and JavaScript packages, protocol version, how file contents travel |
| [docs/threat-model.md](docs/threat-model.md) | What the sandbox promises and what it leaves to the operator |
| [docs/mvdan-sh.md](docs/mvdan-sh.md) | Changes made to the interpreter, `mvdan.cc/sh` |

## Building and testing

```sh
make build          # writes web/hardness.wasm, needs Go 1.25 or later, and
                    # web/hardness-tools.wasm, needs TinyGo 0.43 or later
make test           # Go tests, then the module under Node
make test-browser   # the Web Worker mode, in a headless Chromium
make check-types    # the TypeScript declarations, needs tsc
make lint           # go vet and golangci-lint
make fuzz           # each fuzzer for 30 s, or FUZZTIME=5m make fuzz
make check-size     # the module against its size budget
make check-fork     # third_party/mvdan-sh against upstream and its patch
make build-mcp      # writes ./hardness-mcp
goreleaser release --snapshot --clean   # what a release builds, in dist/
```

## Demo

The demo is a static page: a terminal on a session, its files, a journal of
every script and file call, and a control panel that sets which commands the
terminal and the agents may run. Agents reach the shell through WebMCP, in the
browsers that offer it. Python, numpy, pandas, jq and sqlite3 load the first
time a script runs them. The page works on phones too.

```sh
make demo    # http://127.0.0.1:8787, with the modules of the last release
```

`ADDR=0.0.0.0:8787 make demo` serves it to the local network, and
`MODULES=dist/modules make demo` takes the modules built by `make modules`.
The `pages` workflow publishes it on GitHub Pages after each release. See
[docs/demo.md](docs/demo.md).

## Layout

| Path | Role |
|---|---|
| `vfs/` | The `FileSystem` interface, `Memory`, its in-memory implementation with a byte quota, and `Layered`, a read-only base below it |
| `shell/` | Shell session: runs scripts, routes commands, records what ran |
| `commands/` | The built-in commands, written in Go on top of `vfs` |
| `tools/`, `cmd/hardness-tools/` | `unzip`, `zip`, `tar`, `gzip`, `file`, `od`, `xxd`, `base64`, as `hardness-tools.wasm`, a module loaded on first use |
| `wasi/` | WASI preview 1 over the files of the shell, for WebAssembly modules |
| `api/` | JSON requests and responses around a session |
| `cmd/hardness-wasm/` | The WebAssembly module, a `wasip1` reactor capped at 512 MiB |
| `web/hardness.js` | JavaScript host for the module, on the calling thread |
| `web/hardness-async.js` | `HardnessWorker`, the same API with the module in a Web Worker |
| `web/hardness-worker.js` | The worker script started by `HardnessWorker` |
| `web/stores.js` | Stores that keep the files: IndexedDB, localStorage, memory |
| `web/opfs.js` | The files of a `HardnessWorker` kept in OPFS by its worker |
| `hostcmd/` | Types of the commands the shell hands to its host |
| `remote/`, `web/remote-commands.js` | Commands served over HTTP, and their browser client |
| `web/index.html`, `web/app.js`, `web/terminal.js`, `web/agent-tools.js`, `web/zip.js` | The demo page, with xterm.js in `web/vendor/` |
| `scripts/pages.sh` | Assembles the demo site, for `make demo` and GitHub Pages |
| `mcp/` | MCP server, a Go module of its own |
| `third_party/mvdan-sh/` | Patched copy of `mvdan.cc/sh/v3` v3.13.0 |

## Licence

hardness is under the MIT licence, see `LICENSE`. The copy of mvdan.cc/sh in
`third_party/mvdan-sh` keeps its own BSD-3-Clause licence, in
`third_party/mvdan-sh/LICENSE`. The WebAssembly module contains that code, so
whoever distributes `hardness.wasm` distributes both notices with it.
