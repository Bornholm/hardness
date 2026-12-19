// Types of hardness.js, and of the JSON exchanged with the module.

/** Version of the protocol this release speaks. */
export declare const PROTOCOL_VERSION: number;

/** Thrown when a request fails or the module cannot be used. */
export declare class HardnessError extends Error {}

/** Thrown by the calls that HardnessWorker.interrupt or terminate cut short. */
export declare class HardnessInterrupted extends HardnessError {}

export declare function decodeBase64(text: string | null | undefined): Uint8Array;
export declare function encodeBase64(bytes: Uint8Array): string;
/** The bytes of a tar archive, gunzipped when they are gzipped. */
export declare function readArchive(source: BaseArchive["source"]): Promise<Uint8Array>;
/** Compiles the source of a module, as the modules option takes it. */
export declare function compileModule(source: HostModule["source"]): Promise<WebAssembly.Module>;

/** One command the shell was asked to run. */
export interface CommandRecord {
  args: string[];
  exit_code: number;
  /** True when the command was unknown or refused by the policy. */
  blocked: boolean;
  /** How long the command ran, in milliseconds. The commands of a pipeline overlap. */
  duration_ms: number;
}

/** Outcome of one script. */
export interface ExecResult {
  stdout: string;
  stderr: string;
  /** 124 when the script ran out of time. */
  exit_code: number;
  timed_out: boolean;
  /** True when stdout or stderr was cut to its size limit. */
  truncated: boolean;
  cwd: string;
  commands: CommandRecord[];
  /**
   * How long the shell spent on the script, in milliseconds. A caller that
   * waited much longer lost the time outside the shell.
   */
  duration_ms: number;
}

/** A file or a directory, as stat and listDir describe it. */
export interface Entry {
  name: string;
  path: string;
  is_dir: boolean;
  size: number;
  /** RFC 3339. */
  mod_time: string;
}

/** A file or a directory of a snapshot or of a set of changes. */
export interface SnapshotEntry {
  path: string;
  is_dir?: boolean;
  /** Size of a file, which is all the snapshot and changes requests give of it. */
  size?: number;
  /**
   * Content of a file, in base64: in what Hardness.snapshot and Hardness.changes
   * return and Hardness.restore takes, read and written in parts.
   */
  data?: string;
  /** RFC 3339. */
  mod_time?: string;
  /** Permission bits. Without them the entry gets the default ones. */
  mode?: number;
}

/** The files and the working directory, each directory before what it holds. */
export interface Snapshot {
  cwd: string;
  generation?: number;
  entries: SnapshotEntry[];
}

/**
 * What changed after a generation. A removed path stands for everything below
 * it, and removals are applied before upserts.
 */
export interface ChangeSet {
  generation: number;
  cwd: string;
  removed: string[];
  upserts: SnapshotEntry[];
}

/** Declaration of a host command. */
export interface CommandInfo {
  name: string;
  description?: string;
  stdin?: boolean;
}

export type Request =
  | { op: "exec"; script: string; stream?: boolean }
  | { op: "read_file" | "read_bytes" | "list_dir" | "stat" | "mkdir"; path: string }
  | { op: "write_file"; path: string; content: string }
  | { op: "remove"; path: string; recursive?: boolean }
  | { op: "snapshot" }
  | { op: "changes"; since?: number }
  | { op: "read_chunk"; path: string; offset?: number; length?: number }
  | { op: "restore_begin"; snapshot: Snapshot }
  | { op: "restore_write"; path: string; offset?: number; payload: Uint8Array }
  | { op: "restore_commit" }
  | { op: "register_commands"; commands: CommandInfo[] }
  | { op: "register_modules"; modules: { name: string; description?: string }[] }
  | { op: "configure"; config: Config }
  | { op: "set_policy"; config: Policy }
  | { op: "add_base"; path: string; payload: Uint8Array };

/**
 * Receives what a script prints while it runs, every 50 ms at most, and the
 * rest before the call returns: the same text as the result, within
 * max_output_bytes.
 */
export type OnOutput = (text: string, stream: "stdout" | "stderr") => void;

export interface ExecOptions {
  onOutput?: OnOutput | null;
}

/**
 * Limits and policy of a session. A field left out keeps its default. The
 * module takes it with its first request only: pass it to load or start.
 */
export interface Config {
  /** Bounds one exec call, in milliseconds (default 10000). */
  timeout_ms?: number;
  /** Bounds each of stdout and stderr (default 262144). */
  max_output_bytes?: number;
  /** Quota of the files (default 64 MiB) and how many there may be (default 100000). */
  max_file_bytes?: number;
  max_files?: number;
  /** Bounds one variable or command substitution (default 16 MiB). */
  max_value_bytes?: number;
  /** Bounds one brace expansion or array (default 200000). */
  max_words?: number;
  /** Bounds nested calls of functions, eval, source and scripts (default 64). */
  max_depth?: number;
  /** Bounds the size of a script (default: none). */
  max_script_bytes?: number;
  /** Bounds the commands one exec call starts, echo and test apart (default: none). */
  max_commands?: number;
  /** Bounds what sort and tail hold in memory (default 64 MiB). */
  max_sort_bytes?: number;
  /** The only commands a script may run, when not empty. */
  allow?: string[];
  /** Commands a script may not run. Wins over allow. */
  deny?: string[];
  /** Texts a script must not contain. A filter on the text: use deny to forbid a command. */
  blocked?: string[];
}

