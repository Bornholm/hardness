// Host for the hardness WebAssembly module. Works in browsers and in Node.
//
//   const hardness = await Hardness.load(new URL("./hardness.wasm", import.meta.url));
//   const result = hardness.exec("echo hello | tr a-z A-Z");
//
// Hardness runs the module on the calling thread, so a long script blocks it. In a
// page, use HardnessWorker from hardness-async.js instead: same methods, but they
// return promises and the module runs in a Web Worker.
//
// The module keeps its filesystem in its own memory, so the WASI imports below
// only provide a clock, randomness and a place to print runtime panics.
//
// The host can add commands to the shell. The shell calls them and waits for
// their result, so run must be synchronous:
//
//   const hardness = await Hardness.load(source, {
//     commands: {
//       upper: {
//         description: "Upper-case the input",
//         stdin: true, // the command reads its standard input
//         run: ({ args, stdin, cwd }) => ({ stdout: new TextDecoder().decode(stdin).toUpperCase() }),
//       },
//     },
//   });
//
// run receives stdin as a Uint8Array and returns { stdout, stderr, exit_code },
// stdout and stderr being strings or Uint8Arrays. Throwing fails the command.
// A command does not see the files of the shell. See remote-commands.js for
// commands that run on a server.
//
// The host can also add WebAssembly modules built for WASI preview 1, as
// commands that do see the files of the shell, and nothing else:
//
//   const hardness = await Hardness.load(source, {
//     modules: { jq: { description: "JSON processor", source: new URL("./jq.wasm", import.meta.url) } },
//   });
//
// source is a URL, a Response, the bytes of the module or a WebAssembly.Module.
// A script also runs a module the shell holds as a file, once made executable
// with chmod +x, unless the policy denies the command "wasm". hardness.wasm
// serves every WASI call of the module: the module reads and writes the files of
// the shell, its arguments and its environment, and has no network.
//
// Files can sit below those of the session, in a base the shell reads and
// cannot change, outside snapshots, changes and quotas: the standard library
// of a language that a module needs, for instance. Each base is a tar
// archive, gzipped or not, unpacked below its path:
//
//   const hardness = await Hardness.load(source, {
//     modules: { python3: { source: new URL("./python.wasm", import.meta.url) } },
//     base: [{ path: "/usr/local/lib", source: new URL("./python-lib.tar.gz", import.meta.url) }],
//   });
//
// Writing to a file of the base copies it into the session first. Removing
// one fails. See vfs.Layered in the Go sources.
//
// A module marked lazy is fetched and compiled when a script first runs it,
// not by Hardness.load: the shell knows its name from the start, and which,
// type and help show it. hardnessTools() lists the commands of
// hardness-tools.wasm that way: unzip, zip, tar, gzip, file, od, xxd...
//
//   const hardness = await Hardness.load(source, { modules: hardnessTools() });
//   await hardness.prepare(script); // fetches the modules the script names
//   hardness.exec(script);
//
// The shell waits for a module it runs, so exec cannot fetch one with fetch:
// prepare(script) does, before exec, for the modules whose names the script
// holds as words of their own, wherever they are: "file=a" or a comment
// naming tar fetches hardness-tools.wasm too. HardnessWorker calls it before
// each exec. A module that prepare missed, whose name the script builds or
// reads from a file for instance, is fetched
// synchronously: with a synchronous request in a page, which blocks the main
// thread outside a worker, or from disk for a file: URL under Node. Where
// neither works, exec reports that it could not load it. Names given the same
// source share one compilation.
//
// A module runs on the same thread as the shell, and the deadline of the script
// stops it only when it calls WASI. A module that computes without calling it
// blocks the thread: HardnessWorker restarts its worker when a call outlasts the
// timeout of the session, but Hardness cannot.

// Version of the protocol this file speaks: the JSON requests and the
// functions of the module. Hardness.load refuses a module built for another
// one, which happens when a browser has cached one of the two files.
export const PROTOCOL_VERSION = 4;

// CHUNK_BYTES is how much of a file one request carries: the content of the
// files travels in parts, outside the JSON, which would take several times
// its size in the memory of the module.
const CHUNK_BYTES = 1 << 20;

const ERRNO_BADF = 8;
const ERRNO_NOSYS = 52;

// The status of a run of a module, as module_run returns it to hardness.wasm.
const RUN_ENDED = 0;
const RUN_REFUSED = 1;
const RUN_TRAPPED = 2;
const RUN_STOPPED = 3;
// Set in a result of hardness_wasi when the module is to stop.
const STOP_FLAG = 1 << 16;
// The modules compiled from the files of the shell, by hash, kept for the
// next run.
const COMPILED_FILES = 16;

// GuestStop unwinds a module that hardness.wasm stopped.
class GuestStop extends Error {}

// readArchive returns the bytes of a tar archive given as a URL, a Response,
// a Blob or bytes, gunzipped when they are gzipped. hardness-worker.js uses it
// too.
export async function readArchive(source) {
  let bytes;
  if (source instanceof Uint8Array) bytes = source;
  else if (source instanceof ArrayBuffer) bytes = new Uint8Array(source);
  else if (typeof Blob !== "undefined" && source instanceof Blob) bytes = new Uint8Array(await source.arrayBuffer());
  else {
    const response = source instanceof Response ? source : await fetch(source);
    if (!response.ok) throw new Error(`could not fetch the archive: ${response.status} ${response.statusText}`);
    bytes = new Uint8Array(await response.arrayBuffer());
  }
  if (bytes[0] === 0x1f && bytes[1] === 0x8b) {
    const stream = new Blob([bytes]).stream().pipeThrough(new DecompressionStream("gzip"));
    bytes = new Uint8Array(await new Response(stream).arrayBuffer());
  }
  return bytes;
}

// compileModule compiles what a module option gives as its source.
// hardness-worker.js uses it too.
export async function compileModule(source) {
  if (source instanceof WebAssembly.Module) return source;
  if (source instanceof Uint8Array || source instanceof ArrayBuffer) return WebAssembly.compile(source);
  const response = source instanceof Response ? source : await fetch(source);
  if (!response.ok) throw new HardnessError(`could not fetch ${response.url}: ${response.status}`);
  return WebAssembly.compile(await response.arrayBuffer());
}

export class HardnessError extends Error {}

