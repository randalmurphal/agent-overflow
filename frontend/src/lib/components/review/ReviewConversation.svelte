<script lang="ts">
  import { onDestroy, untrack } from 'svelte';
  import ChatMarkdown from '../chat/ChatMarkdown.svelte';
  import ReviewAvatar from './ReviewAvatar.svelte';
  import ReviewConversationCommits from './ReviewConversationCommits.svelte';
  import ReviewConversationThread from './ReviewConversationThread.svelte';
  import ReviewHeldReplies from './ReviewHeldReplies.svelte';
  import ReviewPRCommentField from './ReviewPRCommentField.svelte';
  import { EMPTY_PATH_REFS } from '../../utils/pathLinkify';
  import { requestReaderJump, watchReaderJumps } from '../../utils/scroll/readerInput';
  import { shiftWithContent } from '../../utils/scroll/ledger';
  import { createMeasuredScrollLayout } from '../../utils/scroll/layout';
  import { relativeTime } from '../../utils/format';
  import { REVIEW_JUMP_PULSE_MS } from '../../utils/reviewJumpPulse';
  import { visibleBody } from '../../utils/reviewComments';
  import { authorDisplayName } from '../../utils/reviewIdentity';
  import { READINESS_PILL_CLASS, reviewEventLabel, reviewEventTone } from '../../utils/reviewReadiness';
  import type { ConversationFeedAnchor, ConversationViewport } from '../../stores/reviewConversationFeed.svelte';
  import type { ReviewPaneState } from '../../stores/reviewPane.svelte';
  import { createLifetime } from '../../utils/lifetime';

  // The Conversation section's body: ONE chronological feed (newest
  // first) interleaving thread cards, review verdicts, forge events
  // (approvals, merges, draft flips, auto-merge) and commit pushes, the
  // forge's overview timeline made compact. Entries hang off one
  // vertical rail so the sequence reads at a glance; the avatar sits on
  // the rail and the card beside it. The store owns the feed: an entry
  // keeps its place and arrivals join at theirs. This component holds the
  // reader's place: while the section is scrolled or focus is inside it,
  // the entry at the top of the viewport stays put to the pixel across
  // arrivals and growth above it (WebKit has no `overflow-anchor`, so the
  // scroll is compensated here, for every engine alike). Under the feed:
  // the count Hide resolved hides, held replies whose thread is gone
  // (kept, to delete or keep out of the review) and the one "Comment…"
  // field. Above it, once, why the comments show no reactions when the
  // forge's read of them failed.

  interface Props {
    review: ReviewPaneState;
  }

  let { review }: Props = $props();

  // The feed while it is mounted. Plain: effects read it as of their run;
  // it is in place before the first of them.
  let rootEl: HTMLElement | undefined;
  let listEl: HTMLElement | undefined = $state();

  function holdRoot(node: HTMLElement): () => void {
    rootEl = node;
    return () => {
      rootEl = undefined;
    };
  }

  // The section's scroll body (ReviewResizableBody) wraps this feed.
  function scrollerOf(): HTMLElement | null {
    return rootEl?.parentElement ?? null;
  }

  function entryOf(id: string): HTMLElement | null {
    return listEl?.querySelector<HTMLElement>(`[data-feed-id="${CSS.escape(id)}"]`) ?? null;
  }

  interface CardPosition {
    el: Element;
    offset: number;
  }

  // Find the first card by binary search, then measure just the viewport.
  function capturePlace(scroller: HTMLElement, scrollTop: number, fixed?: CardPosition): ConversationViewport | null {
    const items = listEl?.children;
    if (!items?.length) return null;
    const { top, bottom } = scroller.getBoundingClientRect();
    let lo = 0;
    let hi = items.length - 1;
    while (lo < hi) {
      const mid = (lo + hi) >> 1;
      if (items[mid].getBoundingClientRect().bottom > top) hi = mid;
      else lo = mid + 1;
    }
    const cards = [];
    for (let i = lo; i < items.length; i++) {
      const el = items[i] as HTMLElement;
      const rect = el.getBoundingClientRect();
      if (i > lo && rect.top >= bottom) break;
      const id = el.dataset.feedId;
      if (!id) continue;
      // Keep the exact reference through rounded writes. Other cards
      // may have moved within the viewport since the previous layout.
      const measured = rect.top - top;
      const offset = fixed?.el === el && Math.abs(fixed.offset - measured) < 1 ? fixed.offset : measured;
      cards.push({ id, offset });
    }
    return cards.length ? { atTop: scrollTop <= layout.origin, cards } : null;
  }

  // Keep the top card while reading. On reopen its replies may have
  // folded, so prefer a card whose start was actually in view.
  function locatePlace(anchor: ConversationFeedAnchor, reopening = false): CardPosition | null {
    let partial: CardPosition | undefined;
    for (const card of anchor.cards) {
      const el = entryOf(card.id);
      if (!el) continue;
      const point = { el, offset: card.offset };
      if (!reopening || card.offset >= 0) return point;
      partial = point;
    }
    if (partial) return partial;

    // The whole visible range disappeared. Other cards above it may
    // also have gone, so locate the gap in the original order.
    const remaining = new Set(review.conversationFeed.map((item) => item.id));
    const start = anchor.order.indexOf(anchor.cards[0].id);
    const next = anchor.order.find((id, i) => i >= start && remaining.has(id));
    const el = next ? entryOf(next) : listEl?.lastElementChild;
    return el ? { el, offset: 0 } : null;
  }

  const layout = createMeasuredScrollLayout((scroller, delta, before) => {
    shiftWithContent(scroller, delta);
    // Translate only our correction. The reader's last step can reach
    // the DOM before its event and still belongs to the next measurement.
    if (layout.top !== null) layout.place(layout.top + (scroller.scrollTop - before));
  });

  function recordPlace(scroller: HTMLElement, top = scroller.scrollTop, fixed?: CardPosition): void {
    layout.place(top);
    review.setConversationAnchor(capturePlace(scroller, top, fixed));
    noteArrivalSeen(scroller);
  }

  // The chip goes once its newest arrival has been in view.
  function noteArrivalSeen(scroller: HTMLElement): void {
    const newest = review.conversationNewestArrivalId;
    const el = newest ? entryOf(newest) : null;
    if (!el) return;
    const view = scroller.getBoundingClientRect();
    const rect = el.getBoundingClientRect();
    if (rect.bottom > view.top && rect.top < view.bottom) review.acknowledgeConversationArrivals();
  }

  // Preserve changes above the reader, including travel the browser
  // has applied but has not reported in a scroll event yet.
  function holdPlace(): void {
    const scroller = scrollerOf();
    if (!scroller || !rootEl || layout.top === null) return;
    const top = scroller.scrollTop;
    const travel = layout.observe(top);
    const anchor = review.conversationAnchor;
    const held = top > layout.origin || rootEl.contains(document.activeElement);
    const point = held && anchor ? locatePlace(anchor) : null;
    if (!point) {
      recordPlace(scroller, top);
      return;
    }
    const offset = point.el.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
    const growth = offset - point.offset + travel;
    if (Math.abs(growth) >= 0.5) {
      const shift = layout.shift(rootEl, top, growth);
      if (shift !== null) shiftWithContent(scroller, shift);
    }
    recordPlace(scroller, scroller.scrollTop, travel === 0 ? point : undefined);
  }

  // Return the part the enclosing diff can expose. A card taller than
  // the section can only be read by scrolling the section itself.
  function revealInSection(scroller: HTMLElement, el: HTMLElement, align: 'start' | 'nearest'): HTMLElement {
    layout.settle();
    const view = scroller.getBoundingClientRect();
    const rect = el.getBoundingClientRect();
    if (align === 'start' || rect.top < view.top) scroller.scrollTop += rect.top - view.top;
    else if (rect.bottom > view.bottom) scroller.scrollTop += Math.min(rect.bottom - view.bottom, rect.top - view.top);
    if (layout.top !== null) recordPlace(scroller);
    return rect.height > view.height ? scroller : el;
  }

  // Work that needs the cards laid out: a markdown body reports its
  // height a flush after mount, and a resize observer's first notice comes
  // after the layout of every flush before the frame and before it
  // paints. A job outlives the effect that asked for it (the effect
  // re-runs when it consumes its request) and ends with the component, as
  // the jump pulse's timer does.
  const layoutJobs = createLifetime();
  onDestroy(layoutJobs.dispose);
  function afterLayout(job: () => void): void {
    const root = rootEl;
    if (!root) return;
    const life = layoutJobs.child();
    life.observe(new ResizeObserver(() => {
      life.dispose();
      job();
    }), root);
  }

  // Restore after the cards lay out. A staged jump owns the destination.
  $effect(() => {
    const scroller = scrollerOf();
    if (!scroller) return;
    const life = createLifetime();
    life.observe(new ResizeObserver((_entries, observer) => {
      observer.disconnect();
      if (!review.pendingConversationThreadId && !review.pendingConversationArrivalId) {
        const anchor = review.conversationAnchor;
        const point = anchor && !anchor.atTop ? locatePlace(anchor, true) : null;
        if (point) {
          scroller.scrollTop += point.el.getBoundingClientRect().top - scroller.getBoundingClientRect().top - point.offset;
        }
      }
      recordPlace(scroller);
    }), scroller);
    life.add(layout.attach(scroller));
    life.add(watchReaderJumps(scroller, ({ target, align }) => revealInSection(scroller, target, align)));
    const publish = (top: number, moved: boolean) => {
      if (moved) recordPlace(scroller, top);
      else noteArrivalSeen(scroller);
    };
    life.listen(scroller, 'scroll', () => {
      if (layout.top !== null) layout.handleScroll(scroller.scrollTop, publish);
    }, { passive: true });
    life.add(() => layout.place(null));
    return life.dispose;
  });

  $effect(() => {
    void review.conversationFeed;
    untrack(holdPlace);
  });

  // The whole section body, so growth above the list (the reactions
  // notice) is held against as well as growth inside it.
  function holdPlaceOnResize(root: HTMLElement): () => void {
    const life = createLifetime();
    life.observe(new ResizeObserver(() => holdPlace()), root);
    return life.dispose;
  }

  $effect(() => review.attachConversationFocusProbe(() => !!rootEl && rootEl.contains(document.activeElement)));

  // The chip's press, or the reader's own posted comment: bring the entry
  // into view.
  $effect(() => {
    const target = review.pendingConversationArrivalId;
    if (!target) return;
    untrack(() => {
      review.consumePendingConversationArrival();
      afterLayout(() => {
        const scroller = scrollerOf();
        const el = entryOf(target);
        if (!scroller || !el) return;
        revealInSection(scroller, el, 'nearest');
      });
    });
  });

  const diffPaths = $derived(new Set(review.files.map((file) => file.path)));

  function verdictTime(submittedAt: string): string {
    const ms = Date.parse(submittedAt);
    return Number.isNaN(ms) ? '' : relativeTime(ms);
  }

  // An event's ref is a commit (a hex oid, shown abbreviated) or a name
  // (a branch, a requested reviewer's login), shown whole.
  function abbreviateEventRef(ref: string): string {
    return /^[0-9a-f]{12,}$/i.test(ref) ? ref.slice(0, 7) : ref;
  }

  function verdictKind(state: string): 'approved' | 'changes' | 'dismissed' | 'comment' {
    switch (state.toUpperCase()) {
      case 'APPROVED':
        return 'approved';
      case 'CHANGES_REQUESTED':
        return 'changes';
      case 'DISMISSED':
        return 'dismissed';
      default:
        return 'comment';
    }
  }

  // A dismissed review (GitHub: an approval withdrawn) keeps its card,
  // since its body still stands, and says what became of it.
  const VERDICT_LABEL = { approved: 'approved', changes: 'requested changes', dismissed: 'review dismissed', comment: 'reviewed' } as const;
  const VERDICT_CHIP = {
    approved: 'bg-success/12 text-success',
    changes: 'bg-error/12 text-error',
    dismissed: 'bg-warning/12 text-warning',
    comment: 'bg-surface-2 text-fg-muted',
  } as const;
  const VERDICT_CARD = {
    approved: 'border-success/45',
    changes: 'border-error/45',
    dismissed: 'border-border',
    comment: 'border-border',
  } as const;
  const VERDICT_HEAD = {
    approved: 'bg-success/8',
    changes: 'bg-error/8',
    dismissed: 'bg-surface-2/60',
    comment: 'bg-surface-2/60',
  } as const;

  // One-shot scroll to a jumped-to thread (inline strip, stepper or peek
  // control). Runs after the cards render; consuming clears it so a later
  // remount of the row does not replay the scroll. The landed-on card
  // pulses: it is held here, with a generation so the same card pulses
  // again on a repeat jump, for the pulse's lifetime and then forgotten,
  // so a later remount of the card does not replay the pulse either.
  let pulse: { threadId: string; generation: number } | null = $state(null);
  let endPulse: (() => void) | null = null;
  $effect(() => {
    const target = review.pendingConversationThreadId;
    if (!target || !rootEl) return;
    const el = rootEl.querySelector<HTMLElement>(`[data-thread-id="${CSS.escape(target)}"]`);
    review.consumePendingConversationThreadId();
    if (!el) return;
    // A freshly mounted feed's card bodies lay out a flush after mount, so
    // scrolling now would aim at a shorter feed. The jump owns the
    // section's reading offset (the store drops the remembered one when it
    // stages the jump): record where it landed, scroll event or not, so a
    // remount of the overview row comes back here.
    const scroller = rootEl.parentElement;
    afterLayout(() => {
      if (!el.isConnected || !scroller) return;
      // Reveal the card in its section first. Only the diff around
      // that section can move next, never the horizontal pane strip.
      const exposed = revealInSection(scroller, el, 'nearest');
      const pane = scroller.closest<HTMLElement>('[data-pane-scroller]');
      if (pane) requestReaderJump(pane, exposed, 'nearest');
    });
    untrack(() => {
      pulse = { threadId: target, generation: (pulse?.generation ?? 0) + 1 };
      endPulse?.();
      endPulse = layoutJobs.timeout(() => { pulse = null; }, REVIEW_JUMP_PULSE_MS);
    });
  });
