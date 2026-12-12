import { HardnessInterrupted, HardnessWorker } from "./hardness-async.js";
import { runTool, tools } from "./tools.js";
import { IndexedDBStore, LocalStorageStore, snapshotToChanges } from "./stores.js";
import { zipDirectory } from "./zip.js";

const SYSTEM_PROMPT =
  "You are a helpful assistant with access to a sandbox: a POSIX shell and an in-memory filesystem that " +
  "run in the user's browser. Use the tools to do what the user asks, then tell them what you did. " +
  "The user sees the files of the sandbox next to this conversation. " +
  "The shell only has the commands listed by `help`. Some of them run on the server and only see their " +
  "arguments and their standard input, not the files: pipe a file into them. Work under /home/user.";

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
let hardness;
let selectedPath = null;

// --- Activity and the Stop button -------------------------------------------

// Number of things in progress: a model turn, a script typed in the terminal.
let activity = 0;
// Set by Stop, read by the model loop. Reset when a new turn starts.
let stopRequested = false;
let abortRequest = null;

// --- Tabs (narrow screens) ----------------------------------------------------

// On a phone one panel is visible at a time. On a wide screen the tabs are
// hidden and data-tab has no effect.
function showTab(tab) {
  $("main").dataset.tab = tab;
  for (const button of $("tabs").querySelectorAll("button")) {
    const current = button.dataset.tab === tab;
    button.setAttribute("aria-pressed", String(current));
    if (current) button.classList.remove("unseen");
  }
  // A hidden panel could not scroll to its last line.
  for (const id of ["messages", "term-output"]) $(id).scrollTop = $(id).scrollHeight;
}

// markUnseen flags the tab of a panel that changed while another was shown.
function markUnseen(tab) {
  if ($("main").dataset.tab === tab) return;
  $("tabs").querySelector(`[data-tab="${tab}"]`).classList.add("unseen");
}

$("tabs").addEventListener("click", (event) => {
  const tab = event.target.closest("button")?.dataset.tab;
  if (tab) showTab(tab);
});

function setBusy(delta) {
  activity += delta;
  $("stop").hidden = activity === 0;
}

$("stop").addEventListener("click", async () => {
  stopRequested = true;
  abortRequest?.abort();
  $("status").textContent = "restarting the sandbox…";
  try {
    await hardness.interrupt();
    $("status").textContent = "sandbox ready";
  } catch (err) {
    showFatal(err);
  }
  await refreshSandbox();
});

function showFatal(err) {
  console.error(err);
  $("status").textContent = `sandbox unavailable: ${err.message}`;
  $("status").classList.add("error");
}

// --- Persistence and downloads ----------------------------------------------

// The files are saved in the browser after each change and loaded at startup.
// The store is chosen in the page; the conversation is not saved.
const HOME = "/home/user";
const STORE_PREFERENCE = "hardness:store";

const STORES = {
  indexeddb: () => new IndexedDBStore("hardness-demo"),
  localstorage: () => new LocalStorageStore("hardness:fs"),
  none: () => null,
};

// The demo kept its files under the first name of the project, leash2, and
// its first version kept them as one JSON document.
const OLD_STORE_PREFERENCE = "leash2:store";
const OLD_STORES = {
  indexeddb: () => new IndexedDBStore("leash2-demo"),
  localstorage: () => new LocalStorageStore("leash2:fs"),
};
const LEGACY_KEY = "leash2:workspace";

function storeKind() {
  const kind = localStorage.getItem(STORE_PREFERENCE) ?? localStorage.getItem(OLD_STORE_PREFERENCE);
  return kind in STORES ? kind : "indexeddb";
}

let store = null;
// Set by a failed write to the store, cleared by the next change.
let storeError = null;

function onStoreError(err) {
  console.warn("could not save the files", err);
  storeError = err;
  $("status").classList.add("warning");
  $("status").textContent = `files not saved: ${err.message || err.name}`;
}

function onChanges(changes) {
  if (changes.removed.length > 0 || changes.upserts.length > 0) markUnseen("files");
  storeError = null;
  // The write to the store is queued right after this callback.
  setTimeout(async () => {
    await hardness?.flush();
    if (storeError === null && $("status").classList.contains("warning")) {
      $("status").classList.remove("warning");
      $("status").textContent = "sandbox ready";
    }
  });
}

