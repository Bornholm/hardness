# Threat model

What the sandbox promises, what it does not, and what an operator has to do
for the promises to hold. It covers the shell, the WebAssembly module, the MCP
server in `mcp/` and the remote commands of `remote/`.

## Who is not trusted

The author of the scripts. In practice that is a language model, and a model
repeats what it reads: a file, a web page fetched by a host command or a tool
result can carry instructions. Treat every script as written by whoever wrote
the last thing the model read.

The operator, the host program and the commands it adds are trusted. So is the
WebAssembly runtime: wazero under the MCP server, the engine of the browser
in a page.

## What a script can reach

The module imports clocks, random bytes, a sleep and an output stream for the
messages of the Go runtime from WASI, and two functions of the host,
`host_call` and `host_read`, which run the commands the host added, `output`,
which hands the host what a script prints while it runs, and
`module_run`, `guest_read` and `guest_write`, which run WebAssembly modules.
It is given no directory, no socket, no environment variable and no argument.

A script therefore has:

- the files of its session, which live in the memory of the module;
- the files of the base the host gave, which it reads and cannot change: a
  write copies the file into the session, a removal fails;
- the commands compiled in the module, which only touch those files;
- the commands the host added, which do whatever their code does;
- WebAssembly modules, those of the host and those a script writes as files.
  The host runs them in a sandbox of their own, and every function they
  import is a WASI call served by the shell from the files of the session,
  or one of the four functions of `hardness_dl`, which load libraries. They
  import nothing else: a module that asks for another import does not
  start. The policy name of a module file is `wasm`.
- libraries a module loads, from the files it can read. A library runs
  inside the module that loads it, with its memory and its limits, and
  imports what the module exports or WASI. A library that asks for another
  import does not load. A library is a module file too: the policy names
  only the module that runs, not the libraries it loads.

It has no process to start, no file of the machine to open and no network,
unless a host command gives it one.

## What is bounded

| Resource | Bound | Where it is set |
| --- | --- | --- |
| Time of one script | `timeout_ms`, exit code 124. Under the MCP server, an instance that has not answered 5 s after it is closed and started again. | `Config` |
| Output | `max_output_bytes` per stream | `Config` |
| Files | `max_file_bytes` of content, `max_files` files and directories | `Config` |
| Paths | 4095 bytes a path, 255 a name, 16 MiB for the paths of all the files of a `vfs.Memory`. A filesystem the host supplies sets its own limits, and a restore into it stages the files without that quota: their content comes from the host. | `vfs.MaxPath`, `vfs.MaxName`, `vfs.MemoryOptions` |
| One value | `max_value_bytes`, `max_words`, `max_depth` | `Config` |
| Memory of a session | `memory_bytes` under the MCP server, 512 MiB in a page | policy file, build |
| Script size, commands started | `max_script_bytes`, `max_commands` | `Config` |
| Nesting of a script | 256 levels of commands, words and expressions, a syntax error past them; one level per command of a `\|` or `&&` chain, per 8 operators of a flat arithmetic chain, two per parenthesis or array index; the values of variables evaluated in an expression included | `syntax.MaxNesting`, `syntax.ArithmChainWeight`, build |
| Arithmetic work of one command | 256 KiB of operands and values of variables read, then the script stops | `expand.MaxArithmWork`, build |
| Index of an array | below `max_words` for an indexed array, checked before the array grows, in arithmetic as in `a[i]=x` and `a=([i]=x)`; past it the script stops. The keys of an associative array count in `max_value_bytes` | `Config` |
| Libraries of a module | 1024 per run, 4096 loads per run failed or not, 256 MiB of code per run failed or not, which the MCP server keeps compiled until the run ends, a table of 2^20 functions, 1 GiB of data each, all within the memory of the module; under the MCP server, 160 compiled libraries kept between runs | `wasmhost`, `hardness.js` |
| A WebAssembly module | its input: 16 MiB, read before it starts; its time: the deadline of the script, at each WASI call, and under the MCP server also within its code; its memory: `module_memory_bytes` under the MCP server, the engine's limit in a page; 1024 open files, 1 MiB per read or write | `wasi`, policy file |
| Sessions, scripts per minute | `max_sessions`, `exec_per_minute`, `session_timeout` | policy file |

