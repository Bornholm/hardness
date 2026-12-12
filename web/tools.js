// Tools given to the model, and how each one maps to the hardness module.

import { HardnessError } from "./hardness.js";

const MAX_TOOL_OUTPUT = 20000;

export const tools = [
  {
    name: "shell_exec",
    description:
      "Run a POSIX shell script in a sandbox with its own in-memory filesystem. " +
      "The session keeps its working directory, variables and functions between calls. " +
      "Pipes, redirections, loops, functions and globs work. Shell scripts saved as files run with `sh file` " +
      "or, once made executable, by their path. There is no other interpreter and no way to install programs: " +
      "run `help` to list the available commands and what they do. Background jobs (&) are refused. " +
      "Returns stdout, stderr and the exit code.",
    parameters: {
      type: "object",
      properties: {
        script: { type: "string", description: "The shell script to run." },
      },
      required: ["script"],
      additionalProperties: false,
    },
  },
  {
    name: "read_file",
    description: "Read a UTF-8 text file of the sandbox filesystem.",
    parameters: {
      type: "object",
      properties: {
        path: { type: "string", description: "Absolute path, or path relative to the shell working directory." },
      },
      required: ["path"],
      additionalProperties: false,
    },
  },
  {
    name: "write_file",
    description:
      "Create or replace a text file of the sandbox filesystem. Missing parent directories are created. " +
      "Prefer this over shell redirections for multi-line content.",
    parameters: {
      type: "object",
      properties: {
        path: { type: "string", description: "Absolute path, or path relative to the shell working directory." },
        content: { type: "string", description: "The full content of the file." },
      },
      required: ["path", "content"],
      additionalProperties: false,
    },
  },
  {
    name: "list_dir",
    description: "List a directory of the sandbox filesystem.",
    parameters: {
      type: "object",
      properties: {
        path: { type: "string", description: "Absolute path, or path relative to the shell working directory." },
      },
      required: ["path"],
      additionalProperties: false,
    },
  },
];

function clip(text) {
  if (text.length <= MAX_TOOL_OUTPUT) return text;
  return text.slice(0, MAX_TOOL_OUTPUT) + `\n[output cut: ${text.length - MAX_TOOL_OUTPUT} more characters]`;
}

function requireString(args, name) {
  if (typeof args[name] !== "string") throw new HardnessError(`missing string argument "${name}"`);
  return args[name];
}

// formatExec renders a shell result the way the model reads it.
export function formatExec(result) {
  const parts = [];
  if (result.stdout) parts.push(result.stdout.trimEnd());
  if (result.stderr) parts.push("[stderr]\n" + result.stderr.trimEnd());
  if (result.truncated) parts.push("[output truncated]");
  parts.push(`[exit code ${result.exit_code}]`);
  return parts.join("\n");
}

// runTool executes one tool call on a Hardness or a HardnessWorker. It never throws:
// a failure is reported to the model as an error result, so that it can react.
// Resolves to { content, isError, result } where result is set for shell_exec.
export async function runTool(hardness, name, argumentsJSON) {
  try {
    let args;
    try {
      args = JSON.parse(argumentsJSON || "{}");
    } catch {
      throw new HardnessError("the tool arguments are not valid JSON");
    }
    if (args === null || typeof args !== "object") throw new HardnessError("the tool arguments must be an object");

    switch (name) {
      case "shell_exec": {
        const result = await hardness.exec(requireString(args, "script"));
        return { content: clip(formatExec(result)), isError: result.exit_code !== 0, result };
      }
      case "read_file":
        return { content: clip(await hardness.readFile(requireString(args, "path"))), isError: false };
      case "write_file": {
        const entry = await hardness.writeFile(requireString(args, "path"), requireString(args, "content"));
        return { content: `wrote ${entry.size} bytes to ${entry.path}`, isError: false };
      }
      case "list_dir": {
        const entries = await hardness.listDir(requireString(args, "path"));
        const lines = entries.map((e) => (e.is_dir ? `${e.name}/` : `${e.name}\t${e.size} bytes`));
        return { content: lines.join("\n") || "(empty directory)", isError: false };
      }
      default:
        throw new HardnessError(`unknown tool "${name}"`);
    }
  } catch (err) {
    if (!(err instanceof HardnessError)) console.error(err);
    return { content: `error: ${err.message}`, isError: true };
  }
}
