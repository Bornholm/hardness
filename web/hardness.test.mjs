// End-to-end test of the WebAssembly module: node --test web/
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";

import { Hardness, HardnessError } from "./hardness.js";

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

test("zips a directory into an archive other tools can read", async () => {
  const { zipDirectory } = await import("./zip.js");
  const { execFileSync } = await import("node:child_process");
  const { mkdtemp, writeFile, rm } = await import("node:fs/promises");
  const { tmpdir } = await import("node:os");
  const { join } = await import("node:path");

  const hardness = await load();
  hardness.exec("mkdir -p proj/src proj/empty && cd proj && seq 1 2000 > src/numbers.txt && printf '\\x00\\xff' > bin && echo 'héllo' > 'nom accentué.txt'");
  const blob = await zipDirectory(hardness, "/home/user/proj");
  assert.equal(blob.type, "application/zip");

  const dir = await mkdtemp(join(tmpdir(), "hardness-zip-"));
  try {
    const archive = join(dir, "proj.zip");
    await writeFile(archive, Buffer.from(await blob.arrayBuffer()));
    // Python's zipfile checks every CRC and decodes the names.
    const script = `
import json, sys, zipfile
z = zipfile.ZipFile(sys.argv[1])
assert z.testzip() is None
print(json.dumps({i.filename: [i.file_size, i.compress_type, z.read(i).hex() if i.file_size < 16 else ""] for i in z.infolist()}))`;
    const listing = JSON.parse(execFileSync("python3", ["-c", script, archive], { encoding: "utf8" }));
    assert.deepEqual(Object.keys(listing).sort(), [
      "proj/",
      "proj/bin",
      "proj/empty/",
      "proj/nom accentué.txt",
      "proj/src/",
      "proj/src/numbers.txt",
    ]);
    assert.deepEqual(listing["proj/bin"], [2, 0, "00ff"]);
    assert.equal(listing["proj/nom accentué.txt"][2], Buffer.from("héllo\n").toString("hex"));
    assert.deepEqual(listing["proj/src/numbers.txt"].slice(0, 2), [8893, 8], "the large text file is deflated");
    assert.ok(blob.size < 8893, "the archive is smaller than its largest file");
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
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
  assert.equal(refused.v, 1);
  assert.equal(hardness.exec("ls").stdout, "");
});