// moveOldFiles copies the files of the earlier versions of the demo into the
// current store, once. What could not be copied stays where it was, for the
// next attempt.
async function moveOldFiles() {
  // Without a store there is nowhere to move them: they wait for one.
  if (!store) return;
  try {
    const old = OLD_STORES[storeKind()]();
    const files = await old.load();
    if (files !== null) {
      if ((await store.load()) === null) await store.apply(snapshotToChanges(files));
      await old.clear();
    }
    const legacy = localStorage.getItem(LEGACY_KEY);
    if (legacy !== null) {
      if ((await store.load()) === null) await store.apply(snapshotToChanges(JSON.parse(legacy)));
      localStorage.removeItem(LEGACY_KEY);
    }
    if (localStorage.getItem(STORE_PREFERENCE) === null) localStorage.setItem(STORE_PREFERENCE, storeKind());
    localStorage.removeItem(OLD_STORE_PREFERENCE);
  } catch (err) {
    console.warn("could not move the files of the previous version", err);
  }
}

$("store").addEventListener("change", async (event) => {
  const next = STORES[event.target.value]();
  try {
    await hardness.flush();
    if (next) {
      await next.clear();
      await next.apply(snapshotToChanges(hardness.snapshot()));
    }
    await store?.clear();
  } catch (err) {
    event.target.value = storeKind();
    onStoreError(err);
    return;
  }
  localStorage.setItem(STORE_PREFERENCE, event.target.value);
  location.reload();
});

function download(blob, filename) {
  const link = el("a");
  link.href = URL.createObjectURL(blob);
  link.download = filename;
  document.body.append(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(link.href), 10_000);
}

async function downloadDirectory(path) {
  try {
    download(await zipDirectory(hardness, path), `${path.split("/").pop() || "root"}.zip`);
  } catch (err) {
    addMessage("error", `Could not download ${path}: ${err.message}`);
  }
}

$("download-all").addEventListener("click", () => downloadDirectory(HOME));

$("download-file").addEventListener("click", async () => {
  if (selectedPath === null) return;
  try {
    download(new Blob([await hardness.readBytes(selectedPath)]), selectedPath.split("/").pop());
  } catch (err) {
    addMessage("error", `Could not download ${selectedPath}: ${err.message}`);
  }
});

$("reset").addEventListener("click", async () => {
  if (!confirm("Delete every file of the sandbox?")) return;
  // After a failed start there is no worker, and reset is the way out.
  hardness?.terminate();
  await store?.clear();
  location.reload();
});

// --- Sandbox panels ---------------------------------------------------------

// Refreshes overlap when calls complete close together: only the latest one
// is drawn.
let refreshToken = 0;

async function buildTree(path) {
  const list = el("ul");
  const entries = await hardness.listDir(path);
  if (entries.length === 0) list.append(el("li", "empty", "(empty)"));
  for (const entry of entries) {
    const item = el("li");
    if (entry.is_dir) {
      const row = el("span", "dir", entry.name + "/");
      const zip = el("button", "mini", "zip");
      zip.type = "button";
      zip.title = `Download ${entry.path} as a zip archive`;
      zip.addEventListener("click", () => downloadDirectory(entry.path));
      row.append(zip);
      item.append(row, await buildTree(entry.path));
    } else {
      const button = el("button", "file", entry.name);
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
}

async function refreshSandbox(cwd) {
  const token = ++refreshToken;
  if (cwd) $("cwd").textContent = cwd;
  try {
    const tree = await buildTree(HOME);
    let content = null;
    if (selectedPath !== null) {
      content = await hardness.readFile(selectedPath).catch((err) => `(${err.message})`);
    }
    if (token !== refreshToken) return;
    $("tree").replaceChildren(...tree.children);
    if (selectedPath !== null) {
      $("viewer-title").textContent = selectedPath;
      $("viewer").textContent = content;
      $("download-file").hidden = false;
    }
  } catch (err) {
    // An interrupted refresh is redone by whoever interrupted it.
    if (!(err instanceof HardnessInterrupted)) console.error(err);
  }
}

function printToTerminal(script, result) {
  const output = $("term-output");
  output.append(el("span", "cmd", `$ ${script}\n`));
  if (result.stdout) output.append(result.stdout);
  if (result.stderr) output.append(el("span", "err", result.stderr));
  output.scrollTop = output.scrollHeight;
  markUnseen("shell");
}

$("term-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const script = $("term-input").value;
  if (script.trim() === "") return;
  $("term-input").value = "";
  setBusy(+1);
  try {
    const result = await hardness.exec(script);
    printToTerminal(script, result);
    await refreshSandbox(result.cwd);
  } catch (err) {
    printToTerminal(script, { stderr: `${err.message}\n` });
  } finally {
    setBusy(-1);
  }
});

// --- Conversation -----------------------------------------------------------

function addMessage(kind, text) {
  const node = el("div", `message ${kind}`, text);
  $("messages").append(node);
  node.scrollIntoView({ block: "end" });
  if (kind !== "user") markUnseen("chat");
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

async function complete(signal) {
  const response = await fetch("/api/chat", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ session_id: sessionID, system: SYSTEM_PROMPT, messages: conversation, tools }),
    signal,
  });
  const body = await response.json().catch(() => null);
  if (!response.ok) throw new Error(body?.error ?? `the server answered ${response.status}`);
  return body.message;
}

