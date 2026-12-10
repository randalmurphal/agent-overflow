// Tool panes: app-wide surfaces (Pull requests, Workflows) that live in the
// pane strip beside threads. A tool pane is a layout item and nothing else:
// it has no ThreadPane, no source pane and no registry entry, and there is at
// most one per kind, under `toolPaneIdFor(kind)`. Whether a tool is open is
// read off the layout, so this store owns only the tool used last.
//
// Opening follows the thread rule. A plain open replaces the focused pane in
// place: a focused thread pane closes through `destroyPane` (its companions
// cascade) and the tool takes its layout index; a focused companion resolves
// to the thread pane it belongs to, which is the one replaced; a focused tool
// pane gives its slot to the other tool. With nothing focused the tool is
// appended. A new-pane open inserts right of the focused pane and replaces
// nothing. A tools-row drag drops the tool at a layout slot (`insertIndex`),
// replacing nothing; an open tool moves to that slot. Every open focuses and
// reveals the tool and records it as used last. The reverse direction, a
// thread opened while a tool pane is focused, is
// `panes.svelte#focusedOpenTargetPane`.
//
// panes.svelte.ts must not import this module. It notifies through
// `addToolPaneReplacedObserver`, armed by `installToolPanes`.

import {
  addPaneLayoutItem,
  averagePaneWidthPx,
  getPaneLayoutItems,
  movePaneLayoutItemToIndex,
  notePaneLayoutMutation,
  paneLayoutKindOf,
  removePaneLayoutItem,
  sourcePaneIdOf,
  toolPaneIdFor,
} from './paneLayout.svelte';
import { isToolKind, type ToolPaneKind } from '../types/toolPane';
import {
  addToolPaneReplacedObserver,
  destroyPane,
  focusPane,
  getFocusedPaneId,
  getFocusedPaneOrNull,
  getPane,
  removeSurfacePaneFromLayout,
  resolveNewPaneInsertIndex,
  revealPane,
} from './panes.svelte';
import { appStorageGet, appStorageSet } from './appStorage';
import { getAttachedBackends } from './attachedBackends.svelte';
import { trackersOn } from './trackers.svelte';
import { scopeGrant, type Scope } from '../transport/scopes';
import { createStore } from '../utils/store.svelte';

const LAST_TOOL_KEY = 'tools:last';
// Listed whatever this window's grants, so the row always has a tool to
// label.
const DEFAULT_TOOL: ToolPaneKind = 'pulls';

// The grant a tool needs on some attached computer; a tool missing here
// needs none.
const TOOL_SCOPES: Partial<Record<ToolPaneKind, Exclude<Scope, 'host'>>> = { issues: 'tracker:read' };

/**
 * Reactive: whether this window may use the tool, which the tools row, the
 * palette and every open read. A tool that needs a scope is available
 * while an attached computer grants it.
 */
export function isToolAvailable(kind: ToolPaneKind): boolean {
  const scope = TOOL_SCOPES[kind];
  if (!scope) return true;
  if (kind === 'issues') {
    return getAttachedBackends().some((entry) => trackersOn(entry.id) && scopeGrant(scope, entry.id) === 'granted');
  }
  return getAttachedBackends().some((entry) => scopeGrant(scope, entry.id) === 'granted');
}

function parseLastTool(raw: string | null): ToolPaneKind {
  return isToolKind(raw) ? raw : DEFAULT_TOOL;
}

const store = createStore();
const lastTool = store.state<ToolPaneKind>(() => parseLastTool(appStorageGet(LAST_TOOL_KEY)));

const openedFromProject = store.collection(new Map<ToolPaneKind, string | null>());

/** The project of the thread focused when the tool last opened, null when
 * none was. Not reactive: a tool reads it when its pane mounts. */
export function toolOpenedFromProject(kind: ToolPaneKind): string | null {
  return openedFromProject.get(kind) ?? null;
}

/** The tool kind of a mounted tool pane, null for any other id. */
export function toolKindOf(paneId: string | null): ToolPaneKind | null {
  if (!paneId) return null;
  const kind = paneLayoutKindOf(paneId);
  return isToolKind(kind) ? kind : null;
}

/** The tool kind of the RAW focused pane, null when focus is not a tool. */
export function focusedToolKind(): ToolPaneKind | null {
  return toolKindOf(getFocusedPaneId());
}

export function isToolOpen(kind: ToolPaneKind): boolean {
  return paneLayoutKindOf(toolPaneIdFor(kind)) === kind;
}

