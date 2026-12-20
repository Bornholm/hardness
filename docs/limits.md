# Limits

## What the shell enforces

A host sets these limits with a `Config`. Pass it as the `config` option of
`Hardness.load` and `HardnessWorker.start`, through `api.Config.Options()` in
Go, or in the policy file of the MCP server.

### Commands

- `allow` lists the only commands scripts may run. `deny` lists commands they
  may not. `help` lists what is left.
- An unknown command exits with 127, a refused one with 126. `Result.Commands`
  lists both as `blocked`.
- `max_commands` bounds the commands one script starts, and
  `max_script_bytes` its size.
- `blocked` refuses scripts that contain a given text. It is a filter, not a
  protection.
- The shell refuses background jobs (`&`) and process substitution (`<(...)`)
  before the script starts.

The other limits are fixed once the session exists. `allow`, `deny` and
`blocked` can change: `setPolicy({ allow, deny, blocked })` in JavaScript, or
the `set_policy` request, replaces the three lists for the scripts run after
it, and keeps the files and the variables of the shell. A list left out is
emptied. `HardnessWorker` starts the workers that replace one after an
interrupt or a crash with the last policy set.

### Files

- `max_file_bytes` bounds the size of a file, 64 MiB by default, and
  `max_files` their number, 100 000 by default.
- As on Linux, a path has at most 4095 bytes and a name 255.
- The root holds directories only: creating a file directly in `/`, or
  moving one there, fails with "permission denied". WebAssembly modules built
  with wasi-libc would not find it: see
  [wasi-modules.md](wasi-modules.md#paths).
- The full paths of all files and directories take at most 16 MiB together,
  set by `vfs.MemoryOptions.MaxPathBytes`. A snapshot lists every path, and a
  deep tree would otherwise make it grow with the square of its depth.

### Time and output

- The shell stops a script after `Options.Timeout`, 10 s by default. The
  result then has exit code 124 and `timed_out` set, whatever the script
  printed before. A pipeline cut short never passes for one that ran to its
  end.
- Output stops at `Options.MaxOutput` per stream.

### Memory

The shell stops a script with an error, not by the timeout, when one value
grows past its limit:

| Value | Limit | Default |
|---|---|---|
| one variable or command substitution | `Options.MaxValueBytes` | 16 MiB |
| one brace expansion or array | `Options.MaxWords` | 200 000 words |
| nested calls of functions, `eval`, `source` and scripts | `Options.MaxDepth` | 64 |
| lines held by `sort` and `tail` | `commands.Options.MaxSortBytes` | 64 MiB |

Beyond `MaxSortBytes`, `sort` and `tail` print nothing. The other commands
read their input as a stream, one line of at most 16 MiB at a time.

These limits apply to each value, and a script can hold many values. The
WebAssembly module therefore caps its whole memory at 512 MiB. A script that
reaches the cap crashes the module. `Hardness` then throws and must be loaded
again. `HardnessWorker` restarts by itself with the files of the last
completed call. A Go program that embeds the shell has no such cap.

### Between scripts

- Traps and the options a script sets with `set` end with it. Variables,
  functions and the working directory stay for the next script.
- A panic in the interpreter or in a command ends the script with an error.

## Known limits

- There is no network and no process spawning. A tool comes in as a
  WebAssembly module, which a script can also bring as a file.
- `read` can't be interrupted while it waits on a pipe.
- `declare -i` is refused, as upstream. `declare -i n; n='2*3'` doesn't
  evaluate the value, `n=$((2*3))` does.
- Arithmetic matches Bash on the cases of `shell/testdata/arithmetic.tsv`,
  which a test checks against bash itself. The differences:
  - an expression that Bash refuses only when it evaluates it, such as
    `$(( 1 + ))`, is a syntax error of the whole script here, with exit
    code 2;
  - messages are worded differently;
  - an index before the first element reads as 0 and prints no message;
  - the key of an associative array written as an expression loses its
    spaces, so `m[1 + 1]` names the key `1+1`;
  - a key that holds a single quote is refused in arithmetic.

The limits of the built-in commands are in [commands.md](commands.md), those
of WebAssembly modules in [wasi-modules.md](wasi-modules.md), those of the
browser stores in [browser.md](browser.md).
