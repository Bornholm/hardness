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

## Tested programs

### CPython

CPython 3.15 built for WASI runs once its standard library is in the shell's
files, under `/usr/local/lib/python3.15`. That is about 13 MB and 600 files,
restored in about 120 ms in Node.

```sh
python3 -c 'import sys; print(sys.version)'
```

Files, pipes, environment variables, exit codes, `json`, `csv` and `hashlib`
work. Sockets don't. The build tested has no `sqlite3` module.

### SQLite

The `sqlite3` shell builds with wasi-sdk from the amalgamation. WASI has no
`popen`, so a header that makes it fail goes in with `-include`:

```c
/* nopopen.h */
#include <errno.h>
#include <stdio.h>
static inline FILE *popen(const char *cmd, const char *mode) {
  (void)cmd;
  (void)mode;
  errno = ENOSYS;
  return NULL;
}
static inline int pclose(FILE *f) {
  (void)f;
  return -1;
}
```

```sh
$SDK/bin/clang --target=wasm32-wasip1 --sysroot=$SDK/share/wasi-sysroot -O2 \
  -include nopopen.h -o sqlite3.wasm shell.c sqlite3.c \
  -DSQLITE_THREADSAFE=0 -DSQLITE_OMIT_LOAD_EXTENSION -DSQLITE_OMIT_WAL \
  -DSQLITE_NOHAVE_SYSTEM \
  -D_WASI_EMULATED_SIGNAL -D_WASI_EMULATED_PROCESS_CLOCKS -D_WASI_EMULATED_GETPID \
  -lwasi-emulated-signal -lwasi-emulated-process-clocks -lwasi-emulated-getpid
```

The result is 1.7 MB. SQLite 3.55 then works on the shell's files:

```sh
sqlite3 notes.db 'create table notes(title text); insert into notes values ("one")'
sqlite3 -json notes.db 'select * from notes'
printf 'a,b\n1,2\n' > in.csv && sqlite3 data.db '.import --csv in.csv t'
```

Databases persist across calls and through a snapshot. A failed transaction
leaves the file as it was. `.system` and `.shell` are not available, and
`readfile('/etc/passwd')` reads nothing.
