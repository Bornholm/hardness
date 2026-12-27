// End-to-end test of the WebAssembly module: node --test web/
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { after, test } from "node:test";

import { PROTOCOL_VERSION, Hardness, HardnessError, hardnessTools, TOOLS } from "./hardness.js";

const wasm = await readFile(new URL("./hardness.wasm", import.meta.url));
const load = () => Hardness.load(wasm);

test("runs a pipeline", async () => {
  const hardness = await load();
  const result = hardness.exec("echo hello | tr a-z A-Z");
  assert.equal(result.stdout, "HELLO\n");
  assert.equal(result.exit_code, 0);
});

test("runs a pipeline of three commands with a shell builtin", async () => {
  const hardness = await load();
  const result = hardness.exec("seq 1 20 | grep 1 | { read first; echo first=$first; wc -l; }");
  assert.equal(result.stdout, "first=1\n10\n");
});

test("stops a producer when the reader exits early", async () => {
  const hardness = await load();
  assert.equal(hardness.exec("seq 1 100000 | head -n 2").stdout, "1\n2\n");
});

test("shares files between the shell and the file API", async () => {
  const hardness = await load();
  hardness.writeFile("notes/todo.txt", "b\na\n");
  assert.equal(hardness.exec("sort notes/todo.txt > sorted.txt; cat sorted.txt").stdout, "a\nb\n");
  assert.equal(hardness.readFile("/home/user/sorted.txt"), "a\nb\n");
  assert.deepEqual(hardness.listDir(".").map((e) => [e.name, e.is_dir]), [["notes", true], ["sorted.txt", false]]);
});

test("keeps the session between calls", async () => {
  const hardness = await load();
  hardness.exec("mkdir work && cd work && export NAME=hardness");
  const result = hardness.exec("pwd; echo $NAME");
  assert.equal(result.stdout, "/home/user/work\nhardness\n");
  assert.equal(result.cwd, "/home/user/work");
});

test("records commands and refuses unknown ones", async () => {
  const hardness = await load();
  const result = hardness.exec("touch f; curl http://example.com");
  assert.equal(result.exit_code, 127);
  assert.match(result.stderr, /curl: command not found/);
  assert.deepEqual(result.commands.map((c) => [c.args[0], c.blocked]), [["touch", false], ["curl", true]]);
  assert.ok(result.commands.every((c) => Number.isInteger(c.duration_ms) && c.duration_ms <= result.duration_ms));
});

test("survives heredocs, substitutions and globs", async () => {
  const hardness = await load();
  const result = hardness.exec('cat > a.txt <<EOF\none\ntwo\nEOF\ntouch b.txt; echo "$(wc -l < a.txt) lines in" *.txt');
  assert.equal(result.stdout, "2 lines in a.txt b.txt\n");
});

test("throws on file errors", async () => {
  const hardness = await load();
  assert.throws(() => hardness.readFile("missing.txt"), HardnessError);
});

test("stays usable after many calls", async () => {
  const hardness = await load();
  for (let i = 0; i < 200; i++) hardness.exec(`echo ${i} >> log.txt`);
  assert.equal(hardness.exec("wc -l < log.txt").stdout, "200\n");
});

test("stops a script that never ends", async () => {
  const hardness = await load();
  const result = hardness.exec("while true; do :; done");
  assert.equal(result.timed_out, true);
  assert.equal(result.exit_code, 124);
  assert.equal(hardness.exec("echo alive").stdout, "alive\n");
});

test("reads binary files as bytes", async () => {
  const hardness = await load();
  hardness.exec("printf '\\x00\\xff\\x10' > bin");
  assert.deepEqual([...hardness.readBytes("bin")], [0, 255, 16]);
  assert.throws(() => hardness.readFile("bin"), HardnessError);
});

