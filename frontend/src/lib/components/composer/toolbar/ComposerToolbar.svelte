<script lang="ts">
  // Bottom row of the composer card. Controls sit right-clustered immediately
  // left of Dictation (desktop) and Send:
  //   [Zap if fast] [ThreadOptionsMenu (non-default icons + sliders)] [Model + Effort trigger] [Dictation?] [Send]
  // Rate-limit and context meters live in ComposerWorkspaceLiveStrip
  // (desktop) and ActivityRail (compact).
  import { onMount } from 'svelte';
  import type { ThreadPane } from '../../../stores/thread.svelte';
  import ModelProviderMenu from './ModelProviderMenu.svelte';
  import ThreadOptionsMenu from './ThreadOptionsMenu.svelte';
  import SendButton from './SendButton.svelte';
  import DictationButton from '../DictationButton.svelte';
  import type { DictationSession } from '../../../dictation/dictationSession.svelte';
  import type { SendButtonAction } from './sendButtonTypes';
  import { asProviderID } from '../../../types/providers';
  import { providerSupports } from '../../../providers/catalog';
  import { isScratchThreadMode } from '../../../utils/threadModes';
  import {
    measureComposerToolbarDensity,
    type ComposerToolbarDensity,
  } from './composerToolbarDensity';
  import { watchDensity } from '../densityLadder';

  interface Props {
    pane: ThreadPane;
    canSend: boolean;
    isTurnActive: boolean;
    /**
     * Stop-button gate: true while the SendMessage RPC is pending, before
     * `provider:turn_started` arrives. Composer flips it via
     * `pane.setSendInFlight(true)` at the top of send() and clears it in
     * finally.
     */
    sendInFlight?: boolean;
    /** A dispatched send the backend has shown no evidence of yet. */
    sendPending?: boolean;
    sendAction?: SendButtonAction;
    sendLabel?: string;
    sendDisabledReason?: string;
    hasCurrentPlan?: boolean;
    planCommentCount?: number;
    onSend: () => void;
    onSendWithoutPlanComments?: () => void;
    onSendInNewThread?: () => void;
    onInterrupt: () => void;
    hideSendButton?: boolean;
    /** The composer's dictation, when this layout puts the mic here (the
     * desktop: an outlined circle immediately left of Send, in its grid). */
    dictation?: DictationSession | null;
  }

  let {
    pane,
    canSend,
    isTurnActive,
    sendInFlight = false,
    sendPending = false,
    sendAction,
    sendLabel,
    sendDisabledReason,
    hasCurrentPlan = false,
    planCommentCount = 0,
    onSend,
    onSendWithoutPlanComments,
    onSendInNewThread,
    onInterrupt,
    hideSendButton = false,
    dictation = null,
  }: Props = $props();

  let providerID = $derived(asProviderID(pane.thread?.provider));
  // Provider capability gates. claude-tui drives the real TUI, so the
  // AO-mediated runtime-mode, plan, and MCP affordances are omitted.
  let supportsPlanMode = $derived(providerSupports(providerID, 'planMode'));
  // A side chat's mode is `scratch` until Keep restores the one recorded at
  // the fork; UpdateThreadMode refuses to move it.
  let showModeToggle = $derived(
    supportsPlanMode && !isScratchThreadMode(pane.thread?.mode),
  );
  let supportsRuntimeModes = $derived(providerSupports(providerID, 'runtimeModes'));
  let supportsMcp = $derived(providerSupports(providerID, 'mcp'));
  let hasComposableSurface = $derived(pane.canCompose && !pane.thread?.askCopy);

  let toolbarEl: HTMLDivElement | undefined = $state(undefined);
  let toolbarDensity = $state<ComposerToolbarDensity>('full');

  onMount(() => {
    const el = toolbarEl;
    if (!el) return;
    return watchDensity(
      el,
      () => measureComposerToolbarDensity(el),
      (density) => {
        if (toolbarEl === el) toolbarDensity = density;
      },
    );
  });
</script>

<div
  bind:this={toolbarEl}
  class="flex items-center gap-1 px-2.5 pb-2 pt-1"
  data-density={toolbarDensity}
  data-composer-toolbar
  data-testid="composer-toolbar"
>
  {#if hasComposableSurface}
    <ModelProviderMenu {pane}>
      {#snippet optionsSlot()}
        <ThreadOptionsMenu
          {pane}
          showMode={showModeToggle}
          showAccess={supportsRuntimeModes}
          showMcp={supportsMcp}
          {hasCurrentPlan}
        />
      {/snippet}
    </ModelProviderMenu>
  {/if}
  {#if dictation}
    <DictationButton session={dictation} />
  {/if}
  {#if !hideSendButton}
    <SendButton
      {canSend}
      {isTurnActive}
      {sendInFlight}
      {sendPending}
      action={sendAction}
      label={sendLabel}
      disabledReason={sendDisabledReason}
      {planCommentCount}
      {onSend}
      {onSendWithoutPlanComments}
      {onSendInNewThread}
      {onInterrupt}
    />
  {/if}
</div>

<style>
  /* Right-align toolbar controls via auto margin on the first child so overflow
     always extends right (into scrollWidth / childrenEnd) rather than left. */
  :global([data-composer-toolbar] > :first-child) {
    margin-left: auto;
  }
  /* Hold the model trigger unshrunk while measuring `full` so overflow extends
     to the right (visible to measureDensity) rather than silently ellipsizing. */
  :global([data-composer-toolbar][data-density='full'] [data-composer-toolbar-model]) {
    flex-shrink: 0;
  }
  /* At `compact`, keep the model label at a readable 3.5rem floor and hold
     the trigger at min-content so squeezing past the floor pushes Send past
     the toolbar content box and triggers `tight` instead of overlapping. */
  :global([data-composer-toolbar][data-density='compact'] [data-composer-toolbar-model]) {
    min-width: min-content;
  }
  :global([data-composer-toolbar][data-density='compact'] [data-composer-toolbar-model] > span.truncate) {
    min-width: 3.5rem;
  }
  /* At `tight` (ultra-narrow panes / 320px viewports with long labels + active
     badges), shed the model chevron, allow full label truncation, and tighten
     padding/gaps so Send stays flush with the content box. */
  :global([data-composer-toolbar][data-density='tight']) {
    gap: 0.125rem;
  }
  :global([data-composer-toolbar][data-density='tight'] [data-composer-toolbar-model-chevron]) {
    display: none;
  }
  :global([data-composer-toolbar][data-density='tight'] [data-composer-toolbar-model]) {
    min-width: 0;
    overflow: hidden;
    padding-inline: 0.25rem;
    gap: 0.25rem;
  }
</style>
