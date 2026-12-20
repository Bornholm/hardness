// The demo: a terminal on a hardness session, its files, a journal of what
// ran, and a control panel that sets what the terminal and the agents that
// come through WebMCP may run.
import { HardnessInterrupted, HardnessWorker, hardnessTools } from "./hardness-async.js";
import { AGENT_TOOLS, clip, formatExec, modelContext, stringArgument } from "./agent-tools.js";
import { EXAMPLES } from "./examples.js";
import { IndexedDBStore } from "./stores.js";
import { LineEditor } from "./terminal.js";
import { zipDirectory } from "./zip.js";

const HOME = "/home/user";
const POLICY_KEY = "hardness-demo:policy";
const JOURNAL_MAX = 500;
// A script may run for a minute: the first import of pandas takes a few
// seconds on a slow phone. Ctrl-C stops it sooner.
const CONFIG = { timeout_ms: 60000 };

// The WebAssembly modules of the release, served next to the page by the
// GitHub Pages workflow. Each is fetched the first time a script names it;
// those missing are left out.
const MODULES = {
  python3: { file: "python.wasm", description: "Python 3.15, with numpy and pandas" },
  python: { file: "python.wasm", description: "Python 3.15, as python3" },
  jq: { file: "jq.wasm", description: "Command-line JSON processor" },
  sqlite3: { file: "sqlite3.wasm", description: "SQLite command-line shell" },
};
// The library of Python, fetched the first time a script names python.
const PYTHON_BASE = ["python-lib-compiled.tar.gz", "python-data.tar.gz"];

const $ = (id) => document.getElementById(id);
const el = (tag, className, text) => {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
};
const touch = matchMedia("(pointer: coarse)").matches;

let hardness = null;
let editor = null;
// The names of the commands the policy covers, for the control panel, and
// of those and the builtins of the shell, for completion.
let commandNames = [];
let completionNames = [];
let selectedPath = null;

// --- Status and panels --------------------------------------------------------

function setStatus(text, kind = "") {
  $("status").textContent = text;
  $("status").dataset.kind = kind;
}

// On a narrow screen one panel shows at a time. On a wide one the terminal
// stays on the left and the tabs choose the panel on the right.
function showTab(tab) {
  const wide = matchMedia("(min-width: 900px)").matches;
  if (wide && tab === "terminal") tab = $("main").dataset.side ?? "files";
  $("main").dataset.tab = tab;
  if (tab !== "terminal") $("main").dataset.side = tab;
  for (const button of document.querySelectorAll(".side-tabs button")) {
    button.setAttribute("aria-pressed", String(button.dataset.tab === tab));
  }
  if (tab === "files") refreshFiles();
  if (tab === "journal") {
    unseenRefusals = 0;
    updateBadge();
  }
  if (tab === "terminal" && !touch) editor?.focus();
}

document.querySelector(".side-tabs").addEventListener("click", (event) => {
  const tab = event.target.closest("button")?.dataset.tab;
  if (tab) showTab(tab);
});

// --- The policy ---------------------------------------------------------------

// policy.commands[name] holds { terminal, agent }: "allow", "deny", or for
// agents "ask". A command left out is allowed.
const policy = loadPolicy();

function loadPolicy() {
  const fallback = {
    commands: {},
    blocked: { terminal: [], agent: [] },
    tools: Object.fromEntries(AGENT_TOOLS.map((t) => [t.name, true])),
    confirmScripts: false,
  };
  try {
    const saved = JSON.parse(localStorage.getItem(POLICY_KEY));
    return saved ? { ...fallback, ...saved, tools: { ...fallback.tools, ...saved.tools } } : fallback;
  } catch {
    return fallback;
  }
}

function savePolicy() {
  try {
    localStorage.setItem(POLICY_KEY, JSON.stringify(policy));
  } catch {
    // The policy still holds for this visit.
  }
}

function stateOf(name, origin) {
  return policy.commands[name]?.[origin] ?? "allow";
}

