import { redactDiagnosticText } from './diagnosticRedaction';
import { UI_TRACE_MAX_LINE_BYTES } from './uiTraceLimits';
import { hasScope, pageGrantsResolved } from '../transport/scopes';
import { HOME_BACKEND } from '../transport/backendKey';
import { createStore } from './store.svelte';

// The trace surface is opt-in at build time via VITE_AGENT_OVERFLOW_UI_TRACE
// (set by `make dev DEBUG=1` / `make dev-wsl DEBUG=1`). Vite inlines the
// env var at build time as a string literal — production builds without
// the env var set leave UI_TRACE_BUILD_GATE === false, so the entire
// surface dead-code-eliminates. We previously gated on `import.meta.env.DEV`,
// but the WSL launcher path runs the `build:dev` output as a Wails-built
// binary and `import.meta.env.DEV` was returning false there. The env var
// is the explicit user-controlled signal regardless of build mode.
//
// Test mode also enables the gate so unit tests can flip `enabled` on
// and off via the public setter.
export const UI_TRACE_BUILD_GATE: boolean =
  import.meta.env.VITE_AGENT_OVERFLOW_UI_TRACE === '1' ||
  import.meta.env.MODE === 'test';

// Second, heavier tier: the standing regression oracles (row-resize /
// margin-divergence / reasoning-tail probes — each an extra
// ResizeObserver per mounted row plus a subtree MutationObserver) and
// the throttled DOM snapshot walks (timeline.dom / chat.dom /
// plan-sidebar.dom querySelectorAll sweeps). During streaming these are
// the expensive part of the trace surface, so a light
// `UI_TRACE=1`-only build captures event traces and the spring chase
// telemetry WITHOUT paying for them — that is the configuration for
// measuring production-representative frame cadence. `DEBUG=1` sets
// both flags (Makefile: `UI_ORACLES ?= $(DEBUG)`); test mode enables
// both so oracle regression suites keep running.
export const UI_ORACLE_BUILD_GATE: boolean =
  import.meta.env.VITE_AGENT_OVERFLOW_UI_ORACLES === '1' ||
  import.meta.env.MODE === 'test';

const MAX_RECORDS = 500;
const MAX_PENDING_FILE_LINES = 200;
// See uiTraceLimits.ts: keeps small per-event diagnostic traces from
// being collateral damage when a snapshot trace (chat.dom / chat.state)
// blows the per-line cap and Go rejects the whole batch.
const MAX_LINE_BYTES = UI_TRACE_MAX_LINE_BYTES;
const MAX_DOM_ROWS = 64;
const PREVIEW_CHARS = 80;
const DOM_TRACE_MIN_INTERVAL_MS = 250;
const FILE_FLUSH_DELAY_MS = 500;

export interface UiTraceRecord {
  seq: number;
  at: number;
  label: string;
  data: unknown;
}

interface UiTraceApi {
  enable(): void;
  disable(): void;
  enabled(): boolean;
  clear(): void;
  records(): UiTraceRecord[];
  recent(count?: number): UiTraceRecord[];
  dump(count?: number): string;
  flush(): Promise<string | null>;
  filePath(): string | null;
}

declare global {
  interface Window {
    __agentOverflowUiTrace?: UiTraceApi;
  }
}

interface PendingDomTrace {
  label: string;
  build: () => unknown;
  frame: number | null;
  /** Cancels the throttle timer; null once it fired. */
  cancelTimer: (() => void) | null;
}

let enabled = initialEnabled();
let nextSeq = 1;
const records: UiTraceRecord[] = [];
const pendingFileLines: string[] = [];
const pendingDomTraces = new Map<string, PendingDomTrace>();
const lastDomTraceAtByKey = new Map<string, number>();
/** Cancels the scheduled file flush; claimed until a flush runs. */
let cancelFileFlush: (() => void) | null = null;
let lastTraceFilePath: string | null = null;

