// HardnessWorker runs the hardness module in a Web Worker. It has the methods of
// Hardness, each returning a promise, and the page stays responsive while a
// script runs.
//
//   const hardness = await HardnessWorker.start({ store: new IndexedDBStore("demo") });
//   const result = await hardness.exec("seq 1 5 | sort -r");
//   await hardness.interrupt(); // stops whatever is running
//
// Calls run one after the other, in the order they were made. exec takes
// onOutput, to follow what a script prints, and signal, an AbortSignal that
// cancels that call alone:
//
//   const controller = new AbortController();
//   await hardness.exec("python3 long.py", {
//     onOutput: (text, stream) => terminal.write(text),
//     signal: controller.signal,
//   });
//
// The page keeps a copy of the files, updated after each call with what that
// call changed. The copy serves two purposes:
//
// - interrupt() kills the worker and starts a new one from it, so the files
//   come back as the last completed call left them: what the interrupted
//   script wrote is rolled back. The working directory comes back too; shell
//   variables and functions do not.
// - a store (see stores.js) receives the same changes and persists them.

import { decodeBase64, HardnessError, HardnessInterrupted, readArchive } from "./hardness.js";
import { checkOPFSName, OPFSBusyError } from "./opfs.js";
import { snapshotToChanges } from "./stores.js";

export { HardnessError, HardnessInterrupted };
export { hardnessTools, TOOLS } from "./hardness.js";
export { deleteOPFSFiles, OPFSBusyError } from "./opfs.js";

// The worker resolves URLs against its own script: make this one absolute.
function resolveRemote(remote) {
  if (!remote) return null;
  const { url, timeout, token } = typeof remote === "string" || remote instanceof URL ? { url: remote } : remote;
  return { url: new URL(url, globalThis.location?.href).href, timeout, token };
}

// The timeout of a session without config.timeout_ms, as in hardness.wasm,
// and how long past the timeout of a script its worker is restarted.
const DEFAULT_TIMEOUT_MS = 10000;
const WATCHDOG_GRACE_MS = 5000;

const fail = (message) => {
  throw new HardnessError(message);
};

export class HardnessWorker {
  #options;
  #worker;
  // #ready settles when the current worker has started or failed to. When a
  // worker is replaced before that, its promise follows the one of the next
  // worker, so nobody is left waiting on a worker that is gone.
  #ready;
  #settleReady;
  #terminated = false;
  #nextID = 1;
  // The calls not answered yet, by id: #queue holds those not sent to the
  // worker, in order, #running the one it handles.
  #pending = new Map();
  #queue = [];
  #running = null;

  // Copy of the files, by path, and of the working directory.
  #entries = new Map();
  #dir = null;

  // Writes to the store run one after the other, in the order of the calls.
  #storeQueue = Promise.resolve();
  // Set when a write failed: the store no longer matches the files.
  #storeStale = false;

  constructor(options) {
    this.#options = options;
  }

