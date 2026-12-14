// Web Worker that owns one hardness module. Started by HardnessWorker, see
// hardness-async.js. It must be loaded as a module worker.
//
// Messages in:  { type: "init", wasmURL, snapshot, trackChanges, remoteCommands, modules, config }
//               { type: "call", id, request }
// Messages out: { type: "ready" } | { type: "failed", error }
//               { type: "result", id, response, changes? }
//               { type: "crashed", id, error }

import { Hardness, HardnessError } from "./hardness.js";
import { remoteCommands } from "./remote-commands.js";

let hardness;
let trackChanges = true;
// State of the session when the page was last told about it.
let syncedGeneration = 0;
let syncedDir = null;

// changesSince returns what happened to the files since the last time the
// page was told, or undefined when nothing did.
function changesSince(response) {
  if (!trackChanges) return undefined;
  if (response.generation === syncedGeneration && response.cwd === syncedDir) return undefined;
  let changes;
  try {
    changes = hardness.changes(syncedGeneration);
  } catch (err) {
    if (hardness.crashed) throw err;
    return undefined;
  }
  syncedGeneration = changes.generation;
  syncedDir = changes.cwd;
  return changes;
}

self.onmessage = async ({ data }) => {
  if (data.type === "init") {
    try {
      trackChanges = data.trackChanges;
      const commands = data.remoteCommands ? await remoteCommands(data.remoteCommands) : {};
      hardness = await Hardness.load(data.wasmURL, { commands, modules: data.modules ?? {}, config: data.config });
      if (data.snapshot) {
        // The page already holds these files: they are not changes to report.
        const restored = hardness.restore(data.snapshot);
        syncedGeneration = restored.generation;
        syncedDir = restored.cwd;
      }
      self.postMessage({ type: "ready" });
    } catch (err) {
      self.postMessage({ type: "failed", error: err.message });
    }
    return;
  }

  let response, changes;
  try {
    response = hardness.callRaw(data.request);
    // The changes travel with the result: once a call has resolved, the page
    // knows the files that call left behind.
    changes = changesSince(response);
  } catch (err) {
    // A trap inside the module leaves it unusable: the page starts a new worker.
    const error = err instanceof HardnessError ? err.message : `the hardness module crashed: ${err.message}`;
    self.postMessage({ type: "crashed", id: data.id, error });
    return;
  }
  self.postMessage({ type: "result", id: data.id, response, changes });
};