// A test ends by cancelling its frames and timers, which strands a pending
// DOM trace: its key would swallow every later schedule and keep the
// element its build closure reads.
const store = createStore();
const bugReportHotkeyInstalled = store.value(() => false);
const traceFile = store.value<UiTraceFile | null>(() => null);
const stickStateReader = store.value<(() => Record<string, unknown>) | null>(() => null);
const paneGeometry = store.value<BugReportPaneGeometry | null>(() => null);
store.onReset(() => {
  clearUiRenderTrace();
  enabled = initialEnabled();
});

function initialEnabled(): boolean {
  // When the build gate is true, the env var was set at build time —
  // tracing is on by default. The localStorage toggle only matters in
  // builds where the env var is intentionally not set; with the env-var
  // gate, that path is unreachable.
  return UI_TRACE_BUILD_GATE;
}

/** The pane-geometry probe's dump, recorder toggle and rolling buffer. */
export interface BugReportPaneGeometry {
  dump(): Record<string, unknown>;
  toggleRecording(): boolean;
  recording(): ReadonlyArray<{ t: number; panes: Record<string, unknown> }>;
}

/** The pane geometry a bug report captures and Ctrl+Shift+Y records.
 * paneGeometryProbe.ts installs it with the first pane's probe and clears it
 * with the last, as it does the window hooks. */
export function setBugReportPaneGeometry(probe: BugReportPaneGeometry | null): void {
  paneGeometry.current = probe;
}

/** The stick state a bug report captures. scroll/devHook.ts installs the
 * newest timeline's reader beside `window.__stickState` and clears it with
 * that hook. */
export function setBugReportStickState(reader: (() => Record<string, unknown>) | null): void {
  stickStateReader.current = reader;
}

export function isUiRenderTraceEnabled(): boolean {
  return UI_TRACE_BUILD_GATE && enabled;
}

/** The heavier diagnostic tier: oracles + DOM snapshot walks. Always
 * implies `isUiRenderTraceEnabled()`. */
export function isUiOracleTraceEnabled(): boolean {
  return UI_ORACLE_BUILD_GATE && isUiRenderTraceEnabled();
}

export function setUiRenderTraceEnabled(next: boolean): void {
  if (!UI_TRACE_BUILD_GATE) return;
  enabled = next;
  if (!next) {
    void flushUiRenderTrace();
  }
}

export function clearUiRenderTrace(): void {
  records.length = 0;
  pendingFileLines.length = 0;
  for (const pending of pendingDomTraces.values()) {
    if (pending.frame !== null) cancelAnimationFrame(pending.frame);
    pending.cancelTimer?.();
  }
  pendingDomTraces.clear();
  lastDomTraceAtByKey.clear();
  cancelFileFlush?.();
  cancelFileFlush = null;
}

export function getUiRenderTraceRecords(): UiTraceRecord[] {
  return records.slice();
}

export function recordUiTrace(label: string, data: unknown): void {
  if (!isUiRenderTraceEnabled()) return;
  const record: UiTraceRecord = {
    seq: nextSeq++,
    at: Date.now(),
    label,
    data,
  };
  records.push(record);
  if (records.length > MAX_RECORDS) {
    records.splice(0, records.length - MAX_RECORDS);
  }
  queueTraceRecordForFile(record);
}

export function scheduleDomUiTrace(
  key: string,
  label: string,
  build: () => unknown,
): void {
  // DOM snapshot walks (querySelectorAll sweeps + geometry reads) are
  // oracle-tier: skipped in a light UI_TRACE=1 build.
  if (!isUiOracleTraceEnabled()) return;
  const existing = pendingDomTraces.get(key);
  if (existing) {
    existing.label = label;
    existing.build = build;
    return;
  }

  const pending: PendingDomTrace = {
    label,
    build,
    frame: null,
    cancelTimer: null,
  };
  pendingDomTraces.set(key, pending);

  const scheduleFrame = () => {
    pending.cancelTimer = null;
    // The throttle timer (below) can fire after the document is
    // gone — between test files in the unit suite, or during shutdown — when
    // `requestAnimationFrame` is no longer defined. This is a best-effort
    // diagnostic frame, so drop it rather than throw an unhandled ReferenceError
    // (which surfaces as a suite-level error even though no test failed).
    if (typeof requestAnimationFrame === 'undefined') {
      pendingDomTraces.delete(key);
      return;
    }
    pending.frame = requestAnimationFrame(() => {
      pendingDomTraces.delete(key);
      lastDomTraceAtByKey.set(key, Date.now());
      recordUiTrace(pending.label, pending.build());
    });
  };

  const lastAt = lastDomTraceAtByKey.get(key) ?? Number.NEGATIVE_INFINITY;
  const delay = Math.max(0, DOM_TRACE_MIN_INTERVAL_MS - (Date.now() - lastAt));
  if (delay > 0) {
    pending.cancelTimer = store.lifetime.timeout(scheduleFrame, delay);
  } else {
    scheduleFrame();
  }
}