// TOOLS lists the commands of hardness-tools.wasm, with their help lines. A
// test checks it against the list the module prints.
export const TOOLS = {
  base64: "encode or decode base64",
  file: "tell the kind of a file",
  gunzip: "decompress gzip files",
  gzip: "compress or decompress gzip files",
  od: "dump bytes in octal, hexadecimal or as characters",
  tar: "create, list or extract tar archives",
  unzip: "list, test or extract zip archives",
  xxd: "dump bytes in hexadecimal, or turn a dump back into bytes",
  zcat: "write gzip files decompressed",
  zip: "create or update zip archives",
};

// hardnessTools returns the commands of hardness-tools.wasm as modules
// loaded on demand, for the modules option: hardness-tools.wasm is fetched
// once, when a script first runs one of them.
export function hardnessTools(source = new URL("./hardness-tools.wasm", import.meta.url)) {
  return Object.fromEntries(Object.entries(TOOLS).map(([name, description]) => [name, { description, source, lazy: true }]));
}

// sourceKey identifies the source of a module, so that names given the same
// one share its compilation.
function sourceKey(source) {
  if (typeof source === "string" || source instanceof URL) return new URL(source, globalThis.location?.href).href;
  return source;
}

// compileModuleSync is compileModule for a module the shell is waiting for.
function compileModuleSync(source) {
  if (source instanceof WebAssembly.Module) return source;
  if (source instanceof Uint8Array || source instanceof ArrayBuffer) return new WebAssembly.Module(source);
  if (typeof Response !== "undefined" && source instanceof Response) {
    throw new Error("a Response cannot be read while a script runs: call prepare(script) before exec");
  }
  const url = new URL(source, globalThis.location?.href);
  if (url.protocol === "file:") {
    const fs = globalThis.process?.getBuiltinModule?.("node:fs");
    if (!fs) throw new Error(`${url.href} cannot be read while a script runs: call prepare(script) before exec`);
    return new WebAssembly.Module(fs.readFileSync(url));
  }
  if (typeof XMLHttpRequest === "undefined") {
    throw new Error(`${url.href} cannot be fetched while a script runs here: call prepare(script) before exec`);
  }
  const xhr = new XMLHttpRequest();
  xhr.open("GET", url.href, false);
  try {
    // Allowed in a worker only.
    xhr.responseType = "arraybuffer";
  } catch {
    // On the main thread, the bytes come as text in a charset that keeps them.
    xhr.overrideMimeType("text/plain; charset=x-user-defined");
  }
  xhr.send();
  if (xhr.status < 200 || xhr.status >= 300) throw new Error(`could not fetch ${url.href}: ${xhr.status}`);
  const bytes =
    xhr.response instanceof ArrayBuffer
      ? new Uint8Array(xhr.response)
      : Uint8Array.from(xhr.responseText, (c) => c.charCodeAt(0) & 0xff);
  return new WebAssembly.Module(bytes);
}

// ModuleSet holds the modules of the host: compiled, or waiting to be.
class ModuleSet {
  // name -> { description, source, lazy, module }
  #modules = new Map();
  // sourceKey -> WebAssembly.Module, or the promise of one
  #byKey = new Map();
  // Names compiled on demand since the last call of takeLoaded.
  #loaded = new Set();

  constructor(modules) {
    for (const [name, { description, source, lazy = false }] of Object.entries(modules)) {
      this.#modules.set(name, { description, source, lazy, module: source instanceof WebAssembly.Module ? source : null });
    }
  }

  // compile compiles the module of name, sharing the compilation of its source.
  async compile(name) {
    const entry = this.#modules.get(name);
    if (entry.module) return entry.module;
    const key = sourceKey(entry.source);
    let pending = this.#byKey.get(key);
    if (!pending) {
      pending = compileModule(entry.source);
      this.#byKey.set(key, pending);
      // A failed fetch may be tried again.
      pending.catch(() => this.#byKey.delete(key));
    }
    const module = await pending;
    this.#settle(key, module);
    return module;
  }

  // settle gives module to every name whose source is key.
  #settle(key, module) {
    this.#byKey.set(key, module);
    for (const [name, entry] of this.#modules) {
      if (entry.module || sourceKey(entry.source) !== key) continue;
      entry.module = module;
      if (entry.lazy) this.#loaded.add(name);
    }
  }

