import { Leash } from "./leash.js";
import { runTool, tools } from "./tools.js";

const SYSTEM_PROMPT =
  "You are a helpful assistant with access to a sandbox: a POSIX shell and an in-memory filesystem that " +
  "run in the user's browser. Use the tools to do what the user asks, then tell them what you did. " +
  "The user sees the files of the sandbox next to this conversation. " +
  "The shell only has the commands listed by `help`. Work under /home/user.";

// A model that keeps calling tools without answering is stopped here.
const MAX_TURNS = 30;

const $ = (id) => document.getElementById(id);
const el = (tag, className, text) => {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
};

const sessionID = crypto.randomUUID();
const conversation = [];
let leash;
let selectedPath = null;

// --- Sandbox panels ---------------------------------------------------------

function renderTree() {
  const build = (path) => {
    const list = el("ul");
    const entries = leash.listDir(path);
    if (entries.length === 0) list.append(el("li", "empty", "(empty)"));
    for (const entry of entries) {
      const item = el("li");
      if (entry.is_dir) {
        item.append(el("span", "dir", entry.name + "/"), build(entry.path));
      } else {
        const button = el("button", null, entry.name);
        button.type = "button";
        if (entry.path === selectedPath) button.setAttribute("aria-current", "true");
        button.addEventListener("click", () => {
          selectedPath = entry.path;
          refreshSandbox();
        });
        item.append(button);
      }
      list.append(item);
    }
    return list;
  };
  $("tree").replaceChildren(...build("/home/user").children);
}

function renderViewer() {
  if (selectedPath === null) return;
  $("viewer-title").textContent = selectedPath;
  try {
    $("viewer").textContent = leash.readFile(selectedPath);
  } catch (err) {
    $("viewer").textContent = `(${err.message})`;
  }
}

function refreshSandbox(cwd) {
  renderTree();
  renderViewer();
  if (cwd) $("cwd").textContent = cwd;
}

function printToTerminal(script, result) {
  const output = $("term-output");
  output.append(el("span", "cmd", `$ ${script}\n`));
  if (result.stdout) output.append(result.stdout);
  if (result.stderr) output.append(el("span", "err", result.stderr));
  output.scrollTop = output.scrollHeight;
}

$("term-form").addEventListener("submit", (event) => {
  event.preventDefault();
  const script = $("term-input").value;
  if (script.trim() === "") return;
  $("term-input").value = "";
  const result = leash.exec(script);
  printToTerminal(script, result);
  refreshSandbox(result.cwd);
});

// --- Conversation -----------------------------------------------------------

function addMessage(kind, text) {
  const node = el("div", `message ${kind}`, text);
  $("messages").append(node);
  node.scrollIntoView({ block: "end" });
  return node;
}

function addToolCall(call, outcome) {
  let args = call.arguments;
  try {
    const parsed = JSON.parse(call.arguments);
    args = call.name === "shell_exec" && typeof parsed.script === "string" ? parsed.script : JSON.stringify(parsed, null, 2);
  } catch {
    // Shown as received.
  }
  const node = el("details", outcome.isError ? "tool failed" : "tool");
  const summary = el("summary");
  summary.append(el("span", "name", call.name), " ", args.split("\n")[0].slice(0, 120));
  node.append(summary, el("pre", "input", args), el("pre", null, outcome.content));
  $("messages").append(node);
  node.scrollIntoView({ block: "end" });
}

async function complete() {
  const response = await fetch("/api/chat", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ session_id: sessionID, system: SYSTEM_PROMPT, messages: conversation, tools }),
  });
  const body = await response.json().catch(() => null);
  if (!response.ok) throw new Error(body?.error ?? `the server answered ${response.status}`);
  return body.message;
}

// runTurn asks the model for messages until it stops calling tools.
async function runTurn(userText) {
  conversation.push({ role: "user", content: userText });
  addMessage("user", userText);

  for (let turn = 0; turn < MAX_TURNS; turn++) {
    const pending = addMessage("note", "thinking…");
    let message;
    try {
      message = await complete();
    } finally {
      pending.remove();
    }
    conversation.push(message);
    if (message.content) addMessage("assistant", message.content);

    const calls = message.tool_calls ?? [];
    if (calls.length === 0) return;

    for (const call of calls) {
      const outcome = runTool(leash, call.name, call.arguments);
      conversation.push({ role: "tool", tool_call_id: call.id, content: outcome.content });
      addToolCall(call, outcome);
      if (outcome.result) {
        printToTerminal(JSON.parse(call.arguments).script, outcome.result);
        refreshSandbox(outcome.result.cwd);
      } else {
        refreshSandbox();
      }
    }
  }
  addMessage("note", `Stopped after ${MAX_TURNS} model turns without a final answer.`);
}

$("chat-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const input = $("chat-input");
  const text = input.value.trim();
  if (text === "") return;
  input.value = "";
  $("chat-send").disabled = true;
  try {
    await runTurn(text);
  } catch (err) {
    addMessage("error", `The request failed: ${err.message}`);
  } finally {
    $("chat-send").disabled = false;
    input.focus();
  }
});

$("chat-input").addEventListener("keydown", (event) => {
  if (event.key === "Enter" && !event.shiftKey) {
    event.preventDefault();
    $("chat-form").requestSubmit();
  }
});

// --- Startup ----------------------------------------------------------------

try {
  leash = await Leash.load(new URL("./leash.wasm", import.meta.url));
  leash.writeFile(
    "/home/user/README.md",
    "# Sandbox\n\nThese files live in the memory of this tab.\nThe model and the shell on the right see the same ones.\n",
  );
  const result = leash.exec("help");
  printToTerminal("help", result);
  refreshSandbox(result.cwd);
  $("status").textContent = "sandbox ready";
} catch (err) {
  console.error(err);
  $("status").textContent = `could not load the sandbox: ${err.message}`;
  $("status").classList.add("error");
  $("chat-send").disabled = true;
}

// Kept for the console: window.leash.exec("ls")
window.leash = leash;
