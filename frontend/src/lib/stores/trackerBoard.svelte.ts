// The tracker board the Issues pane shows: one `SubscribeTrackerBoard`
// handle per board this client shows, released when no surface shows it
// (docs/architecture/tracker-backend.md, "Subscriptions" and "The patch
// read").
//
// The subscribe routes by its project, pinned to the computer whose board
// choices named the board; every later call names the handle and is pinned
// to that computer too. The handle belongs to this client's connection, so
// the backend releases it when the connection ends; the entity store
// re-subscribes on reconnect.
//
// Order. Only the subscribe answer is numbered: an event at or below its
// `seq` is in it, so it is dropped, and one that arrived before the answer
// is held until the answer lands. After that the board has one read in
// flight at a time: a full read, a patch read, or a further page, in that
// priority. Events that arrive meanwhile gather their IDs, and the next
// patch reads them all; a patch reads the board as it is now, so applying
// one after a read that already holds its change is harmless.
//
// The subscribe and every full read ask for no sections, which answers the
// Board screen's (`BoardView.screen`, chosen by the board's computer from
// the structure it read) with the first page of up to 20 of them. So a
// sprint that starts or a column that is added arrives with the full read
// its event asks for. A screen section past those 20 is held unread: the
// subscribe shows the board at once and the one read in flight reads each
// unread section's first page in turn, as it reads a further page.
//
// Who reads a failed read again is decided by the kind of trigger, in
// `run`: a recovery trigger (an update from the tracker, a gap, Refresh;
// a reconnect subscribes afresh) reads every failed read again
// (`releaseRetries`), and a demand trigger (a scroll, a filter) only adds
// its demand. A full or patch read that fails, a timeout with the
// connection up among them, is shown (`readError`) and stays owed; while it
// is, nothing is read until a recovery trigger. A page read that fails is
// its section's (`sectionErrors`): the section keeps its demand, the read
// goes on to the other sections, and only a recovery trigger reads it
// again. Only a dropped connection is left to the reconnect, which
// subscribes again. `paging` is the section whose page is being read, and
// nothing else, so a column says it is loading only while it is.
//
// A full read runs after an event that says to read again (a structure
// change among them), after a gap on the channel, and when a patch would
// name more IDs than an event carries (100). It reads each section again to
// the depth the client held, then replaces the board at once, so a person
// scrolled deep stays where they were.
//
// What the board holds is bounded by each section's loaded part: the first
// page, the pages a person scrolled to, and, while a filter is on, the rest
// of every section (`setTrackerBoardFiltered`); a filter cleared asks for
// no further page. A sprint is read whole as soon as it is held, so the columns
// its rows fill count and sum every card of it. A full read starts a fresh interner, so the shared parts of
// rows go with the board.
//
// The Backlog screen's sections (`BoardView.plan`: the open sprints and the
// backlog) are held while a pane is on Backlog (`holdTrackerBoardPlan`),
// each unread until the one read in flight reads its first page, and their
// rows go when no pane is; the Board screen's stay. The change is made by
// the drain between two reads (`takePlan`), so no read in flight answers
// for sections it did not ask.

import type {
  BoardSubscription,
  BoardView,
  FailureView,
  Section,
} from '../../../bindings/agent-overflow/internal/trackerapp/models';
import {
  RefreshTrackerSubscription,
  ReleaseTrackerSubscription,
  SetTrackerSubscriptionVisible,
  SubscribeTrackerBoard,
  TrackerBoard,
  TrackerBoardPatch,
  TrackerSectionRows,
} from './bindings';
import { createEntityStore, type EntitySourceArgs } from './entityStore.svelte';
import { createPumpVotes } from './pumpVotes';
import { takeTrackerBoardChannel, type TrackerBoardEvent } from './trackerBoardEvents';
import { isTransportClassError } from './transportStatus.svelte';
import { DisconnectedError } from '../transport/wsClient';
import {
  appendPage,
  applyBoardPatch,
  createRowInterner,
  heldFromView,
  heldSections,
  heldTotalsAt,
  sectionKey,
  withPlan,
  type HeldBoard,
} from './trackerBoardModel';
import type { BackendKey } from '../transport/backendKey';
import { withBackendTarget } from '../transport/backends';
import { TransportError } from '../transport/wsClient';
import { documentHidden } from '../utils/pageVisibility';
import { composeWorkspaceKey, workspaceKeyBackend } from '../utils/workspaceKey';
import { createStore } from '../utils/store.svelte';
import { lazyVisibilityWatch } from '../utils/visibilityWatch';

