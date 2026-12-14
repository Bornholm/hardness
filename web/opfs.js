// Files of a HardnessWorker kept in the origin private file system (OPFS) of
// the browser, by the worker itself. Used by hardness-worker.js when
// HardnessWorker.start is given { opfs: name }; deleteOPFSFiles is for pages.
//
// The shell keeps its files in the memory of the module, as always. After
// each call that changed them, the worker writes the changes here before it
// answers, so that a worker started again, after a crash, an interrupt() or a
// reload, finds the files of the last call that completed. The page holds no
// copy of them.
//
// Layout, under the directory hardness-<name> of the OPFS root:
//
//   index-0.json, index-1.json  the list of the files: { generation, cwd,
//                               entries: [{ path, is_dir, mode, mod_time,
//                               size, blob }] }
//   blobs/<id>                  the content of one version of one file
//
// A change set writes the content it brings to new blobs, then the index in
// the slot that does not hold the current one, then removes the blobs no
// index refers to. The index of the highest generation that reads back whole
// is the current one: a write cut short leaves the previous state.
//
// A Web Lock gives the files to one worker at a time, so that two tabs do not
// overwrite each other: the second one fails to start.

const NAME = /^[A-Za-z0-9._-]{1,64}$/;
const LOCK_WAIT_MS = 5000;

export class OPFSBusyError extends Error {}

// checkOPFSName throws when name cannot name the files of a worker.
export function checkOPFSName(name) {
  if (typeof name !== "string" || !NAME.test(name) || name === "." || name === "..") {
    throw new Error(`invalid OPFS name ${JSON.stringify(name)}: use 1 to 64 letters, digits, dots, dashes or underscores`);
  }
}

const lockName = (name) => `hardness-opfs:${name}`;

// holdLock takes the lock of name and keeps it until release() is called or
// the worker ends. A worker that was just terminated may still hold it for a
// moment, hence the wait before giving up.
async function holdLock(name) {
  const deadline = Date.now() + LOCK_WAIT_MS;
  for (;;) {
    let release;
    const held = new Promise((resolve) => {
      navigator.locks.request(lockName(name), { ifAvailable: true }, (lock) => {
        if (!lock) {
          resolve(false);
          return undefined;
        }
        resolve(true);
        return new Promise((r) => (release = r));
      });
    });
    if (await held) return () => release();
    if (Date.now() >= deadline) {
      throw new OPFSBusyError(`the files "${name}" are open elsewhere, in another tab maybe`);
    }
    await new Promise((r) => setTimeout(r, 100));
  }
}

// readText returns the text of a file, or null when there is none. Any other
// failure is thrown: taken for "nothing saved", it would lead the next
// change set to drop the files that were.
async function readText(dir, name) {
  let handle;
  try {
    handle = await dir.getFileHandle(name);
  } catch (err) {
    if (err?.name === "NotFoundError") return null;
    throw err;
  }
  return await (await handle.getFile()).text();
}

async function writeBytes(dir, name, bytes) {
  const handle = await dir.getFileHandle(name, { create: true });
  const access = await handle.createSyncAccessHandle();
  try {
    access.truncate(0);
    let offset = 0;
    while (offset < bytes.length) offset += access.write(bytes.subarray(offset), { at: offset });
    access.flush();
  } finally {
    access.close();
  }
}

const encoder = new TextEncoder();

function base64ToBytes(text) {
  const binary = atob(text ?? "");
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return bytes;
}

// readIndex returns the valid index of the highest generation, with its slot,
// or null when nothing was saved. When there are indexes and none of them
// reads back whole, it throws rather than start from empty files.
async function readIndex(root) {
  let best = null;
  let found = false;
  let failure = null;
  const present = [false, false];
  for (const slot of [0, 1]) {
    let text;
    try {
      text = await readText(root, `index-${slot}.json`);
    } catch (err) {
      failure = err; // the other slot may still do
      found = true;
      continue;
    }
    if (text === null) continue;
    found = true;
    present[slot] = true;
    let index;
    try {
      index = JSON.parse(text);
    } catch {
      continue; // cut short
    }
    if (!Number.isSafeInteger(index?.generation) || !Array.isArray(index.entries)) continue;
    if (!best || index.generation > best.index.generation) best = { index, slot };
  }
  if (!best && !failure && present[0] && !present[1]) {
    // The first list goes in slot 0, then in slot 1: a slot 0 cut short with
    // no slot 1 is a first list, so nothing had been saved. The blobs it
    // wrote are dropped at the next change set.
    return null;
  }
  if (found && !best) {
    const why = failure ? `: ${failure.message ?? failure}` : "";
    throw new Error(`the list of the files in OPFS is unreadable${why}; deleteOPFSFiles(name) starts over from no files`);
  }
  return best;
}

