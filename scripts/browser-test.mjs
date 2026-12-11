// Tests LeashWorker in a real browser: node scripts/browser-test.mjs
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

const server = http.createServer(async (req, res) => {
  const path = new URL(req.url, "http://localhost").pathname;
  if (path === "/blank") {
    res.setHeader("Content-Type", "text/html");
    res.end("<!doctype html><title>leash test</title>");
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

const profile = await mkdtemp(join(tmpdir(), "leash-browser-test-"));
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
      const { LeashWorker, LeashInterrupted, LeashError } = await import("${origin}/leash-async.js");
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
    `const leash = await LeashWorker.start();
     await leash.writeFile("data.txt", "b\\na\\n");
     const result = await leash.exec("sort data.txt | head -n 1");
     return [result.stdout, result.exit_code, await leash.readFile("data.txt")];`,
    equal(["a\n", 0, "b\na\n"]),
  );

  await test(
    "answers concurrent calls in the order they were made",
    `const leash = await LeashWorker.start();
     const results = await Promise.all([1, 2, 3, 4, 5].map((n) => leash.exec("echo " + n + " >> log; cat log | wc -l")));
     return results.map((r) => r.stdout.trim());`,
    equal(["1", "2", "3", "4", "5"]),
  );

  await test(
    "rejects failed calls with LeashError",
    `const leash = await LeashWorker.start();
     try { await leash.readFile("missing.txt"); return "no error"; }
     catch (err) { return [err instanceof LeashError, err instanceof LeashInterrupted]; }`,
    equal([true, false]),
  );

  await test(
    "keeps the page responsive while a script runs, and interrupts it",
    `const leash = await LeashWorker.start();
     const started = performance.now();
     const running = leash.exec("while true; do :; done").then(() => "completed", (err) => err instanceof LeashInterrupted);
     // The longest gap between two timers shows whether the page was blocked.
     let longest = 0, last = performance.now();
     for (let i = 0; i < 20; i++) { await sleep(10); longest = Math.max(longest, performance.now() - last); last = performance.now(); }
     await leash.interrupt();
     const outcome = await running;
     const after = await leash.exec("echo alive");
     return [outcome, longest < 200, performance.now() - started < 5000, after.stdout];`,
    equal([true, true, true, "alive\n"]),
  );

  await test(
    "restores the files and the directory after an interrupt, without the interrupted writes",
    `const leash = await LeashWorker.start();
     await leash.exec("mkdir -p work && cd work && echo kept > kept.txt && export NAME=gone");
     const running = leash.exec("echo partial > partial.txt; while true; do :; done").catch(() => {});
     await sleep(300);
     await leash.interrupt();
     await running;
     const result = await leash.exec('pwd; ls; cat kept.txt; echo "name=$NAME"');
     return result.stdout;`,
    equal("/home/user/work\nkept.txt\nkept\nname=\n"),
  );

  await test(
    "fails the calls queued behind an interrupted one",
    `const leash = await LeashWorker.start();
     const calls = [leash.exec("while true; do :; done"), leash.exec("echo queued"), leash.readFile("x")];
     const outcomes = Promise.all(calls.map((c) => c.then(() => "completed", (err) => err instanceof LeashInterrupted)));
     await sleep(100);
     await leash.interrupt();
     return [await outcomes, leash.busy];`,
    equal([[true, true, true], false]),
  );

  await test(
    "starts from a snapshot taken by another worker",
    `const first = await LeashWorker.start();
     await first.exec("mkdir -p a/b && cd a && echo one > b/file.txt");
     const snapshot = first.snapshot();
     first.terminate();
     const second = await LeashWorker.start({ snapshot });
     return (await second.exec("pwd; cat b/file.txt")).stdout;`,
    equal("/home/user/a\none\n"),
  );

  await test(
    "takes no snapshot when asked not to",
    `const leash = await LeashWorker.start({ snapshots: false });
     await leash.exec("echo x > f");
     const before = leash.snapshot();
     await leash.interrupt();
     return [before, (await leash.exec("ls")).stdout];`,
    equal([null, ""]),
  );

  ws.close();
} finally {
  browser.kill();
  server.close();
  await new Promise((resolve) => browser.once("exit", resolve));
  await rm(profile, { recursive: true, force: true });
}
console.log(failed === 0 ? "all browser tests passed" : `${failed} browser test(s) failed`);
process.exit(failed === 0 ? 0 : 1);
