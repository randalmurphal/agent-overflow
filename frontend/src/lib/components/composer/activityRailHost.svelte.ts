// Host-side state for the ActivityRail: the background-tasks, wake and
// agents controllers, the shared 1Hz clock, and the rail's visibility
// predicate. Desktop reserves one row when idle to keep timeline padding
// stable across turns. Compact reclaims that space.
//
// The Background tray's totals are summed once here (`tray`): the rail's
// toggle and body and the visibility predicate all read that sum, so a
// tray contributor counts in all three or none.
//
// Must be called from component init context (the clock uses runes).
// `mount()` subscribes the controller's event listeners; call it from the
// host's `onMount` and dispose the return value in `onDestroy`.

import { pendingItemEventsSettled } from '../../stores/itemEventSettlement';
import { isCompactLayout } from '../../stores/layoutMode.svelte';
import { createLifetime } from '../../utils/lifetime';
import { motionReduced } from '../../utils/reducedMotion';
import type { ThreadPane } from '../../stores/thread.svelte';
import { getActiveTurn, isThreadWorking } from '../../stores/threadStatuses.svelte';
import {
  createSharedNowClock,
  type SharedNowClock,
} from '../chat/useRunningElapsed.svelte';
import {
  createBackgroundController,
  type BackgroundController,
} from './activityRailBackground.svelte';
import { releaseAfterRowLayout } from './composerClearance';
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
  readonly railVisible: boolean;
  readonly reserveOnCompact: boolean;
  watchReserve(el: HTMLElement): (() => void) | void;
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

  const railVisible = $derived(
    hasInputRequest() ||
      (!getPane().sendAwaitingConfirmation && isThreadWorking(getPane().threadId)) ||
      getPane().liveTodo !== null ||
      tray.count > 0 ||
      agents.shown > 0,
  );

  // The strip can close before the last queued row reaches the timeline.
  // Keep its space for one layout on any compact close, including a tray
  // with nothing queued. Instant pinning reclaims it once at rest.
  let reservedThread = $state<string | null>(null);
  const revealing = $derived(getPane().revealBoundary !== null);
  function release() { reservedThread = null; }

  $effect(() => {
    const threadId = isCompactLayout() ? getPane().threadId : null;
    if (!threadId || railVisible) {
      reservedThread = threadId;
      return;
    }
    if (reservedThread !== threadId) {
      release();
      return;
    }
    if (revealing) return;
    return releaseAfterRowLayout(() => {
      if (!revealing) release();
    }, pendingItemEventsSettled());
  });

  // During a glide the timeline can absorb the strip before the reveal
  // finishes. Without measured room, wait for the normal release above.
  function watchReserve(el: HTMLElement) {
    if (!revealing || motionReduced()) return;
    const wait = getPane().scrollController?.whenBottomSpaceAvailable;
    if (!wait) return;
    const life = createLifetime();
    let cancel: (() => void) | undefined;
    life.observe(new ResizeObserver(([entry]) => {
      cancel?.();
      const height = entry.borderBoxSize[0]?.blockSize;
      if (height) cancel = life.add(wait(Math.ceil(height), release));
    }), el, { box: 'border-box' });
    return life.dispose;
  }

  return {
    watchReserve,
    get reserveOnCompact() { return reservedThread !== null && reservedThread === getPane().threadId; },
    get bg() { return bg; },
    get wakes() { return wakes; },
    get workflows() { return workflows; },
    get agents() { return agents; },
    get tray() { return tray; },
    get clock() { return clock; },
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
