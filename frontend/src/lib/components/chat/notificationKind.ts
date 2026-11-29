// A notification row's kind and whether it reads as a warning. Shared by
// the row and by the header of an activity run that holds only that row,
// so the two cannot disagree about which notices are warnings.

import type { Item } from '../../types/models';
import { parseJsonObject } from '../../utils/parseJsonObject';

/** The row's notification kind: `meta.kind`, else its tool name. */
export function notificationKindOf(item: Item, meta = parseJsonObject(item.meta)): string {
  return typeof meta?.kind === 'string' ? meta.kind : item.toolName || '';
}

const WARNING_KINDS: ReadonlySet<string> = new Set([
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

/** Whether a notification of `kind` is a warning, not chatter. */
export function isWarningNotificationKind(kind: string): boolean {
  return WARNING_KINDS.has(kind);
}