  // Options:
  //   wasmURL      URL of hardness.wasm (default: next to this file)
  //   workerURL    URL of hardness-worker.js (default: next to this file)
  //   store        where to persist the files: an object with load(), apply()
  //                and clear(), see stores.js. The files it holds are loaded
  //                at start, unless snapshot is given.
  //   snapshot     files to start from, as returned by snapshot()
  //   trackChanges keep the copy of the files described above (default: true,
  //                false with opfs). It costs memory in proportion to the
  //                size of the files. Without it there is no store, and
  //                interrupt() starts from an empty filesystem, unless the
  //                files are in OPFS.
  //   remoteCommands  URL of a server that adds commands to the shell, or
  //                { url, timeout } with a timeout in milliseconds for one
  //                call. See remote-commands.js. While such a command runs,
  //                the worker waits for the server and the page stays
  //                responsive; interrupt() abandons the request.
  //   opfs         a name: keep the files in the origin private file system
  //                of the browser, under that name, written by the worker
  //                after each call. The page then holds no copy of them,
  //                a restarted worker finds the files of the last completed
  //                call, and a second tab that asks for the same name fails
  //                to start. Not with store or snapshot. See opfs.js.
  //   modules      WebAssembly modules added as commands, as in Hardness.load.
  //                A source given as a Response is not accepted here: give
  //                its URL, its bytes or a WebAssembly.Module. A lazy module
  //                is fetched by the worker before the first exec whose
  //                script names it, or while the script runs if it does not.
  //   base         tar archives of files below those of the session, as in
  //                Hardness.load, each source a URL, bytes or a Blob.
  //
  // The first worker fetches and compiles the modules and gunzips the
  // archives of the base. The page then keeps them, compiled and unpacked
  // from gzip, for the workers that replace it: a restart costs neither the
  // network nor that work again, and the page holds the archives in memory.
  //   config       limits and policy of the session, as in Hardness.load. It
  //                applies again to the module that replaces a crashed or
  //                interrupted one.
  //
  // A script that outlasts the timeout of the session (config.timeout_ms, 10
  // seconds by default) by more than 5 seconds fails with HardnessInterrupted
  // and has the worker restarted: a WebAssembly module that computes without
  // calling WASI is stopped no other way. The calls after it still run, as
  // after a crash. The timeout counts from when the worker starts the call.
  //   onChanges    called with each set of changes: { cwd, removed, upserts }
  //   onStoreError called with the error of a failed write to the store. The
  //                next change triggers a full rewrite of the store.
  static async start({
    wasmURL,
    workerURL,
    store = null,
    snapshot = null,
    opfs = null,
    trackChanges = opfs == null,
    remoteCommands = null,
    modules = {},
    base = [],
    config = null,
    onChanges = null,
    onStoreError = null,
  } = {}) {
    if (store && !trackChanges) throw new HardnessError("a store needs trackChanges");
    if (opfs != null) {
      try {
        checkOPFSName(opfs);
      } catch (err) {
        throw new HardnessError(err.message);
      }
      if (store || snapshot) throw new HardnessError("opfs keeps the files itself: give neither store nor snapshot");
      // The worker starts from the files of OPFS and reports what changes
      // after: a copy in the page would miss the files it started with.
      if (trackChanges) throw new HardnessError("opfs keeps the files itself: the page cannot keep a copy, leave trackChanges out");
    }
    const hardness = new HardnessWorker({
      wasmURL: String(wasmURL ?? new URL("./hardness.wasm", import.meta.url)),
      workerURL: workerURL ?? new URL("./hardness-worker.js", import.meta.url),
      store,
      trackChanges,
      opfs,
      remoteCommands: resolveRemote(remoteCommands),
      modules: Object.fromEntries(
        Object.entries(modules).map(([name, { description, source, lazy = false }]) => {
          if (source instanceof Response) throw new HardnessError(`module ${name}: give the URL of the module, not a Response`);
          const sendable = source instanceof URL || typeof source === "string" ? new URL(source, globalThis.location?.href).href : source;
          return [name, { description, source: sendable, lazy }];
        }),
      ),
      base: (Array.isArray(base) ? base : fail("base: give an array of { path, source }")).map(({ path, source }) => {
        if (source instanceof Response) throw new HardnessError(`base ${path}: give the URL of the archive, not a Response`);
        const sendable = source instanceof URL || typeof source === "string" ? new URL(source, globalThis.location?.href).href : source;
        return { path, source: sendable };
      }),
      config,
      onChanges,
      onStoreError,
    });
    if (snapshot) {
      // The store may hold other files: it is rewritten at the first change.
      hardness.#storeStale = store !== null;
    } else if (store) {
      snapshot = await store.load();
    }
    if (snapshot) {
      hardness.#dir = snapshot.cwd ?? null;
      for (const entry of snapshot.entries ?? []) hardness.#entries.set(entry.path, entry);
    }
    await hardness.#spawn();
    return hardness;
  }

