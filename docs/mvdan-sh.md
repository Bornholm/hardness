# Changes to mvdan.cc/sh

`third_party/mvdan-sh` holds the `syntax`, `expand`, `pattern`, `fileutil`,
`interp` and `internal` packages of v3.13.0, without their tests, with
`third_party/mvdan-sh.patch` applied. `scripts/fork-mvdan.sh` checks that tree,
rewrites the patch after an edit, and rebuilds the tree from another upstream
version.

They are packages of this module, imported as
`github.com/bornholm/hardness/third_party/mvdan-sh/...`. A program that
depends on hardness gets them that way. A `replace` directive would only apply
inside this repository.

## Running without an operating system

- Pipes, heredocs and herestrings use `io.Pipe` instead of `os.Pipe`. Standard
  input is an `io.ReadCloser` instead of an `*os.File`.
- `interp.Dir` no longer checks the directory on the host.
- File access checks always go through the stat handler, in `os_virtual.go`.
  The dependencies on `golang.org/x/sys` and `golang.org/x/term` are gone.
- `test -ef` compares `FileInfo.Sys()` values.
- `help` is no longer a reserved builtin, so the host can provide it.

## Bounds and robustness

- `interp.Limits` bounds the size of a variable and of a command
  substitution, the words of a brace expansion, the length of an array and
  the depth of calls. Upstream bounds none of them.
- A redirection the interpreter doesn't support, such as `>&7`, is an error
  where upstream panics. A panic on the left side of a pipe ends the script
  instead of the program.
- `Runner.EndScript` forgets the traps and the `set` options of a script.
- The parser refuses a script nested more than 256 levels deep, set by
  `syntax.MaxNesting`. A chain of `|` or `&&` counts one level per command. A
  flat arithmetic chain such as `1+1+...` counts one level per 8 operators. A
  parenthesis or the index of an array counts two levels. So 124 nested
  parentheses hold, and so does a flat chain of 2048 operators. Measured in
  Node with half the default V8 stack, once a first script has grown the Go
  stack of the module, the parser refuses every construction before the
  engine runs out of stack.

## Arithmetic as in Bash

- The value of a variable is evaluated as an expression.
  `x='1+2'; echo $((x))` prints 3 where upstream prints 0.
- A value that holds `$` or a backquote is an error, even in the index of an
  array, where Bash runs the command substitution it finds.
- An expression that nests more than 256 levels deep through such values stops
  the script. So does a command whose expressions read more than 256 KiB of
  values. Otherwise `v1='v0+v0'; v2='v1+v1'; ...` would double the work at
  each level, within one command the deadline can't interrupt. A flat chain
  is evaluated in a loop.
- `a ? b : c` picks `b` for any `a` other than 0, not only for 1.
- `$(( $a * 2 ))` expands `$a` before parsing the expression, so `a='1+2'`
  gives 5.
- `0x10`, `010`, `2#101` and `64#_` are numbers in their base.
- `let "x=1+1"` and `(( $n = 4 ))` assign.
- `a[1]`, `m[key]` and `a[-1]` are read, assigned and incremented as elements.
  `a[-1]=x` and `a+=([0]=x)` assign the element they name.
- `&&` and `||` evaluate their right side only when it can change the result.
- `[[ x -eq 3 ]]` evaluates both sides. `[ abc -eq 0 ]` prints "integer
  expression expected" and returns 2.
- An error in `$((...))` or in the index of an assignment stops the script
  with 1, as Bash does. In `((...))` and `let` it returns 1 and the script
  goes on.
- An index past the limit on the length of an array is an error before the
  array grows.

## Words as in Bash

- A backslash outside quotes goes, keeping the character after it, as it
  does in the arguments of a command, in the value of an assignment, the
  key and the value of an element of an array, the target of a
  redirection, a here-string, `$(< file)`, the word of `case` and the
  operands of `[[ ]]`: `x=a\ 1` sets `a 1` and `echo a > a\ 1` writes the
  file `a 1`, where upstream keeps the backslash. `expand.LiteralUnescaped`
  reads these words. A backslash that ends the script stays, as in Bash,
  and so do those of the home directory a tilde gives.
- It stays in a `case` pattern and a `[[ == ]]` pattern, so that `a\*`
  matches only `a*`, and in the regexp of `[[ =~ ]]`.
- `test` and `[` read their arguments as the shell expanded them, where
  upstream expanded them a second time: `[ -f "$x" ]` with `x='a\\b'` tests
  the file `a\\b`.
- `${x:-word}` and `${x/pattern/word}` keep it, as upstream. Bash removes
  it there by its own rules: outside double quotes, `echo ${u:-a\ b}`
  prints `a b`, and inside them it still removes the one before `\`, `$`,
  `` ` `` or `"`, so `echo "${u:-a\\b}"` prints `a\b`. Here both keep
  every backslash.