function setState(name, origin, state) {
  policy.commands[name] = { ...policy.commands[name], [origin]: state };
  savePolicy();
  renderPolicy();
}

// shellPolicy is what the shell enforces for a script of origin. The commands
// to ask about are denied unless the user agreed to them for this script, so
// that a name the page did not see in the text, built by the script, is
// refused too.
function shellPolicy(origin, approved = []) {
  const deny = Object.keys(policy.commands).filter((name) => {
    const state = stateOf(name, origin);
    return state === "deny" || (state === "ask" && !approved.includes(name));
  });
  return { deny, blocked: policy.blocked[origin] };
}

// namedIn returns the commands to ask about that the text of script names.
function namedIn(script) {
  return Object.keys(policy.commands).filter((name) => {
    if (stateOf(name, "agent") !== "ask") return false;
    const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    return new RegExp(`(^|[^\\w.-])${escaped}($|[^\\w.-])`).test(script);
  });
}

// --- Running scripts ------------------------------------------------------------

// Scripts run one after the other, each with the policy of its origin: the
// policy set and the script must not interleave with another pair.
let chain = Promise.resolve();
function serially(task) {
  const run = chain.then(task, task);
  chain = run.catch(() => {});
  return run;
}

let appliedPolicy = null;
async function applyPolicy(next) {
  const key = JSON.stringify(next);
  if (key === appliedPolicy) return;
  await hardness.setPolicy(next);
  appliedPolicy = key;
}

let pythonReady = null;
let pythonAvailable = false;

// loadPython fetches the library of Python into the base of the session, once.
function loadPython() {
  pythonReady ??= (async () => {
    setStatus("fetching Python, 23 MB…", "busy");
    editor?.notice("Fetching the Python library (23 MB), once per visit…");
    for (const file of PYTHON_BASE) await hardness.addBase("/usr/local/lib", `modules/${file}`);
    setStatus("ready");
  })().catch((err) => {
    pythonReady = null;
    setStatus(`could not fetch Python: ${err.message}`, "error");
    throw err;
  });
  return pythonReady;
}

// pythonNamed lists the names of Python that script holds, as prepare()
// finds the modules a script names: from its text, comments included.
const pythonNamed = (script) =>
  pythonAvailable ? ["python", "python3"].filter((name) => new RegExp(`(^|[^\\w.-])${name}($|[^\\w.-])`).test(script)) : [];

// run runs script for origin ("terminal" or "agent") and records it in the
// journal. It resolves to the result, or to null when the user refused it.
async function run(origin, script, { tool = origin, onOutput = null } = {}) {
  return serially(async () => {
    let approved = [];
    if (origin === "agent") {
      const asked = namedIn(script);
      if (asked.length > 0 || policy.confirmScripts) {
        if (!(await askUser(script, asked))) {
          record({ origin, tool, input: script, outcome: "refused", error: "the user refused the script" });
          return null;
        }
        approved = asked;
      }
    }
    const enforced = shellPolicy(origin, approved);
    await applyPolicy(enforced);
    try {
      // Python is fetched for a script that may run it: not one refused,
      // nor one whose origin may not run it. A failed fetch is journaled.
      if (pythonNamed(script).some((name) => !enforced.deny.includes(name))) await loadPython();
      setStatus(origin === "agent" ? "an agent is running a script…" : "running…", "busy");
      const result = await hardness.exec(script, { onOutput });
      record({ origin, tool, input: script, result, policy: enforced });
      // The terminal and the agents share the working directory.
      editor.setCwd(shortPath(result.cwd));
      if (!pythonReady && pythonAvailable && result.commands.some((c) => /^python3?$/.test(c.args[0]))) {
        // Python ran from a file, without its library: fetch it for the next run.
        loadPython().catch(() => {});
      }
      return result;
    } catch (err) {
      record({ origin, tool, input: script, outcome: err instanceof HardnessInterrupted ? "interrupted" : "error", error: err.message, policy: enforced });
      throw err;
    } finally {
      setStatus("ready");
      refreshFilesSoon();
    }
  });
}

