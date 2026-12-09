// Which backend the `selected` route sends a call to.
//
// Most RPCs resolve their backend from an entity they already name — a
// thread id, a project id, a workflow item (transport/entityIndex.ts). The
// `selected` methods name none: a creation has no id yet, and several
// take a WORKSPACE PATH (UpdateThreadBranch, GetWorkspaceActivity,
// GetLocalImage, StartTerminal), which is not an entity at all because
// the same path names a different checkout on every machine.
//
// So the answer is the machine the person is LOOKING AT, in this order:
//
//  1. The focused thread pane's thread, or its project's owner for an
//     unmaterialized draft. A path-argument call issued while
//     a thread is on screen is about THAT thread's checkout — routing it
//     anywhere else would ask one machine about another's directory, and
//     the answer would be plausible rather than empty. This is why the
//     rule is the focused pane's thread and not merely a picker value: the
//     picker is about where the NEXT thing is created, and a running
//     thread's calls must not follow it.
//  2. Otherwise the draft's chosen backend — a placeholder pane staging a
//     thread on another machine, else the app-wide choice.
//  3. Otherwise this frontend's remembered choice, initially home or the first
//     saved computer on a frontend without a local execution host. It never
//     stays on a computer this frontend no longer has.
//
// The writers are the composer's workspace strip pickers:
// `MachinePicker.svelte` (which machine) and `ProjectPicker.svelte` (a
// project lives on one machine, so choosing it chooses one). Both stage
// the PANE's choice; the machine picker also moves the app-wide one. On a
// single-backend page nothing writes here and the answer is always home.
//
// Per-repository choices belong to projectTargets.ts. This leaf remembers the
// general selection; a focused conversation's actual owner always wins.
//
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { projectBackend, threadBackend } from '../transport/entityIndex';
import { attachedBackends, backendById, onBackendCatalogSynced, onBackendDetached } from '../transport/backends';
import type { Thread } from '../types/models';
import { initialComputer, isFrontendOnly } from '../transport/runMode';
import { setSelectedRouteResolver } from '../transport/selectedRoute';
import { readFrontendValue, writeFrontendValue } from './frontendStorage';
import { SvelteMap } from 'svelte/reactivity';

/** The frontend-storage key the app-wide choice is remembered under. */
export const SELECTED_BACKEND_KEY = 'selected-computer';
const remembered = readFrontendValue(SELECTED_BACKEND_KEY);
const initial = initialComputer() || (typeof remembered === 'string' && remembered.length <= 128 ? remembered : HOME_BACKEND);
let selected = $state<BackendKey>(initial);

/** Boot only: a frontend without a local computer starts on its first saved one.
 * An explicit choice is not judged here: a shell calls this while its
 * computers are still attaching one by one, so a missing one is not yet a
 * removed one. The catalog listener below answers for those. */
export function initializeSelectedBackend(computers: readonly { id: BackendKey }[], preferred?: BackendKey): void {
  if (selected === HOME_BACKEND && !computers.some((computer) => computer.id === HOME_BACKEND)) {
    selected = computers.find((computer) => computer.id === preferred)?.id ?? computers[0]?.id ?? HOME_BACKEND;
  }
}
// The focused thread pane's thread, supplied by stores/panes.svelte.
// A function rather than an import, because `panes → thread →
// gitStatusStore → transport` already exists and importing panes from a
// transport-adjacent leaf would close that ring. The pane module arms this
// when IT loads, the same shape as `setGitStatusPaneBridge`, so there is
// no registration order to get right.
let focusedThread: (() => Pick<Thread, 'id' | 'projectId'> | null) | null = null;

/** Arm the focused-pane resolver. Called once, by stores/panes.svelte.
 * Returns what puts back the one it replaced, for a test that stands one
 * in: the pane module arms it only when it loads. */
