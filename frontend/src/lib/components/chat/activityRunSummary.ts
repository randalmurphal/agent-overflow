// What an activity run's header says about itself: per-tool counts, plus
// the two facts a collapsed run must never hide — that something failed, and
// something is still going.
//
// Deliberately NOT part of the run node. Every value here moves on ordinary
// streaming deltas (a call completes, a status flips, a tool starts), so
// baking them into the projected node would rebuild the virtualizer's data
// array on every chunk. The header resolves current items and calls this
// instead, the same way leaf rows resolve their own items.

import type { Item } from '../../types/models';
import type { ProviderID } from '../../types/providers';
import { fileChangeDisplayRowCount } from '../../utils/fileChangeRows';
import { classifyToolName, type ToolKindIcon } from './toolCardHeader';
import { aoToolPresentation } from './aoTools';
import { parseJsonObject } from '../../utils/parseJsonObject';
import { isWarningNotificationKind, notificationKindOf } from '../../utils/notificationKind';
import { completionEndsLaunch } from '../../utils/parkedStop';
import { isSettledBackgroundLaunch } from '../../utils/chatRowState';
import { extractClaudeTaskID } from '../../utils/claudeTaskMeta';
import { isCompletedCommandLifecycle } from '../../utils/notificationFilter';
import { isOutOfBandLaunchItem, type ActivityRunStubFacts, type ShedRow } from '../../stores/activityRunStubs';

/** Shared empty list: most runs are held whole and shed nothing. */
const EMPTY_SHED: readonly ShedRow[] = Object.freeze([]);

const THINKING_LABEL = 'thinking';
const UNNAMED_TOOL_LABEL = 'Tool';
const WAIT_LABEL = 'Wait';

/** One `14 Bash` term of a run's header line. */
export interface ActivityRunCountEntry {
  /** Stable presentation identity, including reasoning-vs-tool kind. */
  key: string;
  label: string;
  count: number;
  icon: ToolKindIcon;
  /** These rows are thinking, not a tool call. */
  isThinking: boolean;
}

/** Presented tool identity → row count, for a run's header line. */
export interface ActivityRunCounts {
  /** Count-descending, thinking last. */
  entries: ActivityRunCountEntry[];
  /** Total rows represented, including every group member. */
  total: number;
}

export interface ActivityRunSummary {
  counts: ActivityRunCounts;
  /** A member tool call failed. */
  hasFailure: boolean;
  /** A member notification is a warning (`isWarningNotificationKind`). */
  hasWarning: boolean;
  /** Tool name of the newest still-running member, or null. */
  runningLabel: string | null;
  /**
   * The id of the run's only member when that member is a loaded agent
   * message or notification, or null. A collapsed run of one such row
   * shows the row's own line in its header instead of counting it
   * (`ActivityRunHeader`).
   */
  loneMemberId: string | null;
}

interface ActivityRunPresentation {
  key: string;
  label: string;
  icon: ToolKindIcon;
  isThinking: boolean;
}

const THINKING_PRESENTATION: ActivityRunPresentation = {
  key: 'thinking',
  label: THINKING_LABEL,
  icon: 'brain',
  isThinking: true,
};

const WAIT_PRESENTATION: ActivityRunPresentation = {
  key: 'tool:clock:wait',
  label: WAIT_LABEL,
  icon: 'clock',
  isThinking: false,
};

/** The count entry key of the notification term. */
export const NOTIFICATION_COUNT_KEY = 'notification';

// Notifications, which are run members (`isActivityRunMemberRow`): a
// Monitor event, a background-task bell, a hook, a notice the app wrote.
// Label pluralized in the entry post-pass: "2 notification" reads as a
// typo where "12 thinking" does not.
const NOTIFICATION_PRESENTATION: ActivityRunPresentation = {
  key: NOTIFICATION_COUNT_KEY,
  label: 'notification',
  icon: 'speech-bubble',
  isThinking: false,
};

