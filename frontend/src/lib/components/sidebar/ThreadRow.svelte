<script lang="ts">
  import type { Attachment } from 'svelte/attachments';
  import { isLocalEnter } from '../../utils/localEnter';
  import ForkPendingRow from './ForkPendingRow.svelte';
  import {
    getJumpHintsVisible,
    jumpLabelForThread,
  } from '../../stores/keyboardModifiers.svelte';
  import { chordHintForCommand } from '../../stores/keybindings.svelte';
  import { isStandingAgent, sidebarPinGroup } from '../../utils/sidebarTree';
  import { assistantDisplayName } from '../../stores/assistants.svelte';
  import { getShowProviderIcons } from '../../stores/sidebar.svelte';
  import { getThreadWorkerCounts } from '../../stores/threadWorkerSummaries.svelte';
  import { asProviderID, providerLabel } from '../../providers/catalog';
  import ProviderIcon from '../shared/ProviderIcon.svelte';
  import { getSettings } from '../../stores/settings.svelte';
  import { focusRowAfterRename } from './renameFocus';
  import { clearSidebarCursor, getSidebarCursorThreadId, isSidebarCursorShown } from '../../stores/sidebarCursor.svelte';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import { getThreadById, getThreadLiveActivityAt } from '../../stores/threads.svelte';
  import {
    hasMultipleBackends,
    threadMachineUnreachableSettled,
    unreachableThreadMachineName,
  } from '../../stores/attachedBackends.svelte';
  import { getMinuteNow } from '../../stores/minuteClock.svelte';
  import {
    isThreadOpen,
    openThreadFromNavigation,
    openThreadInNewPane,
    openThreadInPane,
  } from '../../stores/panes.svelte';
  import { addErrorToast } from '../../stores/toast.svelte';
  import { getEffectiveThreadStatus, getThreadWaitingOn } from '../../stores/threadStatuses.svelte';
  import type { Thread } from '../../types/models';
  import FileText from '@lucide/svelte/icons/file-text';
  import Terminal from '@lucide/svelte/icons/terminal';
  import UserRound from '@lucide/svelte/icons/user-round';
  import SquarePen from '@lucide/svelte/icons/square-pen';
  import Icon from '../primitives/Icon.svelte';
  import CountBadge from '../primitives/CountBadge.svelte';
  import ConfirmDialog from '../shared/ConfirmDialog.svelte';
  import AgentStateLine from './AgentStateLine.svelte';
  import ThreadRowActions from './ThreadRowActions.svelte';
  import ThreadRowSublabel from './ThreadRowSublabel.svelte';
  import ThreadAttentionLine from './ThreadAttentionLine.svelte';
  import ThreadRowForkAffordance from './ThreadRowForkAffordance.svelte';
  import ThreadContextMenu from './ThreadContextMenu.svelte';
  import ThreadRowPinButton from './ThreadRowPinButton.svelte';
  import SidebarRowMenuButton from './SidebarRowMenuButton.svelte';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { roleButtonKeys } from '../../utils/roleButtonKeys';
  import { activationIntent, type ActivationIntent } from '../../utils/modClick';
  import {
    archiveThreadAction,
    deleteThreadAction,
    nextAssistantThreadAction,
    PIN_GROUP_BACK,
    PIN_GROUP_FRONT,
    pinThreadAction,
    renameThreadAction,
    setThreadPinGroupAction,
    unpinThreadAction,
    type ThreadActionCtx,
  } from '../../stores/threadRowActions';
  import {
    lastKnownThreadStatusPill,
    owesRead,
    pendingAttention,
    resolveThreadStatusPill,
  } from '../../utils/threadStatusPill';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import { countNoun } from '../../utils/format';
  import {
    beginThreadRowDrag,
    encodeThreadDragPayload,
    endThreadRowDrag,
    THREAD_ROW_DRAG_MIME,
    type ThreadDragPayload,
  } from '../../utils/threadDragPayload';
  import {
    GROUP_MEMBER_PIN_SLOT_LEFT,
    sidebarGroupMemberPaddingLeft,
    sidebarRowInset,
    sidebarRowPaddingLeft,
    sidebarTimeLabel,
  } from '../../stores/sidebarRowMetrics';
  import { threadBackend } from '../../transport/entityIndex';
  import { HOME_BACKEND } from '../../transport/backendKey';
  import { threadScopeGrant } from '../../transport/entityScopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';

  let {
    thread,
    pane,
    selected = false,
    onSelectClick,
    indent = 0,
    inGroup = false,
    agentProjects = null,
  }: {
    thread: Thread;
    pane: ThreadPane | null;
    selected?: boolean;
    /**
     * Called before the thread-switch path when the user clicks the row.
     * Return `true` to suppress the thread switch (row handled as a
     * multi-select action instead). `modifier` describes what the click
     * should do: 'range' (shift) or null / 'single'. Cmd/Ctrl-click is
     * reserved for opening/focusing a pane.
     */
    onSelectClick?: (modifier: 'toggle' | 'range' | 'single' | null) => boolean;
    /** Visual indent level. 0 = top, 1 = group member. */
    indent?: number;
    /** Rendered inside a group's rail. Such a row is never a jump target. */
    inGroup?: boolean;
    /**
     * On an assistant's row (docs/specs/standing-agents.md, "Sidebar"), the
     * projects it serves, the line under its state line; null when absent.
     */
    agentProjects?: string | null;
  } = $props();

  // isActive: this thread is what the FOCUSED pane shows (the sidebar's
  // `pane` prop). isOpen: it is mounted in some pane, focused or not.
  // Both read per-thread keyed signals so switching threads or panes wakes
  // only the rows whose state actually flipped.
  let isActive = $derived(
    pane
      ? (typeof pane.isShowingThread === 'function' ? pane.isShowingThread(thread.id) : pane.threadId === thread.id)
      : false,
  );
  let isOpen = $derived(isThreadOpen(thread.id));
  let isCursorTarget = $derived(getSidebarCursorThreadId() === thread.id && isSidebarCursorShown());
  // Compact: no drag (a phone's long press is the menu, and Android starts a
  // drag on a held draggable), no text selection under a hold, taller rows.
  let compact = $derived(isCompactLayout());
  // Terminals aren't archivable — the row offers Delete (X) instead of
  // Archive, and the leading glyph is the terminal icon.
  let isTerminal = $derived(thread.mode === 'terminal');
  let showProviderIcon = $derived(
    getShowProviderIcons() && !isTerminal
      && asProviderID(thread.provider) !== null,
  );

  let liveStatus = $derived(getEffectiveThreadStatus(thread));
  let ownPill = $derived(resolveThreadStatusPill(thread, liveStatus, getThreadWaitingOn(thread.id)));
  let attention = $derived(pendingAttention(thread));
  // A flag its agent raised is unread too: the title is bold until the
  // user opens the thread.
  let unread = $derived(owesRead(thread));

  let forkParent = $derived.by<Thread | undefined>(() => {
    if (!thread.forkedFromThreadId) return undefined;
    return getThreadById(thread.forkedFromThreadId);
  });

  function ctx(): ThreadActionCtx {
    return {
      thread,
      isActive,
      clearPane: () => pane?.clear(),
      switchPane: async (t) => {
        if (pane) await openThreadInPane(t, pane);
        else await openThreadInPane(t);
      },
      reportError: (msg, err) => {
        if (pane) pane.setGeneralError(msg, err);
        else addErrorToast(msg, err);
      },
      replacePaneThread: (t) => pane?.replaceThread(t),
    };
  }

  async function handleJumpToParent(e: MouseEvent): Promise<void> {
    e.stopPropagation();
    if (!forkParent) return;
    if (pane) await openThreadFromNavigation(forkParent, pane);
    else await openThreadFromNavigation(forkParent);
  }

  // Inline rename state (owned by the row so the <input> replaces the
  // title span in place — same pattern as ProjectItem).
  let editing = $state(false);
  let editValue = $state('');
  let renameError: string | null = $state(null);
  let inputEl: HTMLInputElement | undefined = $state(undefined);
  let saving = $state(false);

  // Archive-confirm dialog (shown when settings.confirmArchive is true).
  // The right-click Delete path's confirm dialog lives inside
  // ThreadContextMenu; the terminal row-X's lives here (showDeleteConfirm).
  let showArchiveConfirm = $state(false);
  // Delete-confirm dialog for the terminal row-X (shown when
  // settings.confirmDelete is true).
  let showDeleteConfirm = $state(false);

  // Context menu anchor + state.
  let rowEl: HTMLDivElement | undefined = $state(undefined);
  let ctxOpen = $state(false);
  let ctxMounted = $state(false);
  // Tracks whether a DESCENDANT of `.group/thread-row` holds keyboard
  // `:focus-visible`, matching the exact semantics of `:has(:focus-visible)`
  // without registering a relational `:has()` selector in global CSS.
  let rowFocusVisible = $state(false);

  function isElementFocusVisible(target: EventTarget | null): boolean {
    if (!(target instanceof Element)) return false;
    try {
      return target.matches(':focus-visible');
    } catch {
      return false;
    }
  }

  function handleRowFocusIn(e: FocusEvent): void {
    rowFocusVisible = e.target !== rowEl && isElementFocusVisible(e.target);
  }

  function handleRowFocusOut(e: FocusEvent): void {
    const next = e.relatedTarget;
    if (!(next instanceof Node) || next === rowEl || !rowEl?.contains(next)) {
      rowFocusVisible = false;
    }
  }

  // WebKit does not dispatch `focusout` when a focused descendant is removed
  // from the DOM (e.g. exiting inline rename, showing jump-hint pills, or
  // unmounting a descendant button). Reconcile against `activeElement` when any
  // branch that can unmount a focusable descendant changes.
  function syncDescendantFocusVisible(
    _editing: boolean,
    _hasJump: boolean,
    _compact: boolean,
    _isAgent: boolean,
    _isPinned: boolean,
    _isForked: boolean,
  ): Attachment<HTMLDivElement> {
    return (node) => {
      if (!rowFocusVisible) return;
      const active = node.ownerDocument.activeElement;
      if (
        active === null
        || active === node
        || !node.contains(active)
        || !isElementFocusVisible(active)
      ) {
        rowFocusVisible = false;
      }
    };
  }

  /**
   * The row's one activation, from a click or from Enter or Space: the
   * intent's modifier opens a new pane; `range` (a shift-click) extends a
   * selection when the list keeps one.
   */
  function activate(intent: ActivationIntent, range = false) {
    if (editing) return;
    // Picking a row is an unambiguous "I'm picking THIS thread": drop
    // the visual cursor so it doesn't drift from where the user is.
    clearSidebarCursor();
    if (intent.openInNewPane) {
      void openThreadInNewPane(thread);
      return;
    }
    if (range && onSelectClick?.('range')) return;
    if (pane) void openThreadFromNavigation(thread, pane);
    else void openThreadFromNavigation(thread);
  }

  // Enter and Space open the row as they would a native button.
  const rowKeys = roleButtonKeys((intent) => activate(intent));

  function startRename() {
    editing = true;
    editValue = thread.title || '';
    requestAnimationFrame(() => {
      inputEl?.focus();
      inputEl?.select();
    });
  }

  async function saveRename() {
    // The blur of a field Escape just closed (Chromium blurs a removed
    // focused element) is not a save.
    if (saving || !editing) return;
    saving = true;
    let refused: string | null = null;
    try {
      refused = await renameThreadAction(ctx(), editValue);
    } finally {
      saving = false;
      // A refusal keeps the editor open with the reason under it.
      renameError = refused;
      if (refused) requestAnimationFrame(() => inputEl?.focus());
      else {
        editing = false;
        rowFocusVisible = false;
      }
    }
  }

  function cancelRename() {
    editing = false;
    renameError = null;
    rowFocusVisible = false;
  }

  function handleRenameKeydown(e: KeyboardEvent) {
    // Enter confirms the IME candidate while composing a CJK title; committing
    // the rename here would save the pre-composition text and exit edit mode.
    if (isLocalEnter(e) && isImeComposingEvent(e)) return;
    if (isLocalEnter(e)) {
      e.preventDefault();
      saveRename();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      cancelRename();
      void focusRowAfterRename(rowEl);
    }
  }

  function handleArchive(e: MouseEvent) {
    e.stopPropagation();
    if (getSettings().confirmArchive) {
      showArchiveConfirm = true;
    } else {
      void archiveThreadAction(ctx());
    }
  }

  function handleDelete(e: MouseEvent) {
    e.stopPropagation();
    if (getSettings().confirmDelete) {
      showDeleteConfirm = true;
    } else {
      void deleteThreadAction(ctx());
    }
  }

  // An assistant's row ignores any pin its thread holds (sidebarPinGroup),
  // so it offers none, the collapsed section's preview of it included. A
  // person glyph takes the pin's place, and a state line names its soonest
  // loop or watch.
  let isAgent = $derived(isStandingAgent(thread));
  // An assistant's name carries its computer while another attached
  // computer has an assistant of the same name.
  let rowTitle = $derived((isAgent ? assistantDisplayName(thread) : thread.title) || 'Untitled');
  let isPinned = $derived(!isAgent && thread.pinnedAt != null);
  // The pin, archive and delete controls write the row; inert with a reason
  // when the session lacks the grant, the same treatment the context menu
  // gives its rows.
  let operateGrant = $derived(threadScopeGrant('threads:operate', thread.id, thread.projectId));
  // StartNextAssistantThread rides threads:autonomy.
  let nextThreadGrant = $derived(threadScopeGrant('threads:autonomy', thread.id, thread.projectId));
  let isJumpTarget = $derived(
    !inGroup && !isAgent && sidebarPinGroup(thread) === 'front',
  );
  // A standing agent's own row never joins a group: the drag payload says
  // so, and every group target refuses it. A thread it spawned joins
  // groups like any other (docs/specs/standing-agents.md ruling 36).
  let agentBound = $derived(isAgent);

  // The thread's open workers and how many of them wait on the user, as its
  // Agents list counts them (docs/specs/standing-agents.md, "Sidebar").
  let workers = $derived(getThreadWorkerCounts(thread.id));

  function handleRowKeydown(e: KeyboardEvent): void {
    if (editing) return;
    if (rowKeys.keydown(e)) return;
    if (e.key === 'F2') {
      e.preventDefault();
      startRename();
    }
  }

  // Jump-hint label for this row when the user holds Cmd/Ctrl. Reactive:
  // The store tracks rendered pin order while the modifier is held.
  let jumpLabel = $derived.by<string | null>(() => {
    if (!getJumpHintsVisible()) return null;
    return jumpLabelForThread(thread.id) ?? null;
  });
  let jumpShortcut = $derived.by<string | null>(() => {
    if (!jumpLabel) return null;
    // null when that slot's command is unbound — the pill is a hint for a
    // chord that exists, so it renders nothing rather than a chord the
    // user cleared.
    return chordHintForCommand(`thread.jump.${jumpLabel}`);
  });

  // The row's activity stamp. getThreadLiveActivityAt folds in the
  // per-thread streaming box (row objects no longer churn per beat),
  // and getMinuteNow keeps an idle row's relative label creeping
  // forward when using relative ('locale') format.
  let timeLabel = $derived.by(() => {
    if (getSettings().timestampFormat === 'locale') getMinuteNow();
    // Read against the clock of the machine that minted the stamp
    // (transport/backendClock.ts); a row whose owner is not known yet
    // reads as home, which is what every row meant before a second
    // machine could be attached.
    const backend = threadBackend(thread.id) ?? HOME_BACKEND;
    return sidebarTimeLabel(getThreadLiveActivityAt(thread), backend);
  });

  function handleContextMenu(e: MouseEvent) {
    // Cancel an in-flight rename so the menu anchor is a stable row
    // element and the input doesn't swallow the menu's outside-click.
    if (editing) cancelRename();
    e.preventDefault();
    e.stopPropagation();
    ctxMounted = true;
    ctxOpen = true;
  }

  function handleDragStart(e: DragEvent): void {
    if (editing || !e.dataTransfer) {
      e.preventDefault();
      return;
    }
    const payload: ThreadDragPayload = {
      threadId: thread.id,
      projectId: thread.projectId ?? '',
      ...(thread.groupId ? { groupId: thread.groupId } : {}),
      ...(agentBound ? { agentBound: true } : {}),
    };
    e.dataTransfer.effectAllowed = 'copyMove';
    e.dataTransfer.setData(THREAD_ROW_DRAG_MIME, encodeThreadDragPayload(payload));
    // The group drop targets read this during dragover, where the
    // DataTransfer is in protected mode and hands back nothing.
    beginThreadRowDrag(payload);

    const ghost = document.createElement('div');
    ghost.className = 'fixed -top-96 left-0 flex items-center gap-2 rounded-[var(--radius-field)] border border-border-subtle bg-surface-1 px-2 py-1 text-xs text-fg shadow-menu';
    if (pill) {
      const dot = document.createElement('span');
      dot.className = `h-2 w-2 rounded-full ${pill.dotClass}`;
      ghost.appendChild(dot);
    }
    const title = document.createElement('span');
    title.textContent = thread.title || 'Untitled';
    ghost.appendChild(title);
    document.body.appendChild(ghost);
    e.dataTransfer.setDragImage(ghost, 8, 8);
    // Unowned on purpose: the ghost lives on <body>, so this removal must
    // run even if the row unmounts before the next task.
    window.setTimeout(() => ghost.remove(), 0);
  }

  function closeCtxMenu() {
    ctxOpen = false;
  }

  // Indent + pin gutter come from stores/sidebarRowMetrics so a group row and
  // the member rows under it line up to the pixel.
  let rowPaddingLeft = $derived(
    inGroup ? sidebarGroupMemberPaddingLeft(indent) : sidebarRowPaddingLeft(indent),
  );
  // Inside a group the pin centres under the group's folder glyph.
  let pinSlotLeft = $derived(inGroup ? GROUP_MEMBER_PIN_SLOT_LEFT : '0');

  // A thread on an attached machine this client has not reached for a
  // while dims in place and stays readable from the replica (spec §10); a
  // drop shorter than that changes nothing here.
  let machineUnreachable = $derived(threadMachineUnreachableSettled(thread.id, thread.projectId));
  // A status from an unreachable computer is its last report: shown, but
  // still, and labelled as such.
  let unreachableMachine = $derived(unreachableThreadMachineName(thread.id, thread.projectId));
  let pill = $derived(
    unreachableMachine !== null ? lastKnownThreadStatusPill(ownPill, unreachableMachine) : ownPill,
  );
  const WORKTREE_META_OFFSET_PX = 14;
  let worktreeIndent = $derived(sidebarRowInset(rowPaddingLeft, WORKTREE_META_OFFSET_PX));
  let hasWorkerBadges = $derived(workers.needYou > 0 || workers.open + workers.background > 0);
  let hasSublabel = $derived(
    Boolean(thread.worktreePath) || hasMultipleBackends() || Boolean(thread.ticketLink),
  );
  let hasBottomLines = $derived(
    Boolean(editing && renameError) || isAgent || (!editing && (Boolean(attention) || hasSublabel)),
  );
