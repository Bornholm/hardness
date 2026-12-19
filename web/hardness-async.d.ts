// Types of hardness-async.js.

import type { BaseArchive, ChangeSet, Config, Entry, ExecResult, OnOutput, Policy, Request, Response, Snapshot } from "./hardness.js";
import type { Remote } from "./remote-commands.js";
import type { Store } from "./stores.js";

export { HardnessError, HardnessInterrupted, hardnessTools, TOOLS } from "./hardness.js";
export { deleteOPFSFiles, OPFSBusyError } from "./opfs.js";

export interface WorkerCallOptions {
  /** For an exec request: what the script prints, as it prints it. */
  onOutput?: OnOutput | null;
  signal?: AbortSignal | null;
}

export interface WorkerOptions {
  /** URL of hardness.wasm. Default: next to hardness-async.js. */
  wasmURL?: string | URL;
  /** URL of hardness-worker.js. Default: next to hardness-async.js. */
  workerURL?: string | URL;
  /** Where to persist the files. They are loaded at start, unless snapshot is given. */
  store?: Store | null;
  /** Files to start from. */
  snapshot?: Snapshot | null;
  /**
   * Keep the files in the origin private file system under this name: 1 to
   * 64 letters, digits, dots, dashes or underscores. The worker writes them
   * after each call, the page holds no copy, and a second tab that asks for
   * the same name fails to start with OPFSBusyError. Not with store or
   * snapshot; leave trackChanges out, or false.
   */
  opfs?: string | null;
  /**
   * Keep a copy of the files in the page (default: true, false with opfs).
   * Without it there is no store, and interrupt() starts from an empty
   * filesystem, unless the files are in OPFS.
   */
  trackChanges?: boolean;
  /** A server that adds commands to the shell. */
  remoteCommands?: Remote | null;
  /**
   * WebAssembly modules added as commands, see HostModule. A source cannot be
   * a Response here: give its URL.
   */
  modules?: Record<
    string,
    { description?: string; source: string | URL | Uint8Array | ArrayBuffer | WebAssembly.Module; lazy?: boolean }
  >;
  /**
   * Files below those of the session, see BaseArchive. A source cannot be a
   * Response here: give its URL. A restarted worker loads them again.
   */
  base?: { path: string; source: string | URL | Blob | Uint8Array | ArrayBuffer }[];
  /**
   * Limits and policy of the session, see Config. A script that outlasts
   * timeout_ms by more than 5 seconds has the worker restarted.
   */
  config?: Config | null;
  onChanges?: ((changes: ChangeSet) => void) | null;
  /** Called when a write to the store failed. The next change rewrites the store. */
  onStoreError?: ((error: unknown) => void) | null;
}

/** The module in a Web Worker: the methods of Hardness, each returning a promise. */
export declare class HardnessWorker {
  static start(options?: WorkerOptions): Promise<HardnessWorker>;
  /**
   * Stops the running script and fails every pending call with
   * HardnessInterrupted. The files come back as the last completed call left
   * them. Resolves once the shell is usable again.
   */
  interrupt(): Promise<void>;
  /** Stops the worker for good. */
  terminate(): void;
  /** The files as the last completed call left them. Empty without trackChanges. */
  snapshot(): Snapshot;
  /** Resolves once every change made so far has reached the store. */
  flush(): Promise<void>;
  /** True while a call waits for its answer. */
  readonly busy: boolean;
  /**
   * Sends a request. Calls run one after the other. signal cancels this
   * call: it rejects with the reason of the signal, and a call the worker
   * is running stops as with interrupt(), the files coming back as the last
   * completed call left them, while the calls after it still run.
   */
  call(request: Request, options?: WorkerCallOptions): Promise<Response>;
  /**
   * Unpacks a tar archive, gzipped or not, below path in the base, for the
   * calls made after it, in this worker and in those that replace it. The
   * page keeps the unpacked archive.
   */
  addBase(path: string, source: BaseArchive["source"]): Promise<void>;
  /**
   * Replaces allow, deny and blocked for the calls made after it, in this
   * worker and in those that replace it; a list left out is emptied.
   */
  setPolicy(policy?: Policy): Promise<void>;
  /** Runs a script. onOutput gets what it prints as it runs. */
  exec(script: string, options?: WorkerCallOptions): Promise<ExecResult>;
  readFile(path: string): Promise<string>;
  readBytes(path: string): Promise<Uint8Array>;
  writeFile(path: string, content: string): Promise<Entry>;
  listDir(path: string): Promise<Entry[]>;
  stat(path: string): Promise<Entry>;
  mkdir(path: string): Promise<Entry>;
  remove(path: string, options?: { recursive?: boolean }): Promise<void>;
}
