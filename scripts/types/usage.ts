// Compiled by `make check-types`, never run: it stops compiling when the
// declarations no longer match the way the package is meant to be used.

import { Hardness, HardnessError, hardnessTools, PROTOCOL_VERSION, TOOLS, type HostCommands } from "@bornholm/hardness";
import { remoteCommands } from "@bornholm/hardness/remote-commands";
import { IndexedDBStore, MemoryStore, snapshotToChanges, type Store } from "@bornholm/hardness/stores";
import { deleteOPFSFiles, HardnessInterrupted, HardnessWorker, OPFSBusyError, hardnessTools as workerTools } from "@bornholm/hardness/worker";

const commands: HostCommands = {
  upper: {
    description: "Upper-case the input",
    stdin: true,
    run: ({ stdin }) => ({ stdout: new TextDecoder().decode(stdin).toUpperCase() }),
  },
  ...(await remoteCommands({ url: "/api/commands", timeout: 1000, token: "t" })),
};

const hardness = await Hardness.load(new URL("./hardness.wasm", import.meta.url), {
  commands,
  config: { timeout_ms: 30000, max_commands: 1000, deny: ["rm"], blocked: ["/etc"] },
});
const result = hardness.exec("echo hello | upper");
const code: number = result.exit_code;
const names: string[] = hardness.listDir(".").map((entry) => entry.name);
const bytes: Uint8Array = hardness.readBytes("f");
const version: number = PROTOCOL_VERSION + hardness.call({ op: "changes", since: 0 }).generation;

const store: Store = new MemoryStore();
const worker = await HardnessWorker.start({
  store: new IndexedDBStore("demo"),
  remoteCommands: "/api/commands",
  config: { allow: ["cat", "grep"], max_files: 100 },
  onChanges: (changes) => console.log(changes.removed, changes.upserts.length),
});
try {
  const controller = new AbortController();
  const out: string = (
    await worker.exec("seq 1 5", { onOutput: (text, stream) => console.log(stream, text), signal: controller.signal })
  ).stdout;
  hardness.exec("echo hi", { onOutput: (text) => console.log(text) });
  await store.apply(snapshotToChanges(worker.snapshot()));
  await worker.interrupt();
  console.log(out, code, names, bytes, version, worker.busy);
} catch (err) {
  if (err instanceof HardnessInterrupted || err instanceof HardnessError) console.error(err.message);
} finally {
  worker.terminate();
}

// Files kept in OPFS by the worker.
try {
  const kept = await HardnessWorker.start({ opfs: "notes", trackChanges: false, onStoreError: (err) => console.error(err) });
  kept.terminate();
  await deleteOPFSFiles("notes");
} catch (err) {
  if (!(err instanceof OPFSBusyError)) throw err;
}

// A read-only base below the files of the session.
const withBase = await Hardness.load(new URL("./hardness.wasm", import.meta.url), {
  base: [{ path: "/usr/local/lib", source: new URL("./python-lib.tar.gz", import.meta.url) }],
});
withBase.exec("ls /usr/local/lib");
const based = await HardnessWorker.start({ base: [{ path: "/opt", source: new Uint8Array(1024) }] });
based.terminate();

// The commands of hardness-tools.wasm, fetched on first use.
const withTools = await Hardness.load(new URL("./hardness.wasm", import.meta.url), {
  modules: { ...hardnessTools(), jq: { source: "./jq.wasm", lazy: true } },
});
const prepared: string[] = await withTools.prepare("unzip -l a.zip");
await withTools.loadModules(["jq"]);
const loaded: WebAssembly.Module | undefined = withTools.takeLoadedModules().unzip;
const described: string = TOOLS.unzip + String(withTools.modules.zip?.lazy) + prepared.length + String(loaded);
const toolsWorker = await HardnessWorker.start({ modules: workerTools(new URL("./hardness-tools.wasm", import.meta.url)) });
toolsWorker.terminate();
const lazyWorker = await HardnessWorker.start({ modules: { jq: { source: "./jq.wasm", lazy: true } } });
lazyWorker.terminate();
