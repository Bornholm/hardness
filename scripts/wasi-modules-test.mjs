// Runs the modules built by scripts/wasi-modules.sh in hardness, under Node,
// and fails unless each does its job. Needs web/hardness.wasm (make build).
//   node scripts/wasi-modules-test.mjs [dir of the modules, default dist/modules]
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { Hardness } from "../web/hardness.js";

const dir = process.argv[2] ?? "dist/modules";
const read = (name) => readFile(join(dir, name));
const wasm = await readFile(new URL("../web/hardness.wasm", import.meta.url));
const modules = {
  sqlite3: { source: await read("sqlite3.wasm") },
  jq: { source: await read("jq.wasm") },
  python3: { source: await read("python.wasm") },
};

let failed = 0;
function check(h, script, expected) {
  const t = Date.now();
  const r = h.exec(script);
  const ok = r.exit_code === 0 && r.stdout === expected;
  console.log(`${ok ? "ok  " : "FAIL"} ${script.split("\n")[0].slice(0, 70)} (${Date.now() - t} ms)`);
  if (!ok) {
    failed++;
    console.log(`  exit ${r.exit_code}\n  stdout ${JSON.stringify(r.stdout)}\n  want   ${JSON.stringify(expected)}\n  stderr ${r.stderr.slice(-600)}`);
  }
}

for (const [archive, compiled] of [
  ["python-lib.tar.gz", false],
  ["python-lib-compiled.tar.gz", true],
]) {
  console.log(`# with ${archive}`);
  const h = await Hardness.load(wasm, {
    modules,
    base: [{ path: "/usr/local/lib", source: await read(archive) }],
    config: { timeout_ms: 60000 },
  });
  check(h, "sqlite3 notes.db 'create table t(a); insert into t values (1), (2)' && sqlite3 notes.db 'select sum(a) from t'", "3\n");
  check(h, "sqlite3 :memory: \"select json_object('a', 1)\"", '{"a":1}\n');
  check(h, `echo '{"a":[1,2,3]}' | jq -c '.a | map(. * 2)'`, "[2,4,6]\n");
  check(h, `echo '"Hello"' | jq -r 'test("hel"; "i"), ascii_downcase'`, "true\nhello\n");
  check(h, "python3 -c 'import sys; print(sys.version_info[:2] >= (3, 13))'", "True\n");
  // The database the sqlite3 shell wrote above, read from Python.
  check(
    h,
    "PYTHONDONTWRITEBYTECODE=1 python3 -c 'import sqlite3; print(sqlite3.connect(\"notes.db\").execute(\"select sum(a) from t\").fetchone()[0])'",
    "3\n",
  );
  check(
    h,
    `PYTHONDONTWRITEBYTECODE=1 python3 - <<'PY'
import csv, datetime, hashlib, io, json, re
rows = list(csv.reader(io.StringIO("a,b\\n1,2\\n")))
print(json.dumps(rows), hashlib.sha256(b"x").hexdigest()[:8], re.sub(r"\\d", "#", "a1"))
print(datetime.date(2026, 1, 2).isoformat())
open("out.txt", "w").write("written\\n")
PY
cat out.txt`,
    '[["a", "b"], ["1", "2"]] 2d711642 a#\n2026-01-02\nwritten\n',
  );
  // The compiled library leaves Python nothing to write.
  check(
    h,
    "PYTHONDONTWRITEBYTECODE=1 python3 -c 'import email.message, os; print(os.path.exists(email.message.__spec__.cached))'",
    compiled ? "True\n" : "False\n",
  );
}

process.exit(failed ? 1 : 0);
