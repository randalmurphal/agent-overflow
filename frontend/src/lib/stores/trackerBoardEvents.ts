// What the always-loaded stores tell the Issues stores, which load with the
// Issues pane (`components/panes/ToolPane.svelte` imports it on demand), and
// the tracker setup store, which loads with a ticket or a Settings page: a
// store there registers here when it loads. Until one has, no board or
// ticket is held and no pane holds the board choices, so a frame is dropped
// and a gap has nothing to read again. This module is all of the Issues pane the startup
// chunk holds (`lib/architecture.test.ts` checks it).

import type { BackendKey } from '../transport/backendKey';
import type { FailureView, SyncView } from '../../../bindings/agent-overflow/internal/trackerapp/models';
import { createStore } from '../utils/store.svelte';

/** The `tracker:board_updated` frame (trackerapp.BoardEvent). Wails
 * generates no type for an event payload. */
export interface TrackerBoardEvent {
  scope: { connection: string; board?: string };
  seq: number;
  changed?: string[] | null;
  removed?: string[] | null;
  truncated?: boolean;
  read_again?: boolean;
  /** One project's pins that changed (trackerapp.ProjectPins): only that
   * project's subscriptions hold them. */
  pins?: { project: string; pins: string[] | null } | null;
  /** One project's dashboards of the board changed
   * (trackerapp.ProjectDashboards), and with `counts` what they count:
   * only that project's subscriptions take it. */
  dashboards?: { project: string; counts: boolean } | null;
  /** What the board's dashboards count changed with no row named: the
   * reads of the connection's logged time ended, or the last read of who
   * worked on its tickets ended otherwise (trackerapp tellRecount). */
  recount?: boolean;
  sync?: SyncView;
  ended?: boolean;
}

/** The `tracker:issue_updated` frame (trackerapp.IssueEvent). */
export interface TrackerIssueEvent {
  connection: string;
  issue: string;
  seq: number;
  changed?: boolean;
  failure?: FailureView | null;
  poker?: boolean;
  ended?: boolean;
}

/** The `tracker:time_entries_updated` frame (trackerapp.TimeEntriesEvent):
 * the time entries of a connection's author changed on `days`, drafted by
 * `threads` among others. */
export interface TrackerTimeEntriesEvent {
  connection: string;
  author: string;
  days?: string[] | null;
  threads?: string[] | null;
}

/** What a store does with a channel: a frame, and a gap that answers the
 * settling of the reads it starts, or undefined when nothing of the
 * computer is held. */
interface TrackerChannel<E> {
  event(event: E, backend: BackendKey): void;
  gap(backend: BackendKey): Promise<void> | undefined;
}

// Each is filled by a store's wiring, which its lazy chunk installs as it
// loads.
const store = createStore();
const boards = store.registryCell<TrackerChannel<TrackerBoardEvent> | null>(() => null);
const tickets = store.registryCell<TrackerChannel<TrackerIssueEvent> | null>(() => null);
// The weeks' store and the draft cards' store, each once it loads.
const timeEntries = store.registry(new Set<TrackerChannel<TrackerTimeEntriesEvent>>());
const listsChanged = store.registry(new Set<(backend: BackendKey) => void>());
const setupUpdated = store.registry(new Set<(backend: BackendKey) => void>());

/** Makes `channel` the one `cell` sends to; the release clears it while it is still `channel`. */
function take<E>(cell: { current: TrackerChannel<E> | null }, channel: TrackerChannel<E>): () => void {
  cell.current = channel;
  return () => {
    if (cell.current === channel) cell.current = null;
  };
}

/** The board store takes the channel through its wiring. */
export function takeTrackerBoardChannel(channel: TrackerChannel<TrackerBoardEvent>): () => void {
  return take(boards, channel);
}

/** A `tracker:board_updated` frame from `backend`. */
export function trackerBoardUpdated(event: TrackerBoardEvent, backend: BackendKey): void {
  boards.current?.event(event, backend);
}

/** A gap on `tracker:board_updated` from `backend`; see `TrackerChannel.gap`. */
export function trackerBoardsGap(backend: BackendKey): Promise<void> | undefined {
  return boards.current?.gap(backend);
}

/** The ticket store takes the channel through its wiring. */
export function takeTrackerTicketChannel(channel: TrackerChannel<TrackerIssueEvent>): () => void {
  return take(tickets, channel);
}

/** A `tracker:issue_updated` frame from `backend`. */
export function trackerIssueUpdated(event: TrackerIssueEvent, backend: BackendKey): void {
  tickets.current?.event(event, backend);
}

/** A gap on `tracker:issue_updated` from `backend`. */
export function trackerTicketsGap(backend: BackendKey): Promise<void> | undefined {
  return tickets.current?.gap(backend);
}

/** A store that shows time entries takes the channel through its wiring. */
export function takeTrackerTimeEntriesChannel(channel: TrackerChannel<TrackerTimeEntriesEvent>): () => void {
  timeEntries.add(channel);
  return () => {
    timeEntries.delete(channel);
  };
}

/** A `tracker:time_entries_updated` frame from `backend`. */
export function trackerTimeEntriesUpdated(event: TrackerTimeEntriesEvent, backend: BackendKey): void {
  for (const channel of timeEntries) channel.event(event, backend);
}

/** A gap on `tracker:time_entries_updated` from `backend`: what each store
 * reads again, settled together. */
export function trackerTimeEntriesGap(backend: BackendKey): Promise<void> | undefined {
  const reads = [...timeEntries].flatMap((channel) => channel.gap(backend) ?? []);
  return reads.length > 0 ? Promise.all(reads).then(() => undefined) : undefined;
}

/** Runs `listener` whenever the boards some project of a computer lists may
 * have changed; the returned function stops it. */
export function onTrackerBoardListsChanged(listener: (backend: BackendKey) => void): () => void {
  listsChanged.add(listener);
  return () => { listsChanged.delete(listener); };
}

/** The boards some project of `backend` lists may have changed: its
 * connections changed, or this window saved a project's boards. */
export function trackerBoardListsChanged(backend: BackendKey): void {
  for (const listener of listsChanged) listener(backend);
}

/** Runs `listener` on every `tracker:setup_updated` from a computer: some
 * project's tracker setup there changed as it is stored. The returned
 * function stops it. */
export function onTrackerSetupUpdated(listener: (backend: BackendKey) => void): () => void {
  setupUpdated.add(listener);
  return () => { setupUpdated.delete(listener); };
}

/** A `tracker:setup_updated` frame from `backend`. */
export function trackerSetupUpdated(backend: BackendKey): void {
  for (const listener of setupUpdated) listener(backend);
}