// readZip reads an archive the way an unzip tool does: from the directory at
// its end to each file, whose content it inflates and checks against its CRC.
async function readZip(bytes) {
  const { crc32, inflateRawSync } = await import("node:zlib");
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const decoder = new TextDecoder("utf-8", { fatal: true });
  let end = bytes.length - 22;
  while (end >= 0 && view.getUint32(end, true) !== 0x06054b50) end--;
  assert.ok(end >= 0, "the archive has an end of central directory record");
  const count = view.getUint16(end + 10, true);
  const files = {};
  let at = view.getUint32(end + 16, true);
  for (let i = 0; i < count; i++) {
    assert.equal(view.getUint32(at, true), 0x02014b50, "a central directory entry starts here");
    const flags = view.getUint16(at + 8, true);
    const method = view.getUint16(at + 10, true);
    const crc = view.getUint32(at + 16, true);
    const packed = view.getUint32(at + 20, true);
    const size = view.getUint32(at + 24, true);
    const nameLength = view.getUint16(at + 28, true);
    const local = view.getUint32(at + 42, true);
    assert.ok(flags & 0x800, "names are declared as UTF-8");
    const name = decoder.decode(bytes.subarray(at + 46, at + 46 + nameLength));
    at += 46 + nameLength + view.getUint16(at + 30, true) + view.getUint16(at + 32, true);

    assert.equal(view.getUint32(local, true), 0x04034b50, "a local header starts here");
    const start = local + 30 + view.getUint16(local + 26, true) + view.getUint16(local + 28, true);
    assert.equal(decoder.decode(bytes.subarray(local + 30, local + 30 + view.getUint16(local + 26, true))), name);
    const stored = bytes.subarray(start, start + packed);
    const content = method === 8 ? inflateRawSync(stored) : stored;
    assert.ok(method === 0 || method === 8, `${name}: stored or deflated`);
    assert.equal(content.length, size, `${name}: size`);
    assert.equal(crc32(content), crc, `${name}: CRC`);
    files[name] = { size, method, content };
  }
  assert.equal(at, end, "the central directory ends where the archive says");
  return files;
}

test("zips a directory into an archive other tools can read", async () => {
  const { zipDirectory } = await import("./zip.js");
  const hardness = await load();
  hardness.exec("mkdir -p proj/src proj/empty && cd proj && seq 1 2000 > src/numbers.txt && printf '\\x00\\xff' > bin && echo 'héllo' > 'nom accentué.txt'");
  const blob = await zipDirectory(hardness, "/home/user/proj");
  assert.equal(blob.type, "application/zip");

  const files = await readZip(new Uint8Array(await blob.arrayBuffer()));
  assert.deepEqual(Object.keys(files).sort(), [
    "proj/",
    "proj/bin",
    "proj/empty/",
    "proj/nom accentué.txt",
    "proj/src/",
    "proj/src/numbers.txt",
  ]);
  assert.deepEqual([...files["proj/bin"].content], [0x00, 0xff]);
  assert.equal(files["proj/bin"].method, 0);
  assert.equal(Buffer.from(files["proj/nom accentué.txt"].content).toString(), "héllo\n");
  assert.equal(files["proj/src/numbers.txt"].size, 8893);
  assert.equal(files["proj/src/numbers.txt"].method, 8, "the large text file is deflated");
  assert.equal(Buffer.from(files["proj/src/numbers.txt"].content).toString(), hardness.readFile("/home/user/proj/src/numbers.txt"));
  assert.ok(blob.size < 8893, "the archive is smaller than its largest file");
});

test("runs commands provided by the host", async () => {
  const seen = [];
  const hardness = await Hardness.load(wasm, {
    commands: {
      upper: {
        description: "Upper-case the input",
        stdin: true,
        run: ({ stdin }) => ({ stdout: new TextDecoder().decode(stdin).toUpperCase() }),
      },
      bytes: { run: () => ({ stdout: new Uint8Array([0, 255, 10]) }) },
      fail: { run: ({ args }) => ({ stderr: `no ${args.join(" ")}\n`, exit_code: 4 }) },
      boom: {
        run: (call) => {
          seen.push(call);
          throw new Error("exploded");
        },
      },
    },
  });
  assert.equal(hardness.exec("echo héllo | upper | tr L l").stdout, "HÉllO\n");
  assert.equal(hardness.exec("bytes | wc -c").stdout.trim(), "3");
  assert.deepEqual(
    (({ stdout, stderr, exit_code }) => ({ stdout, stderr, exit_code }))(hardness.exec("fail a 'b c'; echo $?")),
    { stdout: "4\n", stderr: "no a b c\n", exit_code: 0 },
  );
  const boom = hardness.exec("cd /tmp && boom x");
  assert.equal(boom.exit_code, 1);
  assert.equal(boom.stderr, "boom: exploded\n");
  assert.deepEqual(seen.map(({ name, args, cwd }) => ({ name, args, cwd })), [{ name: "boom", args: ["x"], cwd: "/tmp" }]);
  assert.match(hardness.exec("help").stdout, /  upper: Upper-case the input\n/);
  // A large input and output cross the boundary whole.
  assert.equal(hardness.exec("seq 1 20000 | upper | wc -l").stdout.trim(), "20000");
});

test("refuses a host command named like a command of the shell", async () => {
  await assert.rejects(Hardness.load(wasm, { commands: { cat: { run: () => ({}) } } }), /already a command/);
});

