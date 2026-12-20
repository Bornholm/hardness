# WebAssembly modules

A script can run a WebAssembly module built for WASI preview 1 as a command.
That covers Go programs built with `GOOS=wasip1 GOARCH=wasm`, and C, C++ or Rust
programs built for `wasm32-wasip1`.

A module sees the files of the shell, so `jq . data.json` works. A host
command doesn't, see [commands.md](commands.md). Nothing else reaches the
module. It gets its arguments, the exported variables, the files of the
session, the time of day and random bytes. It has no network, no file of the
machine and no other process.

## Adding a module

In a page or in Node:

```js
const hardness = await Hardness.load(wasmURL, {
  modules: { jq: { description: "JSON processor", source: new URL("./jq.wasm", import.meta.url) } },
});
```

`source` is a URL, the bytes of the module or a `WebAssembly.Module`.
`HardnessWorker.start` takes the same option.

## Loading a module on first use

`Hardness.load` fetches and compiles every module before the shell starts. A
module marked `lazy: true` waits until a script runs it. The shell knows its
name from the start, so `command -v`, `which` and `help` list it.

```js
const hardness = await Hardness.load(wasmURL, {
  modules: { jq: { source: new URL("./jq.wasm", import.meta.url), lazy: true } },
});
await hardness.prepare(script);
hardness.exec(script);
```

The shell waits for a command it runs, and `fetch` cannot finish while it
waits. `prepare(script)` fetches and compiles the lazy modules whose names
appear in the script as words of their own, wherever they are. A variable
named `file` or a comment that mentions `tar` also fetches
`hardness-tools.wasm`. `HardnessWorker` calls it before
each `exec`, and keeps the modules it compiled for the workers that replace
it.

A script can still run a module `prepare` missed, one whose name it builds
for example: `t=j; t=${t}q; $t`. In a worker, `exec` then fetches it with a synchronous request.
Under Node it reads a `file:` URL from disk. On the main thread of a page it
also fetches it synchronously, which blocks the page. Where it cannot load the
module, the command fails with a message that names it.

Names given the same source share one fetch and one compilation.
`loadModules(names)` loads lazy modules ahead of time, all of them without
`names`.

## The tools module

`hardness-tools.wasm` ships next to `hardness.wasm`, in each release and in
the npm package. It runs `unzip`, `zip`, `tar`, `gzip`, `gunzip`, `zcat`,
`file`, `od`, `xxd` and `base64`, and picks the command from the name it is
run by. TinyGo builds it, which makes it 1.1 MB, 0.4 MB gzipped, against
4.7 MB with the Go compiler. `hardnessTools()` lists its commands as lazy
modules:

```js
import { Hardness, hardnessTools } from "./hardness.js";

const hardness = await Hardness.load(wasmURL, { modules: hardnessTools() });
```

`hardnessTools(source)` takes the URL of the module, by default
`hardness-tools.wasm` next to `hardness.js`. `hardness-async.js` exports it
too. Spread its result into `modules` to add other modules.

`tools/testdata/scripts.txt` holds 149 command lines whose output and exit
code match Info-ZIP unzip 6.0 and zip 3.0, GNU tar 1.35, gzip, file 5.48 and
coreutils `od` and `base64`, and xxd. The commands cover the common options.
`file` knows about 40 formats. `unzip` and `tar` skip the members whose names
leave the target directory, and refuse symbolic links.

The MCP server lists the same file under each name in its policy, and compiles
it once:

```json
"modules": [
  { "name": "unzip", "path": "hardness-tools.wasm" },
  { "name": "tar", "path": "hardness-tools.wasm" },
  { "name": "file", "path": "hardness-tools.wasm" }
]
```

The MCP server reads its modules from the policy file, with paths relative to
that file. See [mcp.md](mcp.md). In Go, list them in
`wasmhost.EngineOptions.Modules`.

A script can also bring a module as a file and run it once it is executable:

```sh
chmod +x tool.wasm && ./tool.wasm
```

The policy sees such a file as the command `wasm`. `"deny": ["wasm"]` refuses
them and leaves the modules of the host alone. The shell keeps the 16 modules
it compiled last from files, for the next run.

