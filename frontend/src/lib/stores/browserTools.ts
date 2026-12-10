// The browser tools an agent drives, and which machines have them.
//
// The MCP server's name is stated in `internal/browser/types.go` as
// `ServerName`, and repeated here because a tool row's `meta.mcp.server` is
// the only thing that identifies one. If it changes there, it changes here.
//
// The capability is separate from the name and answers a different question.
// A machine that cannot run a headless browser advertises no `browser` in
// its hello, and every surface that offers to send work there says so first,
// rather than letting a turn discover it by failing.

import { SvelteMap } from 'svelte/reactivity';
import { BROWSER_TOOLS_SERVER } from '../generated/toolConstants';
import { getTransportHelloFor } from './transportStatus.svelte';
import type { BackendKey } from '../transport/backendKey';
import { createStore } from '../utils/store.svelte';

const store = createStore();
// A headless computer that found its browser on Refresh installed tools,
// after this connection's hello said it had none, by the server launch the
// refresh answered for. A restart sends a new hello and clears the claim.
const foundAfterHello = store.collection(new SvelteMap<BackendKey, string>());

/** `internal/browser/types.go#ServerName`, generated. */
export { BROWSER_TOOLS_SERVER };

/** The hello capability a machine with browser tools advertises. */
export const BROWSER_CAPABILITY = 'browser';

/**
 * Whether that machine can drive a browser.
 *
 * A machine that has not sent a hello yet answers false, in common with
 * every other capability read: a feature degrades rather than being
 * attempted against a backend that may not serve it.
 */
export function backendHasBrowser(key: BackendKey): boolean {
  const hello = getTransportHelloFor(key);
  if (!hello) return false;
  return hello.capabilities.includes(BROWSER_CAPABILITY)
    || (!!hello.launchId && foundAfterHello.get(key) === hello.launchId);
}

/** Records that `key`'s current launch found its browser after its hello. */
export function noteBrowserFound(key: BackendKey): void {
  const launchId = getTransportHelloFor(key)?.launchId;
  if (launchId) foundAfterHello.set(key, launchId);
}