test("runs script files with sh, bash and by path", async () => {
  const hardness = await load();
  hardness.writeFile(
    "fibonacci.sh",
    '#!/bin/sh\nn=${1:-5}; a=0; b=1; i=0\nwhile [ "$i" -lt "$n" ]; do printf "%s " "$a"; next=$((a + b)); a=$b; b=$next; i=$((i + 1)); done\necho\n',
  );
  const viaSh = hardness.exec('cd /home/user && sh fibonacci.sh && echo "--- N=10 ---" && bash fibonacci.sh 10');
  assert.equal(viaSh.stdout, "0 1 1 2 3 \n--- N=10 ---\n0 1 1 2 3 5 8 13 21 34 \n");
  assert.equal(viaSh.exit_code, 0);

  assert.equal(hardness.exec("./fibonacci.sh").exit_code, 126);
  const viaPath = hardness.exec("chmod +x fibonacci.sh; ./fibonacci.sh 7");
  assert.equal(viaPath.stdout, "0 1 1 2 3 5 8 \n");
  assert.equal(viaPath.stderr, "");
});

test("stops a script file that loops", async () => {
  const hardness = await load();
  hardness.writeFile("loop.sh", "while true; do :; done\n");
  const result = hardness.exec("sh loop.sh");
  assert.equal(result.timed_out, true);
  assert.equal(result.exit_code, 124);
});

test("refuses a request of another protocol version", async () => {
  const hardness = await load();
  const refused = hardness.callRaw({ v: 99, op: "exec", script: "echo late > f" });
  assert.equal(refused.ok, false);
  assert.match(refused.error, /protocol version 99/);
  assert.equal(refused.v, PROTOCOL_VERSION);
  assert.equal(hardness.exec("ls").stdout, "");
});

test("stops scripts that would take memory without end", async () => {
  const hardness = await load();
  for (const [script, message] of [
    ['x=aaaaaaaa; while :; do x="$x$x"; done', /variable x over the limit/],
    ["echo {1..1000000000}", /brace expansion over the limit/],
    ["x=$(seq 1 100000000)", /command substitution over the limit/],
    ["f() { f; }; f", /calls of f over the limit of 64 nested calls/],
    [`x='eval "$x"'; eval "$x"`, /calls of eval over the limit/],
    ["echo 'sh s' > s; sh s", /calls nested over the limit/],
  ]) {
    const result = hardness.exec(script);
    assert.notEqual(result.exit_code, 0, script);
    assert.equal(result.timed_out, false, script);
    assert.match(result.stderr, message, script);
  }
  // The deepest calls allowed fit in the stack of the module, in the
  // constructs that take the most of it.
  const deep = hardness.exec(
    "f() { if [ $1 -ge 60 ]; then echo bottom; else while true; do case x in x) ( for i in 1; do echo $(f $(($1 + 1))); done ); break;; esac; done; fi; }; f 1",
  );
  assert.equal(deep.stdout, "bottom\n", deep.stderr);
});

test("reports a module that ran out of memory", async () => {
  const hardness = await load();
  // Each variable fits its own limit; together they go over what the module
  // may have.
  const script =
    'x=aaaaaaaa; while [ ${#x} -lt 8000000 ]; do x="$x$x"; done; x="$x${x:0:8000000}"; i=0; while [ $i -lt 200 ]; do declare "v$i=$x$i"; i=$((i+1)); done';
  assert.throws(() => hardness.exec(script), (err) => err instanceof HardnessError && /crashed: out of memory/.test(err.message));
  assert.throws(() => hardness.exec("echo alive"), (err) => err instanceof HardnessError && /crashed earlier/.test(err.message));
});

test("reports a module whose call ran out of the call stack of the engine", async () => {
  // The nesting limit of the parser keeps the stack of V8 at its default size;
  // a tenth of it is not enough for 120 levels of parentheses. A call cut
  // short by a RangeError leaves the Go runtime halfway through a function.
  const module = (name) => JSON.stringify(new URL(name, import.meta.url).href);
  const child = spawnSync(
    process.execPath,
    [
      "--stack-size=100",
      "--input-type=module",
      "-e",
      `import { mkdtempSync, rmSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
       import { Hardness } from ${module("./hardness.js")};
       const hardness = await Hardness.load(await readFile(new URL(${module("./hardness.wasm")})));
       const errors = [];
       for (const script of ["echo $(( ${"(".repeat(120)}1${")".repeat(120)} ))", "echo alive"]) {
         try { hardness.exec(script); errors.push("none"); } catch (err) { errors.push(err.constructor.name + ": " + err.message); }
       }
       console.log(JSON.stringify({ crashed: hardness.crashed, errors }));`,
    ],
    { encoding: "utf8" },
  );
  const { crashed, errors } = JSON.parse(child.stdout.trim().split("\n").at(-1));
  assert.equal(crashed, true, child.stderr);
  assert.match(errors[0], /^HardnessError: the hardness module crashed: the call stack of the engine ran out/);
  assert.match(errors[1], /^HardnessError: the hardness module crashed earlier: the call stack of the engine ran out/);
});