// askUser shows the script an agent wants to run and resolves to true when
// the user lets it run.
function askUser(script, names) {
  const dialog = $("ask");
  $("ask-reason").textContent =
    names.length > 0 ? `It names ${names.join(", ")}, which you asked to approve.` : "You asked to approve every script of an agent.";
  $("ask-script").textContent = script;
  dialog.returnValue = "";
  dialog.showModal();
  return new Promise((resolve) => dialog.addEventListener("close", () => resolve(dialog.returnValue === "allow"), { once: true }));
}

// --- The terminal ---------------------------------------------------------------

async function runFromTerminal(line) {
  try {
    const result = await run("terminal", line, { onOutput: (text, stream) => editor.write(text, stream) });
    if (result.timed_out) editor.notice(`timed out after ${CONFIG.timeout_ms / 1000} s`);
  } catch (err) {
    if (err instanceof HardnessInterrupted) editor.notice("interrupted: the files are back as the last command left them");
    else editor.write(`${err.message}\n`, "stderr");
  }
}

const shortPath = (path) => (path === HOME ? "~" : path.startsWith(HOME + "/") ? "~" + path.slice(HOME.length) : path);

async function interrupt() {
  try {
    await hardness.interrupt();
  } catch (err) {
    editor.write(`${err.message}\n`, "stderr");
  }
}

