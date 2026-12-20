# The demo

The demo is a static page. Everything runs in the browser: the shell, its
files, and the WebAssembly modules a script starts. There is no server to
trust, so it can live on GitHub Pages.

## What it shows

- **Terminal.** xterm.js draws it and the page edits the command line:
  history, Tab completion of commands and paths, Ctrl-C to stop a script. On a
  touch screen the line is typed in a plain input below the terminal, with a
  row of keys a phone keyboard lacks, because virtual keyboards send text to a
  terminal in ways it misreads.
- **Files.** The tree of `/home/user`, a viewer, downloads, a zip of any
  directory. The files are kept in IndexedDB between visits.
- **Examples.** On the first visit, and after a reset, the page copies
  `web/examples` into `~/examples`: a CSV of sales, a JSON of orders, and a
  script for each tool, shell and awk, jq, SQLite, pandas, tar. Its
  `README.md` says how to run them. `web/examples.js` lists the files and
  copies them; a file of the sandbox, `/home/.hardness-demo-examples`, says
  they were added, so that deleted examples do not come back.
  `scripts/wasi-modules-test.mjs` runs each of them with the modules of a
  release.
- **Journal.** Every script and file call, from the terminal or from an agent:
  the commands it ran, their exit codes and durations, what the policy
  refused, and the policy in force. A refused command has a button that allows
  it. The journal exports as JSON.
- **Control.** Who may run what, applied before the next script.

## The policy

The terminal and the agents each have a policy, and the page sets the right
one with `setPolicy` before each script. A command is allowed or denied for
the terminal, and allowed, denied or to ask about for the agents.

*Ask* is enforced by the shell, not by the page. A command to ask about is
denied unless the user agreed to it for that script. Before an agent script
runs, the page looks for the names of those commands in its text and asks
the user. A name built while the script runs, such as `c=r; "${c}m" f`, is
not in the text: the shell refuses it. The page can also ask before every
script of an agent.

Blocked texts refuse a script that contains them, before it starts. They are
a filter, easy to get around.

The file tools of the agents, `read_file`, `write_file` and `list_dir`, go
through the file API, not the shell, so the command policy does not cover
them. The control panel turns each tool off.

## WebMCP

The page offers four tools to the agents of the browser through WebMCP:
`shell_exec`, `read_file`, `write_file` and `list_dir`. It looks for
`document.modelContext`, then `navigator.modelContext`, where earlier drafts
had it. Chrome offers WebMCP in an origin trial from version 149, and behind
`chrome://flags/#enable-webmcp-testing`. Other browsers don't yet. Without
WebMCP, the control panel can call a tool as an agent would, through the same
path.

The `pages` workflow puts an origin trial token in the page when the
repository variable `WEBMCP_ORIGIN_TRIAL` holds one, registered for the origin
of the site.

## Modules

`python3`, `python`, `jq` and `sqlite3` are registered as lazy modules: the
worker fetches one the first time a script names it. Python also needs its
library, 23 MB of archives. The page fetches them with `addBase` before the
first script that names `python` or `python3`, and keeps them for the workers
that replace this one. A module whose file the server lacks is left out.

## Serving it

```sh
make demo                          # the modules of the last release, via gh
MODULES=dist/modules make demo     # those built by make modules
ADDR=0.0.0.0:8787 make demo        # reachable from the local network
```

`scripts/pages.sh DIR` assembles the site: the page, the module built by
`make build`, xterm.js, and the modules of a release under `modules/`. The
`pages` workflow runs it after each release and deploys the result. Pages must
have "GitHub Actions" as its source in the settings of the repository.

The page needs no secure context: over plain HTTP on a local network,
everything but WebMCP works.
