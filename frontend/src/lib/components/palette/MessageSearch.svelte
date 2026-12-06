<script module lang="ts">
  import { errString } from '../../utils/errors';
  // Debounce window for re-querying as the user types. The global search is a
  // full table scan; firing one per keystroke piled scans onto the store's
  // single write connection during a live stream. One scan per typing pause is
  // plenty for an interactive dialog.
  export const MESSAGE_SEARCH_DEBOUNCE_MS = 150;
</script>

<script lang="ts">
  import { debounce } from '../../utils/debounce';
  import { isLocalEnter } from '../../utils/localEnter';
  import { navigateToThreadItem } from '../../stores/threadItemNavigation';
  import Modal from '../primitives/Modal.svelte';
  import { SearchThreadMessages, type ThreadMessageHit } from '../../stores/bindings';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { getThreadById } from '../../stores/threads.svelte';
  import { openThreadFromNavigation } from '../../stores/panes.svelte';
  import { getProviderDefinition } from '../../providers/catalog';
  import { asProviderID, type ProviderID } from '../../types/providers';
  import { searchHighlightSegments } from '../../utils/highlight';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import { PICKER_TOGGLE_INPUT_EVENT } from '../../stores/eventNames';
  import { assistantsSignature } from '../../stores/assistants.svelte';

  interface Props {
    open: boolean;
    pane: ThreadPane | null;
    onClose: () => void;
  }

  let { open, pane, onClose }: Props = $props();

  // Searches every thread's titles and messages (mod+shift+f). Finding inside
  // one pane is that pane's find bar.
  const dialogTitle = 'Search messages';
  const inputPlaceholder = 'Search titles and message text…';
  const idleHint = 'Type to search across thread titles and message text.';

  let query = $state('');
  let searchEl: HTMLInputElement | undefined = $state(undefined);
  let listEl: HTMLDivElement | undefined = $state(undefined);
  let hits: ThreadMessageHit[] = $state([]);
  // The query the backend matched `hits` with; their highlight follows it,
  // not the input, which may have moved on while the next search waits.
  let hitsQuery = $state('');
  let loading = $state(false);
  let error: string | null = $state(null);
  let activeIndex = $state(0);

  // Result limit — deliberately modest to keep the dialog scannable. Users
  // with >50 matches should narrow their query.
  const LIMIT = 50;


  let searchSeq = 0;
  async function runSearch(q: string): Promise<void> {
    const seq = ++searchSeq;
    const trimmed = q.trim();
    if (trimmed.length === 0) {
      hits = [];
      error = null;
      loading = false;
      activeIndex = 0;
      return;
    }
    loading = true;
    error = null;
    try {
      const result = await SearchThreadMessages(trimmed, LIMIT);
      // Ignore stale responses — user may have typed more since.
      if (seq !== searchSeq) return;
      hits = result ?? [];
      hitsQuery = trimmed;
      activeIndex = hits.length > 0 ? 0 : -1;
    } catch (err) {
      if (seq !== searchSeq) return;
      error = errString(err);
      hits = [];
    } finally {
      if (seq === searchSeq) loading = false;
    }
  }

  // Re-run (debounced) when the query changes, when the dialog opens, or
  // when a computer turns its assistants on or off: each computer leaves
  // out its own while they are off. The searchSeq guard inside runSearch
  // still discards any stale response that lands out of order; debounce
  // additionally avoids issuing the scans at all.
  const debouncedSearch = debounce((q: string) => void runSearch(q), MESSAGE_SEARCH_DEBOUNCE_MS);
  $effect(() => {
    if (!open) return;
    void assistantsSignature();
    const q = query;
    debouncedSearch.cancel();
    // An empty query is a local clear — nothing to debounce.
    if (q.trim().length === 0) {
      void runSearch(q);
      return;
    }
    debouncedSearch(q);
    return () => debouncedSearch.cancel();
  });

  let wasOpen = false;
  $effect(() => {
    if (open && !wasOpen) {
      // Reset state on each open so the sheet doesn't show yesterday's
      // query. Modal's focus trap lands focus on the search input
      // (`data-autofocus`) so the query can be typed at once; mod+/
      // toggles focus to the list root, where plain j/k navigates.
      query = '';
      hits = [];
      hitsQuery = '';
      error = null;
      loading = false;
      activeIndex = 0;
    } else if (!open && wasOpen) {
      // Release retained search result payloads when the modal closes.
      searchSeq += 1;
      debouncedSearch.cancel();
      hits = [];
      hitsQuery = '';
      error = null;
      loading = false;
    }
    wasOpen = open;
  });

  $effect(() => {
    if (!open || typeof window === 'undefined') return;
    const handler = (): void => {
      if (document.activeElement === searchEl) {
        listEl?.focus();
      } else {
        searchEl?.focus();
        searchEl?.select();
      }
    };
    window.addEventListener(PICKER_TOGGLE_INPUT_EVENT, handler);
    return () => window.removeEventListener(PICKER_TOGGLE_INPUT_EVENT, handler);
  });

  async function openHit(hit: ThreadMessageHit): Promise<void> {
    // The sidebar may not have the full thread row loaded (e.g. archived);
    // fall back to a minimal shape so switchThread still navigates.
    const thread = getThreadById(hit.threadId) ?? ({
      id: hit.threadId,
      title: hit.threadTitle,
      provider: (asProviderID(hit.provider) ?? hit.provider) as ProviderID,
      workspacePath: '',
      projectPath: '',
      mode: 'chat' as const,
      model: '',
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    });
    const target = pane;
    onClose();
    const targetPane = await openThreadFromNavigation(thread, target);
    // Scroll the timeline to the hit: the pane holds the request until its
    // timeline can take it, then loads the item into the window and jumps
    // through the virtualizer's scrollToIndex (an escaped, controller-routed
    // write). Title-match hits have no itemId; those stop after the thread
    // switch without further navigation.
    if (hit.matchType === 'item' && hit.itemId) {
      await navigateToThreadItem(targetPane, hit.threadId, hit.itemId);
    }
  }

  // Escape is handled by Modal. Arrow / Enter keys are caught at the
  // body level so the search input keeps receiving alphanumeric keys.
  // j/k aliases work only when the list root has focus.
  function handleBodyKeydown(e: KeyboardEvent): void {
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (hits.length === 0) return;
      activeIndex = (activeIndex + 1) % hits.length;
      return;
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (hits.length === 0) return;
      activeIndex = (activeIndex - 1 + hits.length) % hits.length;
      return;
    }
    if (isLocalEnter(e)) {
      // Mid-IME-composition Enter confirms the candidate in the search input;
      // opening the highlighted hit would navigate on a half-typed query.
      if (isImeComposingEvent(e)) return;
      e.preventDefault();
      if (activeIndex >= 0 && activeIndex < hits.length) {
        void openHit(hits[activeIndex]);
      }
      return;
    }
    if (
      document.activeElement === listEl &&
      !e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey
    ) {
      if (e.key === 'j') {
        e.preventDefault();
        if (hits.length === 0) return;
        activeIndex = (activeIndex + 1) % hits.length;
      } else if (e.key === 'k') {
        e.preventDefault();
        if (hits.length === 0) return;
        activeIndex = (activeIndex - 1 + hits.length) % hits.length;
      }
    }
  }