/** A board one project lists, on the computer that listed it. */
export interface TrackerBoardRef {
  readonly backend: BackendKey;
  readonly projectId: string;
  readonly connection: string;
  readonly board: string;
}

/** What a Refresh last answered, while it is worth showing. */
export type TrackerRefreshNotice =
  | { readonly kind: 'not_run' | 'waiting'; readonly message: string }
  | { readonly kind: 'failed'; readonly error: unknown };

/** A board as the pane draws it. Replaced whole on every change. */
export interface TrackerBoardState {
  /** The board's shape and the sections held; null until this computer
   * has read the board. */
  readonly held: HeldBoard | null;
  /** The board's failure as its subscribers were last told; null while its
   * reads succeed. */
  readonly failure: FailureView | null;
  /** When the board was last read (Unix ms by its computer), 0 for never. */
  readonly readAt: number;
  /** The board's computer has not finished its first read of the board
   * (it has recorded no reconcile): the sections hold what it has read so
   * far, and an empty one may only be unread. */
  readonly firstRead: boolean;
  /** The subscription ended, or its computer refused it: its connection
   * was turned off or removed, or no project lists the board any more.
   * `renewEndedTrackerBoard` subscribes again. */
  readonly ended: boolean;
  /** The section (sectionKey) whose page is being read now; empty while
   * none is. */
  readonly paging: ReadonlySet<string>;
  /** Each section (sectionKey) whose last page read failed, with its
   * error, until the next event, gap or Refresh reads it again. */
  readonly sectionErrors: ReadonlyMap<string, unknown>;
  readonly refreshing: boolean;
  readonly refreshNotice: TrackerRefreshNotice | null;
  /** A full or patch read of this computer's copy that failed, until one
   * succeeds. */
  readonly readError: unknown;
  /** The subscription's handle, which the board's other reads name (a
   * dashboard's); empty until the subscribe answers. */
  readonly subscription: string;
  /** How many times the board changed since the subscribe answered: an
   * event that named rows, said to read again, told the board's first
   * reconcile or told a change of what this project's dashboards of the
   * board count, or a gap. A surface that reads the board its own way (a
   * dashboard) reads again when it moves. */
  readonly changes: number;
  /** How many times this project's dashboards of the board changed since
   * the subscribe answered (`TrackerBoardEvent.dashboards`: a widget kept,
   * dismissed, removed or proposed, a limit, the unit counted in), an
   * event that said to read the board again (its structure, the unit of
   * its estimates among it, changed), or a gap. A surface that lists them
   * reads the list again when it moves. */
  readonly dashboards: number;
  /** The widgets the board's project pins to its summary row, in the
   * row's order: the board's read's (`BoardView.pins`), then each event
   * that tells the project's pins (`TrackerBoardEvent.pins`), which reads
   * nothing; empty for none, and null until the board is read. */
  readonly pins: readonly string[] | null;
}

interface Live {
  readonly key: string;
  readonly ref: TrackerBoardRef;
  /** The handle, once the subscribe answered. */
  id: string;
  /** The highest sequence folded: the answer's, then each event's. */
  seq: number;
  /** Events that arrived before the subscribe answered. */
  joining: TrackerBoardEvent[] | null;
  state: TrackerBoardState;
  apply: (state: TrackerBoardState) => void;
  aborted: boolean;
  /** IDs events named that no patch has read yet. */
  pending: Set<string>;
  /** A full read is owed. */
  readAgain: boolean;
  /** A read of the totals is owed: an event said what they count changed
   * and named no row (recount). A patch that names no row reads them. */
  totalsOwed: boolean;
  /** A full or patch read failed and is owed: nothing is read until a
   * recovery trigger (`releaseRetries`). */
  retryHeld: boolean;
  /** Sections owed one more page: asked by a scroll, or whose page read
   * failed. */
  wantPage: Set<string>;
  /** The revision a page read was refused at as stale: no page is read
   * again until a patch carries the board past it. */
  staleAt: number;
  intern: ReturnType<typeof createRowInterner>;
  /** The drain in progress, for a gap's recovery to wait on. */
  running: Promise<void> | null;
  /** The visibility this handle last voted, the subscribe's first. */
  voted: boolean;
  /** Those waiting for the full and patch reads owed now
   * (`trackerBoardsSettled`). */
  settled: Array<() => void>;
  /** A full or patch read is out. */
  reading: boolean;
  /** A sync told has carried the board's reconcile: its first read has
   * finished. */
  reconciled: boolean;
  /** The sequence of the last event that told this project's pins: a full
   * read begun before it does not take its pins back. */
  pinsSeq: number;
}

