<script lang="ts">
  // Send-queue overlay. Renders inside the composerOverlay
  // (ChatView.svelte) above the composer card. Pending messages stay
  // here until the provider echoes the user message as visible context;
  // only then does the row move into chat history.

  import type { ThreadPane } from '../../stores/thread.svelte';
  import {
    getFlushedForThread,
    getQueueForThread,
    isPersonQueueEntry,
    type FlushedLifecycle,
  } from '../../stores/sendQueue.svelte';
  import { isWakeSendId, readableWakeText } from '../../utils/wakeText';

  interface Props {
    pane: ThreadPane;
  }

  let { pane }: Props = $props();

  function isUndelivered(lifecycle: FlushedLifecycle | undefined): boolean {
    return lifecycle?.state === 'cancelled' || lifecycle?.state === 'discarded';
  }

  // Hover copy for a provider delivery ack. Undefined lifecycle — the
  // only state an older Claude CLI or a Codex thread ever has — gets the
  // unchanged pre-ack wording, so this channel can only ever add detail.
  function lifecycleTitle(lifecycle: FlushedLifecycle | undefined): string {
    if (!lifecycle) return 'Sent to the agent, waiting for it to enter context';
    switch (lifecycle.state) {
      case 'queued':
        return 'The agent has this message queued';
      case 'started':
        if (lifecycle.delivery === 'mid_turn') return 'Delivered into the running turn';
        if (lifecycle.delivery === 'new_turn') return 'Started as its own turn';
        return 'The agent has picked this message up';
      case 'completed':
        return 'The agent finished with this message';
      case 'cancelled':
      case 'discarded':
        return 'The agent will not deliver this message';
    }
  }

  // Terse trailing hint. Only the two states the user can act on say
  // anything: cancelled/discarded (it is never arriving) and a mid-turn
  // delivery (the running turn just changed course). Everything else stays
  // silent — the row itself already means "pending".
  function lifecycleHint(lifecycle: FlushedLifecycle | undefined): string {
    if (!lifecycle) return '';
    if (isUndelivered(lifecycle)) return 'not delivered';
    if (lifecycle.state === 'started' && lifecycle.delivery === 'mid_turn') return 'steering';
    return '';
  }

  // The preview sits over the timeline and its height is the composer
  // clearance, so it shows the newest few messages and counts the rest.
  const MAX_VISIBLE = 4;

  // A wake reads decoded here as it does in the timeline.
  function shown(message: string, sendId: string | undefined): string {
    return isWakeSendId(sendId) ? readableWakeText(message) : message;
  }

  // The person's messages only: an agent's queued message is listed as
  // incoming in the Agents rail segment, never as if the person typed it.
  let queued = $derived(getQueueForThread(pane.threadId ?? '').filter(isPersonQueueEntry));
  let flushed = $derived(getFlushedForThread(pane.threadId ?? '').filter(item => isPersonQueueEntry(item) && (!item.sendId || item.sendId !== pane.composerSendId)));
  let pending = $derived([
    ...flushed.map((item) => ({
      key: item.userItemId,
      message: shown(item.message, item.sendId),
      state: 'flushed' as const,
      userItemId: item.userItemId,
      queueId: null as string | null,
      lifecycle: item.lifecycle,
      title: lifecycleTitle(item.lifecycle),
      hint: lifecycleHint(item.lifecycle),
    })),
    ...queued.map((item) => ({
      key: item.id,
      message: shown(item.message, item.sendId),
      state: 'queued' as const,
      userItemId: null as string | null,
      queueId: item.id,
      lifecycle: undefined as FlushedLifecycle | undefined,
      title: 'Queued — not sent to the agent yet',
      hint: '',
    })),
  ]);
  let visible = $derived(pending.length > MAX_VISIBLE ? pending.slice(-MAX_VISIBLE) : pending);
  let earlier = $derived(pending.length - visible.length);
</script>

{#if pending.length > 0 && pane.threadId}
  <div
    class="pointer-events-auto compact:pointer-events-none mb-2 flex flex-col gap-0.5 pl-1.5 text-[0.6875rem] leading-snug"
    data-testid="send-queue-preview"
    aria-label="Pending user messages"
  >
    {#if earlier > 0}
      <div class="pl-[1.125rem] text-fg-hint/70" data-testid="send-queue-preview-earlier">
        {earlier} earlier {earlier === 1 ? 'message' : 'messages'} waiting
      </div>
    {/if}
    <ul class="flex flex-col gap-0.5">
      {#each visible as item (item.key)}
        <li
          class="flex items-start gap-1.5"
          data-testid="send-queue-preview-row"
          data-state={item.state}
          data-lifecycle={item.lifecycle?.state}
          data-delivery={item.lifecycle?.delivery}
          data-user-item-id={item.userItemId}
          data-queue-id={item.queueId}
          title={item.title}
        >
          <span
            class="select-none pt-px font-mono text-fg-hint/60"
            class:animate-pulse={item.state === 'flushed' && !isUndelivered(item.lifecycle)}
            aria-hidden="true"
          >→</span>
          <span
            class="line-clamp-3 flex-1 italic text-fg-muted/85"
            class:line-through={isUndelivered(item.lifecycle)}
            class:opacity-60={isUndelivered(item.lifecycle)}
          >
            {item.message}
          </span>
          {#if item.hint}
            <span class="shrink-0 pt-px text-fg-hint/70">{item.hint}</span>
          {/if}
        </li>
      {/each}
    </ul>
  </div>
{/if}
