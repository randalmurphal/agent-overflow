// A notification row's kind, whether it reads as a warning, and its line.
// Shared by the rows and by the header of the activity run that holds
// them, so the two cannot disagree.

import type { Item } from '../types/models';
import { ABANDONED_BLOCKS_NOTIFICATION_KIND } from './discardedItems';
import { parseJsonObject } from './parseJsonObject';

/** The row's notification kind: `meta.kind`, else its tool name. */
export function notificationKindOf(item: Item, meta = parseJsonObject(item.meta)): string {
  return typeof meta?.kind === 'string' ? meta.kind : item.toolName || '';
}

/**
 * Kinds of a standing warning: a notification that stays in view on its own
 * row, outside any activity run (`isStandingWarningRow`). The store's twin
 * is `standingWarningKinds` (internal/store/activity_runs.go); both equal
 * the shared activity-run vectors' `standingWarningKinds`.
 */
export const STANDING_WARNING_KINDS: ReadonlySet<string> = new Set([
  // A posts session's turn-end check did not reach the app, so its turns
  // end without the reminder to post (internal/app/app_posts_hooks.go).
  'turn_end_check',
  // A posts session's thread_post and thread_quiet calls do not say who
  // made them, so they are refused (internal/app/app_posts_tools.go).
  'post_caller_unknown',
]);

/**
 * A standing warning's row. Triage writes a notification's kind as its tool
 * name, which is what the store reads, so this reads the same field.
 */
export function isStandingWarningRow(item: Pick<Item, 'kind' | 'toolName'>): boolean {
  return item.kind === 'notification' && STANDING_WARNING_KINDS.has(item.toolName ?? '');
}

const WARNING_KINDS: ReadonlySet<string> = new Set([
  ...STANDING_WARNING_KINDS,
  'warning',
  'deprecation_notice',
  'model_verification',
  'model_refusal_fallback',
  'transcript_mirror_degraded',
  // The messages run only after a Codex upgrade, so the row is a standing
  // request for action, not chatter.
  'codex_queue_unsupported',
  // Unresolved until the thread is reopened: the user needs to know a
  // message they sent is in limbo, not read it as a passing note.
  'codex_queue_unreconciled',
  // A denial is user-facing state, not chatter: the tool did not run and
  // nothing else on the timeline says why.
  'permission_denied',
]);

/**
 * Whether a notification of `kind` is a warning, not chatter. Triage
 * writes a warning's kind as both `meta.kind` and the row's tool name, so
 * a count of rows the pane does not hold answers from the tool name.
 */
export function isWarningNotificationKind(kind: string): boolean {
  return WARNING_KINDS.has(kind);
}

/** What a kind's row says when the row carries no summary of its own. */
const FALLBACK_LINES: Record<string, string | undefined> = {
  session_died: 'Provider session ended',
  [ABANDONED_BLOCKS_NOTIFICATION_KIND]: 'Discarded by Claude after a stalled response',
};

/** The row's one line: its summary, else what its kind says by default. */
export function notificationLine(item: Item, kind = notificationKindOf(item)): string {
  return item.summary || FALLBACK_LINES[kind] || 'Provider notification';
}