test("takes its limits and its policy from the host", async () => {
  const wasm = await readFile(new URL("./hardness.wasm", import.meta.url));
  const hardness = await Hardness.load(wasm, {
    config: { timeout_ms: 300, max_commands: 3, max_files: 4, deny: ["rm"], blocked: ["secret"] },
  });
  const run = (script) => hardness.exec(script);
  assert.match(run("rm -rf /").stderr, /rm: blocked by policy/);
  assert.match(run("echo secret").stderr, /contains "secret"/);
  assert.match(run("seq 1; seq 1; seq 1; seq 1").stderr, /more than 3 commands/);
  assert.match(run(": > a; : > b; : > c").stderr, /too many files/);
  const started = Date.now();
  assert.equal(run("while :; do :; done").timed_out, true);
  assert.ok(Date.now() - started < 3000, "the loop ended on the configured timeout");
  assert.throws(() => hardness.call({ op: "configure", config: {} }), /exists already/);
});

test("adds a base once loaded", async () => {
  const hardness = await Hardness.load(await readFile(new URL("./hardness.wasm", import.meta.url)));
  hardness.exec("echo mine > f");
  await hardness.addBase("/opt", tarOf({ "lib/a.txt": "from the base\n" }));
  assert.equal(hardness.exec("cat /opt/lib/a.txt f").stdout, "from the base\nmine\n");
  await assert.rejects(hardness.addBase("/opt", new Uint8Array([1, 2, 3])), /base \/opt/);
});

test("changes its policy once loaded, and keeps its limits", async () => {
  const hardness = await Hardness.load(await readFile(new URL("./hardness.wasm", import.meta.url)), { config: { max_commands: 3 } });
  hardness.exec("X=kept; echo a > f");
  hardness.setPolicy({ allow: ["cat", "echo"], deny: ["cat"], blocked: ["secret"] });
  assert.match(hardness.exec("cat f").stderr, /cat: blocked by policy/);
  assert.match(hardness.exec("ls").stderr, /ls: blocked by policy/);
  assert.match(hardness.exec("echo secret").stderr, /contains "secret"/);
  hardness.setPolicy();
  assert.equal(hardness.exec('echo "$X"; cat f').stdout, "kept\na\n");
  assert.match(hardness.exec("seq 1; seq 1; seq 1; seq 1").stderr, /more than 3 commands/);
  assert.throws(() => hardness.call({ op: "set_policy", config: { timeout_ms: 1 } }), /only allow, deny and blocked/);
});

test("snapshots and restores files near the quota", async () => {
  // In JSON, 50 MiB of files took more memory than the module may have.
  const hardness = await load();
  const written = hardness.exec(
    "seq 1 160000 | head -c 1048576 > b0; i=1; while [ $i -lt 50 ]; do cp b0 b$i; i=$((i+1)); done; ls | wc -l",
  );
  assert.equal(written.stdout, "50\n", written.stderr);
  const snapshot = hardness.snapshot();
  const files = snapshot.entries.filter((entry) => !entry.is_dir);
  assert.equal(files.length, 50);
  assert.ok(files.every((entry) => entry.size === files[0].size && entry.data.length > 0));

  const restored = await load();
  restored.restore(snapshot);
  const look = "ls | wc -l; cat b0 b49 | wc -c; tail -n 1 b49";
  assert.equal(restored.exec(look).stdout, hardness.exec(look).stdout);
  const again = restored.changes(0);
  assert.ok(again.upserts.some((entry) => entry.path === "/home/user/b49" && entry.data === files[0].data));
});

// The WASI module of the tests of wasmhost, built for the tests below.
const guest = (() => {
  const out = join(mkdtempSync(join(tmpdir(), "hardness-guest-")), "guest.wasm");
  const built = spawnSync("go", ["build", "-o", out, "./wasmhost/testdata/guest"], {
    cwd: new URL("../mcp", import.meta.url).pathname,
    env: { ...process.env, GOOS: "wasip1", GOARCH: "wasm" },
    encoding: "utf8",
  });
  if (built.status !== 0) throw new Error(`building the guest: ${built.stderr}`);
  return out;
})();
// Every run removes it, whichever tests it ran.
after(() => rmSync(dirname(guest), { recursive: true, force: true }));

