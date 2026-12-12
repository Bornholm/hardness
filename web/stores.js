// Stores persist the files of a HardnessWorker. They all have the same three
// methods, so one can replace another:
//
//   load()          resolves to { cwd, entries } or to null when nothing is saved
//   apply(changes)  saves a set of changes: { cwd, removed, upserts }
//   clear()         deletes everything saved
//
// An entry is { path, is_dir?, data?, mod_time? }, data being the content of a
// file in base64. In a change set, a removed path stands for everything below
// it, and removals are applied before upserts.
//
// The in-memory filesystem stays the reference: a store is a copy that follows
// it, one call late at most. To write another store, for instance one that
// sends the changes to a server, implement these three methods.

// snapshotToChanges describes a whole snapshot as a set of changes, to copy it
// into an empty store.
export function snapshotToChanges(snapshot) {
  return { cwd: snapshot.cwd ?? "", removed: [], upserts: snapshot.entries ?? [] };
}

const isUnder = (path, dir) => path === dir || path.startsWith(dir + "/");
const byPath = (a, b) => (a.path < b.path ? -1 : a.path > b.path ? 1 : 0);

// MemoryStore keeps the files in the page. They are lost with it: this store
// is for tests and as a model for others.
export class MemoryStore {
  #entries = new Map();
  #dir = null;

  async load() {
    if (this.#dir === null && this.#entries.size === 0) return null;
    return { cwd: this.#dir ?? "", entries: [...this.#entries.values()].sort(byPath) };
  }

  async apply(changes) {
    for (const removed of changes.removed) {
      for (const path of this.#entries.keys()) if (isUnder(path, removed)) this.#entries.delete(path);
    }
    for (const entry of changes.upserts) this.#entries.set(entry.path, entry);
    this.#dir = changes.cwd;
  }

  async clear() {
    this.#entries.clear();
    this.#dir = null;
  }
}

// LocalStorageStore saves each file under its own localStorage key, so a
// change only rewrites the files it touched. localStorage holds about 5 MB
// per site: apply() rejects with the browser's quota error beyond that.
export class LocalStorageStore {
  #storage;
  #dirKey;
  #filePrefix;

  // prefix separates this store from other uses of localStorage on the site.
  constructor(prefix = "hardness", storage = globalThis.localStorage) {
    this.#storage = storage;
    this.#dirKey = `${prefix}:cwd`;
    this.#filePrefix = `${prefix}:f:`;
  }

  #paths() {
    const paths = [];
    for (let i = 0; i < this.#storage.length; i++) {
      const key = this.#storage.key(i);
      if (key.startsWith(this.#filePrefix)) paths.push(key.slice(this.#filePrefix.length));
    }
    return paths;
  }

  async load() {
    const dir = this.#storage.getItem(this.#dirKey);
    const paths = this.#paths();
    if (dir === null && paths.length === 0) return null;
    const entries = paths.map((path) => ({ ...JSON.parse(this.#storage.getItem(this.#filePrefix + path)), path }));
    return { cwd: dir ?? "", entries: entries.sort(byPath) };
  }

  async apply(changes) {
    if (changes.removed.length > 0) {
      for (const path of this.#paths()) {
        if (changes.removed.some((removed) => isUnder(path, removed))) this.#storage.removeItem(this.#filePrefix + path);
      }
    }
    for (const { path, ...rest } of changes.upserts) {
      this.#storage.setItem(this.#filePrefix + path, JSON.stringify(rest));
    }
    this.#storage.setItem(this.#dirKey, changes.cwd);
  }

  async clear() {
    for (const path of this.#paths()) this.#storage.removeItem(this.#filePrefix + path);
    this.#storage.removeItem(this.#dirKey);
  }
}

// IndexedDBStore saves each file as a record of an IndexedDB database. A set
// of changes is written in one transaction: it is saved whole or not at all.
// Its capacity is the browser's quota for the site, far above localStorage's.
export class IndexedDBStore {
  #name;
  #db = null;

  // name is the name of the database: one per workspace.
  constructor(name = "hardness") {
    this.#name = name;
  }

  #open() {
    this.#db ??= new Promise((resolve, reject) => {
      const request = indexedDB.open(this.#name, 1);
      request.onupgradeneeded = () => {
        request.result.createObjectStore("entries", { keyPath: "path" });
        request.result.createObjectStore("meta");
      };
      request.onsuccess = () => resolve(request.result);
      request.onerror = () => reject(request.error);
    });
    return this.#db;
  }

  // #transaction runs fn on the two object stores and resolves with its
  // result once the transaction has committed.
  async #transaction(mode, fn) {
    const db = await this.#open();
    return new Promise((resolve, reject) => {
      const tx = db.transaction(["entries", "meta"], mode);
      const result = fn(tx.objectStore("entries"), tx.objectStore("meta"));
      tx.oncomplete = () => resolve(result);
      tx.onerror = () => reject(tx.error);
      tx.onabort = () => reject(tx.error ?? new Error("the IndexedDB transaction was aborted"));
    });
  }

  async load() {
    const requests = await this.#transaction("readonly", (entries, meta) => ({
      entries: entries.getAll(),
      dir: meta.get("cwd"),
    }));
    const entries = requests.entries.result;
    const dir = requests.dir.result;
    if (dir === undefined && entries.length === 0) return null;
    return { cwd: dir ?? "", entries: entries.sort(byPath) };
  }

  async apply(changes) {
    await this.#transaction("readwrite", (entries, meta) => {
      for (const removed of changes.removed) {
        entries.delete(removed);
        // Every path below the removed one: "/" is the lowest character that
        // can follow it, and no path holds U+FFFF.
        entries.delete(IDBKeyRange.bound(removed + "/", removed + "/￿"));
      }
      for (const entry of changes.upserts) entries.put(entry);
      meta.put(changes.cwd, "cwd");
    });
  }

  async clear() {
    await this.#transaction("readwrite", (entries, meta) => {
      entries.clear();
      meta.clear();
    });
  }
}
