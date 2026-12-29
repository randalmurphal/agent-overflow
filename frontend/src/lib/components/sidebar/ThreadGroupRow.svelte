<script lang="ts">
  import { isLocalEnter } from '../../utils/localEnter';
  import type { ThreadPane } from '../../stores/thread.svelte';
  import type { ThreadGroup } from '../../types/models';
  import { toggleGroup } from '../../stores/sidebar.svelte';
  import { focusRowAfterRename } from './renameFocus';
  import { consumePendingGroupRename } from '../../stores/threadGroups.svelte';
  import { getJumpHintsVisible, jumpLabelForGroup } from '../../stores/keyboardModifiers.svelte';
  import { chordHintForCommand } from '../../stores/keybindings.svelte';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import Plus from '@lucide/svelte/icons/plus';
  import Folder from '@lucide/svelte/icons/folder';
  import FolderOpen from '@lucide/svelte/icons/folder-open';
  import Icon from '../primitives/Icon.svelte';
  import ThreadGroupContextMenu from './ThreadGroupContextMenu.svelte';
  import SidebarRowMenuButton from './SidebarRowMenuButton.svelte';
  import {
    moveThreadsToGroupAction,
    newThreadInGroupAction,
    renameThreadGroupAction,
  } from './threadGroupActions';
  import { isImeComposingEvent } from '../../utils/imeComposition';
  import { GROUP_ROW_PADDING_LEFT } from '../../stores/sidebarRowMetrics';
  import {
    canDropThreadInGroup,
    endThreadRowDrag,
    threadDragPayloadForEvent,
  } from '../../utils/threadDragPayload';
  import { projectScopeGrant } from '../../transport/entityScopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import type { ThreadLiveStatus } from '../../types/models';
  import type { ThreadStatusPill } from '../../utils/threadStatusPill';

  interface Props {
    group: ThreadGroup;
    pane: ThreadPane | null;
    expanded: boolean;
    /** How many top-level members the group has. */
    memberCount: number;
    /**
     * True while a droppable thread hovers this group — including over one of
     * its member rows, which is why the state is owned by ProjectThreadList
     * and handed back down rather than kept here.
     */
    dropActive?: boolean;
    /**
     * Reports this row's own hover enter/leave to that owner. `accepts` is
     * false for a payload this group refuses (its own member): the pointer is
     * still OVER the group, so the container behind must not offer to ungroup
     * underneath it, but nothing here lights up.
     */
    onDropTargetChange?: (active: boolean, accepts: boolean) => void;
    /**
     * The members' bubbled status. A collapsed group shows it as one dot;
     * expanded, each member shows its own (ruling 33).
     */
    status?: { liveStatus: ThreadLiveStatus; pill: ThreadStatusPill } | null;
  }

  let {
    group,
    pane,
    expanded,
    memberCount,
    dropActive = false,
    onDropTargetChange,
    status = null,
  }: Props = $props();

  let rowEl: HTMLDivElement | undefined = $state(undefined);
  let ctxOpen = $state(false);
  let ctxMounted = $state(false);

  // A group row is always top-level; its chevron centres on the pin column.
  const rowPaddingLeft = GROUP_ROW_PADDING_LEFT;
  // Rename, new-thread and the menu's rows all write on the project's
  // computer under `threads:operate`. The controls stay and go inert.
  let operateGrant = $derived(projectScopeGrant('threads:operate', group.projectId));
  let operateUngranted = $derived(operateGrant !== 'granted');

  // Modifier-held group-jump pill ("1".."9") when Mod+G targets visible groups.
  let jumpLabel = $derived.by<string | null>(() => {
    if (!getJumpHintsVisible()) return null;
    return jumpLabelForGroup(group.id) ?? null;
  });
  let jumpShortcut = $derived.by<string | null>(() => {
    if (!jumpLabel) return null;
    return chordHintForCommand(`thread.jump.${jumpLabel}`);
  });

  // ── Inline rename ────────────────────────────────────────────────────────
  let editing = $state(false);
  let editValue = $state('');
  let inputEl: HTMLInputElement | undefined = $state(undefined);
  let saving = $state(false);

  function startRename(): void {
    // Double-click, F2 and the menu all land here; a session that cannot
    // write the name must not be handed an editor whose save is refused.
    if (operateUngranted) return;
    editing = true;
    editValue = group.name;
    requestAnimationFrame(() => {
      inputEl?.focus();
      inputEl?.select();
    });
  }

  function cancelRename(): void {
    editing = false;
  }

  async function saveRename(): Promise<void> {
    // The blur of a field Escape just closed (Chromium blurs a removed
    // focused element) is not a save.
    if (saving || !editing) return;
    // A blank name is not a rename the backend will take, and round-tripping
    // to be told so would cost a toast the user did not earn. Treat it the
    // way Escape is treated.
    if (!editValue.trim()) {
      cancelRename();
      return;
    }
    saving = true;
    try {
      await renameThreadGroupAction(group, editValue);
    } finally {
      saving = false;
      editing = false;
    }
  }

  function handleRenameKeydown(e: KeyboardEvent): void {
    // Enter confirms the IME candidate while composing; committing here
    // would save the pre-composition text and leave edit mode.
    if (isLocalEnter(e) && isImeComposingEvent(e)) return;
    if (isLocalEnter(e)) {
      e.preventDefault();
      void saveRename();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      cancelRename();
      void focusRowAfterRename(rowEl);
    }
  }

  // A group is born named "New Group" with its rename already requested, so
  // the first thing its row does is open the editor over that placeholder.
  $effect(() => {
    if (consumePendingGroupRename(group.id)) startRename();
  });

  // ── Expansion + menu ─────────────────────────────────────────────────────
  function toggleExpansion(): void {
    if (editing) return;
    toggleGroup(group.id);
  }

  function handleChevronClick(e: MouseEvent): void {
    e.stopPropagation();
    toggleExpansion();
  }

  function handleKeydown(e: KeyboardEvent): void {
    if (editing || e.target !== e.currentTarget) return;
    if (isLocalEnter(e) || e.key === ' ') {
      e.preventDefault();
      toggleExpansion();
      return;
    }
    if (e.key === 'F2') {
      e.preventDefault();
      startRename();
    }
  }

  function handleContextMenu(e: MouseEvent): void {
    if (editing) cancelRename();
    e.preventDefault();
    e.stopPropagation();
    ctxMounted = true;
    ctxOpen = true;
  }

  // ── Drop target ──────────────────────────────────────────────────────────
  // dragenter/dragleave fire per descendant element, so a plain leave handler
  // would drop the highlight the moment the pointer crossed the chevron. The
  // counter is the standard fix: the row is left only when every enter has
  // been matched.
  let dragDepth = 0;

  function acceptsDrag(e: DragEvent): boolean {
    const payload = threadDragPayloadForEvent(e);
    return payload !== null && canDropThreadInGroup(payload, group.projectId, group.id);
  }

  /**
   * A thread drag over this row is THIS row's business even when it is
   * refused — a member dragged over its own group must not fall through to
   * the container behind, which would offer to ungroup it.
   */
  function claimsDrag(e: DragEvent): boolean {
    return threadDragPayloadForEvent(e) !== null;
  }

  function clearDropActive(): void {
    dragDepth = 0;
    onDropTargetChange?.(false, false);
  }

  function handleDragEnter(e: DragEvent): void {
    if (!claimsDrag(e)) return;
    e.stopPropagation();
    dragDepth += 1;
    const accepts = acceptsDrag(e);
    if (accepts) e.preventDefault();
    onDropTargetChange?.(true, accepts);
  }

  function handleDragOver(e: DragEvent): void {
    if (!e.dataTransfer) return;
    // The container behind this row ungroups; nothing this row has an opinion
    // about may also reach it.
    if (!claimsDrag(e)) return;
    e.stopPropagation();
    const accepts = acceptsDrag(e);
    onDropTargetChange?.(true, accepts);
    if (!accepts) {
      // No preventDefault: the drop is refused outright, and the cursor says so.
      e.dataTransfer.dropEffect = 'none';
      return;
    }
    e.preventDefault();
    e.dataTransfer.dropEffect = 'move';
  }

  function handleDragLeave(): void {
    dragDepth -= 1;
    if (dragDepth <= 0) clearDropActive();
  }

  function handleDrop(e: DragEvent): void {
    const payload = threadDragPayloadForEvent(e);
    clearDropActive();
    if (!payload) return;
    e.stopPropagation();
    // The drag is over whether or not this group takes it, and the source row
    // may have unmounted mid-drag, so no dragend is coming to clear the record.
    endThreadRowDrag();
    if (!canDropThreadInGroup(payload, group.projectId, group.id)) return;
    e.preventDefault();
    void moveThreadsToGroupAction([payload.threadId], group.id);
  }
