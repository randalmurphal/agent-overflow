<script lang="ts">
  import type { Snippet } from 'svelte';
  import ComposerTelemetry from '../ComposerTelemetry.svelte';
  import { onMount } from 'svelte';
  import type { ThreadPane } from '../../../stores/thread.svelte';
  import ModelProviderMenu from './ModelProviderMenu.svelte';
  import { keepInputFocusOnTap } from '../composerActions';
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
    attachment?: Snippet;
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
    /** Dictation shares Send's height and center line. */
    dictation?: DictationSession | null;
  }

  let {
    pane,
    attachment,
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
  class="col-start-1 col-end-3 row-start-3 mt-1 flex min-w-0 items-center gap-1 compact:gap-0 text-[0.6875rem]"
  data-density={toolbarDensity}
  data-composer-toolbar
  data-testid="composer-toolbar"
>
  {#if hasComposableSurface}
    <ModelProviderMenu
      {pane}
      showMode={showModeToggle}
      showAccess={supportsRuntimeModes}
      showMcp={supportsMcp}
      {hasCurrentPlan}
    />
  {/if}
  {@render attachment?.()}
  <span class="composer-gap hidden compact:block" aria-hidden="true"></span>
  <ComposerTelemetry {pane} embedded />
</div>
<div class="relative col-start-2 row-start-2 flex items-center gap-1 p-2 pl-0 compact:p-0 compact:gap-0" data-testid="composer-actions" {@attach keepInputFocusOnTap}>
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
  /* Hold the model trigger unshrunk while measuring `full` so overflow extends
     to the right (visible to measureDensity) rather than silently ellipsizing. */
  :global([data-composer-toolbar]:is([data-density='full'], [data-density='summary']) [data-composer-toolbar-model]) {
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
  /* A long model and status icons can still fill a narrow pane. */
  :global([data-composer-toolbar][data-density='tight']) {
    flex-wrap: wrap;
    justify-content: flex-start;
    gap: 0.125rem;
  }
  :global([data-composer-toolbar][data-density='tight'] [data-model-detail]),
  :global([data-composer-toolbar][data-density='tight'] [data-composer-toolbar-model-chevron]) {
    display: none;
  }
  :global([data-composer-toolbar][data-density='tight'] [data-composer-toolbar-model]) {
    flex-shrink: 0;
    min-width: 2.25rem;
    justify-content: center;
    padding-inline: 0.25rem;
    gap: 0.25rem;
  }
</style>