</script>

<div {@attach holdRoot} {@attach holdPlaceOnResize} class="relative px-3 py-3.5 text-xs" data-testid="review-conversation">
  {#if review.prThreadsTruncated}
    <p class="mb-3 text-[0.6875rem] text-fg-subtle" data-testid="review-threads-truncated">{review.prThreadsTruncated}</p>
  {/if}
  {#if review.reactionsUnavailable}
    <p class="mb-3 text-[0.6875rem] text-fg-subtle" data-testid="review-reactions-unavailable">{review.reactionsUnavailable}</p>
  {/if}
  {#if review.conversationFeed.length > 1}
    <!-- The rail: avatar discs are 28px wide from x=12, so their center
         is x=26; the line runs from the first disc to the last. -->
    <div class="pointer-events-none absolute bottom-7 left-[25.5px] top-7 w-px bg-border" aria-hidden="true"></div>
  {/if}
  <div bind:this={listEl} class="flex flex-col gap-4">
    {#each review.conversationFeed as entry (entry.id)}
      <div class="min-w-0" data-feed-id={entry.id}>
      {#if entry.kind === 'thread'}
        <ReviewConversationThread
          {review}
          thread={entry.thread}
          inDiff={entry.thread.path !== '' && diffPaths.has(entry.thread.path)}
          pulse={pulse?.threadId === entry.thread.id ? pulse.generation : 0}
        />
      {:else if entry.kind === 'verdict'}
        {@const body = visibleBody(entry.verdict.body)}
        {@const kind = verdictKind(entry.verdict.state)}
        <article
          class="grid grid-cols-[28px_minmax(0,1fr)] gap-x-3"
          data-testid="review-conversation-verdict"
        >
          <div class="relative z-10 rounded-full ring-[3px] ring-surface-0/70">
            <ReviewAvatar login={entry.verdict.authorLogin} name={entry.verdict.authorName} size={28} />
          </div>
          <div class="min-w-0 overflow-hidden rounded-[var(--radius-control)] border bg-surface-1 {VERDICT_CARD[kind]}">
            <div class="flex min-w-0 items-center gap-1.5 px-3 py-2 {VERDICT_HEAD[kind]} {body !== '' ? 'border-b border-border-subtle' : ''}">
              <span class="truncate font-semibold text-fg">{authorDisplayName(entry.verdict)}</span>
              <span class="shrink-0 text-fg-muted">{VERDICT_LABEL[kind]}</span>
              {#if verdictTime(entry.verdict.submittedAt)}
                <span class="shrink-0 text-fg-subtle">· {verdictTime(entry.verdict.submittedAt)}</span>
              {/if}
              <span class="min-w-0 flex-1"></span>
              <span class="shrink-0 rounded-full px-2 py-px text-[0.6875rem] {VERDICT_CHIP[kind]}">{VERDICT_LABEL[kind] === 'reviewed' ? 'commented' : VERDICT_LABEL[kind]}</span>
            </div>
            {#if body !== ''}
              <div class="px-3.5 py-3">
                <ChatMarkdown source={body} pathRefs={EMPTY_PATH_REFS} embeddedHtml class="review-prose" />
              </div>
            {/if}
          </div>
        </article>
      {:else if entry.kind === 'event'}
        <!-- A forge event is one line on the rail, like a push: who did
             what, when, and the forge's own words under it. -->
        <div class="grid grid-cols-[28px_minmax(0,1fr)] gap-x-3" data-testid="review-conversation-event" data-kind={entry.event.kind}>
          <div class="relative z-10 rounded-full ring-[3px] ring-surface-0/70">
            <ReviewAvatar login={entry.event.actorLogin} name={entry.event.actorName} size={28} />
          </div>
          <div class="flex min-h-7 min-w-0 flex-wrap items-center gap-x-1.5 gap-y-0.5 text-[0.75rem]">
            <span class="truncate font-semibold text-fg">{authorDisplayName({ authorLogin: entry.event.actorLogin, authorName: entry.event.actorName })}</span>
            <span class="shrink-0 rounded-full px-1.5 py-px text-[0.6875rem] {READINESS_PILL_CLASS[reviewEventTone(entry.event.kind)]}">{reviewEventLabel(entry.event.kind)}</span>
            {#if entry.event.ref}
              <!-- A name can be a branch or a list of reviewers of any
                   length: it wraps inside the row. -->
              <span class="min-w-0 break-words font-mono text-[0.6875rem] text-fg-muted" data-testid="review-conversation-event-ref">{abbreviateEventRef(entry.event.ref)}</span>
            {/if}
            {#if verdictTime(entry.event.at)}
              <span class="shrink-0 text-fg-subtle">· {verdictTime(entry.event.at)}</span>
            {/if}
            {#if entry.event.text && entry.event.text !== reviewEventLabel(entry.event.kind)}
              <span class="basis-full truncate text-fg-muted" title={entry.event.text}>{entry.event.text}</span>
            {/if}
          </div>
        </div>
      {:else}
        <ReviewConversationCommits {review} author={entry.author} commits={entry.commits} />
      {/if}
      </div>
    {/each}
  </div>

  {#if review.conversationFeed.length === 0 && review.hiddenResolvedCount === 0}
    <div class="px-1 py-1 text-fg-muted">No conversation yet.</div>
  {/if}

  {#if review.hiddenResolvedCount > 0}
    <!-- Pressed, it turns Hide resolved threads off. It sits in the card
         column (disc 28px + gap 12px) so the rail does not cross it. -->
    <button
      type="button"
      class="{review.conversationFeed.length > 0 ? 'mt-3 ml-10' : ''} rounded px-1 py-0.5 text-[0.6875rem] text-fg-subtle hover:text-fg compact:select-none"
      title="Show resolved threads"
      data-testid="review-conversation-hidden-resolved"
      onclick={() => review.setHideResolved(false)}
    >
      {review.hiddenResolvedCount} resolved hidden
    </button>
  {/if}

  {#if review.orphanedReplyDrafts.length > 0}
    <div class="mt-4 overflow-hidden rounded-[var(--radius-control)] border border-dashed border-border-strong" data-testid="review-orphaned-replies">
      <p class="px-3 pt-2 text-[0.6875rem] text-fg-muted">Draft replies to threads that are gone</p>
      <ReviewHeldReplies {review} replies={review.orphanedReplyDrafts} />
    </div>
  {/if}

  {#if review.sentCommentActions}
    <ReviewPRCommentField {review} />
  {/if}
</div>