</script>

<div
  class="group/thread-item relative rounded-[var(--radius-field)] transition-colors hover:bg-surface-2/30
    {dropActive ? 'bg-accent/15 ring-1 ring-accent/40 ring-inset' : ''}"
  data-testid="thread-group-row-shell"
  data-drop-active={dropActive || null}
  ondragenter={handleDragEnter}
  ondragover={handleDragOver}
  ondragleave={handleDragLeave}
  ondrop={handleDrop}
  role="presentation"
>
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div
    bind:this={rowEl}
    onclick={toggleExpansion}
    ondblclick={startRename}
    oncontextmenu={handleContextMenu}
    onkeydown={handleKeydown}
    role="button"
    tabindex={0}
    draggable={false}
    aria-expanded={expanded}
    class="group/thread-row relative flex items-center gap-1.5 h-6 pr-1 compact:h-9 compact:select-none rounded-[var(--radius-field)] cursor-pointer transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
    style="padding-left: {rowPaddingLeft}"
    data-testid="thread-group-row"
    data-sidebar-group-id={group.id}
    data-expanded={expanded}
  >
    <!-- Always rendered, even for an empty group: the chevron is what says
         "this row contains things", and a group that shows one only once it
         has a member reads as a different kind of row each time. -->
    <button
      type="button"
      onclick={handleChevronClick}
      data-testid="thread-group-row-expand"
      aria-label={expanded ? 'Collapse group' : 'Expand group'}
      aria-expanded={expanded}
      class="flex items-center justify-center w-4 h-4 rounded text-fg-subtle hover:text-fg hover:bg-surface-2/30 shrink-0 cursor-pointer focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent/40"
    >
      <Icon
        icon={ChevronRight}
        size={11}
        strokeWidth={2.5}
        class={'opacity-80 transition-transform ' + (expanded ? 'rotate-90' : '')}
      />
    </button>

    <span class="inline-flex items-center shrink-0 text-fg-subtle" aria-hidden="true" data-testid="thread-group-row-folder">
      <Icon icon={expanded ? FolderOpen : Folder} size={11} strokeWidth={1.75} />
    </span>

    {#if !expanded && status}
      <span
        class="w-1.5 h-1.5 rounded-full shrink-0 {status.pill.dotClass} {status.pill.pulse ? 'animate-pulse' : ''}"
        role="status"
        aria-label={status.pill.label}
        title={status.pill.label}
        data-testid="thread-group-row-status-dot"
        data-status={status.liveStatus}
      ></span>
    {/if}

    {#if editing}
      <input
        bind:this={inputEl}
        bind:value={editValue}
        onkeydown={handleRenameKeydown}
        onblur={saveRename}
        disabled={saving}
        aria-label="Rename Group"
        class="text-xs compact:text-base flex-1 min-w-0 bg-surface-0 border border-accent/50 rounded-[var(--radius-field)] px-1 py-0.5 text-fg focus:outline-none"
        onclick={(e) => e.stopPropagation()}
      />
    {:else}
      <span
        data-testid="thread-group-row-name"
        class="text-xs font-medium truncate flex-1 min-w-0 text-fg-muted group-hover/thread-item:text-fg"
        title={group.name}
      >
        {group.name}
      </span>
      {#if jumpShortcut}
        <span
          class="inline-flex h-5 items-center rounded-[var(--radius-field)] border border-border-subtle bg-surface-1/90 px-1.5 font-mono text-[0.625rem] font-medium text-fg shadow-sheet pointer-events-none shrink-0"
          aria-hidden="true"
          data-testid="thread-group-row-jump-hint"
        >
          {jumpShortcut}
        </span>
      {:else}
        {#if !expanded}
          <span
            class="-ml-0.5 shrink-0 min-w-5 text-right text-[0.625rem] tabular-nums text-fg-hint"
            data-testid="thread-group-row-count"
          >
            {memberCount}
          </span>
        {/if}
        <button
          type="button"
          aria-label="New Thread in Group"
          title={grantBlockedTitle(operateGrant) ?? 'New Thread in Group'}
          disabled={operateUngranted}
          data-testid="thread-group-new-thread"
          onclick={(e) => {
            e.stopPropagation();
            void newThreadInGroupAction(group, pane);
          }}
          ondblclick={(e) => e.stopPropagation()}
          class="flex h-5 w-5 compact:h-9 compact:w-9 shrink-0 items-center justify-center rounded-[var(--radius-field)] text-fg-subtle hover:text-fg hover:bg-surface-2/30 opacity-0 group-hover/thread-item:opacity-100 group-focus-within/thread-item:opacity-100 compact:opacity-100 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent/40"
        >
          <Icon icon={Plus} size={12} strokeWidth={2} />
        </button>
        <SidebarRowMenuButton label="Group actions" testId="thread-group-row-menu" onOpen={handleContextMenu} />
      {/if}
    {/if}
  </div>
</div>

{#if ctxMounted}
  <ThreadGroupContextMenu
    {group}
    {pane}
    anchor={rowEl}
    open={ctxOpen}
    onClose={() => { ctxOpen = false; }}
    onRename={startRename}
  />
{/if}
