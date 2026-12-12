// Commands of the shell that run on a server.
//
//   const commands = await remoteCommands("/api/commands");
//   const hardness = await Hardness.load(wasmURL, { commands });
//
// HardnessWorker does this itself when given the remoteCommands option.
//
// The server lists its commands at GET {url}/ and runs one at POST
// {url}/{name}: package remote of this repository is such a server. It gets
// the arguments and the standard input of the command and answers with what
// the command printed. It does not see the files of the shell.
//
// The shell waits for the answer, so the request is synchronous. In a Web
// Worker that is harmless: the page keeps running. On the main thread of a
// page it freezes the page for the length of the request, and outside a
// browser there is no synchronous request at all, so the commands fail.

import { decodeBase64, encodeBase64, HardnessError } from "./hardness.js";

const DEFAULT_TIMEOUT = 30000;
const inWorker = typeof WorkerGlobalScope !== "undefined" && globalThis instanceof WorkerGlobalScope;

// remoteCommands asks the server for its commands and resolves to the
// commands option of Hardness.load. remote is a URL or { url, timeout, token }:
// the token is sent as a bearer token, to a server that asks for one. A page
// that holds a token shows it to whoever uses the page.
export async function remoteCommands(remote) {
  const { url, timeout = DEFAULT_TIMEOUT, token = null } =
    typeof remote === "string" || remote instanceof URL ? { url: remote } : remote;
  const base = String(url).replace(/\/+$/, "");
  let infos;
  try {
    const headers = { Accept: "application/json" };
    if (token) headers.Authorization = `Bearer ${token}`;
    const response = await fetch(`${base}/`, { headers });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    infos = await response.json();
  } catch (err) {
    throw new HardnessError(`could not list the remote commands of ${base}: ${err.message}`);
  }
  const commands = {};
  for (const { name, description, stdin } of infos) {
    commands[name] = { description, stdin, run: (call) => runRemote(base, timeout, token, call) };
  }
  return commands;
}

function runRemote(base, timeout, token, call) {
  if (typeof XMLHttpRequest === "undefined") {
    return { error: "remote commands need a browser" };
  }
  const xhr = new XMLHttpRequest();
  xhr.open("POST", `${base}/${encodeURIComponent(call.name)}`, false);
  xhr.setRequestHeader("Content-Type", "application/json");
  if (token) xhr.setRequestHeader("Authorization", `Bearer ${token}`);
  // Browsers only accept a timeout on a synchronous request in a worker.
  if (inWorker) xhr.timeout = timeout;
  try {
    xhr.send(JSON.stringify({ args: call.args, stdin: encodeBase64(call.stdin), cwd: call.cwd }));
  } catch (err) {
    const reason = err.name === "TimeoutError" ? `no answer after ${timeout / 1000} s` : "the server cannot be reached";
    return { error: reason };
  }
  let answer;
  try {
    answer = JSON.parse(xhr.responseText);
  } catch {
    return { error: `the server answered HTTP ${xhr.status}` };
  }
  if (xhr.status !== 200) return { error: answer.error ?? `the server answered HTTP ${xhr.status}` };
  return {
    stdout: decodeBase64(answer.stdout),
    stderr: decodeBase64(answer.stderr),
    exit_code: answer.exit_code,
    error: answer.error,
  };
}