test("runs WebAssembly modules over the files of the shell", async (t) => {
  const code = await readFile(guest);
  const hardness = await Hardness.load(wasm, {
    modules: { guest: { description: "test module", source: code } },
    config: { timeout_ms: 1000 },
  });
  let result = hardness.exec("echo hello > input.txt && guest files && cat /tmp/sub/moved.txt");
  assert.equal(
    result.stdout,
    "cwd /home/user\ninput hello\nlist dir moved.txt\nhost file true\nmade by a module\nappended\n",
    result.stderr,
  );
  result = hardness.exec("echo abc | guest upper | guest cat | tr B Y; export GREETING=hi; guest env 'last arg'");
  assert.equal(result.stdout, "AYC\nhi 3 last arg\n");
  result = hardness.exec("guest flood | guest cat | wc -l");
  assert.equal(result.stdout.trim(), "20000");
  result = hardness.exec('guest exit 7; echo "code $?"; guest panic; echo "code $?"');
  assert.match(result.stdout, /code 7\ncode 2\n/);
  assert.match(result.stderr, /on purpose/);
  // A module waiting for its clock stops at the deadline. One that computes
  // without calling WASI is stopped by HardnessWorker only.
  result = hardness.exec("guest sleep; echo after");
  assert.equal(result.timed_out, true);
  assert.equal(hardness.exec("echo alive").stdout, "alive\n");

  // A file holding a module runs once executable, compiled once.
  hardness.restore({
    cwd: "/home/user",
    entries: [
      { path: "/home", is_dir: true },
      { path: "/home/user", is_dir: true },
      { path: "/home/user/tool.wasm", data: Buffer.from(code).toString("base64") },
    ],
  });
  result = hardness.exec('./tool.wasm env; echo "code $?"');
  assert.match(result.stdout, /code 126/);
  result = hardness.exec("chmod +x tool.wasm && echo hi | ./tool.wasm upper && echo hi | ./tool.wasm upper");
  assert.equal(result.stdout, "HI\nHI\n", result.stderr);
});

