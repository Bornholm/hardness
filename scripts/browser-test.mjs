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

const webDir = fileURLToPath(new URL("../web/", import.meta.url));
const types = { ".js": "text/javascript", ".wasm": "application/wasm", ".html": "text/html" };

// A server of remote commands, speaking the protocol of package remote.
const base64 = (text) => Buffer.from(text).toString("base64");
let slowCallsAborted = 0;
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
      const { HardnessWorker, HardnessInterrupted, HardnessError } = await import("${origin}/hardness-async.js");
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

  ws.close();
} finally {
  browser.kill();
  server.close();
  await new Promise((resolve) => browser.once("exit", resolve));
  await rm(profile, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
}
console.log(failed === 0 ? "all browser tests passed" : `${failed} browser test(s) failed`);
process.exit(failed === 0 ? 0 : 1);