/** Event IDs past which a patch is not read (trackerapp maxEventIssues). */
const MAX_PATCH_IDS = 100;

const NO_SECTIONS: ReadonlySet<string> = Object.freeze(new Set<string>());
const NO_SECTION_ERRORS: ReadonlyMap<string, unknown> = Object.freeze(new Map<string, unknown>());

const FIRST_STATE: TrackerBoardState = {
  held: null, failure: null, readAt: 0, firstRead: false, ended: false, paging: NO_SECTIONS, sectionErrors: NO_SECTION_ERRORS,
  refreshing: false, refreshNotice: null, readError: null, subscription: '', changes: 0, dashboards: 0, pins: null,
};

// The subscribe refusals that hold until the board's lists change: the
// entity store does not retry them (`renewEndedTrackerBoard` does).
const ENDING_REFUSALS: ReadonlySet<string> = new Set(['tracker_connection_off', 'tracker_connection_missing', 'tracker_board_not_listed']);
// The refusals of a call through a handle its computer no longer holds.
const SUBSCRIPTION_GONE: ReadonlySet<string> = new Set(['tracker_subscription_unknown', 'tracker_subscription_ended']);

/** Whether `err` refused a call through a board or ticket handle its
 * computer no longer holds: the holder subscribes again. */
export function isSubscriptionGone(err: unknown): boolean {
  return err instanceof TransportError && SUBSCRIPTION_GONE.has(err.code);
}

const store = createStore();
const lives = store.collection(new Map<string, Live>());
// Whether the pane shows each held board, before the window's own
// visibility; kept across a re-subscribe.
const shownByKey = store.collection(new Map<string, boolean>());
// Whether a filter is on over each held board; kept across a re-subscribe.
const filteredByKey = store.collection(new Map<string, boolean>());
// How many panes are on Backlog over each board; kept across a re-subscribe.
const planHolds = store.collection(new Map<string, number>());

function planning(key: string): boolean {
  return (planHolds.get(key) ?? 0) > 0;
}

const votes = createPumpVotes('trackerBoard', (id, visible) => SetTrackerSubscriptionVisible(id, visible));

/** The key of a board's entry. */
export function trackerBoardKey(ref: TrackerBoardRef): string {
  return composeWorkspaceKey(ref.backend, `${ref.projectId}\n${ref.connection}\n${ref.board}`);
}

/** A board on its computer, whichever project lists it: what the pane
 * remembers per board. */
export function trackerBoardOnComputer(ref: Omit<TrackerBoardRef, 'projectId'>): string {
  return composeWorkspaceKey(ref.backend, `${ref.connection}\n${ref.board}`);
}

const entities = createEntityStore<TrackerBoardState, TrackerBoardRef>({
  name: 'trackerBoard',
  backendForKey: workspaceKeyBackend,
  source: subscribe,
  onDrop: (key) => {
    const live = lives.get(key);
    if (live) {
      live.aborted = true;
      settleWaiters(live);
    }
    lives.delete(key);
    shownByKey.delete(key);
    filteredByKey.delete(key);
  },
});

store.onReset(() => {
  entities.resetForTest();
  for (const live of lives.values()) {
    live.aborted = true;
    settleWaiters(live);
  }
  votes.resetForTest();
});

type SourceArgs = EntitySourceArgs<TrackerBoardState, TrackerBoardRef>;