// complete completes the word before cursor: a command name first, a path
// after. It resolves to null or to { line, cursor, candidates }.
async function complete(line, cursor) {
  const before = line.slice(0, cursor);
  const word = before.match(/[^\s|;&<>()]*$/)[0];
  const start = cursor - word.length;
  const isCommand = /(^|[|;&(]|&&|\|\|)\s*$/.test(before.slice(0, start)) && !word.includes("/");
  let names;
  if (isCommand) {
    names = completionNames.filter((name) => name.startsWith(word)).map((name) => ({ name, dir: false }));
  } else {
    const slash = word.lastIndexOf("/");
    const prefix = word.slice(0, slash + 1);
    const base = word.slice(slash + 1);
    const dir = prefix === "" ? "." : prefix.replace(/^~(?=\/)/, HOME);
    const entries = await hardness.listDir(dir).catch(() => []);
    names = entries
      .filter((e) => e.name.startsWith(base) && (base.startsWith(".") || !e.name.startsWith(".")))
      .map((e) => ({ name: prefix + e.name, dir: e.is_dir }));
  }
  if (names.length === 0) return null;
  let text;
  if (names.length === 1) {
    text = names[0].name + (names[0].dir ? "/" : " ");
  } else {
    text = names.map((n) => n.name).reduce((a, b) => {
      let i = 0;
      while (i < a.length && a[i] === b[i]) i++;
      return a.slice(0, i);
    });
  }
  const candidates = names.length > 1 ? names.map((n) => n.name.slice(n.name.lastIndexOf("/") + 1) + (n.dir ? "/" : "")) : [];
  return { line: line.slice(0, start) + text + line.slice(cursor), cursor: start + text.length, candidates };
}

function setUpTouchInput() {
  const form = $("touch-input");
  const input = $("touch-line");
  form.hidden = false;
  form.addEventListener("submit", (event) => {
    event.preventDefault();
    if (editor.running) return;
    editor.submit(input.value);
    input.value = "";
  });
  form.querySelector(".keys").addEventListener("click", async (event) => {
    const button = event.target.closest("button");
    if (!button) return;
    // Keep the keyboard open.
    input.focus();
    if (button.dataset.insert) {
      const at = input.selectionStart ?? input.value.length;
      input.setRangeText(button.dataset.insert, at, input.selectionEnd ?? at, "end");
      return;
    }
    switch (button.dataset.key) {
      case "tab":
        input.value = await editor.completeLine(input.value);
        break;
      case "up":
      case "down":
        input.value = editor.historyStep(button.dataset.key === "up" ? -1 : 1, input.value);
        break;
      case "ctrl-c":
        input.value = "";
        editor.ctrlC();
        break;
    }
  });
  // A button would take the focus, and the keyboard would close and open again.
  form.querySelector(".keys").addEventListener("pointerdown", (event) => event.preventDefault());
}

// --- The journal ------------------------------------------------------------------

const journal = [];
let nextEntry = 1;
let unseenRefusals = 0;

// refusedCommands lists the commands of a result the policy refused.
const refusedCommands = (result) => (result?.commands ?? []).filter((c) => c.blocked && c.exit_code === 126);
// A blocked text refuses the script before any command runs.
const refusedText = (result) => result?.exit_code === 126 && /blocked by policy/.test(result.stderr) && result.commands.length === 0;

function record({ origin, tool, input, result = null, outcome = null, error = null, policy: enforced = null }) {
  const entry = {
    id: nextEntry++,
    at: new Date().toISOString(),
    origin,
    tool,
    input,
    outcome: outcome ?? (result.exit_code === 0 ? "ok" : "failed"),
    exit_code: result?.exit_code ?? null,
    duration_ms: result?.duration_ms ?? null,
    timed_out: result?.timed_out ?? false,
    commands: result?.commands ?? [],
    stderr: result?.stderr?.slice(0, 2000) ?? "",
    error,
    policy: enforced,
  };
  entry.refused = outcome === "refused" || refusedCommands(result).length > 0 || refusedText(result);
  journal.push(entry);
  journal.splice(0, journal.length - JOURNAL_MAX);
  if (entry.refused && $("main").dataset.tab !== "journal") unseenRefusals++;
  updateBadge();
  renderJournal();
}

function updateBadge() {
  $("journal-badge").hidden = unseenRefusals === 0;
  $("journal-badge").textContent = String(unseenRefusals);
}

function renderJournal() {
  const origin = $("journal-origin").value;
  const refusedOnly = $("journal-refused").checked;
  const shown = journal.filter((e) => (!origin || e.origin === origin) && (!refusedOnly || e.refused)).reverse();
  $("journal-empty").hidden = shown.length > 0;
  $("journal").replaceChildren(...shown.map(renderEntry));
}

function renderEntry(entry) {
  const item = el("li", `entry ${entry.origin}${entry.refused ? " refused" : ""} ${entry.outcome}`);
  const details = el("details");
  const summary = el("summary");
  const time = el("time", "", new Date(entry.at).toLocaleTimeString());
  time.dateTime = entry.at;
  const who = el("span", "who", entry.origin === "agent" ? `agent · ${entry.tool}` : "terminal");
  const input = el("code", "input", entry.input.split("\n")[0]);
  const outcome = el("span", "outcome", outcomeText(entry));
  summary.append(time, who, input, outcome);
  details.append(summary);
  if (entry.input.includes("\n")) details.append(el("pre", "script", entry.input));
  if (entry.error) details.append(el("p", "error", entry.error));
  if (entry.commands.length > 0) {
    const list = el("ul", "commands");
    for (const command of entry.commands) {
      const row = el("li", command.blocked ? "blocked" : "");
      row.append(el("code", "", command.args.join(" ")));
      const name = command.args[0];
      if (command.blocked && command.exit_code === 126) {
        row.append(el("span", "tag", "refused"));
        const allow = el("button", "", `allow for ${entry.origin === "agent" ? "agents" : "the terminal"}`);
        allow.type = "button";
        allow.addEventListener("click", () => {
          setState(policyName(name), entry.origin, "allow");
          allow.disabled = true;
          allow.textContent = "allowed";
        });
        row.append(allow);
      } else if (command.blocked) {
        row.append(el("span", "tag", "unknown"));
      } else {
        row.append(el("span", "meta", `exit ${command.exit_code} · ${command.duration_ms} ms`));
      }
      list.append(row);
    }
    details.append(list);
  }
  if (entry.stderr && entry.outcome !== "ok") details.append(el("pre", "stderr", entry.stderr));
  if (entry.policy && (entry.policy.deny.length > 0 || entry.policy.blocked.length > 0)) {
    const parts = [];
    if (entry.policy.deny.length > 0) parts.push(`denied: ${entry.policy.deny.join(", ")}`);
    if (entry.policy.blocked.length > 0) parts.push(`blocked texts: ${entry.policy.blocked.map((t) => JSON.stringify(t)).join(", ")}`);
    details.append(el("p", "meta", `Policy in force · ${parts.join(" · ")}`));
  }
  item.append(details);
  return item;
}

// policyName is the name the policy knows a command by: a module file run by
// its path is "wasm", a script file "sh".
const policyName = (name) => (name.includes("/") ? (name.endsWith(".wasm") ? "wasm" : "sh") : name);

function outcomeText(entry) {
  switch (entry.outcome) {
    case "refused":
      return "refused by you";
    case "interrupted":
      return "interrupted";
    case "error":
      return "error";
  }
  if (entry.exit_code === null) return entry.outcome;
  const parts = [`exit ${entry.exit_code}`];
  if (entry.timed_out) parts.push("timed out");
  if (entry.duration_ms !== null) parts.push(`${entry.duration_ms} ms`);
  return parts.join(" · ");
}

$("journal-origin").addEventListener("change", renderJournal);
$("journal-refused").addEventListener("change", renderJournal);
$("journal-clear").addEventListener("click", () => {
  journal.length = 0;
  unseenRefusals = 0;
  updateBadge();
  renderJournal();
});
$("journal-export").addEventListener("click", () => {
  const blob = new Blob([JSON.stringify(journal, null, 2)], { type: "application/json" });
  download(blob, `hardness-journal-${new Date().toISOString().slice(0, 19).replaceAll(":", "-")}.json`);
});

// --- The control panel --------------------------------------------------------------

const STATES = { terminal: ["allow", "deny"], agent: ["allow", "ask", "deny"] };

function renderPolicy() {
  const filter = $("policy-filter").value.trim();
  const names = [...new Set([...commandNames, "sh", "wasm"])].filter((n) => n.includes(filter)).sort();
  $("policy-rows").replaceChildren(
    ...names.map((name) => {
      const row = el("tr");
      const label = el("th", "", name);
      label.scope = "row";
      if (name === "wasm") label.title = "A WebAssembly module file run by its path";
      if (name === "sh") label.title = "sh, and the script files run by their path. bash has its own row.";
      row.append(label);
      for (const origin of ["terminal", "agent"]) {
        const cell = el("td");
        const group = el("div", "states");
        group.setAttribute("role", "radiogroup");
        group.setAttribute("aria-label", `${name} for ${origin === "agent" ? "agents" : "the terminal"}`);
        for (const state of STATES[origin]) {
          const button = el("button", `state ${state}`, state);
          button.type = "button";
          button.setAttribute("role", "radio");
          button.setAttribute("aria-checked", String(stateOf(name, origin) === state));
          button.addEventListener("click", () => setState(name, origin, state));
          group.append(button);
        }
        cell.append(group);
        row.append(cell);
      }
      return row;
    }),
  );
}

$("policy-filter").addEventListener("input", renderPolicy);
$("policy-reset").addEventListener("click", () => {
  policy.commands = {};
  savePolicy();
  renderPolicy();
});

for (const origin of ["terminal", "agent"]) {
  const area = $(`blocked-${origin}`);
  area.value = policy.blocked[origin].join("\n");
  area.addEventListener("change", () => {
    policy.blocked[origin] = area.value.split("\n").filter((line) => line.trim() !== "");
    savePolicy();
  });
}

$("confirm-scripts").checked = policy.confirmScripts;
$("confirm-scripts").addEventListener("change", (event) => {
  policy.confirmScripts = event.target.checked;
  savePolicy();
});

// --- Agents, through WebMCP ---------------------------------------------------------

// callTool runs a tool call of an agent and returns what the agent reads.
async function callTool(name, args) {
  const tool = name;
  try {
    if (!policy.tools[name]) throw new Error(`the user turned ${name} off`);
    switch (name) {
      case "shell_exec": {
        const result = await run("agent", stringArgument(args, "script"), { tool });
        if (result === null) return { text: "The user refused to run this script.", isError: true };
        return { text: formatExec(result), isError: result.exit_code !== 0 };
      }
      case "read_file": {
        const path = stringArgument(args, "path");
        const content = await fileCall(tool, path, () => hardness.readFile(path));
        return { text: clip(content), isError: false };
      }
      case "write_file": {
        const path = stringArgument(args, "path");
        const content = stringArgument(args, "content");
        const entry = await fileCall(tool, path, () => hardness.writeFile(path, content));
        refreshFilesSoon();
        return { text: `wrote ${entry.size} bytes to ${entry.path}`, isError: false };
      }
      case "list_dir": {
        const path = stringArgument(args, "path");
        const entries = await fileCall(tool, path, () => hardness.listDir(path));
        const lines = entries.map((e) => (e.is_dir ? `${e.name}/` : `${e.name}\t${e.size} bytes`));
        return { text: lines.join("\n") || "(empty directory)", isError: false };
      }
      default:
        throw new Error(`unknown tool ${name}`);
    }
  } catch (err) {
    return { text: `error: ${err.message}`, isError: true };
  }
}

// fileCall runs a file call of an agent, after the scripts before it, and
// records it.
function fileCall(tool, path, call) {
  return serially(async () => {
    try {
      const value = await call();
      record({ origin: "agent", tool, input: path, outcome: "ok" });
      return value;
    } catch (err) {
      record({ origin: "agent", tool, input: path, outcome: "error", error: err.message });
      throw err;
    }
  });
}

// registrations holds an AbortController for each tool registered with the
// browser: aborting it takes the tool back.
const registrations = new Map();

async function syncTools() {
  const context = modelContext();
  if (!context) return renderWebMCPStatus();
  for (const tool of AGENT_TOOLS) {
    const wanted = policy.tools[tool.name];
    if (wanted && !registrations.has(tool.name)) {
      const controller = new AbortController();
      registrations.set(tool.name, controller);
      try {
        await context.registerTool(
          {
            ...tool,
            async execute(args) {
              const { text, isError } = await callTool(tool.name, args);
              return { content: [{ type: "text", text }], isError };
            },
          },
          { signal: controller.signal },
        );
      } catch (err) {
        registrations.delete(tool.name);
        console.warn(`could not register ${tool.name}`, err);
      }
    } else if (!wanted && registrations.has(tool.name)) {
      registrations.get(tool.name).abort();
      registrations.delete(tool.name);
    }
  }
  renderWebMCPStatus();
}

function renderWebMCPStatus() {
  const status = $("webmcp-status");
  if (!modelContext()) {
    status.replaceChildren(
      "This browser does not offer WebMCP, so no agent can reach the shell yet. Chrome has it in an origin trial from version 149, and behind ",
      el("code", "", "chrome://flags/#enable-webmcp-testing"),
      ". Meanwhile, call a tool below as an agent would.",
    );
    return;
  }
  const count = registrations.size;
  status.textContent = `WebMCP is on: ${count} tool${count === 1 ? "" : "s"} offered to the agents of this browser. Each call shows in the journal.`;
}

function renderTools() {
  const fieldset = $("agent-tools");
  fieldset.querySelectorAll("label").forEach((label) => label.remove());
  for (const tool of AGENT_TOOLS) {
    const label = el("label", "check");
    const box = el("input");
    box.type = "checkbox";
    box.checked = policy.tools[tool.name];
    box.addEventListener("change", () => {
      policy.tools[tool.name] = box.checked;
      savePolicy();
      syncTools();
    });
    label.append(box, " ", el("code", "", tool.name), ` ${tool.title.toLowerCase()}`);
    fieldset.append(label);
  }
  if (!fieldset.querySelector(".note")) {
    fieldset.append(el("p", "note", "The file tools go around the command policy: turn them off to keep agents to the shell."));
  }
  const select = $("try-tool");
  select.replaceChildren(...AGENT_TOOLS.map((t) => el("option", "", t.name)));
  select.addEventListener("change", fillTryArgs);
  fillTryArgs();
}

const TRY_ARGS = {
  shell_exec: { script: "ls -la; rm -f notes.txt" },
  read_file: { path: "notes.txt" },
  write_file: { path: "notes.txt", content: "written by an agent\n" },
  list_dir: { path: "." },
};

function fillTryArgs() {
  $("try-args").value = JSON.stringify(TRY_ARGS[$("try-tool").value], null, 2);
}

$("try-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const out = $("try-result");
  let args;
  try {
    args = JSON.parse($("try-args").value);
  } catch {
    out.textContent = "The arguments are not valid JSON.";
    return;
  }
  out.textContent = "…";
  const { text, isError } = await callTool($("try-tool").value, args);
  out.textContent = text;
  out.dataset.error = String(isError);
});

