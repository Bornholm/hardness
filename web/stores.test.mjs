// Tests of the stores that do not need a browser: node --test web/
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";

import { Hardness } from "./hardness.js";
import { LocalStorageStore, MemoryStore, snapshotToChanges } from "./stores.js";

const wasm = await readFile(new URL("./hardness.wasm", import.meta.url));

// FakeStorage is the part of the Web Storage API the store uses.
class FakeStorage {
  #items = new Map();
  quota = Infinity;
  get length() {
    return this.#items.size;
  }
  key(i) {
    return [...this.#items.keys()][i] ?? null;
  }
  getItem(key) {
    return this.#items.get(key) ?? null;
  }
  setItem(key, value) {
    const size = [...this.#items].reduce((n, [k, v]) => n + (k === key ? 0 : v.length), value.length);
    if (size > this.quota) throw new Error("QuotaExceededError");
    this.#items.set(key, value);
  }
  removeItem(key) {
    this.#items.delete(key);
  }
}

// sync sends to the store what changed in the session since the last sync.
function syncer(hardness, store) {
  let since = 0;
  return async () => {
    const { changes } = hardness.call({ op: "changes", since });
    since = changes.generation;
    await store.apply(changes);
    return changes;
  };
}

// listing describes every file of a session, to compare two of them.
const listing = (hardness) => hardness.exec("cd / && find . | sort; find /home -type f | sort | while read f; do echo \"$f: $(cat $f)\"; done; cd - > /dev/null").stdout;

const stores = {
  MemoryStore: () => new MemoryStore(),
  LocalStorageStore: () => new LocalStorageStore("test", new FakeStorage()),
};

for (const [name, create] of Object.entries(stores)) {
  test(`${name}: loads nothing when nothing was saved`, async () => {
    assert.equal(await create().load(), null);
  });

  test(`${name}: follows the session and brings it back`, async () => {
    const store = create();
    const hardness = await Hardness.load(wasm);
    const sync = syncer(hardness, store);
    const scripts = [
      "mkdir -p proj/src proj/empty && echo one > proj/src/a.txt && printf '\\x00\\xff' > proj/bin",
      "echo two >> proj/src/a.txt && mv proj/src proj/lib",
      "cp -r proj copy && rm -r proj && cd copy/lib",
      "rm /home/user/copy/bin; echo 'accentué' > 'nom à espaces.txt'",
    ];
    for (const script of scripts) {
      assert.equal(hardness.exec(script).exit_code, 0, script);
      await sync();

      const restored = await Hardness.load(wasm);
      restored.call({ op: "restore", snapshot: await store.load() });
      assert.equal(listing(restored), listing(hardness), `after: ${script}`);
      assert.equal(restored.exec("pwd").stdout, hardness.exec("pwd").stdout, `directory after: ${script}`);
    }
  });

  test(`${name}: writes only what changed`, async () => {
    const store = create();
    const hardness = await Hardness.load(wasm);
    const sync = syncer(hardness, store);
    hardness.exec("seq 1 50 > big.txt; echo a > small.txt");
    await sync();
    hardness.exec("echo b > small.txt");
    const changes = await sync();
    assert.deepEqual(changes.upserts.map((e) => e.path), ["/home/user/small.txt"]);
    assert.deepEqual(changes.removed, []);
  });

  test(`${name}: clear forgets everything`, async () => {
    const store = create();
    const hardness = await Hardness.load(wasm);
    hardness.exec("echo a > f");
    await syncer(hardness, store)();
    assert.notEqual(await store.load(), null);
    await store.clear();
    assert.equal(await store.load(), null);
  });
}

test("LocalStorageStore: leaves the other keys of the site alone", async () => {
  const storage = new FakeStorage();
  storage.setItem("unrelated", "kept");
  storage.setItem("test:other", "kept");
  const store = new LocalStorageStore("test", storage);
  await store.apply(snapshotToChanges({ cwd: "/", entries: [{ path: "/a", data: "eA==" }] }));
  await store.clear();
  assert.equal(storage.getItem("unrelated"), "kept");
  assert.equal(storage.getItem("test:other"), "kept");
  assert.equal(storage.length, 2);
});

test("LocalStorageStore: rejects when the quota is exceeded", async () => {
  const storage = new FakeStorage();
  storage.quota = 200;
  const store = new LocalStorageStore("test", storage);
  const big = { path: "/big", data: "x".repeat(500) };
  await assert.rejects(store.apply(snapshotToChanges({ cwd: "/", entries: [big] })), /Quota/);
});