async function subscribe({ key, getCtx, apply, signal }: SourceArgs): Promise<() => Promise<void>> {
  const ref = getCtx();
  const live: Live = {
    key, ref, id: '', seq: 0, joining: [], apply, aborted: false,
    state: FIRST_STATE,
    pending: new Set(), readAgain: false, totalsOwed: false, retryHeld: false, wantPage: new Set(), staleAt: -1,
    intern: createRowInterner(), running: null, voted: visibleOf(key), settled: [], reading: false, reconciled: false, pinsSeq: 0,
  };
  lives.set(key, live);
  watchVisibility();
  signal.addEventListener('abort', () => {
    live.aborted = true;
    settleWaiters(live);
    if (lives.get(key) === live) lives.delete(key);
  }, { once: true });
  let answer: BoardSubscription;
  try {
    answer = await withBackendTarget(ref.backend, () => SubscribeTrackerBoard(ref.projectId, ref.connection, ref.board, [], live.voted));
  } catch (err) {
    if (lives.get(key) === live) lives.delete(key);
    if (err instanceof TransportError && ENDING_REFUSALS.has(err.code) && !signal.aborted) {
      apply({ ...FIRST_STATE, ended: true });
      return async () => {};
    }
    throw err;
  }
  const id = answer.id;
  const cleanup = async (): Promise<void> => {
    try {
      await withBackendTarget(ref.backend, () => ReleaseTrackerSubscription(id));
    } catch (err) {
      // A dead wire needs no release: the backend releases the
      // connection's subscriptions when it ends.
      if (!isTransportClassError(err)) throw err;
    }
  };
  if (signal.aborted) return cleanup;
  const view = answer.view ?? null;
  live.id = id;
  live.seq = answer.seq;
  live.reconciled = Boolean(view?.sync.reconciled_at);
  const held = view ? heldFromView(view, live.intern, planning(key)) : null;
  live.state = {
    ...live.state,
    held,
    failure: answer.failure ?? null,
    readAt: view?.sync.read_at ?? 0,
    firstRead: !live.reconciled,
    subscription: id,
    pins: view ? view.pins ?? [] : null,
  };
  const early = live.joining ?? [];
  live.joining = null;
  for (const event of early) fold(live, event);
  apply(live.state);
  vote(live);
  void drain(live);
  return cleanup;
}

type StateChange = { -readonly [K in keyof TrackerBoardState]?: TrackerBoardState[K] };

function update(live: Live, next: StateChange): void {
  if (live.aborted) return;
  live.state = { ...live.state, ...next };
  live.apply(live.state);
}

function fold(live: Live, event: TrackerBoardEvent): void {
  if (event.seq <= live.seq) return;
  live.seq = event.seq;
  const next: StateChange = {};
  if (event.sync) {
    next.failure = event.sync.failure ?? null;
    if (event.sync.read_at) next.readAt = event.sync.read_at;
    // The board's first read finished: a dashboard that said it had not
    // reads again, though the frame may name no row.
    if (event.sync.reconciled_at && !live.reconciled) {
      live.reconciled = true;
      next.firstRead = false;
      next.changes = live.state.changes + 1;
    }
  }
  if (event.ended) {
    next.ended = true;
    live.pending.clear();
    live.readAgain = false;
    live.totalsOwed = false;
    update(live, next);
    // A read still out reads a subscription that ended: no write waits on it.
    settleWaiters(live);
    return;
  }
  // The pins of this board's project; another project's pins of the same
  // board are not this subscription's.
  if (event.pins && event.pins.project === live.ref.projectId) {
    next.pins = event.pins.pins ?? [];
    live.pinsSeq = event.seq;
  }
  const dashboards = event.dashboards?.project === live.ref.projectId ? event.dashboards : null;
  // A board read again may have changed what its dashboards list, such as
  // the unit of its estimates that their limits apply in.
  if (dashboards || event.read_again) next.dashboards = live.state.dashboards + 1;
  const ids = [...(event.changed ?? []), ...(event.removed ?? [])];
  if (event.read_again || event.truncated) live.readAgain = true;
  // The Backlog's pace counts what the dashboards do.
  if (event.recount) live.totalsOwed = true;
  // What the dashboards count changed with no row named (recount).
  if (ids.length > 0 || event.read_again || event.truncated || dashboards?.counts || event.recount) next.changes = live.state.changes + 1;
  releaseRetries(live, next);
  for (const id of ids) live.pending.add(id);
  if (live.pending.size > MAX_PATCH_IDS) {
    live.pending.clear();
    live.readAgain = true;
  }
  // The read a Refresh left running has landed.
  if (live.state.refreshNotice?.kind === 'waiting' && (ids.length > 0 || event.read_again)) next.refreshNotice = null;
  update(live, next);
}

