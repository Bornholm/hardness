// Tests HardnessWorker in a real browser: node scripts/browser-test.mjs
//
// Node has no Web Worker, so this serves web/, starts a headless Chromium and
// runs the checks inside a page through the DevTools protocol. Set CHROMIUM to
// the browser binary if it is not called "chromium".
import { spawn } from "node:child_process";
import { mkdtemp, readFile, rm } from "node:fs/promises";
import http from "node:http";
import { tmpdir } from "node:os";
import { extname, join } from "node:path";
import { fileURLToPath } from "node:url";

// tarOf builds a tar archive of files, { name: text }, in the page.
function tarOf(files) {
  const encoder = new TextEncoder();
  const blocks = [];
  const field = (header, offset, length, text) => header.set(encoder.encode(text).subarray(0, length), offset);
  for (const [name, text] of Object.entries(files)) {
    const data = encoder.encode(text);
    const header = new Uint8Array(512);
    field(header, 0, 100, name);
    field(header, 100, 8, "0000644\0");
    field(header, 108, 8, "0000000\0");
    field(header, 116, 8, "0000000\0");
    field(header, 124, 12, data.length.toString(8).padStart(11, "0") + "\0");
    field(header, 136, 12, "14000000000\0");
    field(header, 148, 8, "        ");
    field(header, 156, 1, "0");
    field(header, 257, 8, "ustar\u000000");
    const sum = header.reduce((a, b) => a + b, 0);
    field(header, 148, 8, sum.toString(8).padStart(6, "0") + "\0 ");
    blocks.push(header, data, new Uint8Array((512 - (data.length % 512)) % 512));
  }
  blocks.push(new Uint8Array(1024));
  const out = new Uint8Array(blocks.reduce((n, b) => n + b.length, 0));
  let at = 0;
  for (const b of blocks) {
    out.set(b, at);
    at += b.length;
  }
  return out;
}

const webDir = fileURLToPath(new URL("../web/", import.meta.url));
const types = { ".js": "text/javascript", ".wasm": "application/wasm", ".html": "text/html" };

// A server of remote commands, speaking the protocol of package remote.
const base64 = (text) => Buffer.from(text).toString("base64");
let slowCallsAborted = 0;
let archiveFetches = 0;
// How often hardness-tools.wasm was fetched.
let toolsFetches = 0;
async function remoteCommand(req, res, name) {
  res.setHeader("Content-Type", "application/json");
  if (req.method === "GET" && name === "") {
    res.end(
      JSON.stringify([
        { name: "upper", description: "Upper-case the input", stdin: true },
        { name: "slow", description: "Answer after the given milliseconds" },
        { name: "aborted", description: "Count the slow calls the client gave up on" },
      ]),
    );
    return;
  }
  let body = "";
  for await (const chunk of req) body += chunk;
  const call = JSON.parse(body);
  if (name === "upper") {
    const text = Buffer.from(call.stdin ?? "", "base64").toString();
    res.end(JSON.stringify({ stdout: base64(text.toUpperCase()), exit_code: 0 }));
  } else if (name === "slow") {
    const timer = setTimeout(() => res.end(JSON.stringify({ stdout: base64("done\n"), exit_code: 0 })), Number(call.args[0]));
    res.on("close", () => {
      if (!res.writableEnded) slowCallsAborted++;
      clearTimeout(timer);
    });
  } else if (name === "aborted") {
    res.end(JSON.stringify({ stdout: base64(`${slowCallsAborted}\n`), exit_code: 0 }));
  } else {
    res.statusCode = 404;
    res.end(JSON.stringify({ error: `unknown command "${name}"` }));
  }
}


const server = http.createServer(async (req, res) => {
  const path = new URL(req.url, "http://localhost").pathname;
  if (path === "/blank") {
    res.setHeader("Content-Type", "text/html");
    res.end("<!doctype html><title>hardness test</title>");
    return;
  }
  if (path.startsWith("/api/commands/")) return remoteCommand(req, res, path.slice("/api/commands/".length));
  if (path === "/archive.tar") {
    // An archive for a base, and how often it was fetched.
    archiveFetches++;
    res.end(tarOf({ "lib/a.txt": "from the base\n" }));
    return;
  }
  if (path === "/tools-fetches") {
    res.end(String(toolsFetches));
    return;
  }
  if (path === "/hardness-tools.wasm") toolsFetches++;
  if (path === "/archive-fetches") {
    res.end(String(archiveFetches));
    return;
  }
  try {
    const data = await readFile(join(webDir, path));
    res.setHeader("Content-Type", types[extname(path)] ?? "application/octet-stream");
    res.end(data);
  } catch {
    res.statusCode = 404;
    res.end();
  }
});
await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
const origin = `http://127.0.0.1:${server.address().port}`;