</script>

<!--
  Open-thread marker: a 2px accent bar on the shell's left edge (left of
  the pin gutter) for every thread mounted in some pane; the focused
  pane's thread adds a fill on top. Both derive from the theme's accent
  token. The keyboard cursor keeps its own inset ring, so the two never
  share a channel. The bar is the shell's ::after because the approval /
  input glow (`.status-glow-*` in app.css) owns ::before: an open row
  that is also blocked on the user needs both, and one pseudo-element
  cannot be a 2px bar and a full-row ring at once.
-->
<!--
  The shell, not the row, takes the pointer: click, double-click,
  contextmenu (which is also the phone's long press, via the window-level
  bridge) and drag. The row is the focusable ARIA button, but it is one
  line tall and the worktree / computer sublabel under it is a sibling
  inside the shell. A tap on that sublabel must still open the thread, a
  long press on it must still open THIS row's menu, and a press-and-move
  on it must drag the thread rather than select the label's text. So the
  whole shell is the target and selection is off across it under compact.
  Controls inside the row that own their click stop propagation as before.
-->
{#if thread.forkPreparing}
  <ForkPendingRow title={thread.title} />
{:else}
<!-- Keyboard activation lives on the focusable row inside. -->
<!-- svelte-ignore a11y_no_static_element_interactions, a11y_click_events_have_key_events -->
<div
  onclick={(e) => activate(activationIntent(e), e.shiftKey)}
  ondblclick={startRename}
  oncontextmenu={handleContextMenu}
  ondragstart={handleDragStart}
  ondragend={endThreadRowDrag}
  draggable={!editing && !compact}
  class="group/thread-item relative rounded-[var(--radius-field)] transition-colors cursor-pointer compact:select-none
    {selected ? 'bg-accent/15' : isActive ? 'bg-accent/20' : 'hover:bg-surface-2/30'}
    {isOpen ? 'after:absolute after:left-0 after:inset-y-1 after:w-0.5 after:rounded-full after:bg-accent' : ''}
    {isOpen && !isActive ? 'after:opacity-70' : ''}
    {isCursorTarget ? 'ring-1 ring-accent/70 ring-inset' : (pill?.ringClass ?? '')}
    {pill?.glowClass ?? ''}"
  data-testid="thread-row-shell"
  data-open={isOpen || null}
  data-focused={isActive || null}
  data-cursor-target={isCursorTarget || null}
>
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div
    bind:this={rowEl}
    {@attach syncDescendantFocusVisible(
      editing,
      Boolean(jumpShortcut),
      compact,
      isAgent,
      isPinned,
      Boolean(thread.forkedFromThreadId),
    )}
    onkeydown={handleRowKeydown}
    onkeyup={(e) => { if (!editing) rowKeys.keyup(e); }}
    onblur={rowKeys.blur}
    onfocusin={handleRowFocusIn}
    onfocusout={handleRowFocusOut}
    role="button"
    tabindex={0}
    aria-pressed={selected}
    class="group/thread-row relative flex items-center gap-1.5 h-6 pr-1 compact:h-9 compact:select-none rounded-[var(--radius-field)] cursor-pointer transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40
      {selected || isOpen ? 'text-fg' : 'text-fg-muted group-hover/thread-item:text-fg'}
      {machineUnreachable ? 'opacity-50' : ''}"
    style="padding-left: {rowPaddingLeft}"
    data-testid="thread-row"
    data-sidebar-thread-id={thread.id}
    data-sidebar-jump-target={isJumpTarget ? '' : undefined}
    data-sidebar-agent={isAgent ? '' : undefined}
    data-effective-status={liveStatus}
    data-machine-unreachable={machineUnreachable || undefined}
    data-row-focus-visible={rowFocusVisible ? '' : undefined}
  >
  <!--
    Leading pin slot. Absolutely positioned inside the row's reserved
    pin gutter (its padding-left, sidebarRowMetrics) so the pin sits in the
    gap between the project rail and the row content without
    contributing a flex gap of its own. The wrapper is non-interactive;
    the button inside opts back in to pointer events when visible.
  -->
  <div class="absolute inset-y-0 flex items-center justify-center w-6 pointer-events-none" style="left: {pinSlotLeft}">
    {#if isAgent}
      <span
        class="inline-flex items-center text-accent"
        aria-label="Standing agent"
        title="Standing agent"
        role="img"
        data-testid="thread-row-agent-icon"
      >
        <Icon icon={UserRound} size={11} strokeWidth={1.75} />
      </span>
    {:else}
      <ThreadRowPinButton
        {isPinned}
        pinGroup={thread.pinGroup}
        grant={operateGrant}
        onToggle={() => { if (isPinned) void unpinThreadAction(ctx()); else void pinThreadAction(ctx()); }}
        onCycleBurner={() => void setThreadPinGroupAction(
          ctx(),
          thread.pinGroup === PIN_GROUP_BACK ? PIN_GROUP_FRONT : PIN_GROUP_BACK,
        )}
      />
    {/if}
  </div>

  {#if pill}
    <span
      class="w-1.5 h-1.5 rounded-full shrink-0 {pill.dotClass} {pill.pulse ? 'animate-pulse' : ''}"
      role="status"
      aria-label={pill.label}
      title={pill.label}
      data-testid="thread-row-status-dot"
      data-status={liveStatus}
    ></span>
  {/if}

  {#if editing}
    <!-- svelte-ignore a11y_autofocus -->
    <input
      bind:this={inputEl}
      bind:value={editValue}
      onkeydown={handleRenameKeydown}
      onblur={saveRename}
      disabled={saving}
      aria-label="Rename Thread"
      aria-invalid={renameError !== null}
      oninput={() => { renameError = null; }}
      class="text-xs compact:text-base flex-1 min-w-0 bg-surface-0 border border-accent/50 rounded-[var(--radius-field)] px-1 py-0.5 text-fg focus:outline-none"
      onclick={(e) => e.stopPropagation()}
    />
  {:else}
    {#if isTerminal}
      <!--
        Terminal rows render the boxless lucide `Terminal` glyph (a `>_`
        prompt) — the SAME glyph the chat history shows for bash/terminal
        tool calls (ToolKindIcon kind="terminal"), in the matching green
        `text-ico-terminal` — so a terminal reads as "a terminal" at a glance.

        This is checked BEFORE the draft branch on purpose. The backend marks
        any thread with no persisted items as a draft (store.go: IsDraft is
        "no items exist for the thread"), and a terminal is a degenerate,
        item-less thread, so it reaches this row with isDraft === true. Mode is
        the stronger signal — a terminal is never a composer draft — so it must
        win the icon slot regardless of the draft flag.
      -->
      <span
        class="inline-flex items-center shrink-0 text-ico-terminal"
        data-testid="thread-row-terminal-icon"
        aria-label="Terminal thread"
        title="Terminal"
      >
        <Icon icon={Terminal} size={11} strokeWidth={1.75} />
      </span>
    {:else if thread.isDraft}
      <span
        class="inline-flex items-center shrink-0 text-fg-subtle"
        data-testid="thread-row-draft-icon"
        aria-label="Draft thread"
        title="Draft"
      >
        <Icon icon={FileText} size={11} strokeWidth={1.75} class="opacity-70" />
      </span>
    {/if}
    <span
      data-testid="thread-row-title"
      class="text-xs truncate flex-1 min-w-0 {unread ? 'font-semibold text-fg' : isAgent ? 'font-medium' : ''}"
      title={rowTitle}
    >
      {rowTitle}
    </span>
    {#if hasWorkerBadges}
      {#if workers.needYou > 0}
        <CountBadge
          count={workers.needYou}
          tone="warning"
          title={`${countNoun(workers.needYou, 'worker')} waiting on you`}
          testId="thread-row-workers-need-you"
        />
      {/if}
      {#if workers.open + workers.background > 0}
        {@const totalActivity = workers.open + workers.background}
        {@const activityTitle = workers.open > 0 && workers.background > 0
          ? `${countNoun(workers.open, 'open worker')} · ${countNoun(workers.background, 'background item')}`
          : workers.open > 0
            ? countNoun(workers.open, 'open worker')
            : countNoun(workers.background, 'background item')}
        <span
          class="-ml-0.5 mr-1 shrink-0 min-w-5 text-right text-[0.625rem] tabular-nums text-fg-hint"
          title={activityTitle}
          data-testid="thread-row-workers"
        >
          {totalActivity}
        </span>
      {/if}
    {/if}

    <div class="flex items-center gap-1 shrink-0 -ml-0.5" data-testid="thread-row-trailing">
      {#if isAgent || thread.forkedFromThreadId}
        {#if isAgent}
          <!-- New Thread, Same Assistant: on hover, and at rest under the
               compact layout, which has no hover. -->
          <button
            type="button"
            onclick={(e) => { e.stopPropagation(); void nextAssistantThreadAction(ctx()); }}
            disabled={nextThreadGrant !== 'granted'}
            aria-label="New Thread, Same Assistant"
            title={grantBlockedTitle(nextThreadGrant) ?? 'New Thread, Same Assistant'}
            data-testid="thread-row-next-thread"
            class="flex items-center justify-center h-5 w-5 compact:h-9 compact:w-9 rounded-[var(--radius-field)] shrink-0 cursor-pointer text-fg-subtle hover:text-fg hover:bg-surface-2/40 opacity-0 pointer-events-none transition-opacity duration-150 group-hover/thread-item:opacity-100 group-hover/thread-item:pointer-events-auto group-data-[row-focus-visible]/thread-row:opacity-100 group-data-[row-focus-visible]/thread-row:pointer-events-auto compact:opacity-100 compact:pointer-events-auto focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent/40"
          >
            <Icon icon={SquarePen} size={12} strokeWidth={2} class="opacity-90" />
          </button>
        {/if}
        {#if thread.forkedFromThreadId}
          <ThreadRowForkAffordance {forkParent} onJumpToParent={handleJumpToParent} />
        {/if}
      {/if}
      {#if showProviderIcon}
        <span
          class="inline-flex items-center shrink-0"
          title={providerLabel(thread.provider)}
          role="img"
          aria-label={providerLabel(thread.provider)}
          data-testid="thread-row-provider"
        >
          <ProviderIcon provider={thread.provider} size={12} />
        </span>
      {/if}
      <!--
        Right-side slot. A fixed min-w-5 keeps the layout stable when the
        time label fades out and the action button (archive or delete)
        fades in on hover / keyboard focus. Both live in `relative` so the
        button can absolute-position over the time without pushing layout.
        The keyboard reveal keys off `group-data-[row-focus-visible]/thread-row`
        (stamped from `:focus-visible` on focusin) rather than `:focus-within`
        or `:has()`, so a mouse click on the tabindex=0 row doesn't leave the
        action stuck visible and Blink registers no relational `:has()` rule.
      -->
      <div class="relative shrink-0 flex items-center justify-end min-w-5">
        {#if jumpShortcut}
          <!--
            Modifier-held jump-hint pill. Fades in on the right side,
            replacing the relative-time stamp. The shown keybinding navigates to
            this row when active.
          -->
          <span
            class="inline-flex h-5 items-center rounded-[var(--radius-field)] border border-border-subtle bg-surface-1/90 px-1.5 font-mono text-[0.625rem] font-medium text-fg shadow-sheet pointer-events-none"
            aria-hidden="true"
            data-testid="thread-row-jump-hint"
          >
            {jumpShortcut}
          </span>
        {:else}
          <span
            class="text-[0.625rem] tabular-nums text-fg-hint transition-opacity duration-150 pointer-events-none group-hover/thread-item:opacity-0 group-data-[row-focus-visible]/thread-row:opacity-0"
            data-testid="thread-row-time"
          >
            {timeLabel}
          </span>
          <!--
            Hover actions stay unmounted while the jump-hint pill is up —
            otherwise the absolutely-positioned archive/delete button paints
            over the ctrl+# pill on the hovered row.
          -->
          <div
            class="absolute inset-y-0 right-0 flex items-center opacity-0 pointer-events-none transition-opacity duration-150 group-hover/thread-item:opacity-100 group-hover/thread-item:pointer-events-auto group-data-[row-focus-visible]/thread-row:opacity-100 group-data-[row-focus-visible]/thread-row:pointer-events-auto"
          >
            <ThreadRowActions
              onArchive={isTerminal ? undefined : handleArchive}
              onDelete={isTerminal ? handleDelete : undefined}
              grant={operateGrant}
            />
          </div>
        {/if}
      </div>
    </div>
    {#if compact}
      <SidebarRowMenuButton label="Thread actions" testId="thread-row-menu" onOpen={handleContextMenu} />
    {/if}
  {/if}
  </div>

  {#if hasBottomLines}
    {#if editing && renameError}
      <p role="alert" class="px-2 pb-1 text-[0.625rem] text-error" style="padding-left: {worktreeIndent}" data-testid="thread-row-rename-error">{renameError}</p>
    {:else}
      <!-- The lines under the row: the first tucks under the row's own
           bottom padding, and each later one under the line above it, so
           any of them may be absent. -->
      <div class="thread-row-lines" data-testid="thread-row-lines">
        {#if attention && !editing}
          <ThreadAttentionLine {attention} indent={worktreeIndent} />
        {/if}
        {#if isAgent}
          <!-- An assistant's lines start under its title: its glyph sits in
               the pin column, so nothing stands before the title to clear. -->
          <AgentStateLine threadId={thread.id} indent={rowPaddingLeft} />
          {#if agentProjects != null}
            <div
              class="thread-row-line relative flex h-3.5 items-center pr-1 text-[0.625rem] leading-none text-fg-hint"
              style="padding-left: {rowPaddingLeft}"
              title={agentProjects}
              data-testid="thread-row-agent-projects"
            >
              <span class="min-w-0 truncate">{agentProjects}</span>
            </div>
          {/if}
        {:else if !editing && hasSublabel}
          <ThreadRowSublabel {thread} indent={worktreeIndent} />
        {/if}
      </div>
    {/if}
  {/if}
</div>

{#if ctxMounted || showArchiveConfirm || showDeleteConfirm}
  {#if ctxMounted}
    <ThreadContextMenu
      {thread}
      {pane}
      anchor={rowEl}
      open={ctxOpen}
      onClose={closeCtxMenu}
      onRename={startRename}
      {isActive}
      {agentBound}
    />
  {/if}

  {#if showArchiveConfirm}
    <ConfirmDialog
      open={true}
      title="Archive Thread"
      description="This will hide the thread from the sidebar. Open Settings → Storage to find it later."
      confirmLabel="Archive"
      onConfirm={() => { showArchiveConfirm = false; void archiveThreadAction(ctx()); }}
      onCancel={() => { showArchiveConfirm = false; }}
    />
  {/if}

  {#if showDeleteConfirm}
    <ConfirmDialog
      open={true}
      title="Delete Terminal"
      description="This will remove the terminal from the sidebar and close its shell. This cannot be undone."
      confirmLabel="Delete"
      destructive={true}
      onConfirm={() => { showDeleteConfirm = false; void deleteThreadAction(ctx()); }}
      onCancel={() => { showDeleteConfirm = false; }}
    />
  {/if}
{/if}

{/if}
