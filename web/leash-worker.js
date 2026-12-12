// Web Worker that owns one leash module. Started by LeashWorker, see
// leash-async.js. It must be loaded as a module worker.
//
// Messages in:  { type: "init", wasmURL, snapshot, trackChanges, remoteCommands }
//               { type: "call", id, request }
// Messages out: { type: "ready" } | { type: "failed", error }
//               { type: "result", id, response, changes? }
//               { type: "crashed", id, error }

import { Leash } from "./leash.js";
import { remoteCommands } from "./remote-commands.js";

let leash;
let trackChanges = true;
// State of the session when the page was last told about it.
let syncedGeneration = 0;
let syncedDir = null;

// changesSince returns what happened to the files since the last time the
// page was told, or undefined when nothing did.
function changesSince(response) {
  if (!trackChanges) return undefined;
  if (response.generation === syncedGeneration && response.cwd === syncedDir) return undefined;
  const answer = leash.callRaw({ op: "changes", since: syncedGeneration });
  if (!answer.ok) return undefined;
  syncedGeneration = answer.changes.generation;
  syncedDir = answer.changes.cwd;
  return answer.changes;
}

self.onmessage = async ({ data }) => {
  if (data.type === "init") {
    try {
      trackChanges = data.trackChanges;
      const commands = data.remoteCommands ? await remoteCommands(data.remoteCommands) : {};
      leash = await Leash.load(data.wasmURL, { commands });
      if (data.snapshot) {
        // The page already holds these files: they are not changes to report.
        const restored = leash.call({ op: "restore", snapshot: data.snapshot });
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
    response = leash.callRaw(data.request);
    // The changes travel with the result: once a call has resolved, the page
    // knows the files that call left behind.
    changes = changesSince(response);
  } catch (err) {
    // A trap inside the module leaves it unusable: the page starts a new worker.
    self.postMessage({ type: "crashed", id: data.id, error: err.message });
    return;
  }
  self.postMessage({ type: "result", id: data.id, response, changes });
};
