# hardness

A shell and a virtual filesystem for LLM agents, small enough to run in a
browser tab. Prototype.

The shell is written in Go and compiled to WebAssembly by the Go toolchain. It never
touches its host: files live in memory, and a command is either a shell builtin
or a Go function registered by the embedder. Anything else is refused.

## Layout

| Path | Role |
|---|---|
| `vfs/` | The `FileSystem` interface the shell works on, and `Memory`, its in-memory implementation with a byte quota |
| `shell/` | Shell session: runs scripts, routes commands, records what ran |
| `commands/` | `cat`, `ls`, `grep`, `sed`, `awk`, `diff`, `xargs`, `find`… written in Go on top of `vfs` |
| `wasi/` | WASI preview 1 over the files of the shell, for the WebAssembly modules scripts run |
| `api/` | JSON requests and responses around a session |
| `cmd/hardness-wasm/` | The WebAssembly module (`wasip1` reactor, capped at 512 MiB) |
| `web/hardness.js` | JavaScript host for the module, on the calling thread (browsers and Node) |
| `web/hardness-async.js` | `HardnessWorker`: the same API with promises, the module in a Web Worker |
| `web/hardness-worker.js` | The worker script started by `HardnessWorker` |
| `hostcmd/` | Types of the commands the shell hands to its host |
| `remote/` | HTTP handler that serves such commands from a server |
| `web/remote-commands.js` | Their client, for the browser |
| `web/stores.js` | Stores that persist the files: `LocalStorageStore`, `IndexedDBStore`, `MemoryStore` |
| `web/opfs.js` | The files of a `HardnessWorker` kept by its worker in the origin private file system |
| `web/zip.js` | `zipDirectory`: a folder of the filesystem as a zip archive |
| `web/tools.js` | Tool definitions for a model, and their mapping to the module |
| `web/` | The demo page |
| `demo/` | Demo server: static files and an LLM relay built on `genai` |
| `mcp/` | MCP server, a Go module of its own: `wasmhost` runs the module under wazero, `server` gives each MCP session one, `cmd/hardness-mcp` is the command |
| `third_party/mvdan-sh/` | Patched copy of `mvdan.cc/sh/v3` v3.13.0 |

## Usage

```sh
make build   # writes web/hardness.wasm, needs Go 1.25 or later
make test    # Go tests, then the module under Node
make test-browser   # the Web Worker mode, in a headless Chromium
make check-types    # the TypeScript declarations, needs tsc
make lint           # go vet and golangci-lint
make fuzz           # each fuzzer for 30 s, or FUZZTIME=5m make fuzz
make check-size     # the module against its size budget
make check-fork     # third_party/mvdan-sh against upstream and its patch
goreleaser release --snapshot --clean   # what a release builds, in dist/
make demo    # http://127.0.0.1:8787, or ADDR=127.0.0.1:9000 make demo
```

The API of the demo only answers pages it served itself, on `localhost` or a
loopback address. Behind a tunnel or a proxy, name the host the browser uses:
`HOSTS=my-tunnel.example make demo`.

The demo reads the model provider from `.env`; copy `.env.dist` and fill it.
Without a provider the page still works, minus the chat.

From a page, with the module in a Web Worker:

```js
import { HardnessWorker } from "./hardness-async.js";

const hardness = await HardnessWorker.start();
await hardness.writeFile("data.txt", "b\na\n");
const result = await hardness.exec("sort data.txt | head -n 1");
// { stdout: "a\n", stderr: "", exit_code: 0, cwd: "/home/user", commands: [...] }

await hardness.interrupt(); // stops a running script
```

`interrupt()` kills the worker and starts a new one. The files and the working
directory come back as the last completed call left them, so the writes of the
interrupted script are rolled back. Shell variables and functions are lost.

### MCP server

`hardness-mcp` gives each MCP client a shell of its own. The server runs the
same WebAssembly module as the browser, one instance per session, so a
session has its own files, variables and memory, and a script that takes all
that memory crashes its session only.

Each release on GitHub has binaries for Linux, macOS and Windows, with the
policies of `mcp/policies/`, and an image on ghcr.io:

