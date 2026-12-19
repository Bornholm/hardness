# MCP server

`hardness-mcp` gives each MCP client a shell of its own. It runs the same
WebAssembly module as the browser, one instance per session. Each session has
its own files, variables and memory, and a script that takes all that memory
crashes its own session only.

## Running it

Each GitHub release has binaries for Linux, macOS and Windows, with the
policies of `mcp/policies/`. The image is on ghcr.io:

```bash
docker run -i --rm ghcr.io/bornholm/hardness-mcp                 # one session on stdin and stdout
docker run -i --rm ghcr.io/bornholm/hardness-mcp -policy /etc/hardness/restrictive.json
docker run --rm -p 8080:8080 -e HARDNESS_MCP_TOKEN=... \
  ghcr.io/bornholm/hardness-mcp -http 0.0.0.0:8080               # sessions over HTTP
```

An MCP client that starts its servers itself runs the first command.

From the sources:

```bash
make build-mcp                                  # writes ./hardness-mcp, the module inside
./hardness-mcp                                  # one session on stdin and stdout
./hardness-mcp -http 127.0.0.1:8080             # sessions over streamable HTTP
./hardness-mcp -policy mcp/policies/default.json -audit audit.jsonl
```

The server has two tools. `exec` runs a script and returns its output, its
exit code and the commands it refused. `list_commands` says what a script may
run.

## Policy file

The policy file sets the limits of every session. `shell` holds the fields of
`Config`, described in `web/hardness.d.ts` and in [limits.md](limits.md). A
field left out keeps its default. An unknown field is an error.

```json
{
  "shell": { "timeout_ms": 30000, "max_commands": 5000, "deny": ["rm"] },
  "memory_bytes": 268435456,
  "max_sessions": 16,
  "exec_per_minute": 120,
  "session_timeout": "30m",
  "modules": [{ "name": "jq", "description": "JSON processor", "path": "jq.wasm" }],
  "module_memory_bytes": 134217728,
  "base": [{ "path": "/usr/local/lib", "archive": "python-lib.tar.gz" }]
}
```

`modules` adds WebAssembly modules as commands. `base` unpacks tar archives,
gzipped or not, into the base of every session: files the shell reads and
can't change, outside the quotas of the session. Both take paths relative to
the policy file. The base counts in `memory_bytes`. See
[wasi-modules.md](wasi-modules.md).

numpy and pandas come as a second base, next to the standard library of
CPython. Python loads them into its own memory, so `module_memory_bytes`
needs room for them on top of the data:

```json
{
  "memory_bytes": 536870912,
  "modules": [{ "name": "python3", "path": "python.wasm" }],
  "module_memory_bytes": 536870912,
  "base": [
    { "path": "/usr/local/lib", "archive": "python-lib-compiled.tar.gz" },
    { "path": "/usr/local/lib", "archive": "python-data.tar.gz" }
  ]
}
```

The server compiles a library at its first load and keeps the 160 it compiled
last in memory, not in `-cache-dir`. The first `import pandas` after a start
takes some twenty seconds more.

## Over HTTP

The server refuses to listen on an address other machines reach unless
`HARDNESS_MCP_TOKEN` holds the bearer token clients must send. A request
without it gets 403, not 401, because MCP clients take a 401 as a request to
start OAuth, which this server doesn't do.

The server speaks plain HTTP. Put TLS in front of it.

## Start time and audit

The server compiles the module to machine code at start, which takes one to
three seconds. `-cache-dir` keeps the result for the next start, by default in
the user's cache directory. The image has no such directory, so mount a volume
and pass `-cache-dir` to keep the cache there.

`-audit FILE` appends one JSON line per script. `-audit -` writes them to
stderr. Each line gives the duration of the call and of each command, in
`duration_ms`.

## From Go

A Go program can use the packages directly. `wasmhost.Engine` and `Instance`
run sessions with a memory cap. `server.New` serves them, with extra commands
in `Options.Commands`.

[threat-model.md](threat-model.md) says what the sandbox promises and what it
leaves to the operator.
