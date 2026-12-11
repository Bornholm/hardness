# leash2

A shell and a virtual filesystem for LLM agents, small enough to run in a
browser tab. Prototype.

The shell is written in Go and compiled to WebAssembly with TinyGo. It never
touches its host: files live in memory, and a command is either a shell builtin
or a Go function registered by the embedder. Anything else is refused.

## Layout

| Path | Role |
|---|---|
| `vfs/` | In-memory filesystem with a byte quota |
| `shell/` | Shell session: runs scripts, routes commands, records what ran |
| `commands/` | `cat`, `ls`, `grep`, `sed`, `find`… written in Go on top of `vfs` |
| `api/` | JSON requests and responses around a session |
| `cmd/leash-wasm/` | The WebAssembly module (TinyGo, `wasip1` reactor) |
| `web/leash.js` | JavaScript host for the module, for browsers and Node |
| `web/tools.js` | Tool definitions for a model, and their mapping to the module |
| `web/` | The demo page |
| `demo/` | Demo server: static files and an LLM relay built on `genai` |
| `third_party/mvdan-sh/` | Patched copy of `mvdan.cc/sh/v3` v3.13.0 |

## Usage

```sh
make build   # needs TinyGo, writes web/leash.wasm
make test    # Go tests, then the module under Node
make demo    # http://127.0.0.1:8787, or ADDR=127.0.0.1:9000 make demo
```

The demo reads the model provider from `.env`; copy `.env.dist` and fill it.
It expects `../genai` next to this repository. Without a provider the page
still works, minus the chat.

From JavaScript:

```js
import { Leash } from "./leash.js";

const leash = await Leash.load(new URL("./leash.wasm", import.meta.url));
leash.writeFile("data.txt", "b\na\n");
const result = leash.exec("sort data.txt | head -n 1");
// { stdout: "a\n", stderr: "", exit_code: 0, cwd: "/home/user", commands: [...] }
```

From Go:

```go
sh, _ := shell.New(shell.Options{Allow: func(name string) bool { return name != "rm" }})
commands.Register(sh)
res := sh.Run(ctx, `echo hello | tr a-z A-Z`)
```

## What the shell enforces

- Unknown commands exit with 127, commands refused by `Options.Allow` with 126.
  Both are listed as `blocked` in `Result.Commands`.
- A script is stopped after `Options.Timeout` (10 s by default, exit code 124).
- Output is cut at `Options.MaxOutput` per stream, the filesystem at its quota.
- Background jobs (`&`) are refused.

## Known limits

- The module runs on the page's main thread, so a long script freezes the tab
  until the timeout. It belongs in a Web Worker.
- Commands cover common options only. `sed` has the `s` command and nothing
  else, and patterns use Go's regular expression syntax.
- There is no network, no process spawning and no way to add a command at run
  time. Running tools shipped as separate WASI modules is the intended next step.
- The filesystem is lost when the tab closes.
- `read` cannot be interrupted while it waits on a pipe.

## Changes to mvdan.cc/sh

`third_party/mvdan-sh` holds the `syntax`, `expand`, `pattern`, `fileutil`,
`interp` and `internal` packages of v3.13.0, without their tests. The
interpreter is changed so that it runs without an operating system:

- pipes, heredocs and herestrings use `io.Pipe` instead of `os.Pipe`, and
  standard input is an `io.ReadCloser` instead of an `*os.File`;
- `interp.Dir` no longer checks the directory on the host;
- file access checks always go through the stat handler (`os_virtual.go`), and
  the dependencies on `golang.org/x/sys` and `golang.org/x/term` are gone;
- `test -ef` compares `FileInfo.Sys()` values;
- `help` is no longer a reserved builtin, so the host can provide it.
