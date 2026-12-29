<script lang="ts">
  // Chat header: the project crumb and the shared pane title
  // (PaneTitleHandle — renameable, draggable), the action cluster on the
  // right (ChatHeaderActions: PR/diff badges, git actions, the Thread
  // actions menu), and the status line over the bottom border
  // (PaneHeaderLine: focus, or a background pane's attention state). Nothing
  // here needs to render mode chrome.
  //
  // Title regeneration is a row of the actions menu. While a run the user
  // asked for is in flight, a spinner sits beside the title it will replace.
  import type { ThreadPane } from '../../stores/thread.svelte';
  import PaneTitleHandle from '../panes/PaneTitleHandle.svelte';
  import PaneHeaderLine from '../panes/PaneHeaderLine.svelte';
  import PaneCloseButton from '../panes/PaneCloseButton.svelte';
  import PanePromoteButton from '../panes/PanePromoteButton.svelte';
  import SideChatKeepButton from '../panes/SideChatKeepButton.svelte';
  import AgentThreadOpenAsPaneButton from '../panes/AgentThreadOpenAsPaneButton.svelte';
  import ChatHeaderActions from './ChatHeaderActions.svelte';
  import ChatHeaderProject from './ChatHeaderProject.svelte';
  import ChatHeaderFactsLine from './ChatHeaderFactsLine.svelte';
  import ComposerWorkspaceStrip from '../composer/ComposerWorkspaceStrip.svelte';
  import WorktreeNameInput from '../composer/workspace/WorktreeNameInput.svelte';
  import { createWorkspaceChangeLockState } from '../../stores/workspaceChangeLock.svelte';
  import { worktreeIntentForThread } from '../../stores/worktreeIntent.svelte';
  import ArrowLeft from '@lucide/svelte/icons/arrow-left';
  import Icon from '../primitives/Icon.svelte';
  import SteppedSpinner from '../primitives/SteppedSpinner.svelte';
  import PaneHeaderIconButton from '../panes/PaneHeaderIconButton.svelte';
  import { isCompactLayout, showCompactList } from '../../stores/layoutMode.svelte';
  import { getSettings } from '../../stores/settings.svelte';
  import { titleGenerationPending } from '../../stores/threadTitleGeneration.svelte';
  import { hasMultipleBackends } from '../../stores/attachedBackends.svelte';
  import { measureDensity, watchDensity } from '../composer/densityLadder';
  import { headerDensities, singleComputerDensities, headerSegmentSeparatorClasses, type HeaderDensity } from './headerSegmentClasses';

  interface Props {
    pane: ThreadPane;
    onPaneDragStart?: (event: DragEvent) => void;
  }

  let { pane, onPaneDragStart }: Props = $props();
  let compact = $derived(isCompactLayout());
  let density = $state<HeaderDensity>('full');
  function fitHeader(row: HTMLElement) {
    return watchDensity(
      row,
      () => measureDensity(row, hasMultipleBackends() ? headerDensities : singleComputerDensities),
      next => { density = next; },
      { watchLabels: true },
    );
  }
  const workspaceLock = createWorkspaceChangeLockState(() => pane);
  let intent = $derived(worktreeIntentForThread(pane.thread));
  let naming = $derived(intent.creatingBranch || intent.mode === 'new-worktree');
  let titlePending = $derived(pane.threadId ? titleGenerationPending(pane.threadId) : false);
</script>