```bash
docker run -i --rm ghcr.io/bornholm/hardness-mcp                 # one session on stdin and stdout
docker run -i --rm ghcr.io/bornholm/hardness-mcp -policy /etc/hardness/restrictive.json
docker run --rm -p 8080:8080 -e HARDNESS_MCP_TOKEN=... \
  ghcr.io/bornholm/hardness-mcp -http 0.0.0.0:8080               # sessions over HTTP
```

An MCP client that starts its servers itself runs the first command. From
the sources:

```bash
make build-mcp                                  # → ./hardness-mcp, the module inside
./hardness-mcp                                  # one session on stdin and stdout
./hardness-mcp -http 127.0.0.1:8080             # sessions over streamable HTTP
./hardness-mcp -policy mcp/policies/default.json -audit audit.jsonl
```

It has two tools: `exec` runs a script and returns its output, exit code and
the commands that were refused; `list_commands` tells what a script may run.

The policy file sets the limits of every session. `shell` holds the fields of
`Config` described in `web/hardness.d.ts`; a field left out keeps its default,
and an unknown field is an error.

```json
{
  "shell": { "timeout_ms": 30000, "max_commands": 5000, "deny": ["rm"] },
  "memory_bytes": 268435456,
  "max_sessions": 16,
  "exec_per_minute": 120,
  "session_timeout": "30m",
  "modules": [{ "name": "jq", "description": "JSON processor", "path": "jq.wasm" }],
  "module_memory_bytes": 134217728
}
```