/** The host's trace file, written through the store that owns its RPCs
 * (`stores/uiTraceFile.ts`). */
export interface UiTraceFile {
  /** Appends lines; answers the trace file's path. */
  append(lines: string[]): Promise<string>;
  /** Freezes a copy of the trace and its rotated predecessor; answers its path. */
  bookmark(): Promise<string>;
}

/** Sets where traced records are written. Until then they stay queued. */
export function setUiTraceFile(file: UiTraceFile): void {
  traceFile.current = file;
}

export function installUiRenderTraceApi(file: UiTraceFile): void {
  setUiTraceFile(file);
  if (!UI_TRACE_BUILD_GATE || typeof window === 'undefined') return;
  window.__agentOverflowUiTrace = {
    enable: () => setUiRenderTraceEnabled(true),
    disable: () => setUiRenderTraceEnabled(false),
    enabled: () => isUiRenderTraceEnabled(),
    clear: clearUiRenderTrace,
    records: getUiRenderTraceRecords,
    recent: (count = 50) => records.slice(Math.max(0, records.length - count)),
    dump: (count = MAX_RECORDS) => JSON.stringify(
      records.slice(Math.max(0, records.length - count)),
      null,
      2,
    ),
    flush: flushUiRenderTrace,
    filePath: () => lastTraceFilePath,
  };
  installBugReportHotkey();
}

// Ctrl+Shift+B drops a `user.bugReport` marker into the trace, force-
// flushes it to disk, and copies the trace file path to the clipboard.
// The user pastes the path; whoever's reading the report greps for
// `user.bugReport` to land on the bug moment with full surrounding
// context. Active only in DEBUG=1 builds.
function installBugReportHotkey(): void {
  if (!UI_TRACE_BUILD_GATE || typeof window === 'undefined') return;
  // Idempotent: installUiRenderTraceApi can be called more than once (HMR
  // re-eval, re-mount, repeated test setup). Without this guard each call adds
  // another keydown listener and a single Ctrl+Shift+B fires N captures —
  // N bookmarks, N×frames duplicated in the trace.
  if (bugReportHotkeyInstalled.current) return;
  bugReportHotkeyInstalled.current = true;
  store.lifetime.listen(window, 'keydown', (e) => {
    // Match the lowercase key code so the binding works regardless of
    // shift's effect on `e.key`. `code` is the physical key.
    if (!e.ctrlKey || !e.shiftKey) return;
    if (e.code === 'KeyB') {
      e.preventDefault();
      void captureBugReport();
    } else if (e.code === 'KeyY') {
      // Arm/disarm the pane-geometry rolling sampler (paneGeometryProbe.ts) so a
      // following Ctrl+Shift+B dumps the whole transition of a transient glitch,
      // not just the instant the key was pressed. Deliberately NOT KeyR:
      // Ctrl+Shift+R is the webview's hard-reload and is not page-cancelable.
      e.preventDefault();
      const probe = paneGeometry.current;
      if (!probe) {
        console.info('[BugReport] pane-geometry probe not active yet — open a thread first.');
        return;
      }
      console.info(
        probe.toggleRecording()
          ? '[BugReport] pane-geometry recording ON. Now make the glitch happen on screen (toggle a companion pane, or continue a chat), then press Ctrl+Shift+B to dump.'
          : '[BugReport] pane-geometry recording OFF.',
      );
    }
  });
}

