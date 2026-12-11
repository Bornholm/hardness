// End-to-end test of the WebAssembly module: node --test web/
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";

import { Leash, LeashError } from "./leash.js";

const wasm = await readFile(new URL("./leash.wasm", import.meta.url));
const load = () => Leash.load(wasm);

test("runs a pipeline", async () => {
  const leash = await load();
  const result = leash.exec("echo hello | tr a-z A-Z");
  assert.equal(result.stdout, "HELLO\n");
  assert.equal(result.exit_code, 0);
});

test("runs a pipeline of three commands with a shell builtin", async () => {
  const leash = await load();
  const result = leash.exec("seq 1 20 | grep 1 | { read first; echo first=$first; wc -l; }");
  assert.equal(result.stdout, "first=1\n10\n");
});

test("stops a producer when the reader exits early", async () => {
  const leash = await load();
  assert.equal(leash.exec("seq 1 100000 | head -n 2").stdout, "1\n2\n");
});

test("shares files between the shell and the file API", async () => {
  const leash = await load();
  leash.writeFile("notes/todo.txt", "b\na\n");
  assert.equal(leash.exec("sort notes/todo.txt > sorted.txt; cat sorted.txt").stdout, "a\nb\n");
  assert.equal(leash.readFile("/home/user/sorted.txt"), "a\nb\n");
  assert.deepEqual(leash.listDir(".").map((e) => [e.name, e.is_dir]), [["notes", true], ["sorted.txt", false]]);
});

test("keeps the session between calls", async () => {
  const leash = await load();
  leash.exec("mkdir work && cd work && export NAME=leash");
  const result = leash.exec("pwd; echo $NAME");
  assert.equal(result.stdout, "/home/user/work\nleash\n");
  assert.equal(result.cwd, "/home/user/work");
});

test("records commands and refuses unknown ones", async () => {
  const leash = await load();
  const result = leash.exec("touch f; curl http://example.com");
  assert.equal(result.exit_code, 127);
  assert.match(result.stderr, /curl: command not found/);
  assert.deepEqual(result.commands.map((c) => [c.args[0], c.blocked]), [["touch", false], ["curl", true]]);
});

test("survives heredocs, substitutions and globs", async () => {
  const leash = await load();
  const result = leash.exec('cat > a.txt <<EOF\none\ntwo\nEOF\ntouch b.txt; echo "$(wc -l < a.txt) lines in" *.txt');
  assert.equal(result.stdout, "2 lines in a.txt b.txt\n");
});

test("throws on file errors", async () => {
  const leash = await load();
  assert.throws(() => leash.readFile("missing.txt"), LeashError);
});

test("stays usable after many calls", async () => {
  const leash = await load();
  for (let i = 0; i < 200; i++) leash.exec(`echo ${i} >> log.txt`);
  assert.equal(leash.exec("wc -l < log.txt").stdout, "200\n");
});

test("stops a script that never ends", async () => {
  const leash = await load();
  const result = leash.exec("while true; do :; done");
  assert.equal(result.timed_out, true);
  assert.equal(result.exit_code, 124);
  assert.equal(leash.exec("echo alive").stdout, "alive\n");
});
