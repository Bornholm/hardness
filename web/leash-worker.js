// Web Worker that owns one leash module. Started by LeashWorker, see
// leash-async.js. It must be loaded as a module worker.
//
// Messages in:  { type: "init", wasmURL, snapshot, snapshots }
//               { type: "call", id, request }
// Messages out: { type: "ready" } | { type: "failed", error }
//               { type: "result", id, response, snapshot? }
//               { type: "crashed", id, error }

import { Leash } from "./leash.js";

let leash;
let takeSnapshots = true;
// Generation of the filesystem when the last snapshot was posted.
let snapshotGeneration = null;

// snapshotIfChanged returns a new snapshot when the filesystem changed since
// the last one, undefined otherwise.
function snapshotIfChanged(generation) {
  if (!takeSnapshots || generation === snapshotGeneration) return undefined;
  const response = leash.callRaw({ op: "snapshot" });
  if (!response.ok) return undefined;
  snapshotGeneration = response.generation;
  return response.snapshot;
}

self.onmessage = async ({ data }) => {
  if (data.type === "init") {
    try {
      takeSnapshots = data.snapshots;
      leash = await Leash.load(data.wasmURL);
      if (data.snapshot) {
        // The page already holds this snapshot: no need to post it back.
        snapshotGeneration = leash.call({ op: "restore", snapshot: data.snapshot }).generation;
      }
      self.postMessage({ type: "ready" });
    } catch (err) {
      self.postMessage({ type: "failed", error: err.message });
    }
    return;
  }

  let response;
  try {
    response = leash.callRaw(data.request);
  } catch (err) {
    // A trap inside the module leaves it unusable: the page starts a new worker.
    self.postMessage({ type: "crashed", id: data.id, error: err.message });
    return;
  }
  // The snapshot travels with the result: once a call has resolved, the page
  // holds the files that call left behind.
  self.postMessage({ type: "result", id: data.id, response, snapshot: snapshotIfChanged(response.generation) });
};
