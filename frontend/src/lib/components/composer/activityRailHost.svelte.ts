// Host-side state for the ActivityRail: the background-tasks, wake and
// agents controllers, the shared 1Hz clock, and the rail's visibility
// predicate. Owned by the
// HOST (Composer), not the rail, because visibility is load-bearing
// geometry there: the composer mounts the rail iff `railVisible` and
// renders its transparent height-reservation spacer as the exact
// complement, so exactly one of the two holds the row at all times and
// the composer's measured height — and the timeline's padding-bottom it
// drives via --composer-height — stays constant across turn
// start/complete, background-task end, and every other rail transition;
// the last message never jumps. Both branches flip in the same reactive
// flush, so there is no 1-frame double-height blip either. Do not
// re-derive "is the rail showing" anywhere else.
//
// The Background tray's totals are summed once here (`tray`): the rail's
// toggle and body and the visibility predicate all read that sum, so a
// tray contributor counts in all three or none.
//
// Must be called from component init context (the clock uses runes).
// `mount()` subscribes the controller's event listeners; call it from the
// host's `onMount` and dispose the return value in `onDestroy`.

import type { ThreadPane } from '../../stores/thread.svelte';
import { getActiveTurn, isThreadWorking } from '../../stores/threadStatuses.svelte';
import { isCompactLayout } from '../../stores/layoutMode.svelte';
import { getSettings } from '../../stores/settings.svelte';
import { UsageQuery } from '../../stores/bindings';
import { createUsageStats, type UsageStats } from '../../stores/usageQuery.svelte';
import { hasCompactRailMeters, usageChipVisible } from './composerTelemetry';
import {
  createSharedNowClock,
  type SharedNowClock,
} from '../chat/useRunningElapsed.svelte';
import {
  createBackgroundController,
  type BackgroundController,
} from './activityRailBackground.svelte';
import { createWakeController, type WakeController } from './activityRailWakes.svelte';
import { createAgentController, type AgentController } from './activityRailAgents.svelte';
import { createWorkflowController, type WorkflowController } from './activityRailWorkflows.svelte';

/** The Background tray's totals over every contributor. */
export interface ActivityRailTraySummary {
  /** Rows the toggle counts. */
  readonly count: number;
  /** Rows doing work now: the toggle's pulse. */
  readonly runningCount: number;
  /** Rows shown as running, standing watches included: the body's
   *  `N running`. */
  readonly runningRowCount: number;
  /** Rows a human must unblock: the toggle's attention tint. */
  readonly attentionCount: number;
}

export interface ActivityRailHost {
  readonly bg: BackgroundController;
  /** The thread's loops, watches and reminders, listed in the same tray. */
  readonly wakes: WakeController;
  /** The workflow runs the thread started bound to itself, listed in the
   *  same tray. */
  readonly workflows: WorkflowController;
  /** The threads this thread is waiting on and the messages queued for it
   *  by other agents: the Agents segment. */
  readonly agents: AgentController;
  /** The Background tray's totals over `bg`, `wakes` and `workflows`. */
  readonly tray: ActivityRailTraySummary;
  readonly clock: SharedNowClock;
  /** The thread's lifetime usage, fetched only under compact, where the
   *  rail carries the usage chip; the chip renders from this same query. */
  readonly usage: UsageStats;
  readonly railVisible: boolean;
  /** Subscribe the background and agents controllers; returns a
   *  disposer. */
  mount(): () => void;
}

export function createActivityRailHost(
  getPane: () => ThreadPane,
  /** Whether a pending user-input request is being shown (the rail's
   *  "Input requested" chip). Mirrors the `inputRequest` prop the host
   *  passes to the rail. */
  hasInputRequest: () => boolean,
): ActivityRailHost {
  // `bg` captures `clock` lazily; its deriveds first evaluate at render,
  // after both exist. Clock ownership mirrors what the rail renders: the
  // working elapsed label (suppressed while an input request blocks the
  // turn) and the background body's elapsed labels + completion-retention
  // prune.
  const bg = createBackgroundController(getPane, () => clock.now);
  const wakes = createWakeController(getPane);
  const workflows = createWorkflowController(getPane);
  const agents = createAgentController(getPane, () => clock.now);
  const trayCount = $derived(bg.count + wakes.count + workflows.count);
  const trayRunningCount = $derived(bg.runningCount + wakes.runningCount + workflows.runningCount);
  const trayRunningRowCount = $derived(bg.runningCount + wakes.runningRowCount + workflows.runningCount);
  const tray: ActivityRailTraySummary = {
    get count() { return trayCount; },
    get runningCount() { return trayRunningCount; },
    get runningRowCount() { return trayRunningRowCount; },
    get attentionCount() { return workflows.attentionCount; },
  };

  // The Agents body's elapsed labels need the clock while it is open, and a
  // settled row's linger needs it until the row leaves.
  const clock = createSharedNowClock(() => {
    const wantsClockForWorking =
      getActiveTurn(getPane().threadId) !== null && !hasInputRequest();
    const wantsClockForBackground =
      (getPane().activityRailBackgroundOpen && tray.count > 0) || bg.hasPendingCompletion;
    const wantsClockForAgents =
      (getPane().activityRailAgentsOpen && agents.shown > 0) || agents.hasPendingSettled;
    return wantsClockForWorking || wantsClockForBackground || wantsClockForAgents;
  });

  // Under compact the rail also carries the thread's meters and usage chip
  // (the workspace strip does not mount there), so it shows whenever either
  // has something to display: a visible rate-limit/context meter, a lifetime
  // bucket matching the token/cost toggles, or the error the chip reports in
  // its place. The host owns the query so the predicate and the chip read one
  // fetch; on desktop the query is null and never runs.
  const usage = createUsageStats(() => {
    const threadId = getPane().threadId;
    if (!isCompactLayout() || !threadId) return null;
    return new UsageQuery({ threadId });
  });
  const hasSpend = $derived(usageChipVisible(usage, getSettings()));
  const hasCompactMeters = $derived(isCompactLayout() && hasCompactRailMeters(getPane()));

  const railVisible = $derived(
    hasInputRequest() ||
      isThreadWorking(getPane().threadId) ||
      getPane().liveTodo !== null ||
      tray.count > 0 ||
      agents.shown > 0 ||
      hasSpend ||
      hasCompactMeters,
  );

  return {
    get bg() { return bg; },
    get wakes() { return wakes; },
    get workflows() { return workflows; },
    get agents() { return agents; },
    get tray() { return tray; },
    get clock() { return clock; },
    get usage() { return usage; },
    get railVisible() { return railVisible; },
    mount: () => {
      const disposeBg = bg.mount();
      const disposeAgents = agents.mount();
      return () => {
        disposeBg();
        disposeAgents();
      };
    },
  };
}
