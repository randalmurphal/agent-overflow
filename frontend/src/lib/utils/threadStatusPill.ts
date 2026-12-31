// Pure classification for the thread-row status signal and unread state.
//
// The sidebar shows NO status text (ruling 2026-09-02): a state is told
// apart by its dot (color, filled or hollow, pulsing or still), by the
// row glow for a provider blocked on the user, and by a thin row ring for
// the "needs your attention" states (Completed, Plan Ready, an agent's
// attention flag). `label`
// is the accessible name and tooltip only. The palette picker reads the
// same record; the pane header line (components/panes/paneHeaderLine.ts)
// maps the same live statuses to a color of its own.
//
// Keep this file free of Svelte imports so its behaviour stays
// table-drivable from unit tests.

import type { AttentionKind, Thread, ThreadAttention, ThreadLiveStatus } from '../types/models';

export interface ThreadStatusPill {
  /** Accessible name and tooltip of the dot. Never rendered as text. */
  label: string;
  /** Tailwind classes applied to the leading dot. */
  dotClass: string;
  /**
   * Optional inset ring on the row shell: the attention states a user has
   * to act on or read (Completed, Plan Ready). The cursor ring wins over
   * it in the row. `undefined` → no ring.
   */
  ringClass?: string;
  /** True when the dot should animate (running / awaiting input). */
  pulse: boolean;
  /**
   * Optional utility class applied to the row's outer container. Used
   * for the pulsing glow-ring around pending-approval / awaiting-input
   * rows so the sidebar can catch the user's attention when the
   * provider is blocked on them. `null` / undefined → no glow.
   * Defined in app.css (`.status-glow-warning`, `.status-glow-info`).
   */
  glowClass?: string;
}

export interface EffectiveThreadStatusOptions {
  /**
   * Suppress the durable interrupted fallback while the backend live-state
   * snapshot is in flight. A backend of this build sets hasIncompleteTurn
   * only for an interruption its newest turn row recorded, but an older
   * paired build also sets it for an open turn the user has not read, which
   * is a running turn. No capability tells the two apart, so the guard
   * applies to every backend: until the snapshot lands, such a row does not
   * read as Interrupted.
   */
  suppressDurableInterrupted?: boolean;
}

const RUNNING_SUCCESS = {
  dotClass: 'bg-success',
  pulse: true,
} as const;

/**
 * hasUnread returns true when the thread has activity the user hasn't
 * seen yet. The activity clock is the latest completed turn, not broad
 * thread updatedAt; metadata-only changes should not show "Completed".
 * Null `lastReadAt` counts as read so pre-migration rows don't all light up
 * on first deploy.
 */
export function hasUnread(thread: Pick<Thread, 'lastReadAt' | 'latestTurnCompletedAt'>): boolean {
  if (thread.latestTurnCompletedAt == null) return false;
  if (thread.lastReadAt == null) return false;
  return thread.latestTurnCompletedAt > thread.lastReadAt;
}

/**
 * pendingAttention is the attention flag the thread's agent raised that the
 * user has not read since (a post's needs), or null. A read of the thread
 * clears it the way it clears Completed. Unlike a completion, a flag on a
 * row never tracked is pending: no legacy row carries one.
 */
export function pendingAttention(thread: Pick<Thread, 'lastReadAt' | 'attention'>): ThreadAttention | null {
  const attention = thread.attention;
  if (!attention) return null;
  if (thread.lastReadAt != null && attention.at <= thread.lastReadAt) return null;
  return attention;
}

/**
 * owesRead reports whether the thread holds something its next read
 * clears: a completion or an attention flag the user has not read.
 */
export function owesRead(thread: Pick<Thread, 'lastReadAt' | 'latestTurnCompletedAt' | 'attention'>): boolean {
  return hasUnread(thread) || pendingAttention(thread) !== null;
}

/**
 * Each attention kind as the sidebar and pane header show it. `label` is
 * the phrase a dot and a pane header say, and the body of the kind's
 * notification (internal/notify attentionBody), so all three read alike;
 * `name` is the short word on the row's attention line.
 */
