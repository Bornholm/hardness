# Browser and Node

Two JavaScript classes run the module:

- `HardnessWorker`, in `hardness-async.js`, runs it in a Web Worker and
  returns promises. Use it in a page.
- `Hardness`, in `hardness.js`, runs it on the calling thread, with the same
  methods minus the promises. It also works in Node.

## In a page

```js
import { HardnessWorker } from "./hardness-async.js";

const hardness = await HardnessWorker.start();
await hardness.writeFile("data.txt", "b\na\n");
const result = await hardness.exec("sort data.txt | head -n 1");
// { stdout: "a\n", stderr: "", exit_code: 0, cwd: "/home/user", commands: [...], duration_ms: 3 }

await hardness.interrupt(); // stops a running script
```

`duration_ms` is the time the shell spent on the script, and each entry of
`commands` has its own. When `exec` takes much longer than `duration_ms`, the
time went outside the shell, in the worker or in the page.

`interrupt()` kills the worker and starts a new one. The files and the working
directory come back as the last completed call left them, so the writes of the
interrupted script are rolled back. Shell variables and functions are lost.

Calls run one after the other, in the order they were made. `exec` takes two
options:

```js
const controller = new AbortController();
const result = await hardness.exec("python3 build.py", {
  onOutput: (text, stream) => terminal.write(text), // stream: "stdout" or "stderr"
  signal: controller.signal,
});
```

- `onOutput` receives what the script prints while it runs, every 50 ms at
  most, and the rest before `exec` resolves. It is the same text as in the
  result, cut at `max_output_bytes`. Nothing can wake the module up while it
  runs, so the text goes out when the script prints, when the shell reads the
  clock, and before a command of the host or a WebAssembly module starts.
- `signal` cancels that call alone. It rejects with the reason of the signal,
  an `AbortError` by default. A call still waiting for its turn goes without a
  trace. A call that is running stops as with `interrupt()`, the files coming
  back as the last completed call left them, and the calls after it still run.

The first worker fetches and compiles the modules and gunzips the archives of
the base. The page keeps them for the workers that replace it after an
interrupt, a cancelled call or a crash, so a restart doesn't pay for that
again. In exchange, the page holds the unpacked archives in memory.

`Hardness.exec` takes `onOutput` too. On the main thread the page repaints
only once `exec` has returned, so it serves mostly in Node.

## In Node

```js
import { Hardness } from "./hardness.js";

const hardness = await Hardness.load(new URL("./hardness.wasm", import.meta.url));
const result = hardness.exec("echo hello | tr a-z A-Z");
```

## Files below the session

The `base` option of `Hardness.load` and `HardnessWorker.start` unpacks tar
archives below the files of the session. Scripts read them and can't change
them, and they stay out of snapshots, stores and OPFS. See
[wasi-modules.md](wasi-modules.md).

## Keeping the files

The files live in the memory of the module. Two ways keep them across reloads:
a store that the page fills, or OPFS, which the worker fills itself.

### Stores

The in-memory filesystem records which paths change. After each call, the
worker sends the page what that call changed, and `HardnessWorker` passes it
to a store:

```js
import { HardnessWorker } from "./hardness-async.js";
import { IndexedDBStore } from "./stores.js";

const hardness = await HardnessWorker.start({ store: new IndexedDBStore("my-workspace") });
```

`HardnessWorker` loads the files of the store at start and writes each change
after the call that made it. `stores.js` has three stores:

| Store | Holds | Notes |
|---|---|---|
| `IndexedDBStore(name)` | the browser's quota for the site | one record per file, one transaction per set of changes |
| `LocalStorageStore(prefix)` | about 5 MB | one key per file |
| `MemoryStore()` | the page's memory | for tests |

Another backend, a server for instance, takes three methods:

```js
const store = {
  async load() {},         // { cwd, entries } or null when nothing is saved
  async apply(changes) {}, // { cwd, removed: [path], upserts: [entry] }
  async clear() {},
};
```

An entry is `{ path, is_dir, size, data, mode, mod_time }`, with `data` in
base64. A removed path stands for everything below it. Removals come before
upserts.

The filesystem in memory stays the reference. When a write to the store
fails, `HardnessWorker` calls `onStoreError` and rewrites the whole store at
the next change.

`HardnessWorker` also keeps its own copy of the files, base64 included, and
restarts from it after `interrupt()`. `hardness.snapshot()` returns that copy,
and `HardnessWorker.start({ snapshot })` starts from one. `trackChanges: false`
turns all of this off. There is no store then, and an interrupt starts from an
empty filesystem.

### OPFS

The worker can keep the files itself in the origin private file system of the
browser:

```js
const hardness = await HardnessWorker.start({ opfs: "my-workspace" });
```

After each call that changed files, the worker writes the changes to OPFS
before it answers. The page keeps no copy. A worker started again after a
reload, an `interrupt()` or a crash finds the files of the last completed
call.

The worker writes the content first, then the list of the files, in one of
two slots in turn. At start it takes the newer slot that reads back whole, so
a write cut short leaves the files of the call before. If a list exists and
neither slot reads back, the start fails instead of starting empty and
dropping the saved files.

A Web Lock gives a name to one worker at a time. A second tab that asks for
the same name fails to start with `OPFSBusyError`.
`deleteOPFSFiles(name)` deletes the files once no worker holds them.

`onChanges` still gets each set of changes. `onStoreError` gets a failed
write, and the next call then writes all the files again.

`opfs` doesn't go with `store` or `snapshot`. Leave `trackChanges` out or set
it to `false`. `snapshot()` then returns no files, and the working directory
only when `onChanges` is set.

### Why not a filesystem on OPFS

The interpreter calls the filesystem synchronously. OPFS opens files and lists
directories asynchronously. Running the shell directly on OPFS would take
`SharedArrayBuffer`, so a cross-origin isolated page, and a round trip between
two workers for each `stat`.

## Handing files to the user

`readBytes(path)` returns the content of a file as a `Uint8Array`.
`zipDirectory(hardness, path)` from `zip.js` resolves to a `Blob` holding a
folder as a zip archive.

## Known limits

- With a store, the page holds a second copy of the files in base64. That is
  fine for a few megabytes and wasteful beyond. The `opfs` option keeps none.
- Two tabs of the demo on the same store overwrite each other's files. The
  demo doesn't use `opfs` yet, and it doesn't save the conversation.
