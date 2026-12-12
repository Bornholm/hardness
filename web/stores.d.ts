// Types of stores.js.

import type { ChangeSet, Snapshot } from "./hardness.js";

/** What a store receives: a ChangeSet, its generation being optional. */
export type Changes = Omit<ChangeSet, "generation"> & { generation?: number };

/** Where a HardnessWorker persists its files. */
export interface Store {
  /** Resolves to the saved files, or to null when nothing is saved. */
  load(): Promise<Snapshot | null>;
  apply(changes: Changes): Promise<void>;
  clear(): Promise<void>;
}

/** Describes a whole snapshot as changes, to copy it into an empty store. */
export declare function snapshotToChanges(snapshot: Snapshot): Changes;

/** Keeps the files in the page: for tests, and as a model for other stores. */
export declare class MemoryStore implements Store {
  load(): Promise<Snapshot | null>;
  apply(changes: Changes): Promise<void>;
  clear(): Promise<void>;
}

/** One localStorage key per file. About 5 MB per site. */
export declare class LocalStorageStore implements Store {
  constructor(prefix?: string, storage?: Storage);
  load(): Promise<Snapshot | null>;
  apply(changes: Changes): Promise<void>;
  clear(): Promise<void>;
}

/** One IndexedDB record per file, a set of changes per transaction. */
export declare class IndexedDBStore implements Store {
  constructor(name?: string);
  load(): Promise<Snapshot | null>;
  apply(changes: Changes): Promise<void>;
  clear(): Promise<void>;
}