/** The tool opened or focused last, persisted per client. */
export function lastToolKind(): ToolPaneKind {
  return lastTool.current;
}

/** The sidebar's labelled tool: the focused tool pane, else the last used. */
export function activeToolKind(): ToolPaneKind {
  const kind = focusedToolKind() ?? lastTool.current;
  return isToolAvailable(kind) ? kind : DEFAULT_TOOL;
}

/** Record use of a tool. ToolPane calls it whenever its pane takes focus. */
export function noteToolUsed(kind: ToolPaneKind): void {
  if (lastTool.current === kind) return;
  lastTool.current = kind;
  appStorageSet(LAST_TOOL_KEY, kind);
}

/** Adopt the durable copy once appStorage hydration lands (App.svelte boot). */
export function syncToolPanesFromAppStorage(): void {
  lastTool.current = parseLastTool(appStorageGet(LAST_TOOL_KEY));
}

/**
 * Settings is a layer over the pane strip, so a tool opened under it would be
 * invisible. Injected by the settings store's wiring, which keeps the import
 * one-way (settings → this module).
 */
const closeSettingsSurface = store.registryCell<() => void>(() => () => {});

/** Installs what closes settings when a tool opens; the release puts back the one it replaced. */
export function setToolPaneOpenExclusion(closeSettings: () => void): () => void {
  const previous = closeSettingsSurface.current;
  closeSettingsSurface.current = closeSettings;
  return () => {
    if (closeSettingsSurface.current === closeSettings) closeSettingsSurface.current = previous;
  };
}

type ToolPaneClosedObserver = (kind: ToolPaneKind) => void;
// Filled by other modules' wiring (workflowsOverlay.svelte.ts).
const closedObservers = store.registryCell<readonly ToolPaneClosedObserver[]>(() => []);

/**
 * Observe a tool pane leaving the layout: closed, or replaced in place by a
 * thread open. A tool store clears view state that must not outlive its pane
 * (an open dialog, an armed confirm).
 */
export function addToolPaneClosedObserver(observer: ToolPaneClosedObserver): () => void {
  closedObservers.current = [...closedObservers.current, observer];
  return () => {
    closedObservers.current = closedObservers.current.filter((existing) => existing !== observer);
  };
}

function notifyToolPaneClosed(kind: ToolPaneKind): void {
  for (const observe of closedObservers.current) observe(kind);
}

// Each tool pane and ticket pane reports whether a detail step is open in
// it (a tool's detail above its list, a ticket's Details rail or Back
// trail), so the `toolDetailOpen` command flag can gate its surface-dismissal
// command: Escape and the phone's Back step back before they leave the pane.
// Keyed by layout pane id; a pane with no probe has no detail step.
// workflowsOverlay.svelte.ts registers its probe through its wiring, and a
// pane's goes when it unmounts.
const detailProbes = store.registry(new Map<string, () => boolean>());

/** Register a pane's probe. Returns a disposer that restores the previous one. */
export function registerPaneDetailProbe(paneId: string, isOpen: () => boolean): () => void {
  const previous = detailProbes.get(paneId);
  detailProbes.set(paneId, isOpen);
  return () => {
    if (detailProbes.get(paneId) !== isOpen) return;
    if (previous) detailProbes.set(paneId, previous);
    else detailProbes.delete(paneId);
  };
}

/** The focused pane has a detail step open. */
export function focusedPaneDetailOpen(): boolean {
  const paneId = getFocusedPaneId();
  return paneId !== null && (detailProbes.get(paneId)?.() ?? false);
}

const installed = store.value(() => false);

/** Arms the replaced-in-place notice, once; App calls it at startup. */
export function installToolPanes(): void {
  if (installed.current) return;
  installed.current = true;
  store.lifetime.add(addToolPaneReplacedObserver((_paneId, kind) => notifyToolPaneClosed(kind)));
}

/**
 * The layout block the focused pane belongs to: its lead's id, index and
 * width. A companion walks its source chain to the thread pane it hangs from.
 * Null when nothing in the layout holds focus.
 */
function focusedBlockLead(): { paneId: string; index: number; widthPx: number } | null {
  let paneId = getFocusedPaneId();
  if (!paneId) return null;
  const items = getPaneLayoutItems();
  for (let hops = 0; hops < items.length; hops += 1) {
    const source = sourcePaneIdOf(paneId);
    if (!source) break;
    paneId = source;
  }
  const index = items.findIndex((item) => item.paneId === paneId);
  if (index < 0) return null;
  return { paneId, index, widthPx: items[index].widthPx };
}

