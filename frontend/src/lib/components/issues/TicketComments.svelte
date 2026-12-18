<script lang="ts">
  // A ticket's comments: oldest or newest first (remembered by the pane),
  // the newest five mounted and the earlier ones behind a control that
  // mounts 20 more a press and reads the tracker's next page once the
  // held ones run out, so a ticket with hundreds of comments mounts a
  // handful. The comment box sits where the order ends and stays in view
  // while the comments are (sticky within this section). A comment's menu
  // (its button, a right-click, or a long press under compact) edits,
  // deletes or copies it; a delete asks once in place. The comment box's text and each
  // comment's edit are the ticket's drafts (`ticketDraft`), so they come
  // back with this section after a switch to History or a reconnect; a
  // comment's editor is open while its draft is held.
  import { untrack } from 'svelte';
  import { focusInParent } from '../../utils/scroll/reveal';
  import Ellipsis from '@lucide/svelte/icons/ellipsis';
  import Button from '../primitives/Button.svelte';
  import Icon from '../primitives/Icon.svelte';
  import IconButton from '../primitives/IconButton.svelte';
  import ContextMenu from '../primitives/ContextMenu.svelte';
  import MenuItem from '../primitives/MenuItem.svelte';
  import MenuDivider from '../primitives/MenuDivider.svelte';
  import Segmented from '../primitives/Segmented.svelte';
  import TicketMarkdown from './TicketMarkdown.svelte';
  import TicketWriteNote from './TicketWriteNote.svelte';
  import type { CommentView, DetailView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
  import { loadEarlierTrackerComments, type EarlierComments } from '../../stores/trackerTicket.svelte';
  import {
    addTicketComment,
    commentTarget,
    deleteTicketComment,
    editTicketComment,
    dropTicketDraft,
    setTicketDraft,
    ticketCommentDrafts,
    ticketDraft,
    ticketWrite,
    type TicketWriteContext,
  } from '../../stores/trackerTicketWrites.svelte';
  import { COMMENTS_FIRST, COMMENTS_STEP, commentWindow, heldComments, type CommentOrder } from '../../stores/trackerTicketModel';
  import { addToast } from '../../stores/toast.svelte';
  import { getThreadById } from '../../stores/threads.svelte';
  import { openTicketThread } from '../../stores/ticketWork.svelte';
  import { copyToClipboard } from '../../utils/clipboard';
  import { errString } from '../../utils/errors';
  import { relativeTime } from '../../utils/format';
  import { fitTextarea } from '../../utils/fitTextarea';
  import { isEnterKey } from '../../utils/localEnter';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import { isMacPlatform } from '../../utils/platform';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';

  interface Props {
    ctx: TicketWriteContext;
    detail: DetailView;
    earlier: EarlierComments;
    order: CommentOrder;
    onOrder: (order: CommentOrder) => void;
    fieldName: (id: string) => string;
    /** The person's account on the connection; null when it is not known. */
    me: string | null;
  }

  let { ctx, detail, earlier, order, onOrder, fieldName, me }: Props = $props();

  let shown = $state(COMMENTS_FIRST);
  const held = $derived(heldComments(detail, earlier.pages));
  const view = $derived(commentWindow(held, shown, order, ticketCommentDrafts(ctx.key)));
  const moreToRead = $derived((earlier.next ?? detail.more_comments ?? '') !== '');
  const revealCount = $derived(Math.min(COMMENTS_STEP, view.hidden));

  async function revealEarlier(): Promise<void> {
    if (view.hidden < COMMENTS_STEP && moreToRead) await loadEarlierTrackerComments(ctx.key);
    shown += COMMENTS_STEP;
  }

  const NEW = 'new-comment';
  const draft = $derived(ticketDraft(ctx.key, NEW)?.text ?? '');
  let box: HTMLTextAreaElement | undefined = $state();
  const boxPending = $derived(ticketWrite(ctx.key, 'new-comment')?.pending ?? false);

  /** Puts the caret in the comment box, as the header's menu row does. */
  export function focusBox(): void {
    if (box) focusInParent(box);
  }

  let list: HTMLOListElement | undefined = $state();
  let boxFrame: HTMLElement | undefined = $state();
  const newest = $derived(order === 'oldest' ? view.comments.at(-1)?.id : view.comments[0]?.id);
  // The newest comment when one was sent and its own has not shown yet.
  let sentAfter = $state<{ readonly id: string | undefined } | null>(null);
  const SENT_GAP = 8;

  // A sent comment is brought beside the box it was typed in. The box
  // stays at the list's end over the scrolled comments, so the comment
  // would otherwise land behind it or out of view.
  function bringSentBesideBox(from: CommentOrder): void {
    const row = from === 'oldest' ? list?.lastElementChild : list?.firstElementChild;
    const scroller = list?.closest<HTMLElement>('[data-pane-scroller]');
    if (!row || !boxFrame || !scroller) return;
    // Against the edge the box sticks to, not where the box is now: it
    // is off that edge while its section's start is in view.
    const r = row.getBoundingClientRect();
    const top = scroller.getBoundingClientRect().top + scroller.clientTop;
    const boxHeight = boxFrame.offsetHeight;
    const by = from === 'oldest' ? r.bottom + SENT_GAP - (top + scroller.clientHeight - boxHeight) : r.top - SENT_GAP - (top + boxHeight);
    if (from === 'oldest' ? by > 0 : by < 0) scroller.scrollTop += by;
  }
  // The write has ended by then, so the box is the size it stays, and this
  // flush has drawn the comment.
  $effect(() => {
    if (!sentAfter || newest === sentAfter.id || boxPending) return;
    sentAfter = null;
    const from = order;
    untrack(() => {
      bringSentBesideBox(from);
    });
  });

  // An applied comment drops the box's draft.
  async function send(): Promise<void> {
    const text = draft.trim();
    if (!text || boxPending) return;
    sentAfter = { id: newest };
    const outcome = await addTicketComment(ctx, text);
    if (outcome?.kind !== 'applied') sentAfter = null;
  }

  /** Edit and Delete are a person's own comment's: the tracker refuses
   * them on another's. With no known account every comment offers them. */
  function mine(c: CommentView): boolean {
    return me === null || c.author.id === me;
  }

  function onBoxInput(text: string): void {
    if (text) setTicketDraft(ctx.key, NEW, text, '');
    else dropTicketDraft(ctx.key, NEW);
  }

  function onBoxKeydown(event: KeyboardEvent): void {
    if (isImeComposingEvent(event)) return;
    if (isEnterKey(event) && (event.ctrlKey || event.metaKey)) {
      event.preventDefault();
      if (!event.repeat) void send();
    }
  }

  let confirming = $state<string | null>(null);

  /** Cancel: the comment's edit goes, with a Save anyway offered for it. */
  function closeEdit(id: string): void {
    dropTicketDraft(ctx.key, commentTarget(id));
  }

  function startEdit(c: CommentView): void {
    confirming = null;
    if (!ticketDraft(ctx.key, commentTarget(c.id))) setTicketDraft(ctx.key, commentTarget(c.id), c.body, c.body);
  }

  // An applied edit drops the comment's draft, which closes its editor.
  async function saveEdit(id: string): Promise<void> {
    const open = ticketDraft(ctx.key, commentTarget(id));
    if (open) await editTicketComment(ctx, id, open.text, open.from);
  }

  function onEditKeydown(event: KeyboardEvent, id: string): void {
    if (isImeComposingEvent(event)) return;
    if (isEnterKey(event) && (event.ctrlKey || event.metaKey)) {
      event.preventDefault();
      if (!event.repeat) void saveEdit(id);
    } else if (event.key === 'Escape' && !ticketWrite(ctx.key, commentTarget(id))?.pending) {
      event.preventDefault();
      event.stopPropagation();
      closeEdit(id);
    }
  }

  async function remove(id: string): Promise<void> {
    confirming = null;
    await deleteTicketComment(ctx, id);
  }

  let menu = $state<{ x: number; y: number; comment: CommentView } | null>(null);
  const menuPending = $derived(menu ? (ticketWrite(ctx.key, commentTarget(menu.comment.id))?.pending ?? false) : false);

  function openMenu(event: MouseEvent, comment: CommentView): void {
    event.preventDefault();
    menu = { x: event.clientX, y: event.clientY, comment };
  }

  // The menu's visible door, for a pointer with no right button and for
  // a person who would not think to hold or right-click a comment.
  function openMenuFrom(button: HTMLElement, comment: CommentView): void {
    const rect = button.getBoundingClientRect();
    menu = { x: rect.left, y: rect.bottom + 4, comment };
  }

  // A menu row acts on the comment the menu was opened on, taken before
  // the menu closes.
  function fromMenu(action: (comment: CommentView) => void): void {
    const open = menu;
    menu = null;
    if (open) action(open.comment);
  }

  async function copy(comment: CommentView): Promise<void> {
    if (!(await copyToClipboard(comment.body))) addToast('error', 'Could not copy the comment.');
  }

  // A phone has no such keys: its Comment button sends.
  const placeholder = $derived(isCompactLayout() ? 'Add a comment' : `Add a comment (${isMacPlatform() ? '⌘' : 'Ctrl'}+Enter to send)`);
  const earlierError = $derived(earlier.error ? errString(earlier.error) : null);
</script>

{#snippet commentBox()}
  <div bind:this={boxFrame} class="sticky z-[1] flex flex-col gap-1.5 bg-surface-0 py-2 {order === 'oldest' ? 'bottom-0' : 'top-0'}" data-testid="ticket-comment-box">
    <!-- svelte-ignore a11y_no_static_element_interactions -->
    <textarea
      bind:this={box}
      value={draft}
      oninput={(event) => onBoxInput(event.currentTarget.value)}
      rows="3"
      class="w-full resize-y rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-2 py-1.5 text-sm text-fg focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
      {placeholder}
      aria-label="New comment"
      data-testid="ticket-comment-input"
      disabled={boxPending}
      onkeydown={onBoxKeydown}
    ></textarea>
    <div class="flex items-center gap-2">
      <Button size="sm" variant="primary" disabled={boxPending || !draft.trim()} testId="ticket-comment-send" onclick={() => { void send(); }}>Comment</Button>
      <div class="min-w-0 flex-1"><TicketWriteNote ticketKey={ctx.key} target="new-comment" {fieldName} /></div>
    </div>
  </div>
{/snippet}

{#snippet reveal()}
  {#if view.hidden > 0 || moreToRead}
    <div class="flex items-center gap-2 py-1">
      <button
        type="button"
        class="text-xs text-accent hover:underline disabled:opacity-60 compact:min-h-9"
        disabled={earlier.loading}
        data-testid="ticket-comments-earlier"
        onclick={() => { void revealEarlier(); }}
      >{earlier.loading ? 'Reading earlier comments…' : revealCount > 0 ? `Show ${revealCount} earlier ${revealCount === 1 ? 'comment' : 'comments'}` : 'Show earlier comments'}</button>
      {#if earlierError}
        <span class="text-xs text-error" role="alert" data-testid="ticket-comments-earlier-error">Could not read earlier comments: {earlierError}</span>
      {/if}
    </div>
  {/if}
{/snippet}

<section class="flex flex-col gap-2" data-testid="ticket-comments">
  <div class="flex items-center gap-2">
    <span class="text-xs text-fg-muted">{held.length}{moreToRead ? '+' : ''} {held.length === 1 && !moreToRead ? 'comment' : 'comments'}</span>
    <span class="flex-1"></span>
    <Segmented
      ariaLabel="Comment order"
      size="sm"
      value={order}
      onChange={onOrder}
      options={[{ value: 'oldest', label: 'Oldest first' }, { value: 'newest', label: 'Newest first' }]}
    />
  </div>
  {#if order === 'newest'}{@render commentBox()}{:else}{@render reveal()}{/if}
  <ol bind:this={list} class="flex flex-col gap-3" data-testid="ticket-comment-list">
    {#each view.comments as c (c.id)}
      {@const editDraft = ticketDraft(ctx.key, commentTarget(c.id))}
      <li
        class="flex flex-col gap-1 rounded-[var(--radius-field)] border border-border-subtle px-2.5 py-2"
        data-testid="ticket-comment"
        data-comment={c.id}
        oncontextmenu={(event) => openMenu(event, c)}
      >
        <div class="flex min-w-0 items-center gap-1.5 text-xs text-fg-muted">
          <span class="truncate font-medium text-fg">{c.author.name || 'Unknown user'}</span>
          <span class="shrink-0" title={new Date(c.created).toLocaleString()}>{relativeTime(c.created, 'locale', ctx.ref.backend)}</span>
          {#if c.updated && c.updated !== c.created}<span class="shrink-0">edited</span>{/if}
          {#if c.internal}<span class="shrink-0 rounded-sm bg-warning/15 px-1 text-warning">Internal</span>{/if}
          {#if c.thread}
            <!-- An agent of a thread on this computer added it. The mark opens
                 a thread this window lists; a worker with no row and a deleted
                 thread (whose title is gone) are named only. -->
            {@const thread = getThreadById(c.thread.id)}
            {#if thread}
              <button type="button" class="min-w-0 truncate rounded-sm bg-accent/10 px-1 text-accent hover:underline compact:select-none" data-testid="ticket-comment-agent" title="Open the thread" onclick={() => { void openTicketThread(thread); }}>From thread {c.thread.title || thread.title}</button>
            {:else}
              <span class="min-w-0 truncate rounded-sm bg-accent/10 px-1 text-accent" data-testid="ticket-comment-agent">{c.thread.title ? `From thread ${c.thread.title}` : 'From a deleted thread'}</span>
            {/if}
          {/if}
          {#if !editDraft}
            <span class="ml-auto shrink-0">
              <IconButton label="Actions for the comment by {c.author.name || 'an unknown user'}" size="xs" testId="ticket-comment-menu" ariaHaspopup="menu" onClick={(event) => openMenuFrom(event.currentTarget as HTMLElement, c)}>
                {#snippet children()}<Icon icon={Ellipsis} size={12} strokeWidth={2} />{/snippet}
              </IconButton>
            </span>
          {/if}
        </div>
        {#if editDraft}
          {@const pending = ticketWrite(ctx.key, commentTarget(c.id))?.pending ?? false}
          {@const from = editDraft.from}
          <!-- svelte-ignore a11y_no_static_element_interactions -->
          <div class="flex flex-col gap-1.5" onkeydown={(event) => onEditKeydown(event, c.id)}>
            <textarea use:fitTextarea value={editDraft.text} oninput={(event) => setTicketDraft(ctx.key, commentTarget(c.id), event.currentTarget.value, from)} rows="4" class="w-full resize-y rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-2 py-1.5 text-sm text-fg focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40" aria-label="Comment, as Markdown" data-testid="ticket-comment-editor" disabled={pending}></textarea>
            <div class="flex items-center gap-1.5">
              <Button size="sm" variant="primary" disabled={pending} testId="ticket-comment-save" onclick={() => { void saveEdit(c.id); }}>Save</Button>
              <Button size="sm" variant="ghost" disabled={pending} testId="ticket-comment-cancel" onclick={() => closeEdit(c.id)}>Cancel</Button>
            </div>
          </div>
        {:else}
          <div class="min-w-0 text-sm" data-testid="ticket-comment-body">
            <TicketMarkdown source={c.body} />
          </div>
        {/if}
        {#if confirming === c.id}
          <div class="flex items-center gap-1.5 text-xs" data-testid="ticket-comment-confirm-delete">
            <span class="text-fg">Delete this comment from the tracker?</span>
            <Button size="xs" variant="danger" testId="ticket-comment-delete" onclick={() => { void remove(c.id); }}>Delete</Button>
            <Button size="xs" variant="ghost" onclick={() => { confirming = null; }}>Keep</Button>
          </div>
        {/if}
        <TicketWriteNote ticketKey={ctx.key} target={commentTarget(c.id)} {fieldName} />
      </li>
    {:else}
      <li class="text-sm text-fg-muted" data-testid="ticket-comments-none">No comments yet.</li>
    {/each}
  </ol>
  {#if order === 'newest'}{@render reveal()}{:else}{@render commentBox()}{/if}
</section>

{#if menu}
  <ContextMenu x={menu.x} y={menu.y} ariaLabel="Comment actions" onDismiss={() => { menu = null; }}>
    {#if mine(menu.comment)}
      <MenuItem label="Edit" disabled={menuPending} testId="ticket-comment-menu-edit" onSelect={() => fromMenu(startEdit)} />
      <MenuItem label="Delete" variant="danger" disabled={menuPending} testId="ticket-comment-menu-delete" onSelect={() => fromMenu((c) => { confirming = c.id; })} />
      <MenuDivider />
    {/if}
    <MenuItem label="Copy text" testId="ticket-comment-menu-copy" onSelect={() => fromMenu((c) => { void copy(c); })} />
  </ContextMenu>
{/if}
