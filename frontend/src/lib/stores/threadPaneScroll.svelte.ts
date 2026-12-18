// A pane marks structural appends before the list flush, arms warm-up
// and hands navigation to its mounted timeline. Only the controller
// and list receive the resulting geometry and move the viewport.

import type {
  PaneScrollController,
  ScrollToItemOptions,
  ScrollToItemRequest,
  ScrollToItemWithdrawal,
} from './threadPaneShared';

export interface ThreadPaneScrollOptions {
  /** The pane's `loading` flag — a switch+load settle is a restore, not an append. */
  getLoading(): boolean;
  /** Discard navigation requested before a thread switch or clear. */
  getSwitchGeneration(): number;
  /** Rows currently in the loaded window (the warm-up gate's empty-pane test). */
  getItemCount(): number;
  /** Stamp the pane's live-content latch. */
  stampLiveContent(): void;
}

export interface ThreadPaneScroll {
  /**
   * Registered scroll controller for this pane. Read by surfaces that
   * need to suspend auto-follow during a gesture. Call
   * `pause = pane.scrollController?.pauseAutoScroll()`
   * on pointerdown and `pause?.()` on pointerup/cancel — the lease is
   * idempotent so a stray double-release is safe.
   */
  readonly controller: PaneScrollController | null;
  /** MessageTimeline calls this on mount. */
  attach(controller: PaneScrollController): void;
  detach(controller: PaneScrollController): void;
  /** The pending scroll-to-item request, null when none is pending. */
  readonly scrollToItemRequest: ScrollToItemRequest | null;
  requestScrollToItem(itemID: string, options?: ScrollToItemOptions): void;
  /**
   * Clear the pending request and return its item id. Null when nothing
   * is pending or the request is stale (the pane switched, cleared or
   * reloaded since it was made).
   */
  takeScrollToItemRequest(): string | null;
  /** The latest withdrawal, for the timeline that took the request. */
  readonly scrollToItemWithdrawal: ScrollToItemWithdrawal | null;
  /**
   * End `owner`'s request: an untaken one is dropped, and a timeline that
   * took one supersedes its navigation if it is still the current one.
   */
  withdrawScrollToItem(owner: object): void;
  armStructuralSpring(): boolean;
  armInitialSliceWarmup(): boolean;
  armLiveContentAppendSpring(): void;
}

export function createThreadPaneScroll(
  options: ThreadPaneScrollOptions,
): ThreadPaneScroll {
  /**
   * The scroll-to-item intent. Scroll side effects are DOM operations that
   * do not live on the store, so the store holds the request and the
   * timeline that can perform it takes it. Take-once: a remounted or
   * second consumer cannot replay a request another one already ran.
   */
  let scrollToItemRequest: ScrollToItemRequest | null = $state.raw(null);
  let scrollToItemWithdrawal: ScrollToItemWithdrawal | null = $state.raw(null);

  /**
   * Live registration slot for the timeline's sticky-bottom controller.
   * MessageTimeline registers its controller on mount so external surfaces
   * (inspector panels, resizable panes) can acquire a `pauseAutoScroll()` lease while a
   * gesture is in flight, preventing auto-follow from yanking the view
   * mid-drag. The factory only knows about the minimal surface
   * (`PaneScrollController`) — it never depends on the virtualizer or the DOM
   * controller's full type, so the contract stays cheap to honour.
   */
  // `raw`, and load-bearing: a plain `$state` PROXIES the controller on
  // assignment, so the object the pane hands back is never `===` the one that
  // registered. Every identity check against it silently fails —
  // `detach`'s "is this still mine" guard never matched, so the
  // slot was never cleared and a torn-down controller (and through it the whole
  // detached timeline subtree) stayed reachable from the pane for as long as the
  // pane lived. A controller is a handle, not reactive data: nothing reads
  // through it, and every consumer re-reads the slot itself.
  let scrollController: PaneScrollController | null = $state.raw(null);

  // Arm before the flush, including reveal releases and post-turn
  // appends. The list reports growth and position shifts after its
  // rows commit. A switch still loading its first slice is a restore.
  function armStructuralSpring(): boolean {
    if (!scrollController || options.getLoading()) return false;
    scrollController.markStructuralContentPending();
    return true;
  }

  /**
   * Re-close the warm-up gate for the rows an initial slice just merged
   * into an empty pane. See `PaneScrollController.armWarmup` for why the
   * switch-edge arm alone does not survive the fetch, and
   * `armStructuralSpring` above for the same synchronous-with-the-data
   * ordering contract.
   *
   * Returns whether the gate was re-armed (the cold-load trace records
   * it — a fetch that mounted rows without re-arming is this defect
   * regressing).
   *
   * Gate: nothing mounted (`items` still empty — a genuinely empty
   * thread). There is no cascade to hide, and holding the gate closed
   * would sync-pin the first streamed tokens instead of gliding them and
   * leave the pane behind an empty 2.5s failsafe. Empty panes stay
   * visible, exactly as the placeholder→materialized path already treats
   * them.
   */
  function armInitialSliceWarmup(): boolean {
    if (options.getItemCount() === 0) return false;
    const controller = scrollController;
    if (!controller) return false;
    controller.armWarmup();
    return true;
  }

  // The structural mark covers the first delivery. The live stamp
  // keeps the spring ready for the preview and markdown that follow.
  function armLiveContentAppendSpring(): void {
    if (armStructuralSpring()) options.stampLiveContent();
  }

  return {
    get controller() {
      return scrollController;
    },
    attach(controller: PaneScrollController): void {
      scrollController = controller;
    },
    detach(controller: PaneScrollController): void {
      if (scrollController === controller) scrollController = null;
    },
    get scrollToItemRequest() {
      return scrollToItemRequest;
    },
    /**
     * Publish a scroll-to-item intent for the MessageTimeline to take.
     * Consumers call this instead of reaching into the timeline directly,
     * which keeps DOM operations inside the component that owns the scroll
     * container and lets the pane load the target's window first. A newer
     * request replaces an untaken one.
     */
    requestScrollToItem(itemID: string, request?: ScrollToItemOptions): void {
      if (!itemID) return;
      scrollToItemRequest = {
        itemId: itemID,
        switchGeneration: options.getSwitchGeneration(),
        mark: request?.mark === true,
        owner: request?.owner ?? null,
      };
    },
    get scrollToItemWithdrawal() {
      return scrollToItemWithdrawal;
    },
    withdrawScrollToItem(owner: object): void {
      if (scrollToItemRequest?.owner === owner) scrollToItemRequest = null;
      scrollToItemWithdrawal = { owner, seq: (scrollToItemWithdrawal?.seq ?? 0) + 1 };
    },
    takeScrollToItemRequest(): string | null {
      const request = scrollToItemRequest;
      if (!request) return null;
      scrollToItemRequest = null;
      return request.switchGeneration === options.getSwitchGeneration() ? request.itemId : null;
    },
    armStructuralSpring,
    armInitialSliceWarmup,
    armLiveContentAppendSpring,
  };
}