// Agent messages, which are run members (`isActivityRunMemberRow`): another
// thread's reply or request, a wake, a reminder, a loop or a watch. The only
// user_text a run holds, since the person's own messages end runs.
// One bucket, not one per row label (`Reply`, `Alarm`, ...): the server
// counts the members a history page does not ship by row kind
// (`ActivityRunGroupKey`), which cannot tell those apart, and both halves of
// a half-loaded run's header must agree. The gutter-less hue matches the
// row's own uncoloured icon. Pluralized like notifications.
const AGENT_MESSAGE_PRESENTATION: ActivityRunPresentation = {
  key: 'agent-message',
  label: 'agent message',
  icon: 'generic',
  isThinking: false,
};

// A posts turn's folded model output, which are run members
// (`isActivityRunMemberRow`): its prose and generated images. One bucket
// for both, because the server counts the members a page does not ship by
// row kind (`ActivityRunGroupKey`), and both are assistant_text.
// Pluralized like notifications.
const NOTE_PRESENTATION: ActivityRunPresentation = {
  key: 'note',
  label: 'note',
  icon: 'generic',
  isThinking: false,
};

/** The row kind behind each bucket whose lone member names its run. */
const LONE_MEMBER_KIND: Record<string, Item['kind'] | undefined> = {
  [AGENT_MESSAGE_PRESENTATION.key]: 'user_text',
  [NOTIFICATION_PRESENTATION.key]: 'notification',
};

function capitalizedHeaderLabel(label: string): string {
  if (label === 'mcp') return 'MCP';
  return label.length > 0
    ? `${label[0].toUpperCase()}${label.slice(1)}`
    : UNNAMED_TOOL_LABEL;
}

/**
 * Presentation identity for one activity item.
 *
 * Claude's wire names are already the useful header vocabulary (`Bash`,
 * `Read`, `ScheduleWakeup`), so keep them rather than collapsing unknown
 * native tools into the generic row label. Codex item names are protocol
 * categories (`command_execution`, `file_change`, `collab_agent`), so its
 * header uses the same classifier aliases as the rows. Terminal interactions
 * carry no tool name at all and need their item-kind label explicitly.
 *
 * A tool one of AO's own MCP servers served presents by family and verb
 * (`Remote run`, `Browser click`) on both providers: the wire name
 * `MCP/remote_run` is an encoding, not vocabulary.
 */
function activityRunPresentation(
  item: Item,
  provider: ProviderID | null | undefined,
  cache: Map<string, ActivityRunPresentation>,
): ActivityRunPresentation {
  const rawName = item.toolName?.trim() ?? '';
  return presentationFor(
    item.kind,
    rawName,
    // Only MCP rows carry `meta.mcp`; parsing every native tool's meta on
    // each streaming delta would be waste.
    rawName.startsWith('MCP') ? parseJsonObject(item.meta) : null,
    provider,
    cache,
  );
}

/**
 * The same presentation from a raw `(kind, toolName, mcp)` identity: the
 * server's `ActivityRunGroupKey`, and the narrow copy a shed row keeps.
 *
 * One reading of the rule for both halves of a half-loaded run's header.
 * `mcp` is the `{server, tool}` object as JSON text — exactly
 * `json_extract(items.meta, '$.mcp')`, which is the field the server puts
 * on the key — and "" for a native tool.
 */
export function presentationForGroupKey(
  key: { kind: string; toolName: string; mcp: string },
  provider: ProviderID | null | undefined,
  cache: Map<string, ActivityRunPresentation>,
): ActivityRunPresentation {
  const rawName = key.toolName.trim();
  const mcp = key.mcp === '' ? null : parseJsonObject(key.mcp);
  return presentationFor(
    key.kind,
    rawName,
    mcp === null ? null : { mcp },
    provider,
    cache,
  );
}

