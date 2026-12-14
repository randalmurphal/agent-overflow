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
  import { headerSegmentSeparatorClasses } from './headerSegmentClasses';

  interface Props {
    pane: ThreadPane;
    onPaneDragStart?: (event: DragEvent) => void;
  }

  let { pane, onPaneDragStart }: Props = $props();
  let compact = $derived(isCompactLayout());
  let width = $state(0);
  let narrow = $derived(compact || (width > 0 && width < 760));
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
    bind:clientWidth={width}
    data-narrow={narrow || undefined}
    data-testid="chat-header"
    data-transport-tap-hold
    class="@container/chat-header relative z-10 flex items-center gap-2 border-b border-border-subtle bg-transparent px-5 data-narrow:px-2 data-narrow:gap-1 py-2 shrink-0 min-w-0 flex-wrap compact:gap-y-0 compact:px-2 compact:pb-1 compact:pt-[max(0.25rem,env(safe-area-inset-top))]"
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
      {#if !narrow && pane.thread.projectId}
        <ChatHeaderProject {pane} class="max-w-[14rem] text-text-secondary" />
        <span class={headerSegmentSeparatorClasses} aria-hidden="true">/</span>
      {/if}
      <PaneTitleHandle
        {pane}
        {onPaneDragStart}
        class="grow basis-[8rem] max-w-max"
        titleTestId="chat-header-title"
        inputTestId="chat-header-title-input"
      />
      {@render titlePendingMark()}
      <SideChatKeepButton {pane} />
      <AgentThreadOpenAsPaneButton {pane} />
      {#if narrow}
        <ChatHeaderFactsLine {pane} iconOnly={width < 650} />
      {:else}
        <ComposerWorkspaceStrip {pane} />
      {/if}
      <div class="ml-auto flex max-w-full flex-wrap items-center justify-end gap-1">
        <ChatHeaderActions {pane} />
        <PanePromoteButton paneId={pane.paneId} />
        <PaneCloseButton paneId={pane.paneId} testId="pane-close" />
      </div>
    {/if}
    {#if narrow && naming && pane.workspace && !pane.thread.askCopy}
      <div class="flex w-full min-w-0 items-center pl-7" data-testid="chat-header-worktree-naming">
        <WorktreeNameInput {pane} {workspaceLock} />
      </div>
    {/if}
  </div>
{/if}
