# Embedding

## From Go

The shell itself:

```go
sh, _ := shell.New(shell.Options{Allow: func(name string) bool { return name != "rm" }})
commands.Register(sh)
res := sh.Run(ctx, `echo hello | tr a-z A-Z`)
```

`shell.Options.FS` takes any `vfs.FileSystem`. `vfs.Memory` is the only
implementation so far. A store can follow a filesystem that also implements
`vfs.ChangeTracker`.

The JSON requests and responses are in `github.com/bornholm/hardness/api`. A
`Session` can be shared between goroutines and handles its requests one after
the other.

To run sessions in the WebAssembly module under wazero, with a memory cap, see
[mcp.md](mcp.md).

## From JavaScript

`package.json` names what the package exports, each with its TypeScript
declarations:

| Import | File |
| --- | --- |
| `@bornholm/hardness` | `web/hardness.js` |
| `@bornholm/hardness/worker` | `web/hardness-async.js` |
| `@bornholm/hardness/stores` | `web/stores.js` |
| `@bornholm/hardness/remote-commands` | `web/remote-commands.js` |
| `@bornholm/hardness/hardness-worker.js` | the script of the Web Worker |
| `@bornholm/hardness/hardness.wasm` | the module |

`zip.js`, `tools.js` and `app.js` belong to the demo and aren't exported.

See [browser.md](browser.md) for their use.

## Protocol version

The JSON requests and the functions of the module carry one version number,
`api.ProtocolVersion` in Go and `PROTOCOL_VERSION` in JavaScript.
`Hardness.load` refuses a module of another version, and the module refuses a
request of another version. That happens when a browser has cached one of the
two files from an earlier release.

## File contents

File contents don't travel in JSON, where they would take about 16 times
their size in the memory of the module.

- `snapshot` and `changes` describe the files and give their sizes.
- `read_chunk` reads a file 1 MiB at a time. The bytes come back beside the
  JSON.
- A restore is `restore_begin` with the description, `restore_write` for each
  part, then `restore_commit`. The commit swaps the new files in at once.
  Until then the session keeps its own.

`Hardness.snapshot()`, `changes(since)` and `restore(snapshot)` do these steps
in JavaScript. In Go, `api.ReadSnapshot`, `api.ReadChanges` and `api.Restore`
do them.

`restore` takes the content of each file as base64 in `data`, or as a
`Uint8Array` in `bytes`, which saves the encoding.