// --- Files ------------------------------------------------------------------------

let refreshToken = 0;
let refreshTimer = null;

function refreshFilesSoon() {
  clearTimeout(refreshTimer);
  refreshTimer = setTimeout(refreshFiles, 100);
}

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
        refreshFiles();
      });
      item.append(button);
    }
    list.append(item);
  }
  return list;
}

async function refreshFiles() {
  // The files panel is hidden on a phone until its tab is chosen.
  if (!hardness || $("tree").offsetParent === null) return;
  const token = ++refreshToken;
  try {
    const tree = await buildTree(HOME);
    const content = selectedPath === null ? null : await hardness.readFile(selectedPath).catch((err) => `(${err.message})`);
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
    setStatus(`could not download ${path}: ${err.message}`, "error");
  }
}

$("download-all").addEventListener("click", () => downloadDirectory(HOME));
$("download-file").addEventListener("click", async () => {
  if (selectedPath === null) return;
  try {
    download(new Blob([await hardness.readBytes(selectedPath)]), selectedPath.split("/").pop());
  } catch (err) {
    setStatus(`could not download ${selectedPath}: ${err.message}`, "error");
  }
});

// --- Start --------------------------------------------------------------------------

const store = new IndexedDBStore("hardness-shell");

// The examples go into ~/examples on the first visit, and after a reset.
const EXAMPLES_KEY = "hardness-demo:examples";