function presentationFor(
  kind: string,
  rawName: string,
  mcpMeta: Record<string, unknown> | null,
  provider: ProviderID | null | undefined,
  cache: Map<string, ActivityRunPresentation>,
): ActivityRunPresentation {
  if (kind === 'thinking') return THINKING_PRESENTATION;
  if (kind === 'terminal_interaction') return WAIT_PRESENTATION;
  if (kind === 'notification') return NOTIFICATION_PRESENTATION;
  if (kind === 'user_text') return AGENT_MESSAGE_PRESENTATION;
  if (kind === 'assistant_text') return NOTE_PRESENTATION;

  const ao = mcpMeta === null ? null : aoToolPresentation(mcpMeta);
  const sourceKey = ao ? `${rawName}@${ao.server}` : rawName || UNNAMED_TOOL_LABEL;
  const cached = cache.get(sourceKey);
  if (cached) return cached;

  const { label, icon } = ao
    ? { label: ao.headerLabel, icon: ao.icon }
    : nativeToolPresentation(rawName, provider);
  const presentation: ActivityRunPresentation = {
    key: `tool:${icon}:${label}`,
    label,
    icon,
    isThinking: false,
  };
  cache.set(sourceKey, presentation);
  return presentation;
}

function nativeToolPresentation(
  rawName: string,
  provider: ProviderID | null | undefined,
): { label: string; icon: ToolKindIcon } {
  switch (provider) {
    case 'codex': {
      const visual = classifyToolName(rawName);
      return { label: capitalizedHeaderLabel(visual.label), icon: visual.icon };
    }
    case 'claude':
    case 'claude-tui':
    case 'agy':
    case null:
    case undefined:
      return {
        label: capitalizedHeaderLabel(rawName || UNNAMED_TOOL_LABEL),
        icon: classifyToolName(rawName).icon,
      };
    default: {
      const exhaustive: never = provider;
      return exhaustive;
    }
  }
}

function addRows(
  buckets: Map<string, ActivityRunCountEntry>,
  presentation: ActivityRunPresentation,
  rows: number,
): void {
  if (rows === 0) return;
  const bucket = buckets.get(presentation.key);
  if (bucket) bucket.count += rows;
  else buckets.set(presentation.key, { ...presentation, count: rows });
}

function isFailedStatus(status: Item['status']): boolean {
  // `declined` is a user decision, not a failure; `killed` and `errored`
  // are outcomes the user did not choose and a collapsed run must not hide.
  return status === 'errored' || status === 'killed';
}

function isRunningStatus(status: Item['status']): boolean {
  return status === 'running' || status === 'streaming';
}

/**
 * Per-presentation aggregation for the header line, e.g.
 * `14 Bash, 6 Read, 9 thinking`.
 *
 * A `tool_completion` pairs with its call and is not counted separately —
 * one Bash call that finished is one Bash, not two. A completion whose call
 * is outside the run is an orphan and counts under its own presented tool
 * identity, so a run trimmed at the head still reports honestly. Only an
 * ending completion supersedes its call's status (`completionEndsLaunch`):
 * a background agent's parked stops pair with its launch, which stays the
 * run's running member until the agent ends.
 *
 * `stub` is what the pane knows about the members it does NOT hold
 * (docs/architecture/timeline-window-pages.md §4, §6): shed rows, which
 * are classified here like any other member, and the server's aggregate
 * of the rest. Null for a run the pane holds whole, which is every run
 * with no stub. Members from all three sources fold into one header, so a
 * collapsed run reports its whole self whatever part of it is loaded.
 */
