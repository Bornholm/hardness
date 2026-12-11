// Host for the leash WebAssembly module. Works in browsers and in Node.
//
//   const leash = await Leash.load(new URL("./leash.wasm", import.meta.url));
//   const result = leash.exec("echo hello | tr a-z A-Z");
//
// Leash runs the module on the calling thread, so a long script blocks it. In a
// page, use LeashWorker from leash-async.js instead: same methods, but they
// return promises and the module runs in a Web Worker.
//
// The module keeps its filesystem in its own memory, so the WASI imports below
// only provide a clock, randomness and a place to print runtime panics.

const ERRNO_BADF = 8;
const ERRNO_NOSYS = 52;

export class LeashError extends Error {}

// LeashInterrupted is thrown by the calls that LeashWorker.interrupt cut short.
export class LeashInterrupted extends LeashError {}

// decodeBase64 turns the base64 text of a response into bytes.
export function decodeBase64(text) {
  const binary = atob(text ?? "");
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return bytes;
}

export class Leash {
  #exports;
  #encoder = new TextEncoder();
  #decoder = new TextDecoder();

  constructor(exports) {
    this.#exports = exports;
  }

  // source is a URL, a Response, or the bytes of leash.wasm.
  static async load(source) {
    let memory;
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
        if (text.trim() !== "") console.error("[leash.wasm]", text.trimEnd());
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
        throw new LeashError(`leash.wasm exited with code ${code}`);
      },
    };
    // Anything else the runtime imports is reported as unsupported.
    const imports = {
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
    return new Leash(instance.exports);
  }

  // callRaw sends one request object and returns the response object, whether
  // the request succeeded (ok: true) or not (ok: false, error).
  callRaw(request) {
    const { memory, leash_alloc, leash_free, leash_call } = this.#exports;
    const input = this.#encoder.encode(JSON.stringify(request));
    const ptr = leash_alloc(input.length);
    let located;
    try {
      new Uint8Array(memory.buffer, ptr, input.length).set(input);
      located = leash_call(ptr, input.length);
    } finally {
      leash_free(ptr);
    }
    const outPtr = Number(located >> 32n);
    const outLen = Number(located & 0xffffffffn);
    const output = new Uint8Array(memory.buffer, outPtr, outLen).slice();
    return JSON.parse(this.#decoder.decode(output));
  }

  // call is callRaw, except that a failed request throws a LeashError.
  call(request) {
    const response = this.callRaw(request);
    if (!response.ok) throw new LeashError(response.error);
    return response;
  }

  // exec runs a shell script. It resolves to
  // { stdout, stderr, exit_code, timed_out, truncated, cwd, commands }.
  exec(script) {
    return this.call({ op: "exec", script }).result;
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