## A base for the files a module needs

A module often needs files of its own, such as the standard library of a
language. These go in the base, below the files of the session. The shell
reads the base and can't change it, and the base stays out of snapshots,
changes, stores, OPFS and quotas.

Each base is a tar archive, gzipped or not, unpacked below a directory:

```js
const hardness = await Hardness.load(wasmURL, {
  modules: { python3: { source: new URL("./python.wasm", import.meta.url) } },
  base: [{ path: "/usr/local/lib", source: new URL("./python-lib.tar.gz", import.meta.url) }],
});
```

`source` is a URL, the bytes of the archive or a `Blob`. `HardnessWorker.start`
takes the same option and loads the archives again in a restarted worker.
Under the MCP server the policy file lists them, see [mcp.md](mcp.md). In Go,
`api.Options.Base` takes any `vfs.FileSystem`, and the `add_base` request
unpacks an archive into the base of a session.

The base works as copy on write:

- writing to a file of the base copies it into the session first, so the
  copy belongs to the session from then on;
- creating a file in a directory of the base creates that directory in the
  session;
- removing or renaming a file or a directory of the base fails with
  "permission denied";
- removing or renaming the copy of a file of the base brings back the file of
  the base;
- a directory of the base copied only to hold new files goes away with the
  last of them;
- a restore replaces the files of the session and leaves the base alone.

The base takes memory in the module, capped at 512 MiB with the rest.

## Libraries a module loads