</script>

{#snippet highlighted(text: string)}
  {#each searchHighlightSegments(text, hitsQuery) as seg}
    {#if seg.type === 'match'}<mark class="bg-accent/30 text-fg rounded-sm px-0.5">{seg.value}</mark>{:else}{seg.value}{/if}
  {/each}
{/snippet}

<Modal
  {open}
  title={dialogTitle}
  onClose={onClose}
  width="lg"
  padding="tight"
  align="top"
>
  {#snippet children()}
    <!-- svelte-ignore a11y_no_static_element_interactions -->
    <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
    <div
      bind:this={listEl}
      data-testid="message-search"
      tabindex={-1}
      class="focus:outline-none"
      onkeydown={handleBodyKeydown}
    >
      <input
        bind:this={searchEl}
        bind:value={query}
        data-autofocus
        type="text"
        placeholder={inputPlaceholder}
        aria-label={dialogTitle}
        data-testid="message-search-input"
        class="w-full text-[0.8125rem] compact:text-base rounded-[var(--radius-control)] border border-border-subtle bg-surface-0 px-3 py-1.5 compact:py-2 text-fg placeholder:text-fg-hint focus:outline-none focus:border-accent focus-visible:ring-2 focus-visible:ring-accent/40 transition-colors mb-3"
      />

      {#if loading}
        <div class="px-2 py-3 text-[0.75rem] text-fg-muted" data-testid="message-search-loading">Searching…</div>
      {:else if error}
        <div class="px-2 py-3 text-[0.75rem] text-error" data-testid="message-search-error">{error}</div>
      {:else if query.trim().length === 0}
        <div class="px-2 py-3 text-[0.75rem] text-fg-muted" data-testid="message-search-idle">
          {idleHint}
        </div>
      {:else if hits.length === 0}
        <div class="px-2 py-3 text-[0.75rem] text-fg-muted" data-testid="message-search-empty">
          No matches for "{query.trim()}".
        </div>
      {:else}
        <ul class="py-1 -mx-1" data-testid="message-search-results">
          {#each hits as hit, i (hit.threadId + ':' + (hit.itemId || 'title'))}
            {@const providerDefinition = getProviderDefinition(hit.provider)}
            <li>
              <button
                type="button"
                data-testid="message-search-hit-{hit.threadId}-{hit.itemId || 'title'}"
                onclick={() => openHit(hit)}
                aria-current={activeIndex === i}
                class={[
                  'w-full text-left px-3 py-1.5 flex flex-col gap-0.5 cursor-pointer transition-colors rounded-[var(--radius-field)]',
                  activeIndex === i ? 'bg-accent/10 text-fg' : 'hover:bg-surface-2/30 text-fg-muted',
                ].join(' ')}
              >
                <div class="flex items-center gap-2">
                  <span class="text-[0.5625rem] font-semibold px-1 py-0.5 rounded-[4px] shrink-0 tracking-wide
                    {providerDefinition?.badgeClass ?? 'bg-surface-2 text-fg-muted'}" aria-hidden="true">
                    {providerDefinition?.shortLabel ?? '?'}
                  </span>
                  <span class="text-[0.8125rem] truncate text-fg">{@render highlighted(hit.threadTitle || 'Untitled')}</span>
                  <span class="text-[0.5625rem] ml-auto px-1 py-0.5 rounded-[4px] bg-surface-0 border border-border-subtle text-fg-hint shrink-0 tabular-nums">
                    {hit.matchType === 'title' ? 'title' : `turn ${hit.turnIndex}`}
                  </span>
                </div>
                {#if hit.matchType === 'item' && hit.summary}
                  <p class="text-[0.75rem] text-fg-muted truncate">{@render highlighted(hit.summary)}</p>
                {/if}
              </button>
            </li>
          {/each}
        </ul>
      {/if}
    </div>
  {/snippet}
  {#snippet footer()}
    <span class="text-[0.625rem] text-fg-hint w-full">↑↓ to navigate · ↵ to open · Esc to close</span>
  {/snippet}
</Modal>