export function setFocusedThreadResolver(resolve: () => Pick<Thread, 'id' | 'projectId'> | null): () => void {
  const previous = focusedThread;
  focusedThread = resolve;
  return () => {
    focusedThread = previous;
  };
}
// Per-pane overrides: a draft placeholder staging a thread on another
// machine. Keyed by pane id, dropped when the pane closes
// (`stores/panes.svelte.ts`'s `destroyPane`). Routing and mounted controls
// read the same keyed choice, including a picker change in an existing pane.
const byPane = new SvelteMap<string, BackendKey>();
// Which pane's override to prefer, as a RESOLVER rather than a value.
//
// The first shipped form was a setter somebody had to call on every focus
// change, and nobody ever did: `activePane` stayed null for the life of
// the app, so every `setPaneBackend` write was dead and the project
// picker's machine choice reached routing through nothing at all. A pull
// cannot be forgotten, which is the same argument `focusedThread` above
// makes and the same shape `setGitStatusPaneBridge` uses.
let activePaneId: (() => string | null) | null = null;

/**
 * The backend a `selected` call goes to. See the order at the top.
 *
 * Reactive when read from a `$derived`, so 7c's picker renders from the
 * same answer routing uses. Routing itself reads it untracked
 * (transport/runtime.ts `Call`): a call issued inside an effect never
 * subscribes that effect to the focused pane.
 */
export function selectedBackend(): BackendKey {
  const thread = focusedThread?.() ?? null;
  if (thread) {
    // A placeholder has no indexed thread yet, but its project already
    // identifies the execution host. Never let an old selection win it.
    const owner = threadBackend(thread.id) ?? (thread.projectId ? projectBackend(thread.projectId) : undefined);
    if (owner !== undefined) return owner;
  }
  const paneId = activePaneId?.() ?? null;
  const override = paneId === null ? undefined : byPane.get(paneId);
  return override ?? selected;
}

// The transport's `selected` route answers through this (transport/selectedRoute.ts).
setSelectedRouteResolver(selectedBackend);

/** Set the app-wide choice. The picker's write. */
export function setSelectedBackend(backendId: BackendKey): void {
  selected = backendId;
  writeFrontendValue(SELECTED_BACKEND_KEY, backendId);
}

// The app-wide choice never stays on a computer this frontend no longer has.
// Such a choice names nothing a call can reach and, with one computer left,
// nothing mounts a picker to change it. It moves to the first computer, which
// is home on a desktop. This changes the choice itself, at the removal or
// when the catalog is known; dispatch still rejects an absent target and never
// substitutes one for a call (transport/AGENTS.md).
//
// The raw choice is compared, never `selectedBackend()`: a focused thread's
// owner is its own and moves nothing. A HOME choice is left alone: HOME
// leaving is the shell retiring a legacy slot for its canonical entry, or a
// removal that reloads the document, and both are
// `initializeSelectedBackend`'s to answer.

// A removal while this frontend runs.
onBackendDetached(({ backendId }) => {
  if (backendId === HOME_BACKEND || selected !== backendId) return;
  setSelectedBackend(attachedBackends()[0]?.id ?? HOME_BACKEND);
});

// A removal this frontend did not see happen: one made while it was closed,
// or a credential that ended. Judged only when the registry holds the whole
// catalog, and only with a computer to move to.
onBackendCatalogSynced(() => {
  // A standalone frontend's local controller is no computer, so its
  // unresolved choice follows the catalog while the window runs: the first
  // computer may be paired after boot, or after the last one was removed.
  if (isFrontendOnly()) initializeSelectedBackend(attachedBackends());
  if (selected === HOME_BACKEND || backendById(selected)) return;
  const first = attachedBackends()[0];
  if (first) setSelectedBackend(first.id);
});

/** Stage a pane's own choice — a draft placeholder's machine. */
export function setPaneBackend(paneId: string, backendId: BackendKey | null): void {
  if (backendId === null) byPane.delete(paneId);
  else byPane.set(paneId, backendId);
}

/**
 * Arm the resolver for "which pane's staged machine counts right now".
 * Called once, by stores/panes.svelte, beside the focused-thread resolver,
 * and restored the same way.
 */
export function setActiveBackendPaneResolver(resolve: () => string | null): () => void {
  const previous = activePaneId;
  activePaneId = resolve;
  return () => {
    activePaneId = previous;
  };
}

/** Test seam: back to the single-backend answer. */
export function __resetSelectedBackendForTest(): void {
  selected = HOME_BACKEND;
  byPane.clear();
  // Neither resolver is cleared. Both are module wiring armed by
  // stores/panes.svelte at ITS load, not per-test state, and clearing them
  // would silently unarm the rules for every later test in the run.
}