A module can load libraries with `dlopen` while it runs, as CPython loads the
C extensions of numpy and pandas. A library is a side module of the
[WebAssembly dynamic linking convention](https://github.com/WebAssembly/tool-conventions/blob/main/DynamicLinking.md),
what `clang -shared -fPIC` builds for `wasm32-wasip1`, usually named `.so`.

The module reads the library and the libraries it needs from the files of
the shell, so they live in a base or in the session like any file. The host
then links the library into the running module: same memory, same table of
functions. Its symbols resolve against the module, then against the
libraries loaded before, in that order. A function that no library defines
yet resolves at its first call, so two libraries may call each other.

`scripts/dylink/dl.c` provides `dlopen`, `dlsym`, `dlerror` and `dlclose`
through the imports `hardness_dl`. Link it into the module with:

```sh
clang --target=wasm32-wasip1 -fvisibility=default -o main.wasm main.c dl.c \
  -Wl,--export-dynamic -Wl,--export-table -Wl,--growable-table \
  -Wl,--export=__stack_pointer -Wl,--export=malloc
```

The functions of libc that the libraries call must be exported too: wasi-libc
hides them. `scripts/wasi-modules.sh` exports all those of `libc.so` from
`python.wasm`, `scripts/dylink/test/build.sh` only the few its tests need.
Build each library with:

```sh
clang --target=wasm32-wasip1 -O2 -fPIC -fvisibility=default -shared \
  -Wl,--allow-undefined -o libfoo.so foo.c
```

`dlopen` looks for the libraries a library needs next to it, then in
`LD_LIBRARY_PATH`, `/usr/local/lib`, `/usr/lib` and `/lib`, and for a library
named without a directory in the same places but the first. Two libraries
may need each other, sharing functions, or data through weak symbols: the
first one linked does not see the data of the other. A library stays loaded until the module ends, and
`dlclose` does nothing. Each run of the module starts without libraries.

A library that fails to load leaves the libraries loaded before as they
were. A symbol they wait for, weak or called later, resolves to a library
once it is linked, before its constructors run. A constructor that traps,
or lets an exception out, ends the module, as it would end a process.

Under the MCP server, an exception does not cross a call between libraries
that the host resolved at its first call, as when two libraries need each
other: the module ends there.

C++ libraries throw wasm exceptions in their exnref format:
`-fwasm-exceptions -mllvm -wasm-use-legacy-eh=false`. The libraries share
one tag per name, so a library catches what another throws. The C++ runtime,
`libc++.so`, `libc++abi.so` and `libunwind.so`, comes with
`python-data.tar.gz`. An exception that nothing catches ends the module.

The MCP server keeps the 160 libraries it compiled last for the next runs;
hardness.js compiles a library at each load. A run loads at most 1024
libraries, tries at most 4096 loads, failed or not, of 256 MiB of code in
all, and has a table of a million functions and 1 GiB of data per library. A library needs at most
4096 others, whose names take at most 64 KiB.

The engine must run wasm exceptions in their exnref format for C++
libraries. Node 26 does. Under the MCP server, wazero does from the commit
of hardness's `mcp/go.mod` on: version 1.12.0 corrupts the locals of a
function that catches an exception.

## How a module runs

The host runs the module at native speed. In a page that is the engine of the
browser, under the MCP server it is wazero. Each WASI call comes back to the
shell, which serves it from its files in Go. The browser and the server
therefore behave the same.

A module gets its whole standard input before it starts, up to 16 MiB. It
writes its output as it runs, so modules work in pipelines.

A module sees no symbolic link, no hard link and no socket. Its files have one
owner.

## Paths

The module gets three kinds of preopened directories:

- `/`, the root of the shell's files;
- `.`, the working directory;
- each directory at the root, under its own name, such as `/home` or `/tmp`.

The last kind exists for wasi-libc, the C library of C, C++ and Rust programs.
wasi-libc takes `/` for its working directory and looks a path up in the
preopened directory with the longest matching name. Without a preopen per root
directory, `/` and `.` would tie for every absolute path, and `.` would win.

Three things follow for those programs:

- `getcwd()` returns `/`. So does `os.getcwd()` in Python.
- A relative path goes to the working directory, unless its first name is a
  directory at the root. With `/tmp` present, `tmp/x` means `/tmp/x`.
- A path to a file directly at the root goes to the working directory too:
  from `/home/user`, `/f` means `/home/user/f`. To keep this from mattering,
  the root holds directories only: the shell refuses to create a file there,
  or to move one into it, with "permission denied". A file already at the
  root, restored from a snapshot taken before, can still be read, changed
  and removed by the shell, not by those programs.

The tools module is built by TinyGo, whose library is wasi-libc: it reads
`$PWD` to know its working directory. It asks the host which directories
it preopened, and refuses with "permission denied" any path directly at the
root that is not one of them, rather than reach the same path in the working
directory: a file at the root, such as `zip /a.zip`, or a directory made at
the root since the run started, such as `unzip -d /out` before
`mkdir /out`. The root itself is refused too, as in `tar -cf /tmp/all.tar /`.
When the working directory is the root, nothing is refused.
Programs built by the Go compiler talk to WASI without wasi-libc and are not
affected.

## Deadline

The deadline of the script stops a module at its next WASI call. A module that
computes without calling WASI is a different case:

- under the MCP server, wazero stops it at the deadline;
- `HardnessWorker` restarts its worker once the call outlasts `timeout_ms` by
  5 seconds, as `interrupt()` does;
- `Hardness` runs on the calling thread, which stays blocked.

## Modules in each release

Each release carries modules built for hardness, next to `hardness.wasm`:

| File | What | Size |
|---|---|---|
| `hardness-tools.wasm` | `unzip`, `zip`, `tar`, `gzip`, `file`, `od`, `xxd`... see above | 1.1 MB |
| `python.wasm` | CPython 3.15, with its `sqlite3` and `zlib` modules, loading libraries | 10.3 MB |
| `python-lib.tar.gz` | its standard library, a base for `/usr/local/lib` | 2.9 MB |
| `python-lib-compiled.tar.gz` | the same, each module compiled | 7.6 MB |
| `python-data.tar.gz` | numpy and pandas, a second base for `/usr/local/lib` | 14.9 MB |
| `sqlite3.wasm` | the `sqlite3` shell, SQLite 3.55 | 1.7 MB |
| `jq.wasm` | jq 1.8 | 1.3 MB |
| `modules-licenses.txt` | their licenses | |
| `modules-checksums.txt` | their SHA-256 | |

`scripts/wasi-modules.sh` builds them on Linux x86_64, from sources at pinned
versions, each checked against its SHA-256. `scripts/wasi-modules-test.mjs`
runs them in hardness. The `modules` workflow runs both when the build or
hardness changes, and the release workflow before it publishes. `make modules`
does the same locally.

A page serves its own copy of these files:

```js
const here = (file) => new URL(`./${file}`, import.meta.url);
const hardness = await Hardness.load(here("hardness.wasm"), {
  modules: {
    python3: { source: here("python.wasm") },
    sqlite3: { source: here("sqlite3.wasm") },
    jq: { source: here("jq.wasm") },
  },
  base: [{ path: "/usr/local/lib", source: here("python-lib.tar.gz") }],
});
```

### CPython

CPython looks for its standard library under `/usr/local/lib/python3.15`.
The two archives hold the same library, without the tests, IDLE, tkinter,
venv and ensurepip. They trade load time against the time of each run, as
measured in Node:

| Base | Load | Each `python3 -c 'import json, csv, re, datetime'` |
|---|---|---|
| `python-lib.tar.gz` | 0.6 s | 250 ms |
| `python-lib-compiled.tar.gz` | 2.1 s | 80 ms |

With `python-lib.tar.gz`, Python compiles each module it imports, and writes
the result into `__pycache__` next to it. Below the base, those files land in
the session. `PYTHONDONTWRITEBYTECODE=1` stops that:

```sh
export PYTHONDONTWRITEBYTECODE=1
python3 -c 'import sys; print(sys.version)'
```

Files, pipes, environment variables, exit codes, `json`, `csv`, `hashlib`,
`zlib`, `gzip` and `sqlite3` work. Sockets don't. Set
`PYTHONUNBUFFERED=1` for `onOutput` to get the output of `print` as it comes.

### numpy and pandas

`python-data.tar.gz` is a second base for `/usr/local/lib`, next to the
standard library. It holds numpy 2.5 and pandas 3.1, built as libraries that
CPython loads with `dlopen`, their C++ runtime, and python-dateutil and tzdata
for pandas. Each module comes compiled, as in `python-lib-compiled.tar.gz`.

```js
const hardness = await Hardness.load(here("hardness.wasm"), {
  modules: { python3: { source: here("python.wasm") } },
  base: [
    { path: "/usr/local/lib", source: here("python-lib-compiled.tar.gz") },
    { path: "/usr/local/lib", source: here("python-data.tar.gz") },
  ],
});
```

```sh
python3 - <<'PY'
import pandas as pd
df = pd.read_csv("sales.csv", parse_dates=["month"])
print(df.groupby("city")["sales"].sum())
PY
```

The build leaves out what WASI cannot run:

- numpy has no BLAS and no threads: `numpy.linalg` uses its own routines,
  slower on large matrices;
- numpy has no SIMD;
- pandas cannot map files, so `memory_map=True` fails;
- nothing that needs `ctypes` works, as CPython for WASI has none.

The base takes 60 MB of the memory of the shell, as any base does. Under
Node, `import numpy` takes half a second and `import pandas` one and a half.
The MCP server takes some twenty seconds for the first `import pandas` after
a start, as it compiles the libraries, then five.

### SQLite

The `sqlite3` shell runs on the files of the shell:

```sh
sqlite3 notes.db 'create table notes(title text); insert into notes values ("one")'
sqlite3 -json notes.db 'select * from notes'
printf 'a,b\n1,2\n' > in.csv && sqlite3 data.db '.import --csv in.csv t'
```

Databases persist across calls and through a snapshot. A failed transaction
leaves the file as it was. `.system` and `.shell` are not available, and
`readfile('/etc/passwd')` reads nothing. WASI has no `popen`, so the build
gives the shell one that fails.

The build leaves out write-ahead logging: `pragma journal_mode=wal` keeps the
journal in `delete` mode. The `sqlite3` module of Python uses the same SQLite,
so it reads and writes the same databases:

```sh
python3 -c 'import sqlite3; print(sqlite3.connect("notes.db").execute("select count(*) from notes").fetchone()[0])'
```

### jq

jq comes with its regular expressions, Oniguruma:

```sh
jq -r '.items[] | select(.name | test("^a"; "i")) | .id' data.json
```

It reads the files of the shell, and no other.