$("reset").addEventListener("click", async () => {
  if (!confirm("Delete every file of the sandbox?")) return;
  hardness?.terminate();
  await store.clear();
  try {
    localStorage.removeItem(EXAMPLES_KEY);
  } catch {
    // Without the mark, the examples come back all the same: the home is empty.
  }
  location.reload();
});

// addExamples copies the files of examples/ into ~/examples, unless they
// were added before or the user has a directory of that name. They are
// written beside it, then moved in place, so that a copy cut short leaves
// no half of ~/examples behind: the next visit starts it again.
async function addExamples() {
  try {
    if (localStorage.getItem(EXAMPLES_KEY)) return;
  } catch {
    // Storage refused: the test below keeps the examples from coming twice.
  }
  const dir = `${HOME}/examples`;
  const partial = `${HOME}/.hardness-demo-examples-partial`;
  try {
    if ((await hardness.exec(`test -e ${dir}`)).exit_code !== 0) {
      const files = await Promise.all(
        EXAMPLES.map(async (name) => {
          const response = await fetch(`examples/${name}`);
          if (!response.ok) throw new Error(`examples/${name}: ${response.status}`);
          return [name, await response.text()];
        }),
      );
      await hardness.exec(`rm -rf ${partial} && mkdir ${partial}`);
      for (const [name, text] of files) await hardness.writeFile(`${partial}/${name}`, text);
      const { exit_code, stderr } = await hardness.exec(`chmod +x ${partial}/*.sh && mv ${partial} ${dir}`);
      if (exit_code !== 0) throw new Error(stderr.trim());
    }
  } catch (err) {
    setStatus(`examples not added: ${err.message}`, "warning");
    return;
  }
  try {
    localStorage.setItem(EXAMPLES_KEY, "added");
  } catch {
    // The examples are there: the test above finds them next time.
  }
}