// tarOf builds a tar archive of files, { name: text or bytes }.
function tarOf(files) {
  const encoder = new TextEncoder();
  const blocks = [];
  const field = (header, offset, length, text) => header.set(encoder.encode(text).subarray(0, length), offset);
  for (const [name, text] of Object.entries(files)) {
    const data = typeof text === "string" ? encoder.encode(text) : text;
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

test("shows a base below the files of the session", async () => {
  const lib = tarOf({ "python3.15/os.py": "import sys\n", "python3.15/enc/utf8.py": "u\n" });
  const gzipped = new Uint8Array(await new Response(new Blob([tarOf({ "tool/README": "tool\n" })]).stream().pipeThrough(new CompressionStream("gzip"))).arrayBuffer());
  const hardness = await Hardness.load(wasm, {
    base: [
      { path: "/usr/local/lib", source: lib },
      { path: "/opt", source: gzipped },
    ],
    config: { max_file_bytes: 1 << 20 },
  });
  const before = hardness.snapshot();
  let result = hardness.exec("cat /usr/local/lib/python3.15/os.py /opt/tool/README; rm -r /usr/local/lib/python3.15; echo code $?");
  assert.equal(result.stdout, "import sys\ntool\ncode 1\n", result.stderr);
  assert.deepEqual(before.entries.filter((e) => e.path.startsWith("/usr") || e.path.startsWith("/opt")), []);
  // A change below the base belongs to the session, and goes with it.
  hardness.exec("echo changed >> /usr/local/lib/python3.15/os.py");
  const after = hardness.snapshot();
  const paths = after.entries.map((e) => e.path).filter((p) => p.startsWith("/usr"));
  assert.deepEqual(paths, ["/usr", "/usr/local", "/usr/local/lib", "/usr/local/lib/python3.15", "/usr/local/lib/python3.15/os.py"]);
  hardness.restore(before);
  assert.equal(hardness.exec("cat /usr/local/lib/python3.15/os.py").stdout, "import sys\n");

  await assert.rejects(Hardness.load(wasm, { base: [{ path: "/x", source: new Uint8Array(600).fill(7) }] }), /base \/x/);
  await assert.rejects(Hardness.load(wasm, { base: { path: "/x" } }), /array/);
});

test("hands the output of a script as it comes", async () => {
  const hardness = await Hardness.load(wasm, {
    commands: {
      shout: { run: () => ({ stdout: "SHOUT\n" }) },
      pause: {
        run: () => {
          const end = performance.now() + 200;
          while (performance.now() < end);
          return {};
        },
      },
    },
  });
  const chunks = [];
  const started = performance.now();
  const result = hardness.exec("echo first; pause; printf 'caf\\303'; printf '\\251\\n'; echo oops >&2; shout", {
    onOutput: (text, stream) => chunks.push({ text, stream, at: performance.now() - started }),
  });
  // The text is the one of the result, in the order it was printed.
  const stdout = chunks.filter((c) => c.stream === "stdout").map((c) => c.text).join("");
  const stderr = chunks.filter((c) => c.stream === "stderr").map((c) => c.text).join("");
  assert.equal(stdout, result.stdout);
  assert.equal(stderr, result.stderr);
  assert.equal(stdout, "first\ncafé\nSHOUT\n");
  // The first line came before the command of the host ended, the rest after it.
  const early = chunks.filter((c) => c.at < 150).map((c) => c.text).join("");
  assert.equal(early, "first\n");
  // Without onOutput, nothing streams; an exception in onOutput leaves the module whole.
  assert.equal(hardness.exec("echo quiet").stdout, "quiet\n");
  const errors = console.error;
  console.error = () => {};
  try {
    assert.equal(hardness.exec("echo loud", { onOutput: () => { throw new Error("nope"); } }).stdout, "loud\n");
  } finally {
    console.error = errors;
  }
  assert.equal(hardness.crashed, false);
});

test("refuses a request sent from onOutput", async () => {
  const hardness = await Hardness.load(wasm);
  let inner;
  const result = hardness.exec("echo outer", {
    onOutput: () => {
      try {
        hardness.exec("echo inner");
      } catch (err) {
        inner = err;
      }
    },
  });
  assert.equal(result.stdout, "outer\n");
  assert.ok(inner instanceof HardnessError && /a request is running/.test(inner.message), String(inner));
  assert.equal(hardness.exec("echo after").stdout, "after\n");
});

const toolsURL = new URL("./hardness-tools.wasm", import.meta.url);

test("loads the tools on demand, once for all their names", async (t) => {
  // Counts the reads of hardness-tools.wasm: by fetch, for prepare, and by
  // the file system, for a module the shell waits for.
  const realFetch = globalThis.fetch;
  let fetched = 0;
  globalThis.fetch = async (url, ...rest) => {
    if (String(url) === toolsURL.href) {
      fetched++;
      return new Response(await readFile(toolsURL), { headers: { "content-type": "application/wasm" } });
    }
    return realFetch(url, ...rest);
  };
  t.after(() => {
    globalThis.fetch = realFetch;
  });
  const hardness = await Hardness.load(wasm, { modules: hardnessTools() });
  assert.equal(fetched, 0, "load fetched a lazy module");
  // The shell knows the names before the module is fetched.
  assert.equal(hardness.exec("command -v unzip").stdout, "unzip\n");
  assert.equal(fetched, 0);
  assert.deepEqual(await hardness.prepare("echo hi"), []);
  assert.equal(fetched, 0);

  assert.deepEqual(await hardness.prepare("printf 'a\\n' > f && zip -q a.zip f && unzip -l a.zip"), ["unzip", "zip"]);
  assert.equal(fetched, 1, "zip and unzip share one fetch");
  let result = hardness.exec("printf 'a\\n' > f && zip -q a.zip f && unzip -Z1 a.zip && file a.zip");
  assert.equal(result.stdout, "f\na.zip: Zip archive data\n");
  assert.equal(fetched, 1, "file came from the same compilation");
  // One compilation serves every name of hardness-tools.wasm.
  assert.deepEqual(Object.keys(hardness.takeLoadedModules()).sort(), Object.keys(hardnessTools()).sort());
  assert.deepEqual(hardness.takeLoadedModules(), {});
  assert.equal(hardness.modules.zip.source instanceof WebAssembly.Module, true);
  assert.equal(hardness.modules.tar.lazy, true);

  // A tool whose name the script builds is loaded while the script runs.
  result = hardness.exec("t=x; t=${t}xd; printf hi | $t");
  assert.equal(result.stdout, "00000000: 6869                                     hi\n");
  assert.equal(fetched, 1);
});

test("reads a lazy module from a file: URL while the script runs", async () => {
  const hardness = await Hardness.load(wasm, { modules: hardnessTools(toolsURL) });
  assert.deepEqual(await hardness.prepare("c=o; c=${c}d; printf abc | $c -c"), []);
  const result = hardness.exec("c=o; c=${c}d; printf abc | $c -c");
  assert.equal(result.stdout, "0000000   a   b   c\n0000003\n");
  assert.equal(result.exit_code, 0);
});

test("words the errors of the tools", async () => {
  const tools = await WebAssembly.compile(await readFile(toolsURL));
  const hardness = await Hardness.load(wasm, { modules: hardnessTools(tools), config: { max_file_bytes: 900000 } });
  let result = hardness.exec("mkdir -p d/e && cd d && gzip nope; seq 1 120000 > big; gzip big; ls");
  assert.equal(
    result.stderr,
    "gzip: nope: No such file or directory\n" + "gzip: big: write /home/user/d/big.gz: No space left on device\n",
  );
  assert.equal(result.stdout, "big\ne/\n");
  // Extracting copies into the file, by io.Copy.
  // 590 kB of numbers, about 200 kB once in the archive: the archive fits
  // in the quota, extracting it next to the filler does not.
  result = hardness.exec("rm big && seq 1 100000 > s && tar -czf b.tgz s && rm s && seq 1 60000 > filler && tar -xzf b.tgz");
  assert.match(result.stderr, /^tar: .*No space left on device/m);
  assert.doesNotMatch(result.stderr, /errno/);
});

test("keeps the root for directories", async () => {
  const tools = await WebAssembly.compile(await readFile(toolsURL));
  const hardness = await Hardness.load(wasm, { modules: hardnessTools(tools) });
  const result = hardness.exec("echo x > /f; mkdir /data && echo y > /data/g && cd /data && gzip g && mv g.gz / ; ls / /data");
  assert.match(result.stderr, /^open \/f: permission denied\nmv: .*g\.gz.*: permission denied\n$/i);
  assert.equal(result.stdout, "/:\ndata/\nhome/\ntmp/\n\n/data:\ng.gz\n");
  // A tool reaches the directories at the root that existed when it
  // started, not /out made since, nor a file at the root: they would name
  // the same paths in the working directory, where out and a.zip are.
  let run = hardness.exec(
    "cd /data && zip -q a.zip g.gz && cd /home/user && mkdir out && touch a.zip && unzip -q -d /out /data/a.zip; zip -q /a.zip /data/g.gz; ls out",
  );
  assert.equal(run.stderr, "unzip:  cannot create extraction directory: /out\nzip error: Could not create output file (/a.zip): Permission denied\n");
  assert.equal(run.stdout, "");
  run = hardness.exec("mkdir /out && unzip -q -d /out /data/a.zip && ls /out; cd / && unzip -q -d /out2 /data/a.zip && ls /out2");
  assert.equal(run.stdout, "g.gz\ng.gz\n", run.stderr);
  // The root itself is reachable from the root only.
  run = hardness.exec("cd /home/user && tar -cf /tmp/all.tar /; cd / && tar -cf /tmp/all.tar / && tar -tf /tmp/all.tar | grep -c out/g.gz");
  assert.match(run.stderr, /^tar: \/: .*[Pp]ermission denied/);
  assert.equal(run.stdout, "1\n");
});

test("reports a lazy module that cannot be loaded", async () => {
  const hardness = await Hardness.load(wasm, {
    modules: { gone: { source: new URL("./no-such-module.wasm", import.meta.url), lazy: true } },
  });
  assert.deepEqual(await hardness.prepare("gone"), ["gone"]);
  const result = hardness.exec("gone; echo $?");
  assert.match(result.stderr, /gone/);
  assert.notEqual(result.stdout, "0\n");
  await assert.rejects(hardness.loadModules(["gone"]), HardnessError);
});

test("prepare matches whole command names only", async () => {
  const hardness = await Hardness.load(wasm, { modules: hardnessTools(toolsURL) });
  assert.deepEqual(await hardness.prepare("echo unzipped tarball.tar zip-file"), []);
  assert.deepEqual((await hardness.prepare("cat x | gzip -c > y.gz\nfile y.gz")).sort(), ["file", "gzip"]);
});

test("TOOLS lists the commands of hardness-tools.wasm", async () => {
  const hardness = await Hardness.load(wasm, { modules: { "hardness-tools": { source: await readFile(toolsURL) } } });
  const result = hardness.exec("hardness-tools");
  const listed = result.stderr.replace(/.*one of /s, "").trim().split(", ");
  assert.deepEqual(listed, Object.keys(TOOLS).sort());
});

// loadDylink loads hardness with the module of the tests of dynamic linking,
// scripts/dylink/test, as "dltest", and its libraries in /usr/local/lib.
async function loadDylink() {
  const dir = new URL("../testdata/dylink/", import.meta.url);
  const libs = {
    "notlib.so": "not a library\n",
    // _initialize is a global, not a constructor.
    "globalinit.so": new Uint8Array([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x00, 0x0f, 0x08, ...new TextEncoder().encode("dylink.0"), 0x01, 0x04, 0x00, 0x00, 0x00, 0x00, 0x06, 0x06, 0x01, 0x7f, 0x00, 0x41, 0x00, 0x0b, 0x07, 0x0f, 0x01, 0x0b, ...new TextEncoder().encode("_initialize"), 0x03, 0x00]),
    // A name of the libraries it needs runs past its subsection.
    "badneeded.so": new Uint8Array([0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x00, 0x13, 0x08, ...new TextEncoder().encode("dylink.0"), 0x02, 0x02, 0x01, 0x05, 0x01, 0x04, 0x00, 0x00, 0x00, 0x00]),
  };
  for (const name of ["libbase.so", "libgreet.so", "libundefined.so", "libthrow.so", "libcatch.so", "libping.so", "libpong.so", "libnest.so", "libctorfail.so"]) {
    libs[name] = new Uint8Array(await readFile(new URL(name, dir)));
  }
  return Hardness.load(wasm, {
    modules: { dltest: { source: await readFile(new URL("main.wasm", dir)) } },
    base: [{ path: "/usr/local/lib", source: tarOf(libs) }],
  });
}

test("runs modules that load libraries", async () => {
  const hardness = await loadDylink();
  for (let i = 0; i < 2; i++) {
    const result = hardness.exec("dltest greet");
    assert.equal(
      result.stdout,
      "hello hardness, counter 1, hook 10, started 1\n" +
        "hello again, counter 2, hook 20, started 1\n" +
        "greeting hello, same handle 1\n" +
        "dlsym: absent: undefined symbol absent\n",
      result.stderr,
    );
    assert.equal(result.exit_code, 0);
  }
});

test("catches in a library the exceptions of another", async () => {
  const hardness = await loadDylink();
  const result = hardness.exec("dltest throw");
  assert.equal(result.stdout, "caught -1, not thrown 0\n", result.stderr);
  // An exception that nothing catches ends the module, not the shell.
  const uncaught = hardness.exec('dltest uncaught; echo "code $?"');
  assert.doesNotMatch(uncaught.stdout, /not reached|code 0/);
  assert.match(uncaught.stdout, /code \d+/);
  assert.match(uncaught.stderr, /did not catch/);
});

test("loads libraries that need each other", async () => {
  const hardness = await loadDylink();
  const result = hardness.exec("dltest cycle");
  assert.equal(result.stdout, "ping 22, pong loaded 1\n", result.stderr);
});

test("keeps the handle of a library whose constructor loads another", async () => {
  const hardness = await loadDylink();
  const result = hardness.exec("dltest nest");
  assert.equal(result.stdout, "nest 42, own handle 1\n", result.stderr);
});

test("ends the module when a constructor fails", async () => {
  const hardness = await loadDylink();
  const result = hardness.exec('dltest /usr/local/lib/libctorfail.so; echo "code $?"');
  assert.doesNotMatch(result.stdout, /dlopen:|code 0/);
  assert.match(result.stdout, /code \d+/);
  assert.equal(hardness.exec("dltest greet").exit_code, 0);
});

test("bounds the loads of a run, failed or not", async () => {
  const hardness = await loadDylink();
  const result = hardness.exec("dltest loads");
  assert.equal(result.stdout, "failed 4096, then /usr/local/lib/libbase.so: the module has tried to load too many libraries\n", result.stderr);
  assert.equal(hardness.exec("dltest greet").exit_code, 0);
});

test("takes a reserved name that is not a function for no constructor", async () => {
  const hardness = await loadDylink();
  const result = hardness.exec('dltest /usr/local/lib/globalinit.so; echo "code $?"');
  assert.equal(result.stdout, "code 0\n", result.stderr);
});

test("reports the libraries that fail to load", async () => {
  const hardness = await loadDylink();
  for (const [path, message] of [
    ["/usr/local/lib/libundefined.so", "undefined symbol nowhere"],
    ["/usr/local/lib/notlib.so", "not a WebAssembly module"],
    ["/usr/local/lib/badneeded.so", "the library is truncated"],
    ["/nowhere.so", "No such file or directory"],
  ]) {
    const result = hardness.exec(`dltest ${path}`);
    assert.equal(result.exit_code, 1);
    assert.ok(result.stdout.startsWith(`dlopen: ${path}: `) && result.stdout.includes(message), result.stdout);
  }
  assert.equal(hardness.exec("dltest greet").exit_code, 0);
});