export const ATTENTION_KINDS: Record<AttentionKind, {
  label: string;
  name: string;
  textClass: string;
} & Pick<ThreadStatusPill, 'dotClass' | 'ringClass'>> = {
  decision: {
    label: 'Needs your decision', name: 'Decision', textClass: 'text-info',
    dotClass: 'bg-info', ringClass: 'ring-1 ring-inset ring-info/40',
  },
  review: {
    label: 'Ready for your review', name: 'Review', textClass: 'text-accent',
    dotClass: 'bg-accent', ringClass: 'ring-1 ring-inset ring-accent/40',
  },
  problem: {
    label: 'Hit a problem that needs you', name: 'Problem', textClass: 'text-warning',
    dotClass: 'bg-warning', ringClass: 'ring-1 ring-inset ring-warning/40',
  },
};

/**
 * The kind of a flag as this UI knows it. The backend accepts only these
 * kinds, so another one comes from a newer backend, and it reads as a
 * decision: the kind that asks the most of the user.
 */
export function attentionKindOf(attention: ThreadAttention): AttentionKind {
  return Object.hasOwn(ATTENTION_KINDS, attention.kind) ? attention.kind : 'decision';
}

/**
 * Live events win first. When no live event is present, durable Thread-row
 * projections restore boot-time status for a failed worktree setup, failed
 * and interrupted turns, and actionable plans.
 *
 * The early return on a non-idle live status is what makes "setup-failed must
 * never mask error / pending-approval / awaiting-input" structural rather than
 * a matter of ordering below: a thread whose provider is blocked on the user
 * reports that, whatever its worktree's provisioning state is.
 *
 * Among the durable fallbacks, setup-failed goes first. It is the only one
 * naming a concrete failure with a repair the user has to run. Failed comes
 * before Interrupted in the same order the live registry keeps them; both
 * are cleared by the next turn, and Plan Ready is informational.
 */
export function resolveEffectiveThreadStatus(
  thread: Pick<Thread, 'hasIncompleteTurn' | 'hasFailedTurn' | 'hasActionableProposedPlan' | 'worktreeSetupState'>,
  liveStatus: ThreadLiveStatus,
  options: EffectiveThreadStatusOptions = {},
): ThreadLiveStatus {
  if (liveStatus !== 'idle') return liveStatus;
  if (thread.worktreeSetupState === 'failed') return 'setup-failed';
  if (thread.hasFailedTurn) return 'error';
  if (thread.hasIncompleteTurn && !options.suppressDurableInterrupted) return 'interrupted';
  if (thread.hasActionableProposedPlan) return 'plan-ready';
  return 'idle';
}

/**
 * resolveThreadStatusPill picks the right pill for a row. Returns
 * `null` when the row should show nothing more than its title + time
 * (the common idle case). Resolution order:
 *   1. error            → "Failed"
 *   2. pending-approval → "Pending approval" (blocking tool permission)
 *   3. awaiting-input   → "Awaiting input" (agent asking a question)
 *   4. running          → mode-aware (Planning / Working), or
 *                         "Waiting on <agent>" for a worker whose prompts
 *                         went to its standing agent (`waitingOn`)
 *   5. setup-failed     → "Setup Failed" (worktree setup recipe did not finish)
 *   6. plan-ready       → "Plan ready" (settled plan awaiting accept/edit/reject)
 *   7. interrupted      → "Interrupted" (prior app closed mid-turn)
 *   8. idle + flagged   → the attention kind and the agent's reason
 *   9. idle + unread    → "Completed"
 *  10. idle + read      → null (no pill)
 *
 * Visual grammar, with no text to lean on: running / completed are
 * success green (pulsing while running); awaiting-input is info blue and
 * pending-approval amber, both pulsing with a row glow; failed is red;
 * setup-failed is a filled amber dot and interrupted a hollow one;
 * plan-ready is the accent. An attention flag takes its kind's colour,
 * info blue for a decision, the accent for a review and amber for a
 * problem. Completed, plan-ready and a flag add the row ring.
 */