  // compileEager compiles the modules that are not lazy.
  async compileEager() {
    const eager = [...this.#modules].filter(([, entry]) => !entry.lazy).map(([name]) => name);
    await Promise.all(
      eager.map((name) =>
        this.compile(name).catch((err) => {
          throw new HardnessError(`module ${name}: ${err.message}`);
        }),
      ),
    );
  }

  // get returns the module of name, compiling it now if it is lazy.
  get(name) {
    const entry = this.#modules.get(name);
    if (!entry) throw new HardnessError(`the host has no module ${name}`);
    if (entry.module) return entry.module;
    let module;
    try {
      module = compileModuleSync(entry.source);
    } catch (err) {
      throw new HardnessError(`module ${name} is loaded on demand and could not be: ${err.message}`);
    }
    this.#settle(sourceKey(entry.source), module);
    return module;
  }

  // waiting returns the names of the lazy modules not compiled yet.
  waiting() {
    return [...this.#modules].filter(([, e]) => !e.module).map(([name]) => name);
  }

  infos() {
    return [...this.#modules].map(([name, { description }]) => ({ name, description }));
  }

  // takeLoaded returns the modules compiled on demand since its last call.
  takeLoaded() {
    const out = {};
    for (const name of this.#loaded) out[name] = this.#modules.get(name).module;
    this.#loaded.clear();
    return out;
  }

  // options returns the modules as the modules option takes them, compiled
  // where they are.
  options() {
    const out = {};
    for (const [name, { description, source, lazy, module }] of this.#modules) {
      out[name] = { description, source: module ?? source, lazy };
    }
    return out;
  }
}

// mentions tells whether script holds name as a word of its own.
function mentions(script, name) {
  const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return new RegExp(`(^|[^\\w.-])${escaped}($|[^\\w.-])`).test(script);
}

// OUTPUT_EVERY_MS is how often, at most, what a running script prints goes to
// onOutput: often enough to follow it, seldom enough that a script printing
// many short lines does not flood the page with messages.
const OUTPUT_EVERY_MS = 50;

// OutputStream hands onOutput what a script prints while it runs, as text.
// Nothing can wake it up while the module runs: it passes the output on when
// the script prints, reads the clock or calls the host, once the delay has
// passed, and at the end.
class OutputStream {
  #onOutput;
  #decoders = [null, new TextDecoder(), new TextDecoder()];
  // [stream, text] in the order of the writes.
  #chunks = [];
  #last = -Infinity;

  constructor(onOutput) {
    this.#onOutput = onOutput;
  }

  write(stream, bytes) {
    // A character cut between two writes waits in its decoder.
    const text = this.#decoders[stream]?.decode(bytes, { stream: true });
    if (text) {
      const tail = this.#chunks.at(-1);
      if (tail?.[0] === stream) tail[1] += text;
      else this.#chunks.push([stream, text]);
    }
    this.tick();
  }

  tick() {
    if (this.#chunks.length > 0 && performance.now() - this.#last >= OUTPUT_EVERY_MS) this.flush();
  }

  flush() {
    this.#last = performance.now();
    const chunks = this.#chunks;
    this.#chunks = [];
    for (const [stream, text] of chunks) {
      // An exception here would go up through the module and break it.
      try {
        this.#onOutput(text, stream === 1 ? "stdout" : "stderr");
      } catch (err) {
        console.error("onOutput failed", err);
      }
    }
  }

  end() {
    for (const stream of [1, 2]) {
      const text = this.#decoders[stream].decode();
      if (text) this.#chunks.push([stream, text]);
    }
    this.flush();
  }
}

// crashReason returns the reason of a crash when line gives one, as in
// "fatal error: out of memory", or "".
function crashReason(line) {
  return /^\s*(?:fatal error|panic): (.*\S)/.exec(line)?.[1] ?? "";
}

// HardnessInterrupted is thrown by the calls that HardnessWorker.interrupt cut short.
export class HardnessInterrupted extends HardnessError {}

// decodeBase64 turns the base64 text of a response into bytes.
export function decodeBase64(text) {
  const binary = atob(text ?? "");
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return bytes;
}

// encodeBase64 is the reverse of decodeBase64.
export function encodeBase64(bytes) {
  let binary = "";
  for (let off = 0; off < bytes.length; off += 0x8000) {
    binary += String.fromCharCode(...bytes.subarray(off, off + 0x8000));
  }
  return btoa(binary);
}

const textEncoder = new TextEncoder();
const toBase64 = (value) => {
  if (value === undefined || value === null) return undefined;
  return encodeBase64(typeof value === "string" ? textEncoder.encode(value) : value);
};

// runHostCommand answers one call of the shell to a command of the host.
function runHostCommand(commands, call) {
  const command = commands[call.name];
  if (!command) return { error: "the host has no such command" };
  try {
    const result =
      command.run({ name: call.name, args: call.args ?? [], stdin: decodeBase64(call.stdin), cwd: call.cwd }) ?? {};
    return {
      stdout: toBase64(result.stdout),
      stderr: toBase64(result.stderr),
      exit_code: result.exit_code ?? 0,
      error: result.error,
    };
  } catch (err) {
    return { error: err.message };
  }
}

// DlError is a failure of dlopen or dlsym, which the module reads with
// dlerror.
class DlError extends Error {}

// ConstructorError carries the trap of a constructor of a library, which
// ends the module: it may have loaded other libraries that use this one.
class ConstructorError extends Error {
  constructor(trap) {
    super(trap.message);
    this.trap = trap;
  }
}

// Bounds on the libraries a module loads, as wasmhost has them.
const DL_MAX_LIBRARIES = 1024;
// A failed load keeps what it made until the run ends: the loads of a run
// are bounded, failed or not.
const DL_MAX_LOADS = 4096;
// The code of the libraries of a run, failed or not.
const DL_MAX_CODE_BYTES = 256 * 2 ** 20;
const DL_MAX_NEEDED = 4096;
const DL_MAX_NEEDED_BYTES = 65536;
const DL_MAX_TABLE = 1 << 20;
const DL_MAX_MEMORY = 1 << 30;

// isTrap tells whether err ends a module without breaking hardness.wasm: a
// trap, the call stack running out, or an exception the module did not catch.
function isTrap(err) {
  return (
    err instanceof WebAssembly.RuntimeError ||
    err instanceof RangeError ||
    (typeof WebAssembly.Exception === "function" && err instanceof WebAssembly.Exception)
  );
}

// readDylink reads the dylink.0 section of a library, a side module of the
// WebAssembly dynamic linking convention, which comes first in it:
// https://github.com/WebAssembly/tool-conventions/blob/main/DynamicLinking.md
function readDylink(code) {
  const magic = [0, 0x61, 0x73, 0x6d, 1, 0, 0, 0];
  if (code.length < 8 || magic.some((b, i) => code[i] !== b)) throw new DlError("not a WebAssembly module");
  const decoder = new TextDecoder();
  let b = code;
  let p = 8;
  const uleb = () => {
    let n = 0;
    for (let shift = 0; shift < 35; shift += 7) {
      if (p >= b.length) throw new DlError("the library is truncated");
      const c = b[p++];
      n += (c & 0x7f) * 2 ** shift;
      if (!(c & 0x80)) return n;
    }
    throw new DlError("the library holds a number that is not valid");
  };
  const str = () => {
    const n = uleb();
    if (p + n > b.length) throw new DlError("the library is truncated");
    p += n;
    return decoder.decode(b.subarray(p - n, p));
  };
  if (code[p++] !== 0) throw new DlError("not a library: it has no dylink.0 section");
  const size = uleb();
  const end = p + size;
  if (end > code.length) throw new DlError("the library is truncated");
  const section = code.subarray(0, end);
  b = section;
  if (str() !== "dylink.0") throw new DlError("not a library: it has no dylink.0 section");
  const info = { memSize: 0, memAlign: 0, tableSize: 0, needed: [], weak: new Set() };
  while (p < section.length) {
    b = section;
    const kind = b[p++];
    const size = uleb();
    const end = p + size;
    if (end > section.length) throw new DlError("the library is truncated");
    // Each subsection is read within its own bytes, as wasmhost reads it.
    b = section.subarray(0, end);
    if (kind === 1) {
      info.memSize = uleb();
      info.memAlign = uleb();
      info.tableSize = uleb();
    } else if (kind === 2) {
      const n = uleb();
      if (n > DL_MAX_NEEDED) throw new DlError("the library needs too many libraries");
      let size = 0;
      for (let i = 0; i < n; i++) {
        // The bytes of the name and its NUL, as dl.c receives them.
        const len = uleb();
        if (p + len > b.length) throw new DlError("the library is truncated");
        const name = decoder.decode(b.subarray(p, p + len));
        p += len;
        size += len + 1;
        if (size > DL_MAX_NEEDED_BYTES) {
          throw new DlError(`the names of the libraries it needs take more than ${DL_MAX_NEEDED_BYTES} bytes`);
        }
        info.needed.push(name);
      }
    } else if (kind === 4) {
      // module, field, flags: WEAK is 1
      for (let n = uleb(); n > 0; n--) {
        str();
        const field = str();
        if (uleb() & 1) info.weak.add(field);
      }
    }
    p = end;
  }
  if (info.memAlign > 16) throw new DlError("the library asks for an alignment that is not valid");
  if (info.memSize > DL_MAX_MEMORY || info.tableSize > DL_MAX_TABLE) {
    throw new DlError("the library asks for more memory than a module may have");
  }
  return info;
}

// makeLinker returns the imports through which a module loads libraries with
// dlopen, as scripts/dylink/dl.c declares them. The module reads a library
// from the files of the shell; the linker instantiates it in the memory and
// the table of the module, and resolves its symbols against the module and
// the libraries loaded before. Set main to the instance of the module before
// it runs.
function makeLinker(wasi) {
  const decoder = new TextDecoder();
  const encoder = new TextEncoder();
  const linker = { main: null };
  const libraries = []; // { instance, memoryBase }
  const indexes = new Map(); // function -> index in the table
  const pending = []; // entries of the GOT waiting for their symbol
  const tags = new Map();
  let lastError = "";
  let loads = 0;
  let codeBytes = 0;

  const exports = () => linker.main.exports;
  const memory = () => new Uint8Array(exports().memory.buffer);
  // at returns the bytes of the module from ptr to ptr+len, which wasm gives
  // as signed numbers.
  const at = (ptr, len) => {
    ptr >>>= 0;
    len >>>= 0;
    const mem = memory();
    if (ptr + len > mem.length) throw new DlError("outside the memory");
    return mem.subarray(ptr, ptr + len);
  };
  const text = (ptr, len) => decoder.decode(at(ptr, len));

  // grow adds n slots to the table and returns the first. Index 0 is the
  // null function, as dlsym returns 0 for a failure: wasm-ld reserves it, a
  // module that does not gets it reserved.
  const grow = (n) => {
    const table = exports().__indirect_function_table;
    if (table.length === 0) table.grow(1);
    if (table.length + n > DL_MAX_TABLE) throw new DlError("the table of functions cannot grow");
    try {
      return table.grow(n);
    } catch {
      throw new DlError("the table of functions cannot grow");
    }
  };

  // funcIndex returns the index of fn in the table, placing it there first.
  const funcIndex = (fn) => {
    let i = indexes.get(fn);
    if (i === undefined) {
      const table = exports().__indirect_function_table;
      i = grow(1);
      table.set(i, fn);
      indexes.set(fn, i);
    }
    return i;
  };

  // lookup finds a symbol in the module, then in the libraries in the order
  // they were loaded: { fn } for a function, { addr } for data.
  const lookup = (name) => {
    for (const { instance, memoryBase } of [{ instance: linker.main, memoryBase: 0 }, ...libraries]) {
      const e = Object.hasOwn(instance.exports, name) ? instance.exports[name] : undefined;
      if (typeof e === "function") return { fn: e };
      if (e instanceof WebAssembly.Global) return { addr: (e.value + memoryBase) >>> 0 };
    }
    return null;
  };

  // resolve fills the entries of the GOT whose symbols are defined, and
  // returns the others. When the table cannot grow, it throws, and the
  // entries it did not fill stay as they were.
  const resolve = (entries) => {
    const unresolved = [];
    for (const entry of entries) {
      const s = lookup(entry.name);
      if (!s) unresolved.push(entry);
      else entry.global.value = s.fn ? funcIndex(s.fn) : s.addr;
    }
    return unresolved;
  };

  const load = (path, code) => {
    for (const name of ["memory", "__indirect_function_table", "__stack_pointer", "malloc"]) {
      if (!Object.hasOwn(exports(), name)) throw new DlError(`the module cannot load libraries: it does not export ${name}`);
    }
    if (libraries.length >= DL_MAX_LIBRARIES) throw new DlError("the module has loaded too many libraries");
    if (loads >= DL_MAX_LOADS) throw new DlError("the module has tried to load too many libraries");
    if (codeBytes + code.length > DL_MAX_CODE_BYTES) {
      throw new DlError(`the libraries of the module take more than ${DL_MAX_CODE_BYTES / 2 ** 20} MiB of code`);
    }
    loads++;
    codeBytes += code.length;
    const info = readDylink(code);
    // Synchronous, as the module waits: see instantiate.
    let module;
    try {
      module = new WebAssembly.Module(code);
    } catch (err) {
      throw new DlError(err.message);
    }
    const align = Math.max(2 ** info.memAlign, 16);
    let memoryBase = 0;
    if (info.memSize) {
      const raw = exports().malloc(info.memSize + align) >>> 0;
      if (!raw || raw + info.memSize + align > memory().length) throw new DlError("out of memory");
      memoryBase = Math.ceil(raw / align) * align;
      memory().fill(0, memoryBase, memoryBase + info.memSize);
    }
    const table = exports().__indirect_function_table;
    const tableBase = grow(info.tableSize);

    const env = {
      memory: exports().memory,
      __indirect_function_table: table,
      __stack_pointer: exports().__stack_pointer,
      __memory_base: new WebAssembly.Global({ value: "i32", mutable: false }, memoryBase),
      __table_base: new WebAssembly.Global({ value: "i32", mutable: false }, tableBase),
    };
    const got = { "GOT.mem": {}, "GOT.func": {} };
    const entries = [];
    for (const imp of WebAssembly.Module.imports(module)) {
      const { module: from, name, kind } = imp;
      if (from === "wasi_snapshot_preview1") continue;
      if (from === "env" && Object.hasOwn(env, name)) continue;
      if (from === "env" && kind === "function") {
        const s = lookup(name);
        if (s?.fn) {
          env[name] = s.fn;
          continue;
        }
        // Resolved at the first call: two libraries may need each other.
        let fn = null;
        env[name] = (...args) => {
          fn ??= lookup(name)?.fn;
          if (!fn) throw new WebAssembly.RuntimeError(`${path}: undefined function ${name}`);
          return fn(...args);
        };
      } else if ((from === "GOT.mem" || from === "GOT.func") && kind === "global") {
        const global = new WebAssembly.Global({ value: "i32", mutable: true }, 0);
        got[from][name] = global;
        entries.push({ name, global, weak: info.weak.has(name) });
      } else if (from === "env" && kind === "tag") {
        if (typeof WebAssembly.Tag !== "function") throw new DlError("this engine has no WebAssembly exceptions");
        // One tag for all the libraries, so that an exception thrown in one
        // is caught in another. A C++ exception is a pointer.
        if (!tags.has(name)) tags.set(name, new WebAssembly.Tag({ parameters: ["i32"] }));
        env[name] = tags.get(name);
      } else {
        throw new DlError(`the library imports ${from}.${name}, which the host does not provide`);
      }
    }
    let instance;
    try {
      instance = new WebAssembly.Instance(module, { env, ...got, wasi_snapshot_preview1: wasi });
    } catch (err) {
      throw new DlError(err.message);
    }
    const library = { instance, memoryBase };
    // The handle is fixed now: a constructor may load other libraries.
    const handle = libraries.push(library);
    // The GOT of the library is filled now, or after a later load for the
    // weak symbols no library defines yet. Nothing of the libraries loaded
    // before changes until the library is linked: a library that fails to
    // load leaves them as they were.
    let unresolved;
    try {
      unresolved = resolve(entries);
      const undefined_ = unresolved.find((e) => !e.weak);
      if (undefined_) throw new DlError(`undefined symbol ${undefined_.name}`);
    } catch (err) {
      libraries.pop();
      throw err;
    }
    // The libraries loaded before may wait for symbols it defines, which its
    // constructors may need through them. When the table cannot take them,
    // they wait still: the library itself is linked.
    try {
      const still = resolve(pending);
      pending.length = 0;
      pending.push(...still);
    } catch (err) {
      if (!(err instanceof DlError)) throw err;
    }
    pending.push(...unresolved);
    // A constructor that fails ends the module, as it would end a process:
    // it may have loaded other libraries that use this one.
    try {
      // A name that is not a function is not a constructor, as wasmhost has it.
      for (const name of ["__wasm_apply_data_relocs", "_initialize"]) {
        const fn = Object.hasOwn(instance.exports, name) ? instance.exports[name] : undefined;
        if (typeof fn === "function") fn();
      }
    } catch (err) {
      throw isTrap(err) ? new ConstructorError(err) : err;
    }
    return handle;
  };

  // fail keeps the error of a failed call for dlerror, and returns what the
  // module takes for a failure. GuestStop and the failures of hardness.wasm
  // go up.
  const fail = (err, result) => {
    if (!(err instanceof DlError || isTrap(err))) throw err;
    lastError = err.message;
    return result;
  };

  linker.imports = {
    needed(code, len, buf, cap) {
      try {
        const info = readDylink(at(code, len));
        const names = [...new Set(info.needed)].filter((n) => n && n !== "libc.so" && n !== "libdl.so" && !n.includes("\0"));
        const bytes = encoder.encode(names.map((n) => `${n}\0`).join(""));
        cap >>>= 0;
        if (bytes.length > cap) throw new DlError(`the names of the libraries it needs take more than ${cap} bytes`);
        at(buf, bytes.length).set(bytes);
        return bytes.length;
      } catch (err) {
        return fail(err, -1);
      }
    },
    load(code, len, pathPtr, pathLen) {
      try {
        const path = text(pathPtr, pathLen);
        return load(path, at(code, len).slice());
      } catch (err) {
        if (err instanceof ConstructorError) throw err.trap;
        return fail(err, 0);
      }
    },
    sym(handle, ptr, len) {
      try {
        const name = text(ptr, len);
        const library = libraries[handle - 1];
        if (!library) throw new DlError("not a handle of a library");
        const e = Object.hasOwn(library.instance.exports, name) ? library.instance.exports[name] : undefined;
        if (typeof e === "function") return funcIndex(e);
        if (e instanceof WebAssembly.Global) return (e.value + library.memoryBase) >>> 0;
        throw new DlError(`undefined symbol ${name}`);
      } catch (err) {
        return fail(err, 0);
      }
    },
    error(buf, cap) {
      const bytes = encoder.encode(lastError).subarray(0, cap >>> 0);
      try {
        at(buf, bytes.length).set(bytes);
      } catch {
        return 0;
      }
      return bytes.length;
    },
  };
  return linker;
}

// makeGuests returns the imports through which hardness.wasm runs modules:
// module_run instantiates one and runs it, and every WASI call of the module
// goes to hardness_wasi, with the number of the run. exports returns those of
// hardness.wasm, bytes a view of its memory.
function makeGuests(modules, exports, bytes, output) {
  const decoder = new TextDecoder();
  const encoder = new TextEncoder();
  const files = new Map();
  // The memory of each module running, by run: a module can run another.
  const runs = new Map();
  let table;

  // wasiImports returns the functions a module of run imports.
  const wasiImports = (run) => {
    if (!table) {
      const { memory, hardness_wasi_functions } = exports();
      const at = hardness_wasi_functions();
      const json = new Uint8Array(memory.buffer, Number(at >> 32n), Number(at & 0xffffffffn)).slice();
      table = JSON.parse(decoder.decode(json));
    }
    const wasi = {};
    table.forEach(({ name, results }, fn) => {
      wasi[name] = (...args) => {
        const wide = [];
        for (let i = 0; i < 9; i++) {
          const arg = args[i] ?? 0;
          wide.push(typeof arg === "bigint" ? BigInt.asUintN(64, arg) : BigInt(arg >>> 0));
        }
        // An exception of hardness.wasm leaves it broken: it goes up past
        // the module to the caller of hardness_call.
        const result = exports().hardness_wasi(run, fn, ...wide) >>> 0;
        if (result & STOP_FLAG) throw new GuestStop();
        return results.length > 0 ? result : undefined;
      };
    });
    return wasi;
  };

  const instantiate = (request, code) => {
    if (request.name) return modules.get(request.name);
    let module = files.get(request.hash);
    if (!module) {
      // Synchronous: the shell waits. Browsers allow it in a worker for any
      // size, and on the main thread for small modules only.
      module = new WebAssembly.Module(code);
      if (files.size >= COMPILED_FILES) files.delete(files.keys().next().value);
      files.set(request.hash, module);
    }
    return module;
  };

  const report = (msgPtr, msgCap, status, text) => {
    const message = encoder.encode(text ?? "").subarray(0, msgCap);
    bytes(msgPtr, message.length).set(message);
    return (BigInt(status) << 32n) | BigInt(message.length);
  };

  const guestMemory = (run) => runs.get(run)?.memory;
  const inside = (memory, offset, length) => memory && offset + length <= memory.buffer.byteLength;

  const imports = {
    module_run(run, reqPtr, reqLen, codePtr, codeLen, msgPtr, msgCap) {
      // A module may compute for long without printing.
      output.current?.flush();
      let instance;
      try {
        const request = JSON.parse(decoder.decode(bytes(reqPtr, reqLen).slice()));
        const module = instantiate(request, bytes(codePtr, codeLen).slice());
        const entry = { memory: null };
        runs.set(run, entry);
        const wasi = wasiImports(run);
        const linker = makeLinker(wasi);
        instance = new WebAssembly.Instance(module, { wasi_snapshot_preview1: wasi, hardness_dl: linker.imports });
        linker.main = instance;
        entry.memory = instance.exports.memory instanceof WebAssembly.Memory ? instance.exports.memory : null;
        if (typeof instance.exports._start !== "function") {
          runs.delete(run);
          return report(msgPtr, msgCap, RUN_REFUSED, "the module exports no _start function");
        }
      } catch (err) {
        runs.delete(run);
        if (err instanceof GuestStop) return report(msgPtr, msgCap, RUN_STOPPED, "");
        return report(msgPtr, msgCap, RUN_REFUSED, `the module could not start: ${err.message}`);
      }
      try {
        instance.exports._start();
        return report(msgPtr, msgCap, RUN_ENDED, "");
      } catch (err) {
        if (err instanceof GuestStop) return report(msgPtr, msgCap, RUN_STOPPED, "");
        if (isTrap(err)) {
          let text = err.message;
          if (err instanceof RangeError) text = "the call stack of the engine ran out";
          else if (!(err instanceof WebAssembly.RuntimeError)) text = "the module threw an exception it did not catch";
          return report(msgPtr, msgCap, RUN_TRAPPED, text);
        }
        // hardness.wasm itself failed during a call of the module.
        throw err;
      } finally {
        runs.delete(run);
      }
    },
    guest_read(run, offset, length, dst) {
      const memory = guestMemory(run);
      offset >>>= 0;
      length >>>= 0;
      if (!inside(memory, offset, length)) return 1;
      bytes(dst >>> 0, length).set(new Uint8Array(memory.buffer, offset, length));
      return 0;
    },
    guest_write(run, src, length, offset) {
      const memory = guestMemory(run);
      offset >>>= 0;
      length >>>= 0;
      if (!inside(memory, offset, length)) return 1;
      new Uint8Array(memory.buffer, offset, length).set(bytes(src >>> 0, length));
      return 0;
    },
  };
  return { imports };
}

export class Hardness {
  #exports;
  #runtime;
  #encoder = new TextEncoder();
  #decoder = new TextDecoder();
  // Set once the module has trapped: its memory is no longer to be trusted.
  #crashed = null;
  #output;
  // Set while a request runs: onOutput and the commands of the host run in
  // the middle of it, and the module cannot take another one then.
  #calling = false;
  #modules;

  constructor(exports, runtime, output, modules) {
    this.#exports = exports;
    this.#runtime = runtime;
    this.#output = output;
    this.#modules = modules;
  }

  // prepare fetches and compiles the lazy modules whose names script holds,
  // so that exec finds them ready. It returns their names. A module that
  // fails to load is left for exec to report.
  async prepare(script) {
    const names = this.#modules.waiting().filter((name) => mentions(String(script ?? ""), name));
    await Promise.all(names.map((name) => this.#modules.compile(name).catch(() => {})));
    return names;
  }

  // loadModules fetches and compiles lazy modules, all of them when names is
  // left out. It throws when one fails to load.
  async loadModules(names = this.#modules.waiting()) {
    for (const name of names) {
      try {
        await this.#modules.compile(name);
      } catch (err) {
        throw new HardnessError(`module ${name}: ${err.message}`);
      }
    }
  }

  // takeLoadedModules returns the lazy modules compiled since its last call,
  // by name. HardnessWorker hands them to the worker that replaces this one.
  takeLoadedModules() {
    return this.#modules.takeLoaded();
  }

  // modules returns the modules, as the modules option takes them, with the
  // ones compiled as WebAssembly.Module.
  get modules() {
    return this.#modules.options();
  }

  // source is a URL, a Response, or the bytes of hardness.wasm. commands maps
  // the names of the commands the host adds to the shell to
  // { description, stdin, run }, as described at the top of this file. config
  // sets the limits and the policy of the session, for instance
  // { timeout_ms: 30000, deny: ["rm"] }: see Config in hardness.d.ts.
  static async load(source, { commands = {}, modules = {}, base = [], config = null } = {}) {
    if (!Array.isArray(base)) throw new HardnessError("base: give an array of { path, source }");
    // The archives load while the module compiles.
    const archives = Promise.all(
      base.map(async ({ path, source }) => {
        try {
          return { path, bytes: await readArchive(source) };
        } catch (err) {
          throw new HardnessError(`base ${path}: ${err.message}`);
        }
      }),
    );
    // Without a handler, a failed archive would be reported as unhandled
    // when the module fails to load first.
    archives.catch(() => {});
    let memory;
    // What the Go runtime printed: the line it is printing, since a crash
    // prints its reason in several writes, the last line, and the first
    // reason of a crash, which the stacks printed after it would push out.
    const runtime = { said: "", line: "", reason: "" };
    const view = () => new DataView(memory.buffer);
    const bytes = (ptr, len) => new Uint8Array(memory.buffer, ptr, len);
    const decoder = new TextDecoder();
    const nosys = () => ERRNO_NOSYS;

    const wasi = {
      fd_write(fd, iovs, iovsLen, nwritten) {
        let text = "";
        let total = 0;
        for (let i = 0; i < iovsLen; i++) {
          const ptr = view().getUint32(iovs + i * 8, true);
          const len = view().getUint32(iovs + i * 8 + 4, true);
          text += decoder.decode(bytes(ptr, len).slice());
          total += len;
        }
        const lines = (runtime.line + text).split("\n");
        runtime.line = lines.pop().slice(-4096);
        for (const line of lines) {
          if (line.trim() === "") continue;
          console.error("[hardness.wasm]", line);
          runtime.said = line.trim();
          runtime.reason ||= crashReason(line);
        }
        view().setUint32(nwritten, total, true);
        return 0;
      },
      fd_read(fd, iovs, iovsLen, nread) {
        view().setUint32(nread, 0, true);
        return 0;
      },
      fd_close: () => 0,
      fd_fdstat_get(fd, stat) {
        if (fd > 2) return ERRNO_BADF;
        bytes(stat, 24).fill(0);
        view().setUint8(stat, 2); // character device
        return 0;
      },
      fd_prestat_get: () => ERRNO_BADF,
      fd_prestat_dir_name: () => ERRNO_BADF,
      clock_time_get(id, precision, out) {
        // The Go runtime reads the clock often: a chance to pass the output on.
        output.current?.tick();
        const ms = id === 0 ? Date.now() : performance.now();
        view().setBigUint64(out, BigInt(Math.round(ms * 1e6)), true);
        return 0;
      },
      // A browser cannot block, so every subscription fires at once. The Go
      // runtime calls again until its own deadline has passed.
      poll_oneoff(subs, events, nsubs, nevents) {
        for (let i = 0; i < nsubs; i++) {
          const sub = subs + i * 48;
          const event = events + i * 32;
          bytes(event, 32).fill(0);
          view().setBigUint64(event, view().getBigUint64(sub, true), true);
          view().setUint8(event + 10, view().getUint8(sub + 8));
        }
        view().setUint32(nevents, nsubs, true);
        return 0;
      },
      random_get(ptr, len) {
        for (let off = 0; off < len; off += 65536) {
          crypto.getRandomValues(bytes(ptr + off, Math.min(65536, len - off)));
        }
        return 0;
      },
      args_sizes_get(argc, size) {
        view().setUint32(argc, 0, true);
        view().setUint32(size, 0, true);
        return 0;
      },
      args_get: () => 0,
      environ_sizes_get(count, size) {
        view().setUint32(count, 0, true);
        view().setUint32(size, 0, true);
        return 0;
      },
      environ_get: () => 0,
      proc_exit(code) {
        throw new HardnessError(`hardness.wasm exited with code ${code}`);
      },
    };
    // The result of the host command being run, until the module has read it.
    let hostResult = new Uint8Array(0);
    // The OutputStream of the exec request being handled, if it asked for one.
    const output = { current: null };
    const host = {
      output(stream, ptr, len) {
        output.current?.write(stream, bytes(ptr, len));
      },
      host_call(ptr, len) {
        // The command may take long: what came before it shows first.
        output.current?.flush();
        const call = JSON.parse(decoder.decode(bytes(ptr, len).slice()));
        hostResult = textEncoder.encode(JSON.stringify(runHostCommand(commands, call)));
        return hostResult.length;
      },
      host_read(ptr) {
        bytes(ptr, hostResult.length).set(hostResult);
      },
    };
    const moduleSet = new ModuleSet(modules);
    await moduleSet.compileEager();
    const guests = makeGuests(moduleSet, () => instance.exports, bytes, output);
    // Anything else the runtime imports is reported as unsupported.
    const imports = {
      hardness: { ...host, ...guests.imports },
      wasi_snapshot_preview1: new Proxy(wasi, {
        get: (target, name) => target[name] ?? nosys,
      }),
    };

    let instance;
    if (source instanceof Uint8Array || source instanceof ArrayBuffer) {
      ({ instance } = await WebAssembly.instantiate(source, imports));
    } else {
      const response = source instanceof Response ? source : fetch(source);
      ({ instance } = await WebAssembly.instantiateStreaming(response, imports));
    }
    memory = instance.exports.memory;
    instance.exports._initialize();
    const version = instance.exports.hardness_version?.() ?? 0;
    if (version !== PROTOCOL_VERSION) {
      throw new HardnessError(
        `hardness.wasm speaks version ${version} of the protocol and hardness.js version ${PROTOCOL_VERSION}: take both from the same release`,
      );
    }
    const hardness = new Hardness(instance.exports, runtime, output, moduleSet);
    // The module takes its configuration with its first request only.
    if (config) hardness.call({ op: "configure", config });
    const infos = Object.entries(commands).map(([name, { description, stdin }]) => ({ name, description, stdin }));
    if (infos.length > 0) hardness.call({ op: "register_commands", commands: infos });
    const moduleInfos = moduleSet.infos();
    if (moduleInfos.length > 0) hardness.call({ op: "register_modules", modules: moduleInfos });
    for (const { path, bytes } of await archives) {
      const response = hardness.callRaw({ op: "add_base", path, payload: bytes });
      if (!response.ok) throw new HardnessError(`base ${path}: ${response.error}`);
    }
    return hardness;
  }

  // callRaw sends one request object and returns the response object, whether
  // the request succeeded (ok: true) or not (ok: false, error). The payload of
  // a restore_write request is a Uint8Array, sent outside the JSON; the one
  // of a read_chunk response comes back as response.payload.
  //
  // It throws a HardnessError when the module crashes, which is what happens
  // when a script takes more memory than the module may have, or more of the
  // call stack of the engine. The module is
  // then unusable, with the files it held: load another one. HardnessWorker
  // does it by itself and brings back the files of the last completed call.
  //
  // onOutput, for an exec request, is called with what the script prints
  // while it runs, as for exec.
  callRaw(request, { onOutput = null } = {}) {
    if (this.#crashed) throw new HardnessError(`the hardness module crashed earlier: ${this.#crashed}`);
    if (this.#calling) {
      throw new HardnessError("a request is running: onOutput and the commands of the host cannot send another one");
    }
    this.#calling = true;
    const stream = onOutput && request.op === "exec" ? new OutputStream(onOutput) : null;
    this.#output.current = stream;
    try {
      return this.#callRaw(stream ? { ...request, stream: true } : request);
    } finally {
      this.#output.current = null;
      this.#calling = false;
      stream?.end();
    }
  }

  #callRaw(request) {
    const { memory, hardness_alloc, hardness_free, hardness_call, hardness_payload } = this.#exports;
    const { payload, ...fields } = request;
    const input = this.#encoder.encode(JSON.stringify({ v: PROTOCOL_VERSION, ...fields }));
    let located, out;
    try {
      const ptr = hardness_alloc(input.length);
      new Uint8Array(memory.buffer, ptr, input.length).set(input);
      let payloadPtr = 0;
      if (payload?.length > 0) {
        payloadPtr = hardness_alloc(payload.length);
        new Uint8Array(memory.buffer, payloadPtr, payload.length).set(payload);
      }
      located = hardness_call(ptr, input.length, payloadPtr, payload?.length ?? 0);
      const at = hardness_payload();
      if (at !== 0n) out = new Uint8Array(memory.buffer, Number(at >> 32n), Number(at & 0xffffffffn)).slice();
      hardness_free(ptr);
      if (payloadPtr !== 0) hardness_free(payloadPtr);
    } catch (err) {
      // Whatever leaves the module in the middle of a call stopped the Go
      // runtime between two instructions: a trap, the call stack of the
      // engine running out (a RangeError in V8), or an exception thrown by an
      // import. The module cannot be called again.
      const { reason, said, line } = this.#runtime;
      const stack = err instanceof RangeError ? "the call stack of the engine ran out" : "";
      this.#crashed = reason || crashReason(line) || stack || line.trim() || said || err.message;
      throw new HardnessError(`the hardness module crashed: ${this.#crashed}`);
    }
    const outPtr = Number(located >> 32n);
    const outLen = Number(located & 0xffffffffn);
    const output = new Uint8Array(memory.buffer, outPtr, outLen).slice();
    const response = JSON.parse(this.#decoder.decode(output));
    if (out) response.payload = out;
    return response;
  }

  // crashed is true once the module has crashed: it is then unusable.
  get crashed() {
    return this.#crashed !== null;
  }

  // snapshot returns the files and the working directory, the content of
  // each file in base64 in its data field: what a store keeps and restore
  // takes back.
  snapshot() {
    const { snapshot } = this.call({ op: "snapshot" });
    this.#readContents(snapshot.entries, snapshot.generation);
    return snapshot;
  }

  // changes returns what changed after generation since, the content of the
  // files in base64 as in snapshot.
  changes(since = 0) {
    const { changes } = this.call({ op: "changes", since });
    this.#readContents(changes.upserts, changes.generation);
    return changes;
  }

  // restore puts the files of a snapshot in place of those of the session,
  // and returns the last response. When it fails, the session keeps its files.
  restore(snapshot) {
    const contents = new Map();
    const entries = (snapshot.entries ?? []).map(({ data, bytes: given, ...entry }) => {
      if (entry.is_dir) return entry;
      // The content as bytes, as the OPFS files give it, saves the base64.
      if (given instanceof Uint8Array) {
        contents.set(entry.path, given);
        return { ...entry, size: given.length };
      }
      // Protocol 1 left out the data of an empty file, and stores keep
      // what it gave; a file with a size and no data lost its content.
      if (data === undefined && entry.size > 0) {
        throw new HardnessError(`restore: no content for ${entry.path}`);
      }
      const bytes = decodeBase64(data);
      contents.set(entry.path, bytes);
      return { ...entry, size: bytes.length };
    });
    this.call({ op: "restore_begin", snapshot: { cwd: snapshot.cwd ?? "", entries } });
    for (const [path, bytes] of contents) {
      for (let offset = 0; offset < bytes.length; offset += CHUNK_BYTES) {
        this.call({ op: "restore_write", path, offset, payload: bytes.subarray(offset, offset + CHUNK_BYTES) });
      }
    }
    return this.call({ op: "restore_commit" });
  }

  #readContents(entries, generation) {
    for (const entry of entries) {
      if (entry.is_dir) continue;
      const bytes = new Uint8Array(entry.size ?? 0);
      for (let offset = 0; offset < bytes.length; ) {
        const { payload, generation: now } = this.call({ op: "read_chunk", path: entry.path, offset, length: CHUNK_BYTES });
        if (now !== generation || !payload || offset + payload.length > bytes.length) {
          throw new HardnessError(`read_chunk ${entry.path}: the file changed while it was read`);
        }
        bytes.set(payload, offset);
        offset += payload.length;
      }
      entry.data = encodeBase64(bytes);
    }
  }

  // call is callRaw, except that a failed request throws a HardnessError.
  call(request, options) {
    const response = this.callRaw(request, options);
    if (!response.ok) throw new HardnessError(response.error);
    return response;
  }

  // addBase unpacks a tar archive, gzipped or not, below path in the base of
  // the session, for the scripts run after it, as the base option of load
  // does. source is a URL, a Response, a Blob or bytes.
  async addBase(path, source) {
    let payload;
    try {
      payload = await readArchive(source);
    } catch (err) {
      throw new HardnessError(`base ${path}: ${err.message}`);
    }
    const response = this.callRaw({ op: "add_base", path, payload });
    if (!response.ok) throw new HardnessError(`base ${path}: ${response.error}`);
  }

  // setPolicy replaces the allow, deny and blocked lists of the session, for
  // the scripts run after it. A list left out is emptied: setPolicy({})
  // allows every command again. The limits stay those of load.
  setPolicy({ allow, deny, blocked } = {}) {
    this.call({ op: "set_policy", config: { allow, deny, blocked } });
  }

  // exec runs a shell script. It returns
  // { stdout, stderr, exit_code, timed_out, truncated, cwd, commands,
  // duration_ms }.
  //
  // onOutput(text, stream), stream being "stdout" or "stderr", receives what
  // the script prints while it runs, every 50 ms at most, and the rest before
  // exec returns: the same text as the result, within max_output_bytes. On
  // the main thread, the page only repaints once exec has returned: use
  // HardnessWorker to show it as it comes.
  exec(script, { onOutput = null } = {}) {
    return this.call({ op: "exec", script }, { onOutput }).result;
  }

  readFile(path) {
    return this.call({ op: "read_file", path }).content ?? "";
  }

  // readBytes returns the content of any file, text or not, as a Uint8Array.
  readBytes(path) {
    return decodeBase64(this.call({ op: "read_bytes", path }).data);
  }

  writeFile(path, content) {
    return this.call({ op: "write_file", path, content }).entry;
  }

  listDir(path) {
    return this.call({ op: "list_dir", path }).entries ?? [];
  }

  stat(path) {
    return this.call({ op: "stat", path }).entry;
  }

  mkdir(path) {
    return this.call({ op: "mkdir", path }).entry;
  }

  remove(path, { recursive = false } = {}) {
    this.call({ op: "remove", path, recursive });
  }
}
