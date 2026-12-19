import assert from "node:assert/strict";
import { test } from "node:test";
import { formatExec } from "./agent-tools.js";

test("keeps stderr and the status of a long output", () => {
  const text = formatExec({ stdout: "x".repeat(50000), stderr: "warning\n", exit_code: 2, timed_out: true, truncated: false });
  assert.ok(text.length < 25000, `${text.length} characters`);
  assert.match(text, /\[output cut: \d+ more characters\]\n\[stderr\]\nwarning\n\[timed out\]\n\[exit code 2\]$/);
});

test("gives the whole budget to stdout when there is no stderr", () => {
  const text = formatExec({ stdout: "x".repeat(30000), stderr: "", exit_code: 0 });
  assert.match(text, /^x{20000}\n\[output cut: 10000 more characters\]\n\[exit code 0\]$/);
});

test("leaves a short output whole", () => {
  assert.equal(formatExec({ stdout: "a\n", stderr: "", exit_code: 0 }), "a\n[exit code 0]");
});
