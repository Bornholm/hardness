# Embedding

## From Go

The shell itself:

```go
sh, _ := shell.New(shell.Options{Allow: func(name string) bool { return name != "rm" }})
commands.Register(sh)
res := sh.Run(ctx, `echo hello | tr a-z A-Z`)
```

`shell.Options.FS` takes any `vfs.FileSystem`. `vfs.Memory` keeps the files in
memory. `vfs.Layered` shows a read-only base below another filesystem, with
copy on write. A store can follow a filesystem that also implements
`vfs.ChangeTracker`.

The JSON requests and responses are in `github.com/bornholm/hardness/api`. A
`Session` can be shared between goroutines and handles its requests one after
the other.

`api.Options.FS` is the workspace of a session, the files that snapshots,
changes and restores deal with. `api.Options.Base` holds files shown below
it, read-only, through `vfs.Layered`. Both take any `vfs.FileSystem`, so a
host can pass its own workspace, with its own limits, and its own base. The
`add_base` request unpacks an uncompressed tar archive, sent as its payload,
into the base below `path`. The base created by default has no quota of its
own, so a host that passes requests from untrusted clients filters `add_base`
out, as the MCP server does, or gives a `Base` with its own limits. See
[wasi-modules.md](wasi-modules.md).

The `set_policy` request replaces the `allow`, `deny` and `blocked` lists of
a session that exists. A host that passes requests from clients filters it
out unless those clients are the ones who set the policy: the MCP server
refuses it, so that a model cannot give itself the commands the operator
denied.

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

`app.js`, `terminal.js`, `agent-tools.js`, `zip.js` and `vendor/` belong to
the demo and aren't exported.

See [browser.md](browser.md) for their use.

## Protocol version

The JSON requests and the functions of the module carry one version number,
`api.ProtocolVersion` in Go and `PROTOCOL_VERSION` in JavaScript.
`Hardness.load` refuses a module of another version, and the module refuses a
request of another version. That happens when a browser has cached one of the
two files from an earlier release.

Version 4 adds the import `hardness.output(stream, ptr, len)`. The module
calls it during an exec request that sets `"stream": true`, with what the
script prints: stream 1 for its standard output, 2 for its standard error. A
host that doesn't follow the output can make it do nothing, as the MCP server
does. In Go, `shell.Shell.RunWith` and `api.Options.Output` give the same.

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