// availableModules keeps the modules the server has.
async function availableModules() {
  const files = [...new Set([...Object.values(MODULES).map((m) => m.file), ...PYTHON_BASE])];
  const present = new Set();
  await Promise.all(
    files.map(async (file) => {
      const response = await fetch(`modules/${file}`, { method: "HEAD" }).catch(() => null);
      if (response?.ok) present.add(file);
    }),
  );
  pythonAvailable = present.has("python.wasm") && PYTHON_BASE.every((file) => present.has(file));
  return Object.fromEntries(
    Object.entries(MODULES)
      .filter(([name, { file }]) => present.has(file) && (!name.startsWith("python") || pythonAvailable))
      .map(([name, { file, description }]) => [name, { description, source: `modules/${file}`, lazy: true }]),
  );
}

// listCommands reads help: the commands, then the builtins of the shell,
// which the policy does not cover.
async function listCommands() {
  // With no policy yet, help lists every command.
  const { stdout } = await hardness.exec("help");
  const commands = [];
  const builtins = [];
  for (const line of stdout.split("\n")) {
    const words = (prefix) => line.slice(prefix.length).trim().split(/\s+/);
    if (line.startsWith("Commands:")) commands.push(...words("Commands:"));
    if (line.startsWith("Shell builtins:")) builtins.push(...words("Shell builtins:"));
    const more = line.match(/^ {2}([\w.+-]+):/);
    if (more) commands.push(more[1]);
  }
  return { commands: [...new Set(commands)].sort(), builtins };
}

