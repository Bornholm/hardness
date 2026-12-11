// LeashWorker runs the leash module in a Web Worker. It has the methods of
// Leash, each returning a promise, and the page stays responsive while a
// script runs.
//
//   const leash = await LeashWorker.start();
//   const result = await leash.exec("seq 1 5 | sort -r");
//   await leash.interrupt(); // stops whatever is running
//
// interrupt() kills the worker and starts a new one. The new worker gets the
// files as they were after the last call that completed, so whatever the
// interrupted script wrote is rolled back. The working directory comes back
// too; shell variables and functions do not.

import { decodeBase64, LeashError, LeashInterrupted } from "./leash.js";

export { LeashError, LeashInterrupted };

export class LeashWorker {
  #options;
  #worker;
  #ready;
  #nextID = 1;
  #pending = new Map();
  #snapshot = null;

  constructor(options) {
    this.#options = options;
  }

  // Options:
  //   wasmURL    URL of leash.wasm (default: next to this file)
  //   workerURL  URL of leash-worker.js (default: next to this file)
  //   snapshots  keep a copy of the files after each change, so that
  //              interrupt() can bring them back (default: true). The copy
  //              costs time and memory in proportion to the size of the files.
  //   snapshot   a snapshot to start from, as returned by snapshot()
  //   onSnapshot called with each new snapshot, to save it somewhere. A
  //              snapshot is plain JSON data.
  static async start({ wasmURL, workerURL, snapshots = true, snapshot = null, onSnapshot = null } = {}) {
    const leash = new LeashWorker({
      wasmURL: String(wasmURL ?? new URL("./leash.wasm", import.meta.url)),
      workerURL: workerURL ?? new URL("./leash-worker.js", import.meta.url),
      snapshots,
      onSnapshot,
    });
    leash.#snapshot = snapshot;
    await leash.#spawn();
    return leash;
  }

  #spawn() {
    const worker = new Worker(this.#options.workerURL, { type: "module" });
    this.#worker = worker;
    this.#ready = new Promise((resolve, reject) => {
      worker.onmessage = ({ data }) => {
        switch (data.type) {
          case "ready":
            resolve();
            break;
          case "failed":
            reject(new LeashError(`could not start the leash worker: ${data.error}`));
            break;
          case "result":
            if (data.snapshot) {
              this.#snapshot = data.snapshot;
              this.#options.onSnapshot?.(data.snapshot);
            }
            this.#settle(data.id, (call) => call.resolve(data.response));
            break;
          case "crashed":
            this.#settle(data.id, (call) => call.reject(new LeashError(`the leash module crashed: ${data.error}`)));
            // A failed restart is reported by the next call, which awaits #ready.
            this.#restart(new LeashError("the leash module crashed during an earlier call")).catch(() => {});
            break;
        }
      };
      worker.onerror = (event) => reject(new LeashError(`could not start the leash worker: ${event.message}`));
      worker.postMessage({
        type: "init",
        wasmURL: this.#options.wasmURL,
        snapshots: this.#options.snapshots,
        snapshot: this.#snapshot,
      });
    });
    return this.#ready;
  }

  #settle(id, fn) {
    const call = this.#pending.get(id);
    if (!call) return;
    this.#pending.delete(id);
    fn(call);
  }

  // #restart replaces the worker and fails the calls it had not answered.
  #restart(error) {
    for (const call of this.#pending.values()) call.reject(error);
    this.#pending.clear();
    this.#worker.terminate();
    return this.#spawn();
  }

  // interrupt stops the running script, if any, and fails every pending call
  // with LeashInterrupted. It resolves once the shell is usable again.
  async interrupt() {
    await this.#restart(new LeashInterrupted("interrupted"));
  }

  // terminate stops the worker for good.
  terminate() {
    for (const call of this.#pending.values()) call.reject(new LeashInterrupted("terminated"));
    this.#pending.clear();
    this.#worker.terminate();
  }

  // snapshot returns the files as they were after the last completed call that
  // changed them, or null when nothing changed yet or snapshots are off.
  snapshot() {
    return this.#snapshot;
  }

  // busy tells whether a call is waiting for its answer.
  get busy() {
    return this.#pending.size > 0;
  }

  async call(request) {
    await this.#ready;
    const id = this.#nextID++;
    const response = await new Promise((resolve, reject) => {
      this.#pending.set(id, { resolve, reject });
      this.#worker.postMessage({ type: "call", id, request });
    });
    if (!response.ok) throw new LeashError(response.error);
    return response;
  }

  // exec runs a shell script. It resolves to
  // { stdout, stderr, exit_code, timed_out, truncated, cwd, commands }.
  async exec(script) {
    return (await this.call({ op: "exec", script })).result;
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