// OPFSFiles are the files of one name, opened by openOPFS.
export class OPFSFiles {
  #root;
  #blobs;
  #release;
  #index;
  #slot;
  #nextBlob = 0;

  constructor(root, blobs, release, current) {
    this.#root = root;
    this.#blobs = blobs;
    this.#release = release;
    this.#index = current?.index ?? { generation: 0, cwd: "", entries: [] };
    this.#slot = current?.slot ?? 1;
    for (const entry of this.#index.entries) {
      const n = Number(entry.blob);
      if (Number.isSafeInteger(n) && n >= this.#nextBlob) this.#nextBlob = n + 1;
    }
  }

  // load returns the files as Hardness.restore takes them, the content of
  // each file as bytes, or null when nothing was saved yet.
  async load() {
    if (this.#index.generation === 0) return null;
    const entries = [];
    for (const { blob, ...entry } of this.#index.entries) {
      if (entry.is_dir) {
        entries.push(entry);
        continue;
      }
      let bytes = new Uint8Array(0);
      if (blob !== undefined) {
        const file = await (await this.#blobs.getFileHandle(blob)).getFile();
        bytes = new Uint8Array(await file.arrayBuffer());
      }
      entries.push({ ...entry, bytes });
    }
    return { cwd: this.#index.cwd, entries };
  }

  // apply saves a set of changes: { cwd, removed, upserts }, the content of
  // the files in base64 in their data field, as Hardness.changes gives it.
  async apply(changes, { reset = false } = {}) {
    const isUnder = (path, dir) => path === dir || path.startsWith(dir + "/");
    const byPath = new Map(reset ? [] : this.#index.entries.map((e) => [e.path, e]));
    for (const removed of changes.removed ?? []) {
      for (const path of byPath.keys()) if (isUnder(path, removed)) byPath.delete(path);
    }
    for (const { data, ...entry } of changes.upserts ?? []) {
      if (!entry.is_dir) {
        const bytes = base64ToBytes(data);
        if (bytes.length > 0) {
          entry.blob = String(this.#nextBlob++);
          await writeBytes(this.#blobs, entry.blob, bytes);
        }
      }
      byPath.set(entry.path, entry);
    }
    await this.#commit({ cwd: changes.cwd ?? "", entries: [...byPath.values()] });
  }

  // replace saves a whole snapshot in place of what is saved.
  async replace(snapshot) {
    await this.apply({ cwd: snapshot.cwd, removed: [], upserts: snapshot.entries ?? [] }, { reset: true });
  }

  async #commit({ cwd, entries }) {
    entries.sort((a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0));
    const index = { generation: this.#index.generation + 1, cwd, entries };
    const bytes = encoder.encode(JSON.stringify(index));
    let slot = 1 - this.#slot;
    await writeBytes(this.#root, `index-${slot}.json`, bytes);
    if (index.generation === 1) {
      // The first list goes in both slots: a saved state always has two, and
      // slot 0 alone can only be a first list cut short.
      slot = 1;
      await writeBytes(this.#root, `index-${slot}.json`, bytes);
    }
    this.#index = index;
    this.#slot = slot;
    await this.#collect();
  }

  // collect removes the blobs the current index does not refer to.
  async #collect() {
    const used = new Set(this.#index.entries.map((e) => e.blob).filter((b) => b !== undefined));
    const unused = [];
    for await (const name of this.#blobs.keys()) if (!used.has(name)) unused.push(name);
    for (const name of unused) await this.#blobs.removeEntry(name).catch(() => {});
  }

  // close gives the files back for another worker to open.
  close() {
    this.#release?.();
    this.#release = null;
  }
}

// openOPFS takes the files of name for this worker. It rejects with an
// OPFSBusyError when another one holds them.
export async function openOPFS(name) {
  checkOPFSName(name);
  const release = await holdLock(name);
  try {
    const root = await (await navigator.storage.getDirectory()).getDirectoryHandle(`hardness-${name}`, { create: true });
    const blobs = await root.getDirectoryHandle("blobs", { create: true });
    const files = new OPFSFiles(root, blobs, release, await readIndex(root));
    return files;
  } catch (err) {
    release();
    throw err;
  }
}

// deleteOPFSFiles deletes the files of name. It rejects with an
// OPFSBusyError while a worker holds them: terminate it first.
export async function deleteOPFSFiles(name) {
  checkOPFSName(name);
  const release = await holdLock(name);
  try {
    await (await navigator.storage.getDirectory()).removeEntry(`hardness-${name}`, { recursive: true }).catch((err) => {
      if (err?.name !== "NotFoundError") throw err;
    });
  } finally {
    release();
  }
}