/** A `tracker:board_updated` frame from `backend`. */
function applyTrackerBoardEvent(event: TrackerBoardEvent, backend: BackendKey): void {
  if (!event?.scope || typeof event.seq !== 'number') return;
  for (const live of lives.values()) {
    if (live.ref.backend !== backend || live.ref.connection !== event.scope.connection || live.ref.board !== event.scope.board) continue;
    if (live.joining) {
      live.joining.push(event);
      continue;
    }
    fold(live, event);
    void drain(live);
  }
}

/** A gap on `tracker:board_updated`: every board of the computer reads
 * whole again, and what reads it its own way reads again, its dashboards
 * listed and counted. Answers the settling of the boards' reads, or
 * undefined when no board of the computer is held. */
function resyncTrackerBoardsAfterGap(backend: BackendKey): Promise<void> | undefined {
  const runs: Promise<void>[] = [];
  for (const live of lives.values()) {
    if (live.ref.backend !== backend || !live.id || live.state.ended) continue;
    live.readAgain = true;
    const next: StateChange = { changes: live.state.changes + 1, dashboards: live.state.dashboards + 1 };
    releaseRetries(live, next);
    update(live, next);
    runs.push(drain(live));
  }
  return runs.length === 0 ? undefined : Promise.all(runs).then(() => undefined);
}

function drain(live: Live): Promise<void> {
  if (live.running) return live.running;
  if (!live.id || live.aborted || live.state.ended) return Promise.resolve();
  live.running = run(live).finally(() => {
    live.running = null;
    settleWaiters(live);
  });
  return live.running;
}

/** Whether a full or a patch read is out or owed: what the board was
 * told that it does not show yet. */
function readOwed(live: Live): boolean {
  return live.reading || live.readAgain || (live.state.held !== null && (live.pending.size > 0 || live.totalsOwed));
}

function settleWaiters(live: Live): void {
  if (live.settled.length === 0) return;
  const waiting = live.settled;
  live.settled = [];
  for (const settle of waiting) settle();
}

/** A recovery trigger: the next drain reads every failed read again, the
 * board's and each section's. `next` is the state change it lands in. */
function releaseRetries(live: Live, next: StateChange): void {
  live.retryHeld = false;
  next.sectionErrors = NO_SECTION_ERRORS;
}

/** Holds or lets go of the Backlog screen's sections as the panes on
 * Backlog ask, between two reads. */
function takePlan(live: Live): void {
  const held = live.state.held;
  if (!held) return;
  const next = withPlan(held, planning(live.key));
  if (next !== held) update(live, { held: next });
}

async function run(live: Live): Promise<void> {
  for (;;) {
    if (live.aborted || live.state.ended) return;
    takePlan(live);
    const held = live.state.held;
    // A failed full or patch read waits for a recovery trigger, and every
    // page read waits behind it.
    if (live.retryHeld && readOwed(live)) return;
    // What the board was told is shown: a page read does not hold a
    // write's "Saving".
    if (!readOwed(live)) settleWaiters(live);
    try {
      if (live.readAgain) {
        live.reading = true;
        await readWhole(live).finally(() => { live.reading = false; });
      } else if (held && (live.pending.size > 0 || live.totalsOwed)) {
        live.reading = true;
        await readPatch(live, held).finally(() => { live.reading = false; });
      } else {
        const at = held ? pageWanted(live, held) : -1;
        if (at < 0) return;
        await readPage(live, held!, at);
      }
    } catch (err) {
      if (live.aborted) return;
      // The reconnect subscribes again.
      if (err instanceof DisconnectedError) return;
      if (isSubscriptionGone(err)) {
        // The handle is gone on its computer: subscribe again.
        entities.invalidate(live.key);
        return;
      }
      // Only a full or patch read fails here: a page read keeps its own.
      live.retryHeld = true;
      update(live, { readError: err });
      return;
    }
  }
}