export function activityRunSummary(
  items: readonly Item[],
  provider: ProviderID | null | undefined,
  stub: ActivityRunStubFacts | null = null,
  coveredTaskIds?: ReadonlySet<string>,
  failedLaunchIds?: ReadonlySet<string>,
): ActivityRunSummary {
  const shed = stub?.shed ?? EMPTY_SHED;
  const presentIds = new Set(items.map((item) => item.id));
  for (const row of shed) presentIds.add(row.id);
  // Launches an ending completion supersedes.
  const completedCallIds = new Set<string>();
  const allCoveredTasks = new Set<string>(coveredTaskIds ?? []);
  for (const id of Object.keys(stub?.unshippedCoveredTasks ?? {})) allCoveredTasks.add(id);
  for (const item of items) {
    if (item.completionOf && completionEndsLaunch(item)) completedCallIds.add(item.completionOf);
    if (isCompletedCommandLifecycle(item)) {
      const tid = extractClaudeTaskID(item);
      if (tid) allCoveredTasks.add(tid);
    }
  }
  for (const row of shed) {
    if (completionEndsLaunch(row)) completedCallIds.add(row.completionOf);
    if (row.coveredTaskId) allCoveredTasks.add(row.coveredTaskId);
  }
  // Members the pane does not hold whose completion it DOES hold (§4).
  // The held completion pairs with them and counts zero, exactly as it
  // would if both rows were loaded.
  for (const id of stub?.unshippedPairedLaunchIds ?? []) presentIds.add(id);
  // And the mirror: held launches whose ending completion the pane does
  // not hold. Their status is superseded exactly as if the completion were
  // loaded; a detached launch would otherwise read as running forever.
  for (const id of stub?.shippedSupersededLaunchIds ?? []) completedCallIds.add(id);
  // A run can hold hundreds of repeated Bash/Edit rows and this summary
  // re-evaluates on streaming deltas. Classify each distinct source name once
  // per pass; a module-level cache would be unbounded by provider input.
  const presentationCache = new Map<string, ActivityRunPresentation>();
  const buckets = new Map<string, ActivityRunCountEntry>();
  let total = 0;
  let hasFailure = false;
  let runningLabel: string | null = null;

  // Oldest first, so "last running wins" holds across the whole run: the
  // stub's `runningBefore` edge, then the shed rows, then the loaded
  // ones, then its `runningAfter` edge.
  if (stub?.runningBefore) {
    runningLabel = presentationForGroupKey(stub.runningBefore, provider, presentationCache).label;
  }
  for (const row of shed) {
    if (!completedCallIds.has(row.id)) {
      if (isFailedStatus(row.status as Item['status'])
        || (row.detachedLaunch && failedLaunchIds?.has(row.id))) hasFailure = true;
      if (isRunningStatus(row.status as Item['status']) && !row.settledBackground) {
        runningLabel = presentationForGroupKey(row, provider, presentationCache).label;
      }
    }
    // A shed completion pairs with a call the run still holds anywhere —
    // loaded, shed, or named by the stub's pairing list.
    if (row.kind === 'tool_completion' && row.completionOf !== ''
      && presentIds.has(row.completionOf)) continue;
    // A shed redundant command bell covered by a completed command lifecycle
    // row in this window or another run is hidden just like loaded bells.
    if (row.hideableBellTaskId && allCoveredTasks.has(row.hideableBellTaskId)) continue;
    // `fileRows` was resolved when the row was shed, from the payload
    // blob the record deliberately does not retain.
    addRows(buckets, presentationForGroupKey(row, provider, presentationCache), row.fileRows);
    total += row.fileRows;
  }

  for (const item of items) {
    // An ending completion supersedes its immutable call record. Detached
    // agent/background launches deliberately remain `running` forever in
    // canonical history (with `live_background_active: false` once settled),
    // so ignore settled launches even when their completion landed in a later
    // activity run after prose or a steered user message.
    if (!completedCallIds.has(item.id)) {
      if (isFailedStatus(item.status)
        || (failedLaunchIds?.has(item.id) && isOutOfBandLaunchItem(item))) hasFailure = true;
      // Last one wins: the newest active row is what the user wants named.
      if (isRunningStatus(item.status) && !isSettledBackgroundLaunch(item)) {
        runningLabel = activityRunPresentation(item, provider, presentationCache).label;
      }
    }

    if (item.kind === 'tool_completion') {
      const callId = item.completionOf;
      if (callId && presentIds.has(callId)) continue;
    }
    const displayRowCount = fileChangeDisplayRowCount(item);
    total += displayRowCount;
    addRows(buckets, activityRunPresentation(item, provider, presentationCache), displayRowCount);
  }

  // Finally the members the pane holds neither as rows nor as shed
  // copies: the server's aggregate of the same rule over the same rows,
  // subtracting any unshipped command bells covered by completions elsewhere
  // in the loaded window or other run stubs.
  let remainingSuppressedBells = 0;
  if (stub?.unshippedHideableBellTaskIds?.length && allCoveredTasks.size > 0) {
    for (const tid of stub.unshippedHideableBellTaskIds) {
      if (allCoveredTasks.has(tid)) remainingSuppressedBells += 1;
    }
  }
  for (const group of stub?.unshippedGroups ?? []) {
    let rows = group.rows;
    if (remainingSuppressedBells > 0
      && group.kind === 'notification'
      && !isWarningNotificationKind(group.toolName)) {
      const drop = Math.min(rows, remainingSuppressedBells);
      rows -= drop;
      remainingSuppressedBells -= drop;
    }
    if (rows <= 0) continue;
    total += rows;
    addRows(buckets, presentationForGroupKey(group, provider, presentationCache), rows);
  }
  if (stub?.unshippedFailed
    || (failedLaunchIds?.size && stub?.unshippedDetachedLaunchIds?.some((id) => failedLaunchIds.has(id)))) {
    hasFailure = true;
  }
  if (stub?.runningAfter) {
    runningLabel = presentationForGroupKey(stub.runningAfter, provider, presentationCache).label;
  }

  const entries = [...buckets.values()]
    .sort((a, b) => {
      // Ambient rows last regardless of count — a reader scanning a header
      // wants the tools first. Agent messages next: each carries words
      // addressed to this thread. Then notifications: they are events.
      // Then notes, the model narrating work it did not post, and thinking
      // last: it is background hum.
      const rank = (e: ActivityRunCountEntry): number => {
        if (e.isThinking) return 4;
        if (e.key === NOTE_PRESENTATION.key) return 3;
        if (e.key === NOTIFICATION_PRESENTATION.key) return 2;
        return e.key === AGENT_MESSAGE_PRESENTATION.key ? 1 : 0;
      };
      const aRank = rank(a);
      const bRank = rank(b);
      if (aRank !== bRank) return aRank - bRank;
      if (a.count !== b.count) return b.count - a.count;
      return a.label.localeCompare(b.label);
    });
  for (const entry of entries) {
    if (entry.count < 2) continue;
    if (entry.key === NOTIFICATION_PRESENTATION.key) entry.label = 'notifications';
    else if (entry.key === AGENT_MESSAGE_PRESENTATION.key) entry.label = 'agent messages';
    else if (entry.key === NOTE_PRESENTATION.key) entry.label = 'notes';
  }

  let loneMemberId: string | null = null;
  if (total === 1 && entries.length === 1) {
    const kind = LONE_MEMBER_KIND[entries[0].key];
    if (kind) loneMemberId = items.find((item) => item.kind === kind)?.id ?? null;
  }

  // A warning among the members, from the same three sources. A member the
  // pane does not hold is known by its tool name, which is a warning's kind.
  const isUnheldWarning = (row: { kind: string; toolName: string }): boolean =>
    row.kind === 'notification' && isWarningNotificationKind(row.toolName);
  const hasWarning = shed.some(isUnheldWarning)
    || items.some((item) => item.kind === 'notification' && isWarningNotificationKind(notificationKindOf(item)))
    || (stub?.unshippedGroups ?? []).some(isUnheldWarning);

  return { counts: { entries, total }, hasFailure, hasWarning, runningLabel, loneMemberId };
}