/** The part of Config that setPolicy changes once the session exists. */
export type Policy = Pick<Config, "allow" | "deny" | "blocked">;

export interface Response {
  v: number;
  ok: boolean;
  error?: string;
  result?: ExecResult;
  content?: string;
  /** Answer to read_bytes, in base64. */
  data?: string;
  entries?: Entry[];
  entry?: Entry;
  snapshot?: Snapshot;
  changes?: ChangeSet;
  /** Answer to read_chunk, outside the JSON. */
  payload?: Uint8Array;
  /** Changes whenever the files do. */
  generation: number;
  cwd: string;
}

/** What the shell hands to a command of the host. */
export interface HostCall {
  name: string;
  /** Arguments, without the command name. */
  args: string[];
  stdin: Uint8Array;
  cwd: string;
}

export interface HostResult {
  stdout?: string | Uint8Array;
  stderr?: string | Uint8Array;
  exit_code?: number;
  /** Set when the command could not run at all. */
  error?: string;
}

/** A command the host adds to the shell. The shell waits for run to return. */
export interface HostCommand {
  /** Shown by the help command. */
  description?: string;
  /** True when the command reads its standard input. */
  stdin?: boolean;
  run(call: HostCall): HostResult | void;
}

export type HostCommands = Record<string, HostCommand>;

/**
 * A WebAssembly module built for WASI preview 1, added to the shell as a
 * command. It sees the files of the shell and nothing else.
 */
export interface HostModule {
  /** Shown by the help command. */
  description?: string;
  source: string | URL | Response | Uint8Array | ArrayBuffer | WebAssembly.Module;
  /**
   * Fetch and compile the module when a script first runs it, not at load.
   * Names given the same source share one compilation.
   */
  lazy?: boolean;
}

/** The commands of hardness-tools.wasm, with their help lines. */
export declare const TOOLS: Readonly<Record<string, string>>;
/**
 * The commands of hardness-tools.wasm as lazy modules: unzip, zip, tar, gzip,
 * gunzip, zcat, file, od, xxd and base64. source defaults to
 * hardness-tools.wasm next to hardness.js.
 */
export declare function hardnessTools(source?: HostModule["source"]): HostModules;

export type HostModules = Record<string, HostModule>;

/**
 * A tar archive, gzipped or not, unpacked below path into the base: files the
 * shell reads and cannot change, outside snapshots, changes and quotas.
 * Writing to one copies it into the session first; removing one fails.
 */
export interface BaseArchive {
  /** Absolute directory the archive is unpacked into. */
  path: string;
  source: string | URL | Response | Blob | Uint8Array | ArrayBuffer;
}

export interface LoadOptions {
  commands?: HostCommands;
  modules?: HostModules;
  base?: BaseArchive[];
  config?: Config | null;
}

/**
 * The module, run on the calling thread: a long script blocks it. In a page,
 * use HardnessWorker.
 */
export declare class Hardness {
  /** source is a URL, a Response, or the bytes of hardness.wasm. */
  static load(
    source: string | URL | Response | Promise<Response> | Uint8Array | ArrayBuffer,
    options?: LoadOptions,
  ): Promise<Hardness>;
  /** Sends a request and returns the response, failed or not. onOutput is for an exec request. */
  callRaw(request: Request, options?: ExecOptions): Response;
  /** callRaw, except that a failed request throws a HardnessError. */
  call(request: Request, options?: ExecOptions): Response;
  /** True once the module has crashed: it is then unusable. */
  readonly crashed: boolean;
  /**
   * Fetches and compiles the lazy modules whose names the script holds, so
   * that exec finds them ready, and resolves to their names. A module that
   * fails to load is left for exec to report.
   */
  prepare(script: string): Promise<string[]>;
  /** Fetches and compiles lazy modules, all of them by default. */
  loadModules(names?: string[]): Promise<void>;
  /** The lazy modules compiled since the last call, by name. */
  takeLoadedModules(): Record<string, WebAssembly.Module>;
  /** The modules, as the modules option takes them, compiled where they are. */
  readonly modules: HostModules;
  /** The files, with their content in base64. */
  snapshot(): Snapshot;
  /** What changed after a generation, with the content of the files in base64. */
  changes(since?: number): ChangeSet;
  /** Puts the files of a snapshot in place of those of the session. */
  restore(snapshot: Snapshot): Response;
  /** Unpacks a tar archive, gzipped or not, below path in the base, for the scripts run after it. */
  addBase(path: string, source: BaseArchive["source"]): Promise<void>;
  /** Replaces allow, deny and blocked for the scripts run after it; a list left out is emptied. */
  setPolicy(policy?: Policy): void;
  /**
   * Runs a script. onOutput gets what it prints as it runs; on the main
   * thread, the page repaints only once exec has returned.
   */
  exec(script: string, options?: ExecOptions): ExecResult;
  readFile(path: string): string;
  readBytes(path: string): Uint8Array;
  writeFile(path: string, content: string): Entry;
  listDir(path: string): Entry[];
  stat(path: string): Entry;
  mkdir(path: string): Entry;
  remove(path: string, options?: { recursive?: boolean }): void;
}