// runTurn asks the model for messages until it stops calling tools.
async function runTurn(userText) {
  stopRequested = false;
  conversation.push({ role: "user", content: userText });
  addMessage("user", userText);

  for (let turn = 0; turn < MAX_TURNS; turn++) {
    const pending = addMessage("note", "thinking…");
    abortRequest = new AbortController();
    let message;
    try {
      message = await complete(abortRequest.signal);
    } catch (err) {
      if (stopRequested) break;
      throw err;
    } finally {
      pending.remove();
    }
    conversation.push(message);
    if (message.content) addMessage("assistant", message.content);

    const calls = message.tool_calls ?? [];
    if (calls.length === 0) return;

    // Every call gets a result, even after Stop: a conversation holding a
    // tool call without its result is refused by the providers.
    for (const call of calls) {
      const outcome = stopRequested
        ? { content: "error: interrupted by the user", isError: true }
        : await runTool(hardness, call.name, call.arguments);
      conversation.push({ role: "tool", tool_call_id: call.id, content: outcome.content });
      addToolCall(call, outcome);
      if (outcome.result) {
        printToTerminal(JSON.parse(call.arguments).script, outcome.result);
        await refreshSandbox(outcome.result.cwd);
      } else if (!stopRequested) {
        await refreshSandbox();
      }
    }
    if (stopRequested) break;
  }
  addMessage("note", stopRequested ? "Stopped." : `Stopped after ${MAX_TURNS} model turns without a final answer.`);
}

$("chat-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const input = $("chat-input");
  const text = input.value.trim();
  if (text === "") return;
  input.value = "";
  $("chat-send").disabled = true;
  setBusy(+1);
  try {
    await runTurn(text);
  } catch (err) {
    addMessage("error", `The request failed: ${err.message}`);
  } finally {
    setBusy(-1);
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
  $("store").value = storeKind();
  store = STORES[storeKind()]();
  await moveOldFiles();
  // The server adds its own commands to the shell, fetch for instance.
  const options = { store, onChanges, onStoreError, remoteCommands: "/api/commands" };
  // A failed start leaves the saved files alone: the cause may be a server
  // that does not answer, and they are still good. Only reset deletes them.
  hardness = await HardnessWorker.start(options);
  if (hardness.snapshot().entries.every((entry) => !entry.path.startsWith(HOME + "/"))) {
    await hardness.writeFile(
      `${HOME}/README.md`,
      "# Sandbox\n\nThese files live in this browser: they are saved after each change\nand come back when the page is reopened.\nThe model and the shell on the right see the same ones.\n",
    );
  }
  const result = await hardness.exec("help");
  printToTerminal("help", result);
  await refreshSandbox(result.cwd);
  $("status").textContent = "sandbox ready";
} catch (err) {
  showFatal(err);
  if (store) $("status").textContent += ". The saved files were kept: reload to try again.";
  $("chat-send").disabled = true;
}

// Kept for the console: await hardness.exec("ls")
window.hardness = hardness;