{#snippet titlePendingMark()}
  {#if titlePending}
    <span
      role="status"
      aria-label="Regenerating title"
      title="Regenerating title"
      data-testid="thread-title-regenerating"
      class="flex shrink-0 text-fg-hint"
    >
      <SteppedSpinner size={12} animate={!getSettings().lowPowerMode} />
    </span>
  {/if}
{/snippet}

{#if pane.thread}
  <!-- The timeline fade overdraws its composited clip by one pixel. Keep the
       header's existing bottom border (and the status line over it) above
       that overlap. -->
  <div
    data-testid="chat-header"
    data-transport-tap-hold
    class="pane-titlebar @container/chat-header relative z-10 flex items-center gap-2 border-b border-border-subtle bg-transparent px-2 py-2 shrink-0 min-w-0 flex-wrap compact:gap-y-0 compact:pb-1 compact:pt-[max(0.25rem,env(safe-area-inset-top))]"
  >
    <PaneHeaderLine paneId={pane.paneId} thread={pane.thread} />
    {#if compact}
      <div class="flex w-full min-w-0 items-center gap-1" data-testid="chat-header-title-row">
        <PaneHeaderIconButton label="Back to threads" testId="compact-back" onclick={showCompactList}>
          <Icon icon={ArrowLeft} size={14} strokeWidth={2} />
        </PaneHeaderIconButton>
        <PaneTitleHandle
          {pane}
          fade
          titleTestId="chat-header-title"
          inputTestId="chat-header-title-input"
        />
        {@render titlePendingMark()}
        <SideChatKeepButton {pane} />
        <AgentThreadOpenAsPaneButton {pane} />
        <ChatHeaderFactsLine {pane} />
        <ChatHeaderActions {pane} />
      </div>
    {:else}
      <div class="chat-identity flex min-w-0 grow basis-[13rem] items-center" data-density={density} {@attach fitHeader}>
        <div class="title-group contents">
          {#if pane.thread.projectId}
            <ChatHeaderProject {pane} class="project-crumb max-w-[14rem] text-text-secondary" />
            <span class={headerSegmentSeparatorClasses} aria-hidden="true">/</span>
          {/if}
          <PaneTitleHandle
            {pane}
            {onPaneDragStart}
            class="thread-title grow basis-[22rem] max-w-max"
            titleTestId="chat-header-title"
            inputTestId="chat-header-title-input"
          />
          {@render titlePendingMark()}
          <SideChatKeepButton {pane} />
          <AgentThreadOpenAsPaneButton {pane} />
        </div>
        <ComposerWorkspaceStrip {pane} />
      </div>
      <div class="header-actions ml-auto flex max-w-full flex-wrap items-center justify-end gap-1">
        <ChatHeaderActions {pane} />
        <PanePromoteButton paneId={pane.paneId} />
        <PaneCloseButton paneId={pane.paneId} testId="pane-close" />
      </div>
    {/if}
    {#if compact && naming && pane.workspace && !pane.thread.askCopy}
      <div class="flex w-full min-w-0 items-center pl-7" data-testid="chat-header-worktree-naming">
        <WorktreeNameInput {pane} {workspaceLock} />
      </div>
    {/if}
  </div>
{/if}

<style>
  .chat-identity {
    padding-left: clamp(0px, 5cqi - 2rem, 0.75rem);
    column-gap: clamp(0.25rem, 2cqi - 0.5rem, 0.5rem);
  }
  .chat-identity :global(.header-workspace) {
    column-gap: inherit;
  }
  .chat-identity :global([data-header-picker]) {
    gap: 0.25rem;
    padding-inline: 0.25rem;
  }
  .header-actions {
    padding-right: clamp(0px, 5cqi - 2rem, 0.75rem);
  }

  /* Measure full labels before shortening the title. The final layout
     keeps the pickers in place and shares the remaining space with it. */
  .chat-identity:not([data-density='icons']) .title-group > :global(:is(button, span)) {
    flex-shrink: 0;
  }
  .chat-identity:not([data-density='full']) :global([data-header-picker='machine'] > :not(:first-child)),
  .chat-identity[data-density='icons'] :global([data-header-picker='worktree'] > :not(:first-child)),
  .chat-identity[data-density='icons'] :global([data-header-picker='branch'] > :last-child),
  .chat-identity :global([data-repeat-branch] > :not(:first-child)) {
    display: none;
  }
  .chat-identity[data-density='icons'] {
    gap: 0.125rem;
  }
  .chat-identity[data-density='icons'] .title-group {
    display: flex;
    /* Reserve room for both labels, but give the branch anything
       a short title or project icon leaves unused. */
    flex: 1 0 clamp(6rem, 45%, 15rem);
    min-width: 0;
    max-width: max-content;
    align-items: center;
    gap: inherit;
  }
  .chat-identity[data-density='icons'] :global(.project-crumb) {
    padding-inline: 0.125rem;
  }
  .chat-identity[data-density='icons'] .title-group > :global(span:has(input)),
  .chat-identity[data-density='icons'] :global(.thread-title) {
    flex: 1 0 min(8rem, 63%);
  }
  .chat-identity[data-density='icons'] :global(.header-workspace) {
    flex-shrink: 1;
    min-width: 0;
  }
  .chat-identity :global([data-header-picker]:not([data-header-picker='branch'])) {
    flex-shrink: 0;
  }

  /* Only the naming input wraps. Keep its identity and focus. */
  .chat-identity[data-density='icons']:has(:global(.header-naming)) {
    flex-wrap: wrap;
  }
  .chat-identity[data-density='icons']:has(:global(.header-naming)) .title-group {
    flex-basis: 0;
  }
  .chat-identity[data-density='icons']:has(:global(.header-naming)) + .header-actions {
    align-self: flex-start;
  }
  .chat-identity[data-density='icons'] :global(.header-workspace:has(.header-naming)) {
    display: contents;
  }
  .chat-identity[data-density='icons']:has(:global(.header-naming)) :global([data-header-picker='branch']) {
    max-width: 40%;
  }
  .chat-identity[data-density='icons'] :global(.header-naming) {
    flex-basis: 100%;
  }
</style>
