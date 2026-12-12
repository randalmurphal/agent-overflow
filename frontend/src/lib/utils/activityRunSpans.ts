// Activity-run membership over a flat list of ROWS, which is the form the
// server classifies in (docs/architecture/timeline-window-pages.md §1).
//
// `activityRunGrouping.ts` groups projected NODES — a read group or a
// subagent card is one row standing for several items — because that is
// what renders. The data layer needs the same rule over physical rows:
// matching a server stub to the members a pane holds, deciding whether a
// pushed row falls inside a held run, and shedding a run's older members
// are all statements about items, not about nodes. Keeping both readings
// of one rule here rather than re-deriving membership from a projection
// is also what lets the shared fixture
// (`src/test/fixtures/activityRunVectors.json`) run without one.

import type { Item } from '../types/models';
import type { TimelineSelection } from '../../../bindings/agent-overflow/internal/store/models';
import { RAIL_EXEMPT_PAYLOAD_KINDS, RAIL_LEAF_KINDS } from './timelineRail';
import { isAgentMessageItem } from './agentMessage';
import { isPostsFoldedMember } from './postsRows';
import { isStandingWarningRow } from './notificationKind';

/** Eligible direct rows of the selected transcript; mirrors the store filter. */
export function isWindowedTimelineRow(item: Item, selection: TimelineSelection = {}): boolean {
  if ((item.parentId ?? '') !== (selection.scopeRootId ?? '')) return false;
  if (selection.tools && !['tool_call', 'tool_completion', 'terminal_interaction'].includes(item.kind)) return false;
  return !(item.kind === 'notification' && item.toolName === 'plan_update');
}

/**
 * A rail row: the kinds that sit on the activity rail, minus the payload
 * kinds that break out of it into a full-width card. Mirrors
 * `timelineNodeHasRail` for a leaf, which is the predicate
 * `activityRunGrouping.ts` applies to every node it wraps.
 */
export function isActivityRailRow(item: Item): boolean {
  return RAIL_LEAF_KINDS.has(item.kind)
    && !RAIL_EXEMPT_PAYLOAD_KINDS.has(item.payloadKind ?? '');
}

/**
 * A row that is a run member on sight, wherever it lands: a rail row, an
 * agent message (`isAgentMessageItem`: a message the app wrote into the
 * thread for an agent, such as another thread's reply or request, a wake,
 * a reminder, a loop or a watch), a `notification` other than a standing
 * warning (`isStandingWarningRow`), or a posts turn's
 * folded model output (`isPostsFoldedMember`: its prose and generated
 * images, which are not what it posted). Agent messages and notifications
 * are activity the reader did not write and the model did not say, so
 * they group exactly as a tool row does. None of them sits on the rail
 * (`timelineRail.ts`). The store's twin is `activityScanRow.isMember`.
 */
export function isActivityRunMemberRow(item: Item): boolean {
  return isActivityRailRow(item) || (item.kind === 'notification' && !isStandingWarningRow(item))
    || isAgentMessageItem(item) || isPostsFoldedMember(item);
}

/**
 * One maximal run over a contiguous stretch of rows, in timeline order.
 * `items` is every physical member the caller's list holds; `firstItemId`
 * and `lastItemId` are that stretch's edges, which are the RUN's edges
 * only when the caller holds the whole run.
 */
export interface ActivityRunSpan {
  firstItemId: string;
  lastItemId: string;
  items: Item[];
}

/**
 * Group visible top-level rows into maximal activity runs.
 *
 * A run is a maximal consecutive stretch of members
 * (`isActivityRunMemberRow`). Anything else ends the run. Rows a history
 * page would not return (subagent children, `plan_update` notifications)
 * are skipped without breaking a run: they are not part of any page's
 * range, so they cannot split one.
 *
 * Pure, and allocation-proportional to the runs found rather than to the
 * input: a prose-only window allocates one empty array.
 */
export function groupActivityRunSpans(
  items: readonly Item[],
  includes: (item: Item) => boolean = isWindowedTimelineRow,
): ActivityRunSpan[] {
  const spans: ActivityRunSpan[] = [];
  let open: ActivityRunSpan | null = null;
  for (const item of items) {
    if (!includes(item)) continue;
    if (isActivityRunMemberRow(item)) {
      if (open === null) {
        open = { firstItemId: item.id, lastItemId: item.id, items: [item] };
        spans.push(open);
      } else {
        open.items.push(item);
        open.lastItemId = item.id;
      }
      continue;
    }
    open = null;
  }
  return spans;
}
