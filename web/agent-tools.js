// The tools the demo gives to agents through WebMCP, and the text they read
// back. The page decides what each call may do: see app.js.

const MAX_TOOL_OUTPUT = 20000;

const path = { type: "string", description: "Absolute path, or relative to the working directory of the shell." };

export const AGENT_TOOLS = [
  {
    name: "shell_exec",
    title: "Run a shell script",
    description:
      "Run a POSIX shell script in a sandbox that lives in the user's browser tab, with its own in-memory filesystem. " +
      "The session keeps its working directory, variables and functions between calls. " +
      "Pipes, redirections, loops, functions and globs work. Run `help` to list the commands. " +
      "There is no network and no way to install programs. Background jobs (&) are refused. " +
      "The user decides which commands you may run: a refused one exits with 126. Returns stdout, stderr and the exit code.",
    inputSchema: {
      type: "object",
      properties: { script: { type: "string", description: "The shell script to run." } },
      required: ["script"],
    },
    annotations: { readOnlyHint: false },
  },
  {
    name: "read_file",
    title: "Read a file",
    description: "Read a UTF-8 text file of the sandbox filesystem.",
    inputSchema: { type: "object", properties: { path }, required: ["path"] },
    annotations: { readOnlyHint: true },
  },
  {
    name: "write_file",
    title: "Write a file",
    description:
      "Create or replace a text file of the sandbox filesystem. Missing parent directories are created. " +
      "Prefer this over shell redirections for multi-line content.",
    inputSchema: {
      type: "object",
      properties: { path, content: { type: "string", description: "The full content of the file." } },
      required: ["path", "content"],
    },
    annotations: { readOnlyHint: false },
  },
  {
    name: "list_dir",
    title: "List a directory",
    description: "List a directory of the sandbox filesystem.",
    inputSchema: { type: "object", properties: { path }, required: ["path"] },
    annotations: { readOnlyHint: true },
  },
];

// clip keeps a tool result within what an agent should read at once.
export function clip(text, max = MAX_TOOL_OUTPUT) {
  if (text.length <= max) return text;
  return text.slice(0, max) + `\n[output cut: ${text.length - max} more characters]`;
}

// formatExec renders a shell result the way an agent reads it.
// stdout and stderr are clipped each on its own budget, so that a long
// stdout leaves stderr in; the status after them is never clipped.
export function formatExec(result) {
  // stderr has a quarter of the budget when there is one.
  const stderrBudget = result.stderr ? MAX_TOOL_OUTPUT / 4 : 0;
  const parts = [];
  if (result.stdout) parts.push(clip(result.stdout.trimEnd(), MAX_TOOL_OUTPUT - stderrBudget));
  if (result.stderr) parts.push("[stderr]\n" + clip(result.stderr.trimEnd(), stderrBudget));
  if (result.truncated) parts.push("[output truncated]");
  if (result.timed_out) parts.push("[timed out]");
  parts.push(`[exit code ${result.exit_code}]`);
  return parts.join("\n");
}

// stringArgument returns args[name], or throws when it is not a string.
export function stringArgument(args, name) {
  if (typeof args?.[name] !== "string") throw new Error(`missing string argument "${name}"`);
  return args[name];
}

// modelContext returns the WebMCP object of the browser, or null. The draft
// moved it from navigator to document in 2026: browsers have either.
export function modelContext() {
  const context = globalThis.document?.modelContext ?? globalThis.navigator?.modelContext ?? null;
  return typeof context?.registerTool === "function" ? context : null;
}