async function captureBugReport(): Promise<void> {
  const stickState = stickStateReader.current?.() ?? null;
  // Per-pane geometry dump (utils/paneGeometryProbe.ts). Unlike stickState
  // (last-writer-wins, single pane, distanceFromBottom-centric), this reports
  // EVERY mounted timeline with the engine's bottom-row slot vs the real DOM
  // row height — the deltas that discriminate the width-reflow strand, where a
  // healthy bottom and the strand both read distanceFromBottom ~0.
  const probe = paneGeometry.current;
  const paneGeometryDump = probe?.dump() ?? null;
  const capturedAt = Date.now();
  // If the rolling sampler was armed (Ctrl+Shift+Y), it holds up to ~80 full
  // multi-pane frames — for a transient strand that self-heals in ~1s, THIS, not
  // the single snapshot above, captures the reserve→release transition. Folding
  // the whole buffer into the marker's `data` blew the 64KiB per-line cap, so the
  // marker was silently dropped (`__droppedOversize`) and every capture came back
  // empty. Emit each frame as its OWN trace line instead (one frame ≈ one
  // single-shot dump, well under cap) and correlate to the marker by `recId`.
  const recording = probe?.recording() ?? null;
  if (recording) {
    for (const frame of recording) {
      recordUiTrace('user.bugReportRecFrame', {
        recId: capturedAt,
        t: frame.t,
        panes: frame.panes,
      });
    }
  }
  // Marker trace event — searchable via `grep user.bugReport` on the file.
  // Includes the full stick state so the bug moment is self-describing even
  // without scanning surrounding events. The rolling-buffer frames are the
  // separate `user.bugReportRecFrame` lines above (recId === capturedAt);
  // `paneGeometryRecordingFrames` is their count, or null if never armed.
  recordUiTrace('user.bugReport', {
    capturedAt,
    href: typeof location !== 'undefined' ? redactDiagnosticText(location.href) : '',
    stickState,
    paneGeometry: paneGeometryDump,
    paneGeometryRecordingFrames: recording?.length ?? null,
  });
  // Force-flush before bookmarking so the marker is on disk and the
  // bookmark file captures it. Without this, the in-memory pending
  // lines would copy-out only after the next scheduled flush and the
  // marker could miss the bookmark.
  await flushUiRenderTrace();
  const file = traceFile.current;
  if (!hasScope('host', HOME_BACKEND) || file === null) {
    console.info('[BugReport] Browser trace is available through __agentOverflowUiTrace.dump().');
    return;
  }
  // Take a frozen snapshot of the current trace file (plus any rotated
  // `.1` predecessor) so the bug-moment context survives the next
  // rotation triggered by ongoing render activity. The live trace can
  // turn over in minutes during a streaming session, but the bookmark
  // doesn't rotate — analysis can happen hours later.
  let bookmarkPath: string | null = null;
  try {
    bookmarkPath = await file.bookmark();
  } catch (err) {
    console.warn('[BugReport] Failed to bookmark trace:', err);
  }
  const copyPath = bookmarkPath || lastTraceFilePath;
  if (copyPath && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(copyPath);
    } catch (err) {
      console.warn('[BugReport] Failed to copy path to clipboard:', err);
    }
  }
  const message = bookmarkPath
    ? `[BugReport] Bookmark saved. Path copied to clipboard:\n${bookmarkPath}`
    : lastTraceFilePath
      ? `[BugReport] Bookmark unavailable; live trace path copied to clipboard:\n${lastTraceFilePath}`
      : '[BugReport] Saved marker but no trace file path is available yet.';
  console.log(message);
}

export async function flushUiRenderTrace(): Promise<string | null> {
  await pageGrantsResolved();
  cancelFileFlush?.();
  cancelFileFlush = null;
  if (!hasScope('host', HOME_BACKEND)) {
    pendingFileLines.length = 0;
    lastTraceFilePath = null;
    return null;
  }
  const file = traceFile.current;
  if (!UI_TRACE_BUILD_GATE || pendingFileLines.length === 0 || file === null) {
    return lastTraceFilePath;
  }

  const lines = pendingFileLines.splice(0, pendingFileLines.length);
  try {
    lastTraceFilePath = await file.append(lines);
  } catch (error) {
    console.warn('Failed to write UI render trace batch', error);
  }
  return lastTraceFilePath;
}