function welcome() {
  const lines = [
    "\x1b[1mhardness\x1b[0m: a POSIX shell written in Go, compiled to WebAssembly, running in this tab.",
    "Its files live in this browser. The Control panel decides what the terminal and the agents may run.",
    "",
    "Try:  cd examples; cat README.md   scripts on CSV and JSON files, ready to run",
    "      help",
    "      seq 1 10 | awk '{ s += $1 } END { print s }'",
    "      echo '{\"a\": [1, 2]}' > d.json && jq '.a | add' d.json",
  ];
  if (pythonAvailable) lines.push("      python3 -c 'import pandas as pd; print(pd.Series([1, 2, 3]).mean())'");
  lines.push("", "Ctrl-C stops a script. Tab completes. Up and down walk the history.", "");
  editor.write(lines.join("\n"));
}

async function start() {
  editor = new LineEditor($("terminal"), { run: runFromTerminal, interrupt, complete, touch });
  if (touch) setUpTouchInput();
  showTab("terminal");
  try {
    const modules = { ...(await availableModules()), ...hardnessTools() };
    hardness = await HardnessWorker.start({
      store,
      modules,
      config: CONFIG,
      onChanges: refreshFilesSoon,
      onStoreError: (err) => setStatus(`files not saved: ${err.message || err.name}`, "warning"),
    });
    // Before any policy, and out of the journal: this is the page setting
    // up its own files, with fixed commands, not a script of the user.
    await addExamples();
    const { commands, builtins } = await listCommands();
    commandNames = commands;
    completionNames = [...new Set([...commands, ...builtins])].sort();
    const { cwd } = await hardness.exec("pwd");
    editor.cwd = shortPath(cwd);
  } catch (err) {
    console.error(err);
    setStatus(`the shell could not start: ${err.message}`, "error");
    editor.write(`The shell could not start: ${err.message}\n`, "stderr");
    return;
  }
  renderPolicy();
  renderTools();
  await syncTools();
  renderJournal();
  // The panel shown beside the terminal was drawn before the files came back.
  refreshFiles();
  setStatus("ready");
  welcome();
  editor.prompt();
  if (!touch) editor.focus();
}

start();
