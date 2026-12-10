<script lang="ts">
  // Transient HUD for Hold-Mod + G group jumping when any active 1..9 target
  // is not mounted in the visible sidebar DOM (collapsed sidebar, collapsed
  // group with hidden members, truncated "Show N More" group, collapsed
  // project, or compact thread screen). Dormant at rest; disappears the instant
  // Mod releases or Esc cancels.
  import type { ThreadPane } from '../../stores/thread.svelte';
  import {
    areGroupJumpTargetsRendered,
    findJumpGroup,
    getJumpHintsVisible,
    getJumpMode,
    hasOtherVisibleGroup,
  } from '../../stores/keyboardModifiers.svelte';
  import { chordHintForCommand } from '../../stores/keybindings.svelte';
  import { getCompactScreen, isCompactLayout } from '../../stores/layoutMode.svelte';
  import { airspaceSurface } from '../../utils/paneAirspace.svelte';
  import { readSidebarGroupJumpSnapshot } from './sidebarListing';
  import Folder from '@lucide/svelte/icons/folder';
  import FolderOpen from '@lucide/svelte/icons/folder-open';
  import Icon from '../primitives/Icon.svelte';

  interface Props {
    pane: ThreadPane | null;
  }

  let { pane }: Props = $props();

  let overlay = $derived.by(() => {
    if (!getJumpHintsVisible()) return null;
    const mode = getJumpMode();
    if (mode.kind === 'pins') return null;

    const compactListHidden = isCompactLayout() && getCompactScreen() !== 'list';
    if (!compactListHidden && areGroupJumpTargetsRendered()) return null;

    const snapshot = readSidebarGroupJumpSnapshot(pane);
    const groupChord = chordHintForCommand('thread.jump.group') ?? 'G';

    if (mode.kind === 'group-threads') {
      const group = findJumpGroup(snapshot, mode.groupId);
      if (!group || group.threads.length === 0) return null;
      return {
        mode: 'group-threads' as const,
        title: group.name,
        cycleHint: `${groupChord} ${hasOtherVisibleGroup(snapshot, group.id) ? 'groups' : 'pins'} · Esc`,
        items: group.threads.map((thread, idx) => ({
          id: thread.id,
          index: idx + 1,
          shortcut: chordHintForCommand(`thread.jump.${idx + 1}`),
          label: thread.title || 'Untitled',
          meta: null as string | null,
          active: snapshot.focusedThreadId === thread.id,
        })),
      };
    }

    if (snapshot.visibleGroups.length === 0) return null;
    const distinctProjects = new Set(snapshot.visibleGroups.map((group) => group.projectName)).size;
    return {
      mode: 'groups' as const,
      title: 'Groups',
      cycleHint: `${groupChord} pins · Esc`,
      items: snapshot.visibleGroups.map((group, idx) => ({
        id: group.id,
        index: idx + 1,
        shortcut: chordHintForCommand(`thread.jump.${idx + 1}`),
        label: group.name,
        meta: distinctProjects > 1 ? `${group.projectName} · ${group.memberCount}` : String(group.memberCount),
        active: snapshot.focusedGroup?.id === group.id,
      })),
    };
  });
</script>

{#if overlay}
  <div
    class="pointer-events-none fixed inset-x-0 top-3 compact:top-[max(0.75rem,env(safe-area-inset-top))] z-[80] flex justify-center px-4"
    data-testid="group-jump-overlay"
    data-jump-mode={overlay.mode}
    aria-hidden="true"
  >
    <div
      use:airspaceSurface={{ overlay: false }}
      class="w-fit max-w-[min(36rem,calc(100vw-2rem))] rounded-[var(--radius-control)] border border-border-subtle bg-surface-1 px-3 py-2 shadow-menu"
    >
      <div class="mb-1.5 flex items-center justify-between gap-4 text-[0.6875rem]">
        <span class="flex min-w-0 items-center gap-1.5 font-medium text-fg" data-testid="group-jump-overlay-title">
          <Icon
            icon={overlay.mode === 'group-threads' ? FolderOpen : Folder}
            size={12}
            strokeWidth={1.75}
            class="shrink-0 text-fg-subtle"
          />
          <span class="truncate">{overlay.title}</span>
        </span>
        <span class="shrink-0 font-mono text-[0.625rem] text-fg-hint" data-testid="group-jump-overlay-hint">
          {overlay.cycleHint}
        </span>
      </div>
      <div class="flex flex-wrap gap-1.5" data-testid="group-jump-overlay-items">
        {#each overlay.items as item (item.id)}
          <div
            class="flex max-w-full items-center gap-1.5 rounded-[var(--radius-field)] border px-2 py-1 text-xs {item.active ? 'border-accent/50 bg-accent/15 text-fg' : 'border-border-subtle bg-surface-0 text-fg-muted'}"
            data-testid="group-jump-overlay-item"
            data-jump-index={item.index}
            data-jump-target-id={item.id}
            data-active={item.active || undefined}
          >
            {#if item.shortcut}
              <span
                class="inline-flex h-4 items-center rounded-[var(--radius-field)] border border-border-subtle bg-surface-1 px-1 font-mono text-[0.625rem] font-medium text-fg shrink-0"
                data-testid="group-jump-overlay-pill"
              >
                {item.shortcut}
              </span>
            {/if}
            <span class="truncate">{item.label}</span>
            {#if item.meta}
              <span class="shrink-0 text-[0.625rem] tabular-nums text-fg-hint">{item.meta}</span>
            {/if}
          </div>
        {/each}
      </div>
    </div>
  </div>
{/if}