A script that takes all the memory of its session crashes that session and no
other. It starts again with its files as they were after the last call that
completed, without its variables and functions, and the call returns an error
that says so. The same goes for a call that runs out of the call stack of the
engine, in a page or in Node: the nesting limit keeps a script well below it
with the default stack of V8, which goes about three times deeper.

## What the policy is and is not

`allow` and `deny` are checked when a command starts, on the name the
interpreter resolved: quoting, variables and `eval` do not get around them.
Running a script file counts as running `sh`. Denying `sh` and `bash` stops
script files and `sh -c`, not `eval` or functions, which are the interpreter
itself.

`blocked` is a filter on the text of the script. `c"a"t /etc/x` passes a
filter on `cat /etc`. It and `max_script_bytes` are checked on the script of
a call and on the scripts run with `sh`, not on what `eval` and `source` read.
Use it to turn away obvious mistakes, never as the thing that protects a
secret.

`max_commands` counts the commands that go through the policy. The builtins of
the interpreter, such as `echo`, `test` and `:`, are not counted. A loop of
builtins ends at the timeout.

## What the sandbox does not protect

- **Data the model can read.** Everything in the files of a session can end up
  in the answers of the model. Do not put there what the user of that session
  must not see.
- **Host commands.** A command such as the `fetch` of the demo is a way out:
  a script can send it the content of any file of the session as a URL or a
  body. Adding a command with network access means accepting that. The rules
  for writing one are at the top of `remote/remote.go`.
- **Other sessions against a noisy one.** A session can keep one core busy for
  the length of its timeout, as often as `exec_per_minute` allows, and hold its
  memory. Under the MCP server, count for one session about twice
  `memory_bytes` plus twice `max_file_bytes`: the instance, its copy of the
  files, and the JSON that carries them. `max_sessions` times that must fit in
  the machine.
- **A module that computes in a page.** The engine of the browser cannot stop
  a module that runs without calling WASI. `HardnessWorker` restarts its
  worker 5 s after the timeout; `Hardness` on the main thread stays blocked.
- **Timing between sessions.** Sessions of one server share a process and its
  caches. Nothing here addresses side channels.
- **Bugs in the runtime.** The boundary is the WebAssembly runtime. A flaw in
  wazero, in the engine of the browser or in the code Go generates is a
  flaw in the sandbox. The interpreter is a copy of mvdan.cc/sh kept as a
  patch: its fixes arrive when someone runs `scripts/fork-mvdan.sh apply`.

## What the operator has to do

- **MCP over HTTP.** The server speaks plain HTTP. It refuses to listen on an
  address other machines reach without `HARDNESS_MCP_TOKEN`. Put TLS in front
  of it. The token is one secret for all clients: they are equally trusted,
  and a client that knows the session id of another can use that session. For
  users who must not see each other's files, run one server per user or put
  an authenticating proxy in front.
- **MCP over stdio.** The client that starts the process owns the session.
  Nothing to configure.
- **Compilation cache.** `hardness-mcp` keeps the module compiled to machine
  code in `-cache-dir`, by default `hardness-mcp` in the cache directory of the
  user. That code runs outside the sandbox: whoever can write there runs code
  as the server. The server creates the directory readable by its owner only
  and starts without a cache when it or a parent can be written by others.
  `-cache-dir ""` turns it off.
- **Audit log.** `-audit` writes one JSON line per script: the session, the
  first 4096 bytes of the script and its SHA-256, each command with its
  arguments, exit code and whether it was refused. Scripts can contain what
  the user typed: the file is created readable by its owner only, keep it so.
- **Base archives.** The archives of `base` in the policy file are read at
  start and unpacked into every session. Whoever can write them chooses what
  every script reads under their path, the standard library of Python for
  instance. Keep them as protected as the policy file.
- **Remote commands.** `remote.Options.Authorize` and `CallsPerMinute` are off
  by default, which suits a server that only answers its own pages on
  localhost. A token given to a page is visible to whoever uses the page: it
  tells users apart, it does not hide the commands from them.
- **In a page.** The files are also in the memory of the page and, with a
  store, in IndexedDB: any script of the same origin reads them. Serve the page
  from an origin that runs nothing else.

## Out of scope

Confirmation of a command by a human before it runs. `leash` had it as an
environment variable the script set itself, which a model sets as easily as it
writes the command. The honest version asks the user through the client, with
MCP elicitation, and is not written yet. Until then, a command that needs
confirmation should not be added.