const profile = await mkdtemp(join(tmpdir(), "hardness-browser-test-"));
const browser = spawn(
  process.env.CHROMIUM ?? "chromium",
  ["--headless", "--disable-gpu", "--no-sandbox", "--remote-debugging-port=0", `--user-data-dir=${profile}`, `${origin}/blank`],
  { stdio: ["ignore", "ignore", "pipe"] },
);

// Chromium prints the address of its DevTools endpoint on stderr.
const devtools = await new Promise((resolve, reject) => {
  let stderr = "";
  browser.stderr.on("data", (chunk) => {
    stderr += chunk;
    const match = stderr.match(/DevTools listening on ws:\/\/([^/]+)\//);
    if (match) resolve(`http://${match[1]}`);
  });
  browser.on("error", reject);
  browser.on("exit", (code) => reject(new Error(`the browser exited with code ${code}\n${stderr}`)));
});

let failed = 0;
try {
  let page;
  for (let i = 0; i < 50 && !page; i++) {
    const targets = await (await fetch(`${devtools}/json`)).json();
    page = targets.find((t) => t.type === "page" && t.url.startsWith(origin));
    if (!page) await new Promise((r) => setTimeout(r, 100));
  }
  const ws = new WebSocket(page.webSocketDebuggerUrl);
  await new Promise((resolve, reject) => {
    ws.onopen = resolve;
    ws.onerror = reject;
  });
  let nextID = 0;
  const waiting = new Map();
  ws.onmessage = (event) => {
    const message = JSON.parse(event.data);
    waiting.get(message.id)?.(message);
    waiting.delete(message.id);
  };
  const evaluate = (expression) =>
    new Promise((resolve, reject) => {
      const id = ++nextID;
      waiting.set(id, (message) => {
        const details = message.result?.exceptionDetails;
        if (message.error) reject(new Error(message.error.message));
        else if (details) reject(new Error(details.exception?.description ?? details.text));
        else resolve(message.result.result.value);
      });
      ws.send(JSON.stringify({ id, method: "Runtime.evaluate", params: { expression, awaitPromise: true, returnByValue: true } }));
    });
  // run evaluates the body of an async function in the page and returns its value.
  const run = (body) =>
    evaluate(`(async () => {
      const { HardnessWorker, HardnessInterrupted, HardnessError, deleteOPFSFiles } = await import("${origin}/hardness-async.js");
      const { IndexedDBStore, LocalStorageStore, MemoryStore } = await import("${origin}/stores.js");
      const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
      ${body}
    })()`);

  // The page may still be loading: a navigation would discard a running test.
  for (let i = 0; i < 50; i++) {
    const loaded = await evaluate(`document.readyState === "complete" && location.origin === "${origin}"`).catch(() => false);
    if (loaded) break;
    await new Promise((r) => setTimeout(r, 100));
  }

  const test = async (name, body, check) => {
    try {
      check(await run(body));
      console.log(`✔ ${name}`);
    } catch (err) {
      failed++;
      console.log(`✖ ${name}\n  ${String(err.message).replaceAll("\n", "\n  ")}`);
    }
  };
  const equal = (expected) => (actual) => {
    if (JSON.stringify(actual) !== JSON.stringify(expected)) {
      throw new Error(`got  ${JSON.stringify(actual)}\nwant ${JSON.stringify(expected)}`);
    }
  };

  await test(
    "runs scripts and file calls in a worker",
    `const hardness = await HardnessWorker.start();
     await hardness.writeFile("data.txt", "b\\na\\n");
     const result = await hardness.exec("sort data.txt | head -n 1");
     return [result.stdout, result.exit_code, await hardness.readFile("data.txt")];`,
    equal(["a\n", 0, "b\na\n"]),
  );

  await test(
    "answers concurrent calls in the order they were made",
    `const hardness = await HardnessWorker.start();
     const results = await Promise.all([1, 2, 3, 4, 5].map((n) => hardness.exec("echo " + n + " >> log; cat log | wc -l")));
     return results.map((r) => r.stdout.trim());`,
    equal(["1", "2", "3", "4", "5"]),
  );

  await test(
    "rejects failed calls with HardnessError",
    `const hardness = await HardnessWorker.start();
     try { await hardness.readFile("missing.txt"); return "no error"; }
     catch (err) { return [err instanceof HardnessError, err instanceof HardnessInterrupted]; }`,
    equal([true, false]),
  );

  await test(
    "keeps the page responsive while a script runs, and interrupts it",
    `const hardness = await HardnessWorker.start();
     const started = performance.now();
     const running = hardness.exec("while true; do :; done").then(() => "completed", (err) => err instanceof HardnessInterrupted);
     // The longest gap between two timers shows whether the page was blocked.
     let longest = 0, last = performance.now();
     for (let i = 0; i < 20; i++) { await sleep(10); longest = Math.max(longest, performance.now() - last); last = performance.now(); }
     await hardness.interrupt();
     const outcome = await running;
     const after = await hardness.exec("echo alive");
     return [outcome, longest < 200, performance.now() - started < 5000, after.stdout];`,
    equal([true, true, true, "alive\n"]),
  );

  await test(
    "restores the files and the directory after an interrupt, without the interrupted writes",
    `const hardness = await HardnessWorker.start();
     await hardness.exec("mkdir -p work && cd work && echo kept > kept.txt && export NAME=gone");
     const running = hardness.exec("echo partial > partial.txt; while true; do :; done").catch(() => {});
     await sleep(300);
     await hardness.interrupt();
     await running;
     const result = await hardness.exec('pwd; ls; cat kept.txt; echo "name=$NAME"');
     return result.stdout;`,
    equal("/home/user/work\nkept.txt\nkept\nname=\n"),
  );

  await test(
    "fails the calls queued behind an interrupted one",
    `const hardness = await HardnessWorker.start();
     const calls = [hardness.exec("while true; do :; done"), hardness.exec("echo queued"), hardness.readFile("x")];
     const outcomes = Promise.all(calls.map((c) => c.then(() => "completed", (err) => err instanceof HardnessInterrupted)));
     await sleep(100);
     await hardness.interrupt();
     return [await outcomes, hardness.busy];`,
    equal([[true, true, true], false]),
  );

  await test(
    "starts from a snapshot taken by another worker",
    `const first = await HardnessWorker.start();
     await first.exec("mkdir -p a/b && cd a && echo one > b/file.txt");
     const snapshot = first.snapshot();
     first.terminate();
     const second = await HardnessWorker.start({ snapshot });
     return (await second.exec("pwd; cat b/file.txt")).stdout;`,
    equal("/home/user/a\none\n"),
  );

  await test(
    "starts empty after an interrupt when changes are not tracked",
    `const hardness = await HardnessWorker.start({ trackChanges: false });
     await hardness.exec("echo x > f");
     const before = hardness.snapshot().entries.length;
     await hardness.interrupt();
     return [before, (await hardness.exec("ls")).stdout];`,
    equal([0, ""]),
  );

  await test(
    "reports each set of changes, and only what changed",
    `const seen = [];
     const hardness = await HardnessWorker.start({ onChanges: (c) => seen.push(c) });
     await hardness.exec("seq 1 50 > big.txt; echo a > small.txt");
     await hardness.exec("echo b > small.txt; rm big.txt");
     await hardness.exec("cd /tmp");
     await hardness.exec("echo nothing changes");
     return seen.slice(1).map((c) => [c.cwd, c.removed, c.upserts.map((e) => e.path)]);`,
    equal([
      // The directory is there for its date, which the removal changed.
      ["/home/user", ["/home/user/big.txt"], ["/home/user", "/home/user/small.txt"]],
      ["/tmp", [], []],
    ]),
  );

  for (const [name, create] of [
    ["IndexedDBStore", `new IndexedDBStore("test-" + crypto.randomUUID())`],
    ["LocalStorageStore", `new LocalStorageStore("test-" + crypto.randomUUID())`],
  ]) {
    await test(
      `${name}: brings the files back in a new worker`,
      `const store = ${create};
       const first = await HardnessWorker.start({ store });
       await first.exec("mkdir -p proj/lib && cd proj && echo one > lib/a.txt && printf '\\x00\\xff' > bin");
       await first.exec("echo two >> lib/a.txt; mv lib src; mkdir gone; echo x > gone/f; rm -r gone");
       await first.flush();
       first.terminate();
       const second = await HardnessWorker.start({ store });
       const result = await second.exec("pwd; find . | sort; cat src/a.txt; wc -c < bin");
       await store.clear();
       return [result.stdout, await store.load()];`,
      equal(["/home/user/proj\n.\n./bin\n./src\n./src/a.txt\none\ntwo\n2\n", null]),
    );
  }

  await test(
    "does not save what an interrupted script wrote",
    `const store = new MemoryStore();
     const hardness = await HardnessWorker.start({ store });
     await hardness.exec("echo kept > kept.txt");
     const running = hardness.exec("echo partial > partial.txt; while true; do :; done").catch(() => {});
     await sleep(300);
     await hardness.interrupt();
     await running;
     await hardness.exec("echo after > after.txt");
     await hardness.flush();
     return (await store.load()).entries.map((e) => e.path).filter((p) => p.startsWith("/home/user/"));`,
    equal(["/home/user/after.txt", "/home/user/kept.txt"]),
  );

  await test(
    "rewrites the store after a failed write",
    `const inner = new MemoryStore();
     let failures = 1;
     const errors = [];
     const store = {
       load: () => inner.load(),
       clear: () => inner.clear(),
       apply: async (changes) => { if (failures-- > 0) throw new Error("disk full"); return inner.apply(changes); },
     };
     const hardness = await HardnessWorker.start({ store, onStoreError: (err) => errors.push(err.message) });
     await hardness.exec("echo lost-unless-rewritten > first.txt");
     await hardness.flush();
     const afterFailure = await inner.load();
     await hardness.exec("echo b > second.txt");
     await hardness.flush();
     const paths = (await inner.load()).entries.map((e) => e.path).filter((p) => p.startsWith("/home/user/"));
     return [errors, afterFailure, paths];`,
    equal([["disk full"], null, ["/home/user/first.txt", "/home/user/second.txt"]]),
  );

  await test(
    "runs remote commands and lists them in help",
    `const hardness = await HardnessWorker.start({ remoteCommands: "/api/commands" });
     const piped = await hardness.exec("echo héllo | upper | tr L l");
     const help = await hardness.exec("help | grep upper");
     return [piped.stdout, piped.exit_code, help.stdout];`,
    equal(["HÉllO\n", 0, "  upper: Upper-case the input\n"]),
  );

  await test(
    "keeps the page responsive while a remote command runs",
    `const hardness = await HardnessWorker.start({ remoteCommands: "/api/commands" });
     let ticks = 0;
     const timer = setInterval(() => ticks++, 20);
     const result = await hardness.exec("slow 600");
     clearInterval(timer);
     return [result.stdout, ticks > 15];`,
    equal(["done\n", true]),
  );

  await test(
    "gives up on a remote command after the timeout",
    `const hardness = await HardnessWorker.start({ remoteCommands: { url: "/api/commands", timeout: 300 } });
     const started = performance.now();
     const result = await hardness.exec("slow 5000; echo after");
     return [result.stderr, result.stdout, performance.now() - started < 2000];`,
    equal(["slow: no answer after 0.3 s\n", "after\n", true]),
  );

  await test(
    "interrupts a remote command, and the server sees the request end",
    `const hardness = await HardnessWorker.start({ remoteCommands: "/api/commands" });
     const before = Number((await hardness.exec("aborted")).stdout);
     const running = hardness.exec("slow 8000").then(() => "finished", (err) => err.constructor.name);
     await sleep(300);
     const started = performance.now();
     await hardness.interrupt();
     const outcome = await running;
     const usable = (await hardness.exec("echo x | upper")).stdout;
     await sleep(200);
     const after = Number((await hardness.exec("aborted")).stdout);
     return [outcome, usable, performance.now() - started < 3000, after - before];`,
    equal(["HardnessInterrupted", "X\n", true, 1]),
  );

  await test(
    "fails to start when the server of remote commands is missing",
    `return HardnessWorker.start({ remoteCommands: "/nowhere" }).then(() => "started", (err) => err.message);`,
    (value) => (/could not list the remote commands/.test(value) ? null : `got ${JSON.stringify(value)}`),
  );

  const within = (ms, promise) => 'Promise.race([' + promise + ', sleep(' + ms + ').then(() => "still waiting")])';

  await test(
    "resolves every interrupt when two overlap",
    `const hardness = await HardnessWorker.start();
     await hardness.exec("echo kept > f");
     hardness.exec("while true; do :; done").catch(() => {});
     await sleep(100);
     const both = Promise.all([hardness.interrupt(), hardness.interrupt()]).then(() => "resolved");
     const outcome = await ${within(5000, "both")};
     return [outcome, (await hardness.exec("cat f")).stdout];`,
    equal(["resolved", "kept\n"]),
  );

  await test(
    "fails the calls made after terminate, and those waiting for the start",
    `const hardness = await HardnessWorker.start();
     hardness.terminate();
     const name = (promise) => promise.then(() => "resolved", (err) => err.constructor.name);
     const after = await ${within(2000, 'name(hardness.exec("echo x"))')};
     const interrupt = await ${within(2000, "name(hardness.interrupt())")};
     const starting = await HardnessWorker.start();
     starting.exec("while true; do :; done").catch(() => {});
     starting.interrupt().catch(() => {});
     const waiting = name(starting.exec("echo x"));
     starting.terminate();
     return [after, interrupt, await ${within(2000, "waiting")}];`,
    equal(["HardnessError", "HardnessError", "HardnessInterrupted"]),
  );

  await test(
    "settles a call and saves its changes when onChanges throws",
    `const store = new MemoryStore();
     const hardness = await HardnessWorker.start({ store, onChanges: () => { throw new Error("bad callback"); } });
     const outcome = await ${within(2000, 'hardness.exec("echo x > f").then((r) => r.exit_code)')};
     await hardness.flush();
     return [outcome, (await store.load()).entries.some((entry) => entry.path === "/home/user/f")];`,
    equal([0, true]),
  );

  await test(
    "restarts when the working directory was removed",
    `const hardness = await HardnessWorker.start();
     await hardness.exec("echo kept > f; mkdir gone && cd gone && rm -r ../gone");
     const outcome = await ${within(5000, 'hardness.interrupt().then(() => "restarted", (err) => err.message)')};
     return [outcome, (await hardness.exec("pwd; cat f")).stdout];`,
    equal(["restarted", "/home/user\nkept\n"]),
  );

  await test(
    "leaves the store alone when the start fails",
    `const store = new MemoryStore();
     const first = await HardnessWorker.start({ store });
     await first.exec("echo precious > f");
     await first.flush();
     first.terminate();
     const outcome = await HardnessWorker.start({ store, remoteCommands: "/nowhere" }).then(() => "started", () => "failed");
     return [outcome, (await store.load()).entries.some((entry) => entry.path === "/home/user/f")];`,
    equal(["failed", true]),
  );

  await test(
    "brings the files back after a script ran the module out of memory",
    `const hardness = await HardnessWorker.start();
     await hardness.exec("echo kept > f");
     const script = 'echo lost > g; x=aaaaaaaa; while [ \${#x} -lt 8000000 ]; do x="$x$x"; done; x="$x\${x:0:8000000}"; i=0; while [ $i -lt 200 ]; do declare "v$i=$x$i"; i=$((i+1)); done';
     const outcome = await ${within(20000, "hardness.exec(script).then(() => 'resolved', (err) => err.message)")};
     return [outcome, (await ${within(10000, 'hardness.exec("cat f; ls")')}).stdout];`,
    equal(["the hardness module crashed: out of memory", "kept\nf\n"]),
  );

  await test(
    "keeps the files in OPFS from one worker to the next, with no copy in the page",
    `await deleteOPFSFiles("t-keep");
     const first = await HardnessWorker.start({ opfs: "t-keep" });
     await first.exec("mkdir -p work/sub && cd work && printf 'a\\nb\\n' > sub/data && echo 'echo ran' > run.sh && chmod +x run.sh && printf '\\\\0\\\\1\\\\2' > bin");
     const copy = first.snapshot().entries.length;
     first.terminate();
     const second = await HardnessWorker.start({ opfs: "t-keep" });
     const result = await second.exec("pwd; cat sub/data; ./run.sh; wc -c < bin");
     await second.exec("rm -r sub; echo new > n");
     second.terminate();
     const third = await HardnessWorker.start({ opfs: "t-keep" });
     const after = (await third.exec("ls; cat n")).stdout;
     third.terminate();
     await deleteOPFSFiles("t-keep");
     const empty = await HardnessWorker.start({ opfs: "t-keep" });
     const gone = (await empty.exec("ls /home/user")).stdout;
     empty.terminate();
     await deleteOPFSFiles("t-keep");
     return [copy, result.stdout, after, gone];`,
    equal([0, "/home/user/work\na\nb\nran\n3\n", "bin\nn\nrun.sh\nnew\n", ""]),
  );

  await test(
    "refuses the files of OPFS to a second worker while the first holds them",
    `await deleteOPFSFiles("t-busy");
     const first = await HardnessWorker.start({ opfs: "t-busy" });
     const second = await HardnessWorker.start({ opfs: "t-busy" }).then(() => "started", (err) => err.constructor.name);
     const busy = await deleteOPFSFiles("t-busy").then(() => "deleted", (err) => err.constructor.name);
     first.terminate();
     await deleteOPFSFiles("t-busy");
     const refused = [];
     for (const options of [{ opfs: "" }, { opfs: "../x" }, { opfs: "t-busy", trackChanges: true }]) {
       refused.push(await HardnessWorker.start(options).then((w) => (w.terminate(), "started"), () => "refused"));
     }
     return [second, busy, refused];`,
    equal(["OPFSBusyError", "OPFSBusyError", ["refused", "refused", "refused"]]),
  );

  await test(
    "falls back to the previous list of the files of OPFS when the last one is cut short, and fails when none reads back",
    `await deleteOPFSFiles("t-slots");
     const first = await HardnessWorker.start({ opfs: "t-slots" });
     await first.exec("echo one > a");
     await first.exec("echo two > b");
     first.terminate();
     await sleep(100);
     const dir = await (await navigator.storage.getDirectory()).getDirectoryHandle("hardness-t-slots");
     const read = async (name) => JSON.parse(await (await (await dir.getFileHandle(name)).getFile()).text());
     const newest = (await read("index-0.json")).generation > (await read("index-1.json")).generation ? "index-0.json" : "index-1.json";
     const cut = async (name) => {
       const writable = await (await dir.getFileHandle(name)).createWritable();
       await writable.write('{"generation": 9, "entr');
       await writable.close();
     };
     await cut(newest);
     const second = await HardnessWorker.start({ opfs: "t-slots" });
     const files = (await second.exec("ls")).stdout;
     second.terminate();
     await sleep(100);
     await cut("index-0.json");
     await cut("index-1.json");
     const failed = await HardnessWorker.start({ opfs: "t-slots" }).then((w) => (w.terminate(), "started"), (err) => err.message);
     await deleteOPFSFiles("t-slots");
     // A first list cut short, before any content was saved: nothing to lose.
     const fresh = await (await navigator.storage.getDirectory()).getDirectoryHandle("hardness-t-slots", { create: true });
     await fresh.getDirectoryHandle("blobs", { create: true });
     const writable = await (await fresh.getFileHandle("index-0.json", { create: true })).createWritable();
     await writable.write('{"gener');
     await writable.close();
     const empty = await HardnessWorker.start({ opfs: "t-slots" }).then(async (w) => { const out = (await w.exec("ls")).stdout; w.terminate(); return out; }, (err) => err.message);
     await sleep(100);
     await deleteOPFSFiles("t-slots");
     // After a single change set, both slots hold it: one cut slot loses nothing.
     const once = await HardnessWorker.start({ opfs: "t-slots" });
     await once.exec("echo only > o");
     once.terminate();
     await sleep(100);
     const again = await (await navigator.storage.getDirectory()).getDirectoryHandle("hardness-t-slots");
     const cutOne = await (await again.getFileHandle("index-0.json")).createWritable();
     await cutOne.write('{"gener');
     await cutOne.close();
     const kept = await HardnessWorker.start({ opfs: "t-slots" }).then(async (w) => { const out = (await w.exec("cat o")).stdout; w.terminate(); return out; }, (err) => err.message);
     await sleep(100);
     await deleteOPFSFiles("t-slots");
     return [files, /unreadable/.test(failed), empty, kept];`,
    equal(["a\n", true, "", "only\n"]),
  );

  await test(
    "writes all the files to OPFS again after a write failed",
    `await deleteOPFSFiles("t-stale");
     const hardness = await HardnessWorker.start({ opfs: "t-stale", onStoreError: (err) => errors.push(err.constructor.name) });
     const errors = [];
     await hardness.exec("echo one > a");
     const dir = await (await navigator.storage.getDirectory()).getDirectoryHandle("hardness-t-stale");
     // An open writable keeps the worker from opening the next slot.
     const blocked = [];
     for (const name of ["index-0.json", "index-1.json"]) blocked.push(await (await dir.getFileHandle(name, { create: true })).createWritable({ keepExistingData: true }));
     await hardness.exec("echo two > b");
     for (const writable of blocked) await writable.abort();
     await hardness.exec("echo three > c");
     hardness.terminate();
     const again = await HardnessWorker.start({ opfs: "t-stale" });
     const files = (await again.exec("cat a b c")).stdout;
     again.terminate();
     await deleteOPFSFiles("t-stale");
     return [errors, files];`,
    equal([["HardnessError"], "one\ntwo\nthree\n"]),
  );

  await test(
    "hands the output of a script to the page as it comes",
    `const hardness = await HardnessWorker.start({ remoteCommands: "/api/commands", config: { timeout_ms: 60000 } });
     const chunks = [];
     const started = performance.now();
     let resolved;
     // The command of the server holds the script 300 ms after the first line.
     const result = await hardness.exec("echo first; slow 300 >/dev/null; echo last >&2", {
       onOutput: (text, stream) => chunks.push({ text, stream, at: performance.now() - started }),
     });
     resolved = performance.now() - started;
     hardness.terminate();
     const first = chunks.find((c) => c.text.includes("first"));
     return [
       chunks.filter((c) => c.stream === "stdout").map((c) => c.text).join(""),
       chunks.filter((c) => c.stream === "stderr").map((c) => c.text).join(""),
       result.stdout, result.stderr,
       first.at < resolved - 100,
     ];`,
    equal(["first\n", "last\n", "first\n", "last\n", true]),
  );

  await test(
    "cancels a call with its signal, waiting or running, and runs the calls after it",
    `const hardness = await HardnessWorker.start({ config: { timeout_ms: 60000 } });
     const name = (err) => err?.name ?? String(err);
     // Aborted before it is made.
     const before = await hardness.exec("echo no", { signal: AbortSignal.abort() }).then(() => "ran", name);
     // Aborted while it waits behind another: the other completes.
     const waiting = new AbortController();
     const first = hardness.exec("i=0; while [ $i -lt 20000 ]; do i=$((i+1)); done; echo first");
     const second = hardness.exec("echo second > second.txt", { signal: waiting.signal }).then(() => "ran", name);
     waiting.abort();
     const results = [(await first).stdout, await second, (await hardness.exec("cat second.txt")).exit_code];
     // Aborted while it runs: its files roll back, and the next call runs.
     const running = new AbortController();
     const loop = hardness.exec("echo x > lost.txt; while true; do :; done", { signal: running.signal }).then(() => "ran", name);
     const next = hardness.exec("echo after");
     await sleep(300);
     running.abort();
     results.push(await loop, (await next).stdout, (await hardness.exec("cat lost.txt")).exit_code, hardness.busy);
     hardness.terminate();
     return [before, ...results];`,
    equal(["AbortError", "first\n", "AbortError", 1, "AbortError", "after\n", 1, false]),
  );

  await test(
    "fails a request it cannot send, and goes on",
    `const hardness = await HardnessWorker.start();
     const sent = await hardness.call({ op: "exec", script: "echo no", extra: () => 1 }).then(() => "sent", (err) => err instanceof HardnessError);
     const empty = await hardness.call(null).then(() => "sent", (err) => err instanceof HardnessError);
     const after = (await hardness.exec("echo after")).stdout;
     hardness.terminate();
     return [sent, empty, after];`,
    equal([true, true, "after\n"]),
  );

  await test(
    "fetches the tools when a script first runs one, and once whatever the restarts",
    `const { hardnessTools } = await import("${origin}/hardness-async.js");
     const fetches = async () => Number(await (await fetch("/tools-fetches")).text());
     const before = await fetches();
     const hardness = await HardnessWorker.start({ modules: hardnessTools() });
     const atStart = (await fetches()) - before;
     const listed = (await hardness.exec("command -v tar")).stdout;
     const out = (await hardness.exec("printf 'hi\\n' > f && tar -czf a.tgz f && tar -tzf a.tgz && zcat a.tgz | head -c 0 && file a.tgz")).stdout;
     const afterFirst = (await fetches()) - before;
     await hardness.interrupt();
     const again = (await hardness.exec("printf hi | xxd -p")).stdout;
     hardness.terminate();
     return [atStart, listed, out, afterFirst, again, (await fetches()) - before];`,
    equal([0, "tar\n", "f\na.tgz: gzip compressed data\n", 1, "6869\n", 1]),
  );

  await test(
    "fetches a tool synchronously when the script hides its name from prepare",
    `const { hardnessTools } = await import("${origin}/hardness-async.js");
     const fetches = async () => Number(await (await fetch("/tools-fetches")).text());
     const hardness = await HardnessWorker.start({ modules: hardnessTools() });
     const before = await fetches();
     // prepare cannot see base64 in this script: the worker fetches it
     // while the script runs.
     const result = await hardness.exec("t=bas; t=\${t}e64; printf hi | $t");
     hardness.terminate();
     return [result.stdout, result.exit_code, (await fetches()) - before];`,
    equal(["aGk=\n", 0, 1]),
  );

  await test(
    "fetches the base once, whatever the restarts",
    `const before = Number(await (await fetch("/archive-fetches")).text());
     const hardness = await HardnessWorker.start({ base: [{ path: "/opt", source: "/archive.tar" }] });
     await hardness.interrupt();
     await hardness.interrupt();
     const text = (await hardness.exec("cat /opt/lib/a.txt")).stdout;
     hardness.terminate();
     const after = Number(await (await fetch("/archive-fetches")).text());
     return [text, after - before];`,
    equal(["from the base\n", 1]),
  );

  await test(
    "loads a base in the worker, keeps it out of OPFS, and again after an interrupt",
    `const tarOf = ${tarOf.toString()};
     await deleteOPFSFiles("t-base");
     const base = [{ path: "/usr/local/lib", source: tarOf({ "python3.15/os.py": "import sys\\n" }) }];
     const first = await HardnessWorker.start({ opfs: "t-base", base, config: { timeout_ms: 60000 } });
     const read = (await first.exec("cat /usr/local/lib/python3.15/os.py; rm /usr/local/lib/python3.15/os.py; echo code $?")).stdout;
     await first.exec("echo mine > /usr/local/lib/python3.15/mine.py");
     const running = first.exec("while true; do :; done").catch((err) => err.constructor.name);
     await sleep(300);
     await first.interrupt();
     await running;
     const afterInterrupt = (await first.exec("ls /usr/local/lib/python3.15")).stdout;
     first.terminate();
     const dir = await (await navigator.storage.getDirectory()).getDirectoryHandle("hardness-t-base");
     const slots = [];
     for (const name of ["index-0.json", "index-1.json"]) slots.push(JSON.parse(await (await (await dir.getFileHandle(name)).getFile()).text()));
     const index = slots[0].generation > slots[1].generation ? slots[0] : slots[1];
     const saved = index.entries.map((e) => e.path).filter((p) => p.startsWith("/usr/local/lib/python3.15/"));
     const second = await HardnessWorker.start({ opfs: "t-base", base });
     const again = (await second.exec("cat /usr/local/lib/python3.15/os.py /usr/local/lib/python3.15/mine.py")).stdout;
     second.terminate();
     await deleteOPFSFiles("t-base");
     const refused = await HardnessWorker.start({ base: { path: "/x" } }).then(() => "started", () => "refused");
     return [read, afterInterrupt, saved, again, refused];`,
    equal(["import sys\ncode 1\n", "mine.py\nos.py\n", ["/usr/local/lib/python3.15/mine.py"], "import sys\nmine\n", "refused"]),
  );

  await test(
    "brings back the files of OPFS after an interrupt and after a crash",
    `await deleteOPFSFiles("t-crash");
     const hardness = await HardnessWorker.start({ opfs: "t-crash", config: { timeout_ms: 60000 } });
     await hardness.exec("echo kept > f");
     const running = hardness.exec("echo lost > g; while true; do :; done").catch((err) => err.constructor.name);
     await sleep(300);
     await hardness.interrupt();
     const interrupted = await running;
     const afterInterrupt = (await hardness.exec("ls")).stdout;
     const script = 'echo lost > g; x=aaaaaaaa; while [ \${#x} -lt 8000000 ]; do x="$x$x"; done; x="$x\${x:0:8000000}"; i=0; while [ $i -lt 200 ]; do declare "v$i=$x$i"; i=$((i+1)); done';
     const crash = await hardness.exec(script).then(() => "no crash", (err) => err.constructor.name);
     const afterCrash = (await hardness.exec("cat f; ls")).stdout;
     hardness.terminate();
     await deleteOPFSFiles("t-crash");
     return [interrupted, afterInterrupt, crash, afterCrash];`,
    equal(["HardnessInterrupted", "f\n", "HardnessError", "kept\nf\n"]),
  );

  await test(
    "adds a base to a worker, and to the workers that replace it",
    `const hardness = await HardnessWorker.start();
     await hardness.exec("X=1");
     await hardness.addBase("/opt", "/archive.tar");
     const read = (await hardness.exec('cat /opt/lib/a.txt; echo "x=$X"')).stdout;
     await hardness.interrupt();
     const afterRestart = (await hardness.exec("cat /opt/lib/a.txt")).stdout;
     const refused = await hardness.addBase("/opt", "/nowhere.tar").then(() => "added", (err) => err.message);
     hardness.terminate();
     return [read, afterRestart, /base \\/opt/.test(refused)];`,
    equal(["from the base\nx=1\n", "from the base\n", true]),
  );

  await test(
    "changes the policy of a worker, and of the workers that replace it",
    `const hardness = await HardnessWorker.start();
     await hardness.exec("echo a > f");
     await hardness.setPolicy({ deny: ["cat"] });
     const denied = (await hardness.exec("cat f")).stderr;
     await hardness.interrupt();
     const afterRestart = (await hardness.exec("cat f")).stderr;
     await hardness.setPolicy({});
     const allowed = (await hardness.exec("cat f")).stdout;
     hardness.terminate();
     return [denied, afterRestart, allowed];`,
    equal(["hardness: cat: blocked by policy\n", "hardness: cat: blocked by policy\n", "a\n"]),
  );

  // The examples of the demo, as web/app.js adds them to the home.
  const examples = `const { addExamples, EXAMPLES, EXAMPLES_MARK } = await import("${origin}/examples.js");
     const fetchText = async (name) => (await fetch("/examples/" + name)).text();
     const add = (hardness) => addExamples(hardness, "/home/user/examples", fetchText);`;

  await test(
    "examples: added once, kept as the user changes or deletes them, back after a reset",
    `${examples}
     const store = new IndexedDBStore("test-" + crypto.randomUUID());
     const visit = async (script) => {
       const hardness = await HardnessWorker.start({ store });
       const added = await add(hardness);
       const out = (await hardness.exec(script)).stdout;
       await hardness.flush();
       hardness.terminate();
       return [added, out];
     };
     const first = await visit("ls examples | wc -l; test -x examples/report.sh && echo x; echo changed > examples/README.md");
     const second = await visit("cat examples/README.md; rm -r examples");
     const third = await visit("test -e examples || echo none; ls -A");
     await store.clear();
     const afterReset = await visit("ls examples | wc -l");
     await store.clear();
     return [first, second, third, afterReset, EXAMPLES.length];`,
    equal([[true, "9\nx\n"], [false, "changed\n"], [false, "none\n"], [true, "9\n"], 9]),
  );

  await test(
    "examples: a copy cut short is started again, a directory of the user is kept",
    `${examples}
     const hardness = await HardnessWorker.start();
     await hardness.exec("mkdir /home/.hardness-demo-examples-partial && echo x > /home/.hardness-demo-examples-partial/junk");
     const added = await add(hardness);
     const after = (await hardness.exec("ls -A examples | wc -l; ls -A /home | grep -c partial")).stdout;
     const other = await HardnessWorker.start();
     await other.exec("mkdir examples && echo mine > examples/f");
     const kept = [await add(other), (await other.exec("ls examples; test -e " + EXAMPLES_MARK + " && echo marked")).stdout];
     hardness.terminate();
     other.terminate();
     return [added, after, kept];`,
    equal([true, "9\n0\n", [false, "f\nmarked\n"]]),
  );

  await test(
    "examples: added again when the store did not save them",
    `${examples}
     const inner = new MemoryStore();
     const store = { load: () => inner.load(), apply: async () => { throw new Error("quota"); }, clear: () => inner.clear() };
     const visit = async () => {
       const hardness = await HardnessWorker.start({ store, onStoreError: () => {} });
       const added = await add(hardness);
       await hardness.flush();
       hardness.terminate();
       return added;
     };
     return [await visit(), await visit()];`,
    equal([true, true]),
  );

  ws.close();
} finally {
  browser.kill();
  server.close();
  await new Promise((resolve) => browser.once("exit", resolve));
  await rm(profile, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
}
console.log(failed === 0 ? "all browser tests passed" : `${failed} browser test(s) failed`);
process.exit(failed === 0 ? 0 : 1);
