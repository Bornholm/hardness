// Types of opfs.js.

import type { ChangeSet, Snapshot } from "./hardness.js";

/**
 * Thrown by HardnessWorker.start and deleteOPFSFiles when another worker, in
 * another tab maybe, holds the files.
 */
export declare class OPFSBusyError extends Error {}

/** The files of one name in the origin private file system. Worker only. */
export declare class OPFSFiles {
  load(): Promise<Snapshot | null>;
  apply(changes: ChangeSet, options?: { reset?: boolean }): Promise<void>;
  replace(snapshot: Snapshot): Promise<void>;
  close(): void;
}

/** Throws when name cannot name the files of a worker. */
export declare function checkOPFSName(name: string): void;

/** Takes the files of name for this worker. Worker only. */
export declare function openOPFS(name: string): Promise<OPFSFiles>;

/** Deletes the files of name. Rejects with OPFSBusyError while a worker holds them. */
export declare function deleteOPFSFiles(name: string): Promise<void>;