  #spawn() {
    let worker;
    try {
      worker = new Worker(this.#options.workerURL, { type: "module" });
    } catch (err) {
      // The calls waiting for a worker learn that none will come.
      this.#worker = { postMessage() {}, terminate() {} };
      this.#settleReady = { resolve() {}, reject() {} };
      this.#ready = Promise.reject(new HardnessError(`could not start the hardness worker: ${err.message}`));
      this.#ready.catch(() => {});
      return this.#ready;
    }
    this.#worker = worker;
    this.#ready = new Promise((resolve, reject) => {
      this.#settleReady = { resolve, reject };
      worker.onmessage = ({ data }) => {
        // A message of a worker that was replaced is about files that were
        // rolled back.
        if (worker !== this.#worker || this.#terminated) return;
        switch (data.type) {
          case "ready":
            // What the next worker starts from, without fetching again.
            this.#options.modules = data.modules ?? this.#options.modules;
            this.#options.base = data.base ?? this.#options.base;
            resolve();
            break;
          case "output": {
            const call = this.#pending.get(data.id);
            try {
              call?.onOutput?.(data.text, data.stream);
            } catch (err) {
              console.error("onOutput failed", err);
            }
            break;
          }
          case "failed":
            reject(data.busy ? new OPFSBusyError(data.error) : new HardnessError(`could not start the hardness worker: ${data.error}`));
            break;
          case "result":
            try {
              // The next worker starts with these compiled.
              for (const [name, module] of Object.entries(data.modules ?? {})) {
                const known = this.#options.modules[name];
                if (known) this.#options.modules[name] = { ...known, source: module };
              }
              if (data.changes) this.#applyChanges(data.changes);
              if (data.storeError) {
                // The call succeeded whatever the callback does.
                try {
                  this.#options.onStoreError?.(new HardnessError(data.storeError));
                } catch (err) {
                  console.error("onStoreError failed", err);
                }
              }
            } finally {
              this.#settle(data.id, (call) => call.resolve(data.response));
            }
            break;
          case "crashed":
            this.#settle(data.id, (call) => call.reject(new HardnessError(data.error)));
            // The calls queued run in the next worker. A failed restart is
            // reported by them, as they await #ready.
            this.#replace().catch(() => {});
            break;
        }
      };
      worker.onerror = (event) => {
        if (worker === this.#worker) reject(new HardnessError(`could not start the hardness worker: ${event.message}`));
      };
      worker.postMessage({
        type: "init",
        wasmURL: this.#options.wasmURL,
        trackChanges: this.#options.trackChanges,
        reportChanges: this.#options.trackChanges || Boolean(this.#options.onChanges),
        opfs: this.#options.opfs,
        remoteCommands: this.#options.remoteCommands,
        modules: this.#options.modules,
        base: this.#options.base,
        config: this.#options.config,
        snapshot: this.#entries.size > 0 || this.#dir !== null ? this.snapshot() : null,
      });
    });
    // A failed start is reported to whoever awaits the promise, later maybe.
    this.#ready.catch(() => {});
    return this.#ready;
  }