function queueTraceRecordForFile(record: UiTraceRecord): void {
  const line = stringifyTraceRecord(record);
  if (!line) return;
  // Oversize lines are replaced with a stub placeholder so the
  // existence of the dropped record is still visible in the trace
  // file, but the batch sent to Go stays under the per-line cap.
  // Without this, one fat snapshot trace blows AppendUIRenderTraceBatch
  // for the entire batch (validateUITraceLines fails fast on the first
  // offender) and we lose dozens of small adjacent diagnostic traces.
  const safeLine = line.length <= MAX_LINE_BYTES
    ? line
    : stubLineForOversizeRecord(record, line.length);
  if (!safeLine) return;
  pendingFileLines.push(safeLine);
  if (pendingFileLines.length > MAX_PENDING_FILE_LINES) {
    pendingFileLines.splice(0, pendingFileLines.length - MAX_PENDING_FILE_LINES);
  }
  scheduleFileFlush();
}

function stringifyTraceRecord(record: UiTraceRecord): string | null {
  try {
    return JSON.stringify(record);
  } catch (error) {
    console.warn('Failed to serialize UI render trace record', error);
    return null;
  }
}

function stubLineForOversizeRecord(
  record: UiTraceRecord,
  originalBytes: number,
): string | null {
  return stringifyTraceRecord({
    seq: record.seq,
    at: record.at,
    label: record.label,
    data: { __droppedOversize: true, originalBytes, maxBytes: MAX_LINE_BYTES },
  });
}

function scheduleFileFlush(): void {
  if (!UI_TRACE_BUILD_GATE || cancelFileFlush !== null || typeof window === 'undefined') return;
  cancelFileFlush = store.lifetime.timeout(() => {
    // Keep the scheduled flush claimed while bootstrap is unresolved.
    void flushUiRenderTrace();
  }, FILE_FLUSH_DELAY_MS);
}

export function snapshotChatDomForTrace(root: HTMLElement | undefined): Record<string, unknown> {
  if (!root) {
    return { mounted: false };
  }
  return {
    mounted: true,
    threadId: root.dataset.threadId ?? '',
    loadingVisible: root.querySelector('[role="status"]')?.textContent?.trim() ?? '',
    timelineRows: Array.from(root.querySelectorAll<HTMLElement>('[data-item-id]'))
      .slice(0, MAX_DOM_ROWS)
      .map((el) => ({
        itemId: el.dataset.itemId ?? '',
      })),
    approvalCount: root.querySelectorAll('[data-testid="approval-card"]').length,
    activityRailMounted: root.querySelector('[data-testid="activity-rail"]') !== null,
    backgroundRows: Array.from(root.querySelectorAll<HTMLElement>('[data-testid="background-task-tray-row"]'))
      .map((el) => ({
        rowId: el.dataset.rowId ?? '',
        status: el.querySelector<HTMLElement>('[data-testid="background-task-tray-row-status"]')?.dataset.status ?? '',
      })),
    workingIndicator: snapshotTestIdText(root, 'activity-rail-working'),
    composerDisabled: root.querySelector<HTMLTextAreaElement>('textarea')?.disabled ?? null,
    scroll: snapshotScroll(root.querySelector<HTMLElement>('[data-testid="message-timeline-scroll"]')),
  };
}

function snapshotTestIdText(root: HTMLElement, testId: string): string {
  const el = root.querySelector<HTMLElement>(`[data-testid="${testId}"]`);
  return el ? preview(el.textContent ?? '') : '';
}

function snapshotScroll(el: HTMLElement | null): Record<string, number> | null {
  if (!el) return null;
  return {
    scrollTop: Math.round(el.scrollTop),
    scrollHeight: Math.round(el.scrollHeight),
    clientHeight: Math.round(el.clientHeight),
  };
}

function preview(value: string): string {
  const normalized = value.replace(/\s+/g, ' ').trim();
  if (normalized.length <= PREVIEW_CHARS) return normalized;
  return `${normalized.slice(0, PREVIEW_CHARS - 1).trimEnd()}...`;
}
