// Types of remote-commands.js.

import type { HostCommands } from "./hardness.js";

/** A server of commands: its URL, or the URL and a timeout in milliseconds for one call. */
export type Remote = string | URL | { url: string | URL; timeout?: number };

/** Asks the server for its commands and resolves to the commands option of Hardness.load. */
export declare function remoteCommands(remote: Remote): Promise<HostCommands>;