export function resolveThreadStatusPill(
  thread: Pick<Thread, 'mode' | 'lastReadAt' | 'latestTurnCompletedAt' | 'attention'>,
  liveStatus: ThreadLiveStatus,
  waitingOn = '',
): ThreadStatusPill | null {
  if (liveStatus === 'error') {
    return {
      label: 'Failed',
      dotClass: 'bg-error',
      pulse: false,
    };
  }
  if (liveStatus === 'pending-approval') {
    return {
      label: 'Pending Approval',
      dotClass: 'bg-warning',
      pulse: true,
      glowClass: 'status-glow-warning',
    };
  }
  if (liveStatus === 'awaiting-input') {
    return {
      label: 'Awaiting Input',
      dotClass: 'bg-info',
      pulse: true,
      glowClass: 'status-glow-info',
    };
  }
  if (liveStatus === 'running') {
    // A worker whose question went to the standing agent that spawned it
    // is working, not waiting on the user: no glow.
    if (waitingOn) return { label: `Waiting on ${waitingOn}`, ...RUNNING_SUCCESS };
    return { label: thread.mode === 'plan' ? 'Planning' : 'Working', ...RUNNING_SUCCESS };
  }
  if (liveStatus === 'setup-failed') {
    // Warning, not error: the thread and its worktree are usable — the agent
    // can even repair the setup itself. Red is reserved for a turn that
    // actually failed. No glow: nothing is blocked waiting on the user.
    return {
      label: 'Setup Failed',
      dotClass: 'bg-warning',
      pulse: false,
    };
  }
  if (liveStatus === 'plan-ready') {
    return {
      label: 'Plan Ready',
      dotClass: 'bg-accent',
      pulse: false,
      ringClass: 'ring-1 ring-inset ring-accent/40',
    };
  }
  if (liveStatus === 'interrupted') {
    return {
      label: 'Interrupted',
      // Hollow: same amber as Setup Failed, and with no text the fill is
      // the only thing that tells a stopped turn from a broken worktree.
      dotClass: 'border border-warning bg-transparent',
      pulse: false,
    };
  }
  // idle
  const attention = pendingAttention(thread);
  if (attention) {
    const { label, dotClass, ringClass } = ATTENTION_KINDS[attentionKindOf(attention)];
    return { label: `${label}: ${attention.reason}`, dotClass, ringClass, pulse: false };
  }
  if (hasUnread(thread)) {
    return {
      label: 'Completed',
      dotClass: 'bg-success',
      pulse: false,
      ringClass: 'ring-1 ring-inset ring-success/40',
    };
  }
  return null;
}

/**
 * Whether a reachable thread is waiting on the user to act: a blocking tool
 * approval, a clarifying question, an actionable plan, or an unread attention
 * flag. A worker waiting on its standing agent has `liveStatus === 'running'`,
 * so it is not counted here.
 */
export function threadWaitsOnYou(
  thread: Pick<Thread, 'lastReadAt' | 'attention'>,
  liveStatus: ThreadLiveStatus,
): boolean {
  if (liveStatus === 'pending-approval' || liveStatus === 'awaiting-input' || liveStatus === 'plan-ready') {
    return true;
  }
  return liveStatus === 'idle' && pendingAttention(thread) !== null;
}

/**
 * The pill for a status last reported by a computer this client cannot
 * reach right now: the same status and colour, without the motion that
 * says it is live, labelled with the computer it came from. The status is
 * corrected when the computer reconnects. Built where the status is read,
 * so it keeps its attribution wherever it is shown (a parent row, a
 * project rollup).
 */
export function lastKnownThreadStatusPill(pill: ThreadStatusPill | null, machineName: string): ThreadStatusPill | null {
  if (!pill) return pill;
  return {
    ...pill,
    pulse: false,
    glowClass: undefined,
    label: `Last known: ${pill.label}. ${machineName || 'Its computer'} is unreachable`,
  };
}