  #applyChanges(changes) {
    if (!this.#options.trackChanges) {
      // The files live in OPFS: the page only follows the changes.
      this.#dir = changes.cwd;
      try {
        this.#options.onChanges?.(changes);
      } catch (err) {
        console.error("onChanges failed", err);
      }
      return;
    }
    for (const removed of changes.removed) {
      for (const path of this.#entries.keys()) {
        if (path === removed || path.startsWith(removed + "/")) this.#entries.delete(path);
      }
    }
    for (const entry of changes.upserts) this.#entries.set(entry.path, entry);
    this.#dir = changes.cwd;
    this.#persist(changes);
    try {
      this.#options.onChanges?.(changes);
    } catch (err) {
      // The call these changes come from succeeded, whatever the callback does.
      console.error("onChanges failed", err);
    }
  }

  #persist(changes) {
    const store = this.#options.store;
    if (!store) return;
    this.#storeQueue = this.#storeQueue.then(async () => {
      try {
        if (this.#storeStale) {
          // An earlier write failed, so this set alone would leave gaps.
          await store.clear();
          await store.apply(snapshotToChanges(this.snapshot()));
          this.#storeStale = false;
        } else {
          await store.apply(changes);
        }
      } catch (err) {
        this.#storeStale = true;
        // The queue goes on whatever the callback does.
        try {
          this.#options.onStoreError?.(err);
        } catch (callbackErr) {
          console.error("onStoreError failed", callbackErr);
        }
      }
    });
  }

  // #settle ends the call id with fn, and sends the next one to the worker.
  #settle(id, fn) {
    const call = this.#pending.get(id);
    if (!call) return;
    this.#pending.delete(id);
    clearTimeout(call.watchdog);
    call.signal?.removeEventListener("abort", call.abort);
    const queued = this.#queue.indexOf(call);
    if (queued >= 0) this.#queue.splice(queued, 1);
    if (this.#running === call) this.#running = null;
    fn(call);
    this.#pump();
  }

  // #pump sends the next call to the worker once it has answered the last.
  #pump() {
    if (this.#running || this.#queue.length === 0 || this.#terminated) return;
    const call = this.#queue.shift();
    this.#running = call;
    this.#current().then(
      () => {
        // The call may have been aborted while the worker started.
        if (this.#running !== call) return;
        const worker = this.#worker;
        try {
          worker.postMessage({ type: "call", id: call.id, request: call.request, stream: call.onOutput !== null });
        } catch (err) {
          // A request that cannot be copied, holding a function for instance.
          this.#settle(call.id, (c) => c.reject(new HardnessError(`could not send the request: ${err.message}`)));
          return;
        }
        call.sent = true;
        if (call.request.op === "exec") {
          const timeout = (this.#options.config?.timeout_ms || DEFAULT_TIMEOUT_MS) + WATCHDOG_GRACE_MS;
          call.watchdog = setTimeout(() => {
            if (this.#running === call && worker === this.#worker && !this.#terminated) {
              this.#settle(call.id, (c) => c.reject(new HardnessInterrupted("the script ran past its timeout")));
              this.#replace().catch(() => {});
            }
          }, timeout);
        }
      },
      (err) => {
        if (this.#running === call) this.#settle(call.id, (c) => c.reject(err));
      },
    );
  }

  // #abort ends call with the reason of its signal. A call the worker is
  // running stops with the worker, which another replaces, from the files of
  // the last completed call; the calls after it still run.
  #abort(call) {
    if (!this.#pending.has(call.id)) return;
    if (this.#running === call && call.sent) this.#replace().catch(() => {});
    this.#settle(call.id, (c) => c.reject(c.signal.reason));
  }

  // #replace starts a new worker in place of the current one. The calls
  // queued go to the new one.
  #replace() {
    if (this.#running?.sent) this.#running = null;
    this.#worker.terminate();
    const replaced = this.#settleReady;
    const ready = this.#spawn();
    // No effect if the replaced worker had already started or failed.
    replaced.resolve(ready);
    return ready;
  }

  // #restart replaces the worker and fails every call not answered.
  #restart(error) {
    this.#failPending(error);
    return this.#replace();
  }

  #failPending(error) {
    for (const call of [...this.#pending.values()]) this.#settle(call.id, (c) => c.reject(error));
  }

  // #current resolves once the worker in place has started. A worker can be
  // replaced while this waits, hence the loop.
  async #current() {
    for (;;) {
      if (this.#terminated) throw new HardnessError("the hardness worker was terminated");
      const ready = this.#ready;
      await ready;
      if (ready === this.#ready) return;
    }
  }

  // interrupt stops the running script, if any, and fails every pending call
  // with HardnessInterrupted. It resolves once the shell is usable again.
  async interrupt() {
    if (this.#terminated) throw new HardnessError("the hardness worker was terminated");
    this.#restart(new HardnessInterrupted("interrupted")).catch(() => {});
    await this.#current();
  }

  // terminate stops the worker for good. Calls made afterwards fail.
  terminate() {
    if (this.#terminated) return;
    this.#terminated = true;
    this.#failPending(new HardnessInterrupted("terminated"));
    this.#worker.terminate();
    // Whoever waits for the worker to start learns that it will not.
    this.#ready.catch(() => {});
    this.#settleReady.reject(new HardnessInterrupted("terminated"));
  }

  // snapshot returns the files as the last completed call left them:
  // { cwd, entries }, each directory before what it contains. It is empty
  // when trackChanges is off: with opfs, the files live in OPFS, and cwd is
  // that of the last call only when onChanges is given.
  snapshot() {
    const entries = [...this.#entries.values()].sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
    return { cwd: this.#dir ?? "", entries };
  }

  // flush resolves once every change made so far has reached the store.
  async flush() {
    await this.#storeQueue;
  }

  // busy tells whether a call is waiting for its answer.
  get busy() {
    return this.#pending.size > 0;
  }

  // call sends one request and resolves to its response. onOutput is for an
  // exec request, as in exec. signal, an AbortSignal, cancels the call: it
  // rejects with the reason of the signal. A call still waiting for its turn
  // goes without a trace; one the worker is running stops as with
  // interrupt(), the files coming back as the last completed call left them,
  // but the calls after it still run.
  async call(request, { onOutput = null, signal = null } = {}) {
    if (this.#terminated) throw new HardnessError("the hardness worker was terminated");
    if (typeof request !== "object" || request === null) throw new HardnessError("a request is an object with an op");
    signal?.throwIfAborted();
    const response = await new Promise((resolve, reject) => {
      const call = { id: this.#nextID++, request, onOutput, signal, resolve, reject, sent: false, watchdog: null, abort: null };
      if (signal) {
        call.abort = () => this.#abort(call);
        signal.addEventListener("abort", call.abort, { once: true });
      }
      this.#pending.set(call.id, call);
      this.#queue.push(call);
      this.#pump();
    });
    if (!response.ok) throw new HardnessError(response.error);
    if (request.op === "set_policy") {
      // The workers that replace this one start with it.
      const { allow, deny, blocked } = request.config ?? {};
      this.#options.config = { ...this.#options.config, allow, deny, blocked };
    }
    return response;
  }

  // setPolicy replaces the allow, deny and blocked lists of the session, for
  // the calls made after it, in this worker and in those that replace it. A
  // list left out is emptied: setPolicy({}) allows every command again.
  async setPolicy({ allow, deny, blocked } = {}) {
    await this.call({ op: "set_policy", config: { allow, deny, blocked } });
  }

  // addBase unpacks a tar archive, gzipped or not, below path in the base of
  // the session, for the calls made after it, as the base option of start
  // does. source is a URL, a Response, a Blob or bytes. The page fetches and
  // gunzips it, and keeps it for the workers that replace this one.
  async addBase(path, source) {
    if (this.#terminated) throw new HardnessError("the hardness worker was terminated");
    let payload;
    try {
      payload = await readArchive(source);
    } catch (err) {
      throw new HardnessError(`base ${path}: ${err.message}`);
    }
    await this.call({ op: "add_base", path, payload }).catch((err) => {
      if (err instanceof HardnessInterrupted || !(err instanceof HardnessError)) throw err;
      throw new HardnessError(`base ${path}: ${err.message}`);
    });
    this.#options.base = [...this.#options.base, { path, source: payload }];
  }

  // exec runs a shell script. It resolves to
  // { stdout, stderr, exit_code, timed_out, truncated, cwd, commands,
  // duration_ms }.
  //
  // onOutput(text, stream), stream being "stdout" or "stderr", receives what
  // the script prints while it runs, every 50 ms at most, and the rest before
  // exec resolves: the same text as the result, within max_output_bytes.
  // signal cancels the call, as for call().
  async exec(script, { onOutput = null, signal = null } = {}) {
    return (await this.call({ op: "exec", script }, { onOutput, signal })).result;
  }

  async readFile(path) {
    return (await this.call({ op: "read_file", path })).content ?? "";
  }

  // readBytes resolves to the content of any file, text or not, as a Uint8Array.
  async readBytes(path) {
    return decodeBase64((await this.call({ op: "read_bytes", path })).data);
  }

  async writeFile(path, content) {
    return (await this.call({ op: "write_file", path, content })).entry;
  }

  async listDir(path) {
    return (await this.call({ op: "list_dir", path })).entries ?? [];
  }

  async stat(path) {
    return (await this.call({ op: "stat", path })).entry;
  }

  async mkdir(path) {
    return (await this.call({ op: "mkdir", path })).entry;
  }

  async remove(path, { recursive = false } = {}) {
    await this.call({ op: "remove", path, recursive });
  }
}
