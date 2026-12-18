# Commands

The commands of `commands/` are compiled into the module: `cat`, `ls`, `grep`,
`sed`, `awk`, `diff`, `xargs`, `find` and others. A host can add two more
kinds:

- host commands, functions of the page or of a server, described here;
- WebAssembly modules, described in [wasi-modules.md](wasi-modules.md).

## Host commands

The shell calls the host and waits for the result. A host command gets its
arguments and its standard input, and returns what it printed. It doesn't see
the files, so `cat data.csv | tool` works and `tool data.csv` doesn't.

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

`run` must be synchronous. Leave `stdin` off for a command that doesn't read
its input. Otherwise the shell reads the input to the end before the call,
which would empty the input of a `while read` loop around the command.

A host command gets its whole input before it starts and returns its whole
output when it ends. It can't stream.

A host command can't take the name of a compiled-in command or of an
interpreter builtin such as `echo`. It goes through the same `allow` policy
and shows up in the command records like any other.

## Commands from a server

Package `remote` serves commands over HTTP:

```go
handler := remote.NewHandler(remote.Options{Commands: []remote.Command{{
	Info: hostcmd.Info{Name: "upper", Description: "Upper-case the input", Stdin: true},
	Run: func(ctx context.Context, call hostcmd.Call) hostcmd.Result {
		return hostcmd.Result{Stdout: bytes.ToUpper(call.Stdin)}
	},
}}})
mux.Handle("/api/commands/", http.StripPrefix("/api/commands", handler))
```

`HardnessWorker` adds them to the shell:

```js
const hardness = await HardnessWorker.start({ remoteCommands: "/api/commands" });
```

The worker sends a synchronous request and waits. The page stays responsive,
and other calls to the shell queue behind it. The worker gives a request up
after 30 seconds, or another delay with `remoteCommands: { url, timeout }`.
`interrupt()` abandons it, and the server sees the request end through the
context of the call. The timeout of the shell can't cut a request short. It
applies once the server has answered.

### Untrusted input

Whoever drives the shell picks the arguments and the input of these commands.
With a model driving, the server must treat them as untrusted.

The demo server has two commands. `sha256sum` hashes its input. `fetch URL`
downloads a public URL and refuses the addresses of the server's machine and
private network. `fetch` gives a model a way out of the sandbox, since a page
it reads can tell it to send the files elsewhere. Start the demo with
`-fetch=false` to leave it out.

## What the built-in commands cover

Commands cover common options only. `commands/testdata/scripts.txt` holds 886
command lines whose output and exit code match GNU coreutils, grep, sed, awk,
diffutils and findutils.

- Patterns are POSIX ones, basic or extended, without backreferences.
- `sed` has the commands `s`, `y`, `p`, `d`, `q` and blocks, with line, `$`,
  regular expression and range addresses.
- `cat` takes `-n`, `-b`, `-s`, `-v`, `-E`, `-T`, `-A`, `-e` and `-t`.
- `ls` marks directories with a slash, as `ls -p` does. It never lists `.`
  and `..`, so `-a` and `-A` are the same.
- `which`, `type` and `command -v` find the commands a script can run: the
  built-in ones, the host commands and the modules, under their names, and
  executable files by their paths when they would run. What the policy
  refuses is not found, so `command -v jq >/dev/null` tells whether `jq` will
  run. `which`, as on a system, does not see the functions of the script.
- `rmdir` refuses `.`, `..` and the working directory of the script.
- `awk` is POSIX awk without the gawk extensions. `for (k in a)` lists the
  keys in sorted order. `print | "cmd"` runs `cmd` when the stream is closed,
  on everything printed to it.
- `awk` and `xargs` run their commands through the shell, under its policy.
- `date` works in UTC only.

Archives, compression and byte dumps, `unzip`, `tar`, `gzip`, `file`, `od` and
`xxd` among them, come from `hardness-tools.wasm`, which a page loads when a
script first runs one. See [wasi-modules.md](wasi-modules.md#the-tools-module).

## Script files

`sh file`, `bash file` and, once the file is executable, its path run a
script file. It runs in the same interpreter as a child shell. Exported
variables go in and nothing comes back. A file that asks for another
interpreter, python for instance, is refused.