async function readWhole(live: Live): Promise<void> {
  const before = live.state.held;
  // An event folded while the read is out is newer than the read's sync
  // state, and keeps its failure and read time.
  const seq = live.seq;
  // The read sees every change an event named before it began.
  live.readAgain = false;
  live.totalsOwed = false;
  live.pending.clear();
  const { ref } = live;
  let view: BoardView;
  try {
    view = await withBackendTarget(ref.backend, () => TrackerBoard(live.id, []));
  } catch (err) {
    if (err instanceof TransportError && err.code === 'tracker_board_not_read') {
      if (!live.aborted) update(live, { held: null, readError: null });
      return;
    }
    live.readAgain = true;
    throw err;
  }
  if (live.aborted) return;
  const intern = createRowInterner();
  let held = heldFromView(view, intern, planning(live.key));
  // Read each section again to the depth the client held, one the view
  // did not carry from its first page; one not held before is read after.
  for (let i = 0; i < held.sections.length; i += 1) {
    const sec = held.sections[i];
    const had = before?.sections.find((s) => sectionKey(s.section) === sectionKey(sec.section))?.rows.length ?? 0;
    const owed = () => (held.sections[i].unread || held.sections[i].next) && held.sections[i].rows.length < had;
    while (owed()) {
      const cursor = held.sections[i].next;
      try {
        const page = await withBackendTarget(ref.backend, () => TrackerSectionRows(live.id, sec.section, cursor));
        if (live.aborted) return;
        held = appendPage(held, i, page, intern);
      } catch (err) {
        // A change landed since the read: its event patches what is held,
        // and scrolling reads on from there.
        if (err instanceof TransportError && err.code === 'tracker_page_stale') break;
        live.readAgain = true;
        throw err;
      }
    }
  }
  live.intern = intern;
  live.staleAt = -1;
  const sync: StateChange = live.seq === seq
    ? { failure: view.sync.failure ?? null, readAt: view.sync.read_at || live.state.readAt }
    : {};
  // The read is the first to say the board's first read finished (its
  // frame was lost to a gap): a dashboard reads again, as on that frame.
  if (view.sync.reconciled_at && !live.reconciled) {
    live.reconciled = true;
    sync.firstRead = false;
    sync.changes = live.state.changes + 1;
  }
  // Pins an event told after the read began are newer than the read's.
  const pins = live.pinsSeq > seq ? {} : { pins: view.pins ?? [] };
  update(live, { held, ...sync, ...pins, readError: null });
}

async function readPatch(live: Live, held: HeldBoard): Promise<void> {
  const ids = [...live.pending];
  live.pending.clear();
  live.totalsOwed = false;
  const sections = heldSections(held);
  let patch;
  try {
    patch = await withBackendTarget(live.ref.backend, () => TrackerBoardPatch(live.id, sections, ids, heldTotalsAt(held)));
  } catch (err) {
    // The IDs it carried are lost with it: only a full read recovers them.
    // A patch refused as stale held sections read under the project's
    // status groups before a save changed them, and the full read is the
    // answer, not a failure.
    live.readAgain = true;
    if (err instanceof TransportError && (err.code === 'tracker_board_not_read' || err.code === 'tracker_page_stale')) return;
    throw err;
  }
  if (live.aborted || live.state.held !== held) return;
  const next = applyBoardPatch(held, ids, patch, live.intern);
  update(live, { held: next, readError: null });
}

/** The index of the held section owed a page, -1 for none. */
function pageWanted(live: Live, held: HeldBoard): number {
  if (held.revision === live.staleAt) return -1;
  for (let i = 0; i < held.sections.length; i += 1) {
    const sec = held.sections[i];
    const k = sectionKey(sec.section);
    if (!sec.next && !sec.unread) {
      live.wantPage.delete(k);
      continue;
    }
    // A failed section waits for the next event, a gap or Refresh.
    if (live.state.sectionErrors.has(k)) continue;
    if (owedPage(live, sec)) return i;
  }
  return -1;
}

/** Whether a held section with more to read is owed its next page: an
 * unread section is owed its first. */
function owedPage(live: Live, sec: HeldBoard['sections'][number]): boolean {
  const k = sectionKey(sec.section);
  return sec.unread === true || sec.section.kind === 'sprint' || live.wantPage.has(k) || filteredByKey.get(live.key) === true;
}

