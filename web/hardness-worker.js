// Web Worker that owns one hardness module. Started by HardnessWorker, see
// hardness-async.js. It must be loaded as a module worker.
//
// Messages in:  { type: "init", wasmURL, snapshot, trackChanges, reportChanges, opfs, remoteCommands, modules, base, config }
//               { type: "call", id, request }
// Messages out: { type: "ready" } | { type: "failed", error, busy }
//               { type: "result", id, response, changes?, storeError? }
//               { type: "crashed", id, error }

import { Hardness, HardnessError } from "./hardness.js";
import { OPFSBusyError, openOPFS } from "./opfs.js";
import { remoteCommands } from "./remote-commands.js";

let hardness;
let trackChanges = true;
// Whether the page wants the changes: it keeps a copy, or follows them.
let reportChanges = true;
// The files in OPFS, when the page asked for them, and whether they missed a
// set of changes, which the next call then makes up for with a whole copy.
let opfs = null;
let opfsStale = false;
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
    // OPFS missed these changes: saveChanges writes all the files, which
    // are the state of this response, so the next changes start from it.
    opfsStale = Boolean(opfs);
    if (opfs) {
      syncedGeneration = response.generation;
      syncedDir = response.cwd;
    }
    return undefined;
  }
  syncedGeneration = changes.generation;
  syncedDir = changes.cwd;
  return changes;
}

// saveChanges writes the changes of a call to OPFS before the call is
// answered: a worker started again finds the files of the last completed call.
async function saveChanges(changes) {
  if (!opfs || (!changes && !opfsStale)) return undefined;
  try {
    if (opfsStale) {
      await opfs.replace(hardness.snapshot());
      opfsStale = false;
    } else {
      await opfs.apply(changes);
    }
    return undefined;
  } catch (err) {
    if (hardness.crashed) throw err;
    opfsStale = true;
    return String(err?.message ?? err);
  }
}

async function init(data) {
  try {
    trackChanges = data.trackChanges || Boolean(data.opfs);
    reportChanges = data.reportChanges ?? data.trackChanges;
    const commands = data.remoteCommands ? await remoteCommands(data.remoteCommands) : {};
    if (data.opfs) opfs = await openOPFS(data.opfs);
    hardness = await Hardness.load(data.wasmURL, { commands, modules: data.modules ?? {}, base: data.base ?? [], config: data.config });
    // The files of OPFS come first: the page holds none of them.
    const snapshot = opfs ? await opfs.load() : data.snapshot;
    if (snapshot) {
      // These files are saved already: they are not changes to report.
      const restored = hardness.restore(snapshot);
      syncedGeneration = restored.generation;
      syncedDir = restored.cwd;
    }
    self.postMessage({ type: "ready" });
  } catch (err) {
    opfs?.close();
    opfs = null;
    self.postMessage({ type: "failed", error: err.message, busy: err instanceof OPFSBusyError });
  }
}

async function handleCall(data) {
  let response, changes, storeError;
  try {
    response = hardness.callRaw(data.request);
    // The changes travel with the result: once a call has resolved, the page
    // knows the files that call left behind.
    changes = changesSince(response);
    storeError = await saveChanges(changes);
  } catch (err) {
    // A trap inside the module leaves it unusable: the page starts a new worker.
    const error = err instanceof HardnessError ? err.message : `the hardness module crashed: ${err.message}`;
    self.postMessage({ type: "crashed", id: data.id, error });
    return;
  }
  self.postMessage({ type: "result", id: data.id, response, changes: reportChanges ? changes : undefined, storeError });
}

// Messages are handled one after the other: the changes of a call reach OPFS
// before the next call runs.
let queue = Promise.resolve();
self.onmessage = ({ data }) => {
  queue = queue
    .then(() => (data.type === "init" ? init(data) : handleCall(data)))
    .catch((err) => {
      // The queue goes on: the page restarts a worker that crashed.
      self.postMessage({ type: "crashed", id: data.id, error: `the hardness worker failed: ${err?.message ?? err}` });
    });
};