`modules` adds WebAssembly modules as commands, read from paths relative to
the policy file: see [Running WebAssembly modules](#running-webassembly-modules).

Over HTTP the server refuses to listen on an address other machines reach
unless `HARDNESS_MCP_TOKEN` holds the bearer token clients must send. A request
without it gets 403, not 401: MCP clients take 401 for a request to start
OAuth, which this server does not do.

The module is compiled to machine code at start, which takes one to three
seconds. `-cache-dir` keeps the result for the next start, by default in the
cache directory of the user. The image has no such directory: mount a volume
and pass `-cache-dir` to keep the cache there. It
speaks plain HTTP: put TLS in front of it. `-audit FILE` appends one JSON line
per script, `-audit -` writes them to stderr.

A Go program can use the packages directly: `wasmhost.Engine` and `Instance`
to run sessions with a memory cap, `server.New` to serve them, with commands
of its own in `Options.Commands`.

[docs/threat-model.md](docs/threat-model.md) says what the sandbox promises
and what it leaves to the operator.

### Packages and versions

From Go, import `github.com/bornholm/hardness/api`. A `Session` can be shared
between goroutines: it handles its requests one after the other.

From JavaScript, `package.json` names what the package exports, each with its
TypeScript declarations:

| Import | File |
| --- | --- |
| `@bornholm/hardness` | `web/hardness.js` |
| `@bornholm/hardness/worker` | `web/hardness-async.js` |
| `@bornholm/hardness/stores` | `web/stores.js` |
| `@bornholm/hardness/remote-commands` | `web/remote-commands.js` |
| `@bornholm/hardness/hardness-worker.js` | the script of the Web Worker |
| `@bornholm/hardness/hardness.wasm` | the module |

`zip.js`, `tools.js` and `app.js` belong to the demo and are not exported.

The JSON requests and the functions of the module carry one version number,
`api.ProtocolVersion` in Go and `PROTOCOL_VERSION` in JavaScript. `Hardness.load`
refuses a module of another version, and the module refuses a request of
another version. Both happen when a browser has cached one of the two files of
an earlier release.

The content of the files does not travel in JSON, where it would take about
16 times its size in the memory of the module. The `snapshot` and `changes`
requests describe the files and give their sizes; `read_chunk` reads a file
1 MiB at a time, the bytes coming back beside the JSON. A restore is
`restore_begin` with the description, `restore_write` for each part, then
`restore_commit`, which puts the new files in place of the old ones at once:
until then the session keeps its own. `Hardness.snapshot()`, `changes(since)`
and `restore(snapshot)` do these steps in JavaScript, `api.ReadSnapshot`,
`api.ReadChanges` and `api.Restore` in Go.

### Keeping the files

The in-memory filesystem records which paths change. After each call, the
worker hands the page what that call changed, and `HardnessWorker` forwards it to
a store:

```js
import { HardnessWorker } from "./hardness-async.js";
import { IndexedDBStore } from "./stores.js";

const hardness = await HardnessWorker.start({ store: new IndexedDBStore("my-workspace") });
```

The files of the store are loaded at start, and each change is written as it
happens. `stores.js` has three stores:

| Store | Holds | Notes |
|---|---|---|
| `IndexedDBStore(name)` | the browser's quota for the site | one record per file, one transaction per set of changes |
| `LocalStorageStore(prefix)` | about 5 MB | one key per file |
| `MemoryStore()` | the page's memory | for tests |

A store is any object with three methods, so another backend, a server for
instance, is a matter of writing them:

```js
const store = {
  async load() {},         // { cwd, entries } or null when nothing is saved
  async apply(changes) {}, // { cwd, removed: [path], upserts: [entry] }
  async clear() {},
};
```

An entry is `{ path, is_dir, size, data, mode, mod_time }`, `data` being base64. A removed
path stands for everything below it, and removals come before upserts. The
filesystem in memory stays the reference and the store follows it: a change is
saved after the call that made it returns, not before. When a write fails,
`onStoreError` is called and the store is rewritten in full at the next change.

`HardnessWorker` also keeps its own copy of the files, which is what `interrupt()`
restarts from. `hardness.snapshot()` returns it and
`HardnessWorker.start({ snapshot })` starts from one. `trackChanges: false` turns
all of this off: no store, and an interrupt starts from an empty filesystem.

#### In the origin private file system

The worker can keep the files itself, in the origin private file system
(OPFS) of the browser:

```js
const hardness = await HardnessWorker.start({ opfs: "my-workspace" });
```

After each call that changed files, the worker writes the changes to OPFS
before it answers. The page keeps no copy of the files, and a worker started
again, after a reload, an `interrupt()` or a crash, finds them as the last
completed call left them. A write cut short leaves the files of the call
before: the list of the files goes in one of two slots in turn, after the
content, and the newer slot that reads back whole wins.

A Web Lock gives the files of a name to one worker at a time. A second tab
that asks for the same name fails to start with an `OPFSBusyError`, instead of
overwriting the first one's files. When the list of the files is there but
cannot be read, the start fails too, rather than start from empty files and
drop the saved ones at the next change.
`deleteOPFSFiles(name)` deletes them once no worker holds them. `onChanges`
still gets each set of changes, and `onStoreError` a failed write, after which
the next call writes all the files again. `opfs` goes with neither `store`
nor `snapshot`; leave `trackChanges` out, or `false`: `snapshot()` then gives
no files, and the working directory only when `onChanges` is given.

### Adding commands

The commands of `commands/` are compiled into the module. The host can add
others: the shell calls the host and waits for the result. A host command gets
its arguments and its standard input and returns what it printed. It does not
see the files, so `cat data.csv | tool` works and `tool data.csv` does not.

In JavaScript, with `Hardness`:

```js
const hardness = await Hardness.load(wasmURL, {
  commands: {
    upper: {
      description: "Upper-case the input", // shown by help
      stdin: true,                         // the command reads its input
      run: ({ args, stdin, cwd }) => ({ stdout: new TextDecoder().decode(stdin).toUpperCase() }),
    },
  },
});
```

`run` must be synchronous. Leave `stdin` off for a command that does not read
its input: the shell reads the input to the end before the call, which would
empty the input of a `while read` loop around the command.

On a server, package `remote` serves commands over HTTP:

```go
handler := remote.NewHandler(remote.Options{Commands: []remote.Command{{
	Info: hostcmd.Info{Name: "upper", Description: "Upper-case the input", Stdin: true},
	Run: func(ctx context.Context, call hostcmd.Call) hostcmd.Result {
		return hostcmd.Result{Stdout: bytes.ToUpper(call.Stdin)}
	},
}}})
mux.Handle("/api/commands/", http.StripPrefix("/api/commands", handler))
```

and `HardnessWorker` adds them to the shell:

```js
const hardness = await HardnessWorker.start({ remoteCommands: "/api/commands" });
```

The worker sends a synchronous request and waits, so the page stays responsive
and other calls to the shell queue behind it. A request is given up after 30
seconds (`remoteCommands: { url, timeout }`), and `interrupt()` abandons it:
the server sees the request end through the context of the call. The timeout
of the shell cannot cut a request short, it only applies once the server has
answered.

Whoever drives the shell picks the arguments and the input of these commands.
With a model in that seat, the server must treat them as untrusted. The demo
server has two: `sha256sum`, and `fetch URL`, which downloads a public URL and
refuses the addresses of the server's own machine and private network. `fetch`
gives a model a way out of the sandbox: what it reads on a page can tell it to
send the files elsewhere. Start the demo with `-fetch=false` to leave it out.

A host command cannot take the name of a compiled-in command. It goes through
the same `Allow` policy and shows up in the command records like any other.

To hand files to the user, `readBytes(path)` returns the content of any file as
a `Uint8Array`, and `zipDirectory(hardness, path)` from `zip.js` resolves to a
`Blob` holding a folder as a zip archive.

`Hardness` in `hardness.js` has the same methods without promises and runs the
module on the calling thread. It also works in Node:

```js
import { Hardness } from "./hardness.js";

const hardness = await Hardness.load(new URL("./hardness.wasm", import.meta.url));
const result = hardness.exec("echo hello | tr a-z A-Z");
```

From Go:

```go
sh, _ := shell.New(shell.Options{Allow: func(name string) bool { return name != "rm" }})
commands.Register(sh)
res := sh.Run(ctx, `echo hello | tr a-z A-Z`)
```

### Running WebAssembly modules

A command can also be a WebAssembly module built for WASI preview 1, such as
a Go program built with `GOOS=wasip1 GOARCH=wasm`, or a Rust or C one built for
`wasm32-wasip1`. Unlike a host command, a module sees the files of the shell:
`jq . data.json` works. It sees nothing else. It gets its arguments, the
exported variables, the files of the session (with `/` and the working
directory as its preopened directories), the time of day and random bytes. It
has no network, no file of the machine and no other process.

```js
const hardness = await Hardness.load(wasmURL, {
  modules: { jq: { description: "JSON processor", source: new URL("./jq.wasm", import.meta.url) } },
});
```

`source` is a URL, the bytes of the module or a `WebAssembly.Module`.
`HardnessWorker.start` takes the same option. Under the MCP server, the policy
file lists them, and `wasmhost.EngineOptions.Modules` does in Go.

A script also runs a module it holds as a file, once made executable:
`chmod +x tool.wasm && ./tool.wasm`. That is the command `wasm` as far as the
policy goes: `"deny": ["wasm"]` refuses them, and leaves the modules of the
host alone.

The host runs the module: the engine of the browser in a page, wazero under the
MCP server. It runs at native speed, not interpreted inside the shell. Every
WASI call of the module comes back to the shell, which serves it from its files
in Go, so that the browser and the server behave the same. A module gets its
standard input whole before it starts, up to 16 MiB, and writes its output as
it runs, so modules work in pipelines.

The module sees the root of the shell's files and its working directory,
preopened as `/` and `.`, plus each directory at the root under its own name.
That last part is for programs built on wasi-libc, C, C++ and Rust ones: such
a program takes `/` for its working directory, so `getcwd()` and Python's
`os.getcwd()` return `/`, and resolves a relative path in `.` unless its first
name is that of a directory at the root: `tmp/x` then means `/tmp/x`. Go
programs use `$PWD` and are not affected. CPython 3.15 built for WASI runs with
its standard library copied under `/usr/local/lib/python3.15`, about 13 MB:
files, pipes, `json`, `csv`, `hashlib` and the like work, sockets do not, and
that build has no `sqlite3`.

The deadline of the script stops a module at its next WASI call. Under the MCP
server, wazero also stops one that computes without calling WASI. In a page it
cannot be stopped: `HardnessWorker` restarts its worker when a call outlasts
`timeout_ms` by more than 5 seconds, as `interrupt()` does, and `Hardness`,
which runs on the calling thread, stays blocked.

`shell.Options.FS` takes any `vfs.FileSystem`. `vfs.Memory` is the only
implementation so far. A filesystem that also implements `vfs.ChangeTracker`
can be followed by a store.

## What the shell enforces

A host sets the limits below with a `Config`: the `config` option of
`Hardness.load` and `HardnessWorker.start`, `api.Config.Options()` in Go, the
policy file of the MCP server.

- `allow` lists the only commands scripts may run, `deny` commands they may
  not. `help` lists what is left. `max_commands` bounds the commands one
  script starts, `max_script_bytes` its size, and `blocked` refuses scripts
  that contain a text, which is a filter and not a protection.
- The files are bounded in size (`max_file_bytes`, 64 MiB) and in number
  (`max_files`, 100 000). As on Linux, a path has at most 4095 bytes and a
  name 255, and the full paths of all the files and directories take at most
  16 MiB together (`vfs.MemoryOptions.MaxPathBytes`): a snapshot lists every
  path, and a deep tree would otherwise make it grow with the square of its
  depth.

- Unknown commands exit with 127, commands refused by `Options.Allow` with 126.
  Both are listed as `blocked` in `Result.Commands`.
- A script is stopped after `Options.Timeout` (10 s by default). The result
  then has exit code 124 and `timed_out` set, whatever the script printed
  before: a pipeline cut short never passes for one that ran to its end.
- Output is cut at `Options.MaxOutput` per stream, the filesystem at its quota.
- A script that makes a value grow without end is stopped with an error, not
  by the timeout: one variable or one command substitution over
  `Options.MaxValueBytes` (16 MiB), one brace expansion or one array over
  `Options.MaxWords` (200 000), calls of functions, `eval`, `source` and
  scripts nested over `Options.MaxDepth` (64).
- `sort` and `tail` hold lines in memory, up to `commands.Options.MaxSortBytes`
  (64 MiB), and print nothing beyond that. The other commands read their
  input as a stream, one line of at most 16 MiB at a time.
- The limits above are per value, and a script can hold many values. The
  WebAssembly module therefore has a cap on its whole memory, 512 MiB. A
  script that reaches it crashes the module: `Hardness` throws and must be
  loaded again, `HardnessWorker` restarts by itself with the files of the
  last completed call. A Go program that embeds the shell has no such cap.
- The traps and the options a script sets with `set` end with it. Variables,
  functions and the working directory stay for the next script.
- A panic in the interpreter or in a command ends the script with an error.
- Background jobs (`&`) and process substitution (`<(...)`) are refused before
  the script starts.
- A host command cannot take the name of a command of the shell or of a
  builtin of the interpreter, such as `echo`.

## Known limits

- With a store, the page holds a second copy of the files, in base64, next to
  the one in the module. Fine for a few megabytes, wasteful beyond: the
  `opfs` option keeps none.
- Host commands get their whole input before they start and return their
  whole output when they end: no streaming. WebAssembly modules get their
  whole input too, and stream their output.
- A WebAssembly module sees no symbolic link, no hard link and no socket, and
  its files have one owner. A module compiled from a file of the session is
  kept for the next run, 16 of them at most.
- Script files run with `sh file`, `bash file` or, once `chmod +x`, by their
  path. They run in this same interpreter as a child shell: exported variables
  go in, nothing comes back. A file that asks for another interpreter, python
  for instance, is refused.
- Commands cover common options only. `commands/testdata/scripts.txt` lists
  what is checked against GNU coreutils, grep, sed, awk, diffutils and
  findutils: 844 command lines whose output and exit code are the same. Patterns are POSIX ones,
  basic or extended, without backreferences. `sed` has the commands `s`, `y`,
  `p`, `d`, `q` and blocks, with line, `$`, regular expression and range
  addresses. `ls` marks directories with a slash, as `ls -p` does. `awk` is
  POSIX awk without the extensions of gawk; `for (k in a)` lists the keys in
  sorted order. `awk` and `xargs` run their commands through the shell, under
  its policy; `print | "cmd"` runs `cmd` when the stream is closed, on all
  that was printed to it. `date` works in UTC only.
- There is no network and no process spawning. A tool comes in as a
  WebAssembly module, which a script can also bring as a file.
- Two tabs of the demo on the same store overwrite each other's files: the
  demo does not use the `opfs` option yet. The conversation is not saved.
- The files live in the memory of the module, OPFS or a store holding a copy
  that follows them. The interpreter calls the filesystem synchronously, and
  OPFS opens files and lists directories asynchronously: backing a
  `vfs.FileSystem` with it would take `SharedArrayBuffer`, so a cross-origin
  isolated page, and a trip between two workers for each `stat`.
- `read` cannot be interrupted while it waits on a pipe.
- `declare -i` is refused, as upstream: `declare -i n; n='2*3'` does not
  evaluate the value. `n=$((2*3))` does.
- Arithmetic matches Bash on the cases of `shell/testdata/arithmetic.tsv`,
  where a test checks the expected output and exit code against bash itself.
  An expression that Bash would only refuse when it evaluates it, such as
  `$(( 1 + ))`, is a syntax error of the whole script here, with exit code 2.
  Messages are worded differently, and an index before the first element,
  which reads as 0, prints none. The key of an associative array written as
  an expression loses its spaces, `m[1 + 1]` names the key `1+1`, and a key
  that holds a single quote is refused in arithmetic.

## Changes to mvdan.cc/sh

`third_party/mvdan-sh` holds the `syntax`, `expand`, `pattern`, `fileutil`,
`interp` and `internal` packages of v3.13.0, without their tests, with
`third_party/mvdan-sh.patch` applied. `scripts/fork-mvdan.sh` checks that,
rewrites the patch after an edit, and rebuilds the tree from another upstream
version. They are
packages of this module, imported as
`github.com/bornholm/hardness/third_party/mvdan-sh/...`, so that a program
that depends on hardness gets them: a `replace` directive would only apply
inside this repository. The interpreter is changed so that it runs without an
operating system:

- pipes, heredocs and herestrings use `io.Pipe` instead of `os.Pipe`, and
  standard input is an `io.ReadCloser` instead of an `*os.File`;
- `interp.Dir` no longer checks the directory on the host;
- file access checks always go through the stat handler (`os_virtual.go`), and
  the dependencies on `golang.org/x/sys` and `golang.org/x/term` are gone;
- `test -ef` compares `FileInfo.Sys()` values;
- `help` is no longer a reserved builtin, so the host can provide it;
- `interp.Limits` bounds the size of a variable and of a command
  substitution, the words of a brace expansion, the length of an array and the
  depth of calls, none of which upstream bounds;
- a redirection the interpreter does not support, such as `>&7`, is an error
  where upstream panics, and a panic on the left side of a pipe ends the
  script instead of the program;
- `Runner.EndScript` forgets the traps and the `set` options of a script;
- the parser refuses a script nested more than 256 levels deep
  (`syntax.MaxNesting`). A chain of `|` or `&&` counts one level per
  command, a flat arithmetic chain such as `1+1+...` one level per 8
  operators, and a parenthesis or the index of an array two levels: 124
  nested parentheses hold, and a flat chain of 2048 operators. Measured in
  Node with half the default stack of V8, once a first script has grown the
  Go stack of the module, every construction is refused before the engine
  runs out of stack;
- in an arithmetic expression, the value of a variable is evaluated as an
  expression, as Bash does: `x='1+2'; echo $((x))` prints 3 where upstream
  prints 0. A value that holds `$` or a backquote is an error, even in the
  index of an array, where Bash runs the command substitution it finds. An
  expression that nests, through such values, more than 256 levels deep stops
  the script, and so does a command whose expressions read more than 256 KiB
  of values:
  `v1='v0+v0'; v2='v1+v1'; ...` would otherwise double the work at each
  level, within one command that the deadline cannot interrupt. A flat chain
  is evaluated in a loop. `a ? b : c` picks `b` for any `a` other than 0, not
  only 1;
- arithmetic follows Bash where upstream does not. `$(( $a * 2 ))` expands
  `$a` before it parses the expression, so `a='1+2'` gives 5. `0x10`, `010`,
  `2#101` and `64#_` are numbers in their base. `let "x=1+1"` and
  `(( $n = 4 ))` assign. `a[1]`, `m[key]` and `a[-1]` are read, assigned and
  incremented as elements, and `&&` and `||` evaluate their right side only
  when it can change the result. `a[-1]=x` and `a+=([0]=x)` assign the element
  they name. `[[ x -eq 3 ]]` evaluates both sides, and
  `[ abc -eq 0 ]` prints "integer expression expected" and returns 2. An error
  in `$((...))` or in the index of an assignment stops the script with 1, as
  Bash does; in `((...))` and `let` it returns 1 and the script goes on. An
  index past the limit on the length of an array is an error before the array
  grows.

## Licence

hardness is under the MIT licence, see `LICENSE`. The copy of mvdan.cc/sh in
`third_party/mvdan-sh` keeps its own, BSD-3-Clause, in
`third_party/mvdan-sh/LICENSE`. The WebAssembly module contains that code, so
whoever distributes `hardness.wasm` distributes both notices with it.