async function readPage(live: Live, held: HeldBoard, at: number): Promise<void> {
  const sec = held.sections[at];
  const k = sectionKey(sec.section);
  update(live, { paging: new Set([k]) });
  let page;
  try {
    page = await withBackendTarget(live.ref.backend, () => TrackerSectionRows(live.id, sec.section, sec.next));
  } catch (err) {
    update(live, { paging: NO_SECTIONS });
    if (err instanceof TransportError && err.code === 'tracker_page_stale') {
      // The change that moved the board's revision is on its way as an
      // event; its patch carries the cursor on, and the page is read then.
      live.staleAt = held.revision;
      return;
    }
    // The connection and the handle are the whole board's.
    if (err instanceof DisconnectedError || isSubscriptionGone(err)) throw err;
    // The section keeps its demand, whatever first asked for the page.
    live.wantPage.add(k);
    update(live, { sectionErrors: new Map(live.state.sectionErrors).set(k, err) });
    return;
  }
  if (live.aborted) return;
  if (live.state.held !== held) {
    update(live, { paging: NO_SECTIONS });
    return;
  }
  live.wantPage.delete(k);
  const next = appendPage(held, at, page, live.intern);
  update(live, { held: next, paging: NO_SECTIONS, sectionErrors: withoutKey(live.state.sectionErrors, k) });
}

function withoutKey(errors: ReadonlyMap<string, unknown>, k: string): ReadonlyMap<string, unknown> {
  if (!errors.has(k)) return errors;
  const out = new Map(errors);
  out.delete(k);
  return out.size === 0 ? NO_SECTION_ERRORS : out;
}

/**
 * Settles once each held board of `connection` on `backend` shows what its
 * computer last told it: the full or patch read owed when this is called,
 * and any owed by an event that arrives meanwhile, have landed or failed.
 * A write waits on it before its control stops saying "Saving", as it
 * waits on the ticket's view (`trackerTicketSettled`), since the write's
 * refresh tells the board's event before the write's answer arrives.
 * What ends the wait for a board, in every case: no full or patch read is
 * owed (a page read running then is not waited for); a full or patch read
 * failed (the board shows its failure and holds the read for a recovery
 * trigger); the board is released or its subscription ends; the
 * connection to its computer drops (the read in flight fails with it).
 * A board not subscribed yet, or not running a read, adds no wait. Every
 * read it waits for is of the computer's copy, never the tracker.
 */
export function trackerBoardsSettled(backend: BackendKey, connection: string): Promise<void> {
  const waits: Promise<void>[] = [];
  for (const live of lives.values()) {
    if (live.ref.backend !== backend || live.ref.connection !== connection) continue;
    if (!live.running || live.aborted || live.state.ended || !readOwed(live)) continue;
    waits.push(new Promise((resolve) => live.settled.push(resolve)));
  }
  return waits.length === 0 ? Promise.resolve() : Promise.all(waits).then(() => undefined);
}

/** The board `key` (trackerBoardKey) holds now; null when it is not held
 * or not read. Not reactive: for a write deciding what it sends. */
export function heldTrackerBoard(key: string): HeldBoard | null {
  return lives.get(key)?.state.held ?? null;
}

/** Asks for the next page of a held section, once: a demand trigger. A
 * failed read stays for a recovery trigger (`run`), so a column nearing
 * its end, which asks again as soon as it stops loading, never retries
 * one. */
export function loadMoreOfSection(key: string, section: Section): void {
  const live = lives.get(key);
  const held = live?.state.held;
  if (!live || !held) return;
  const k = sectionKey(section);
  const sec = held.sections.find((s) => sectionKey(s.section) === k);
  if (!sec?.next && !sec?.unread) return;
  live.wantPage.add(k);
  void drain(live);
}

/** Whether a filter (Only mine, Search) is on over the board: while it is,
 * every held section is read to its end, so the filter sees every card. */
export function setTrackerBoardFiltered(key: string, filtered: boolean): void {
  if ((filteredByKey.get(key) ?? false) === filtered) return;
  filteredByKey.set(key, filtered);
  const live = lives.get(key);
  if (!live?.state.held) return;
  void drain(live);
}

/** A pane on the Backlog screen of the board `key`: its sections are held,
 * and read, until the last such pane lets go. Answers the release. */
export function holdTrackerBoardPlan(key: string): () => void {
  planHolds.set(key, (planHolds.get(key) ?? 0) + 1);
  let held = true;
  const changed = () => {
    const live = lives.get(key);
    if (live?.state.held) void drain(live);
  };
  changed();
  return () => {
    if (!held) return;
    held = false;
    const n = (planHolds.get(key) ?? 1) - 1;
    if (n > 0) planHolds.set(key, n);
    else planHolds.delete(key);
    changed();
  };
}

