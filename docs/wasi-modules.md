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

Two things follow for those programs:

- `getcwd()` returns `/`. So does `os.getcwd()` in Python.
- A relative path goes to the working directory, unless its first name is a
  directory at the root. With `/tmp` present, `tmp/x` means `/tmp/x`.

Go programs read `$PWD` and are not affected.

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
| `python.wasm` | CPython 3.15, with its `sqlite3` module | 9.3 MB |
| `python-lib.tar.gz` | its standard library, a base for `/usr/local/lib` | 2.9 MB |
| `python-lib-compiled.tar.gz` | the same, each module compiled | 7.6 MB |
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

Files, pipes, environment variables, exit codes, `json`, `csv`, `hashlib` and
`sqlite3` work. Sockets don't. Set
`PYTHONUNBUFFERED=1` for `onOutput` to get the output of `print` as it comes.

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
