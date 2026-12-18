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
  /** While loading, the pane restores the existing conversation. */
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
  armInitialSliceWarmup(): boolean;
  armLiveContentAppendSpring(): void;
}

export function createThreadPaneScroll(
  options: ThreadPaneScrollOptions,
): ThreadPaneScroll {
  // The mounted timeline takes a request once, even across remounts.
  let scrollToItemRequest: ScrollToItemRequest | null = $state.raw(null);
  let scrollToItemWithdrawal: ScrollToItemWithdrawal | null = $state.raw(null);

  // A teardown may arrive after the replacement has attached. Keep
  // identity intact so detach only releases its own controller.
  let scrollController: PaneScrollController | null = $state.raw(null);

  // Arm synchronously so the list's first geometry delivery can glide.
  // The live stamp also covers later preview and Markdown measurements.
  function armLiveContentAppendSpring(): void {
    if (!scrollController || options.getLoading()) return;
    scrollController.markStructuralContentPending();
    options.stampLiveContent();
  }

  // A slow fetch can outlast the warm-up started on switch. Re-arm
  // for the first slice only if it actually has rows to measure.
  function armInitialSliceWarmup(): boolean {
    if (options.getItemCount() === 0) return false;
    const controller = scrollController;
    if (!controller) return false;
    controller.armWarmup();
    return true;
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
    armInitialSliceWarmup,
    armLiveContentAppendSpring,
  };
}