/** Has the board's computer read it from the tracker now, as the
 * person's action; what the read finds arrives as events. A read of this
 * computer's copy that failed is run again with it, since a tracker read
 * that finds nothing new sends no event to run it. */
export async function refreshTrackerBoard(key: string): Promise<void> {
  const live = lives.get(key);
  if (!live?.id || live.state.refreshing) return;
  update(live, { refreshing: true, refreshNotice: null });
  const notice = await requestTrackerRefresh(live.ref.backend, live.id);
  if (notice?.kind === 'failed' && isSubscriptionGone(notice.error)) entities.invalidate(live.key);
  if (lives.get(key) !== live) return;
  const next: StateChange = { refreshing: false, refreshNotice: notice };
  releaseRetries(live, next);
  update(live, next);
  void drain(live);
}

/** Has a board's or ticket's computer read it from the tracker now, and
 * answers what is worth showing of the answer: a refresh that did not run
 * or was still reading, or its failure; null when it ran. */
export async function requestTrackerRefresh(backend: BackendKey, id: string): Promise<TrackerRefreshNotice | null> {
  try {
    await withBackendTarget(backend, () => RefreshTrackerSubscription(id));
    return null;
  } catch (err) {
    const code = err instanceof TransportError ? err.code : '';
    if (code === 'tracker_refresh_not_run' || code === 'tracker_refresh_waiting') {
      return { kind: code === 'tracker_refresh_not_run' ? 'not_run' : 'waiting', message: (err as Error).message };
    }
    return { kind: 'failed', error: err };
  }
}

/** Subscribes an ended board again: its computer lists it as openable
 * again. Nothing for a board that has not ended. */
export function renewEndedTrackerBoard(key: string): void {
  if (entities.snapshot(key)?.ended) entities.invalidate(key);
}

/** Drops what a Refresh answered. */
export function dismissTrackerRefreshNotice(key: string): void {
  const live = lives.get(key);
  if (live?.state.refreshNotice) update(live, { refreshNotice: null });
}

/** Whether the board's pump should read: the pane shows it and the window
 * is visible. */
function visibleOf(key: string): boolean {
  return (shownByKey.get(key) ?? true) && !documentHidden();
}

function vote(live: Live): void {
  if (!live.id) return;
  const visible = visibleOf(live.key);
  if (live.voted === visible) return;
  live.voted = visible;
  votes.setActive(live.ref.backend, live.id, visible);
}

/** Whether the pane shows the board: a board nobody shows is not read
 * from the tracker. The window's own visibility is folded in here. */
export function setTrackerBoardShown(key: string, shown: boolean): void {
  shownByKey.set(key, shown);
  const live = lives.get(key);
  if (live) vote(live);
}

function handleVisibilityChange(): void {
  for (const live of lives.values()) vote(live);
}

const watchVisibility = lazyVisibilityWatch(store, handleVisibilityChange);

/** A surface's hold on a board until its release. */
export interface TrackerBoardAttachment {
  readonly key: string;
  /** Reactive: the board as last applied; null before the subscribe answers. */
  readonly current: TrackerBoardState | null;
  /** Reactive: the subscribe failed and is retrying; null when healthy. */
  readonly error: string | null;
  release(): void;
}

/** Holds a board's subscription until the release; `shown` is whether the
 * pane shows it now, which the subscribe carries (setTrackerBoardShown
 * after). */
export function attachTrackerBoard(ref: TrackerBoardRef, shown: boolean): TrackerBoardAttachment {
  const key = trackerBoardKey(ref);
  shownByKey.set(key, shown);
  const handle = entities.attach(key, ref);
  return {
    key,
    get current() {
      return handle.current;
    },
    get error() {
      return handle.error;
    },
    release: () => handle.release(),
  };
}

const wiring = store.wiring((life) => {
  life.add(takeTrackerBoardChannel({ event: applyTrackerBoardEvent, gap: resyncTrackerBoardsAfterGap }));
});

/** Takes the board channel. The board store loads with the Issues pane's lazy chunk, so this wires itself as it loads. */
export function wireTrackerBoard(): () => void {
  return wiring();
}

wireTrackerBoard();