export type OpenToolOptions =
  | {
    /** Insert a new pane right of the focused pane instead of replacing it. */
    newPane?: boolean;
    insertIndex?: never;
  }
  | {
    /**
     * Place the tool at this slot of the layout as it stands (0..length, a
     * tools-row drop), replacing nothing; an open tool moves there. A slot
     * past the end, left by a layout that shrank during the drag, is the
     * end; anything that is not a non-negative integer throws.
     */
    insertIndex: number;
    newPane?: never;
  };

export function openTool(kind: ToolPaneKind, options: OpenToolOptions = {}): void {
  const { insertIndex: slot } = options;
  if (slot !== undefined && (!Number.isInteger(slot) || slot < 0)) {
    throw new RangeError(`openTool: insert index ${slot} is not a layout slot`);
  }
  if (!isToolAvailable(kind)) {
    throw new Error(`openTool: no attached computer grants this window ${TOOL_SCOPES[kind]}, which the ${kind} tool needs`);
  }
  closeSettingsSurface.current();
  noteToolUsed(kind);
  const paneId = toolPaneIdFor(kind);
  if (isToolOpen(kind)) {
    if (slot !== undefined) moveToolToSlot(kind, slot);
    focusPane(paneId);
    revealPane(paneId);
    return;
  }
  // Read before a plain open replaces the thread pane.
  openedFromProject.set(kind, getFocusedPaneOrNull()?.thread?.projectId || null);
  if (slot !== undefined) {
    notePaneLayoutMutation();
    addPaneLayoutItem({ id: paneId, paneId, kind, widthPx: averagePaneWidthPx() }, slot);
    focusPane(paneId);
    revealPane(paneId);
    return;
  }
  notePaneLayoutMutation();
  let insertIndex: number | undefined;
  let widthPx = averagePaneWidthPx();
  if (options.newPane) {
    insertIndex = resolveNewPaneInsertIndex();
  } else {
    const lead = focusedBlockLead();
    if (lead) {
      insertIndex = lead.index;
      widthPx = lead.widthPx;
      replaceLead(lead.paneId);
    }
  }
  addPaneLayoutItem({ id: paneId, paneId, kind, widthPx }, insertIndex);
  focusPane(paneId);
  revealPane(paneId);
}

function toolIndex(paneId: string): number {
  return getPaneLayoutItems().findIndex((item) => item.paneId === paneId);
}

/** The tool is open and `slot` is either side of it, so placing it there
 * changes nothing. The pane strip shows no drop preview for such a slot. */
export function isToolAtSlot(kind: ToolPaneKind, slot: number): boolean {
  const index = toolIndex(toolPaneIdFor(kind));
  return index >= 0 && (slot === index || slot === index + 1);
}

// `slot` counts the tool's own item, so a later slot is one less once the
// item is lifted out.
function moveToolToSlot(kind: ToolPaneKind, slot: number): void {
  if (isToolAtSlot(kind, slot)) return;
  const paneId = toolPaneIdFor(kind);
  const index = toolIndex(paneId);
  if (index < 0) return;
  movePaneLayoutItemToIndex(paneId, slot > index ? slot - 1 : slot);
}

// The lead and everything after it in its block leave together, so the lead's
// index is still the slot the tool takes once they are gone.
function replaceLead(leadPaneId: string): void {
  const toolKind = toolKindOf(leadPaneId);
  if (toolKind) {
    removePaneLayoutItem(leadPaneId, { persist: false });
    notifyToolPaneClosed(toolKind);
  } else if (getPane(leadPaneId)) {
    destroyPane(leadPaneId);
  } else {
    // A layout item with no registry pane renders "Pane unavailable"; it has
    // nothing to tear down.
    removePaneLayoutItem(leadPaneId, { persist: false });
  }
}

/** Close a tool pane. Focus moves to the adjacent pane. */
export function closeToolPane(paneId: string): void {
  const kind = toolKindOf(paneId);
  if (!kind) return;
  if (removeSurfacePaneFromLayout(paneId)) notifyToolPaneClosed(kind);
}

/** `workflows.toggle` and its kin: open or reveal, or close when focused. */
export function toggleTool(kind: ToolPaneKind): void {
  if (focusedToolKind() === kind) closeToolPane(toolPaneIdFor(kind));
  else openTool(kind);
}
