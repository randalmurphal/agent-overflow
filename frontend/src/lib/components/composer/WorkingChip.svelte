<script lang="ts">
  // The "working" chip: the per-key sprite (or the stock LED chase), a
  // rotating label, and an elapsed timer. Two hosts:
  //
  //   - ActivityRail, keyed on the thread's working session
  //     (`stableTurnKey`), with the compaction label/sprite swap;
  //   - AgentPaneComposerShell, keyed on the scoped launch, so the pane's
  //     chip holds its own label and sprite for the agent's whole run.
  //
  // Both picks hash over (threadId, pickKey), so a re-render or remount
  // never rerolls mid-run. The chip box is `activityRailChipClasses`,
  // shared by construction with every height-reservation twin.

  import { getSettings } from '../../stores/settings.svelte';
  import { activityRailChipClasses } from './activityRailClasses';
  import WorkingSprite from './WorkingSprite.svelte';
  import { BUILTIN_WORKING_LABELS } from '../../workingIndicator/builtinLabels';
  import { assembleLabelPool, pickFromPool } from '../../workingIndicator/pick';
  import { selectWorkingSprite } from '../../workingIndicator/select';
  import { peekCustomWorkingSprites } from '../../stores/workingSprites.svelte';

  interface Props {
    threadId: string;
    /** Stable per-run key the label and sprite picks hash over. */
    pickKey: string;
    /** Label-only swap to "Compacting" (+ the compaction sprite). Wins over a label. */
    compacting?: boolean;
    labelOverride?: string;
    elapsedLabel: string;
    /**
     * False reserves the timer's width without showing a clock across the
     * pending-send handoff before the provider supplies its authoritative start.
     */
    showElapsed?: boolean;
    testIdPrefix?: string;
  }

  let {
    threadId,
    pickKey,
    compacting = false,
    labelOverride,
    elapsedLabel,
    showElapsed = true,
    testIdPrefix = 'activity-rail-working',
  }: Props = $props();

  // One label per key, drawn from built-ins + custom labels. Null when the
  // feature is off or the assembled pool is empty (falls back to "Working").
  let pickedLabel = $derived.by<string | null>(() => {
    const settings = getSettings();
    if (!settings.spinnerVerbsEnabled) return null;
    const pool = assembleLabelPool(
      BUILTIN_WORKING_LABELS,
      settings.spinnerCustomVerbs ?? [],
      settings.spinnerBuiltinVerbsDisabled,
    );
    return pickFromPool(pool, threadId, pickKey, 'label');
  });

  // The compaction label always wins over a rotating label because it carries state.
  let workingLabel = $derived(labelOverride || (compacting ? 'Compacting' : (pickedLabel ?? 'Working')));

  // The per-key sprite standing in for the LED chase. Compacting swaps to the
  // assigned compaction sprite; null renders the stock LEDs.
  let workingSprite = $derived.by(() => {
    const settings = getSettings();
    if (!settings.spinnerAnimationsEnabled) return null;
    return selectWorkingSprite(
      peekCustomWorkingSprites().sprites,
      settings.spinnerDisabledAnimations ?? [],
      compacting,
      settings.spinnerCompactionAnimation,
      threadId,
      pickKey,
    );
  });

  // Low-power mode drops the LED chase and freezes the working sprite at frame 0.
  let ledChase = $derived(!getSettings().lowPowerMode);
</script>

<span
  class="{activityRailChipClasses} shrink-0"
  role="status"
  aria-live="polite"
  data-testid={testIdPrefix}
>
  {#if workingSprite}
    <WorkingSprite sprite={workingSprite} animate={ledChase} />
  {:else}
    <span
      class="inline-flex items-center gap-1 {ledChase ? 'working-leds' : ''}"
      aria-hidden="true"
      data-testid="{testIdPrefix}-leds"
    >
      <span class="working-led h-2 w-1 rounded-[1.5px] bg-accent"></span>
      <span class="working-led h-2 w-1 rounded-[1.5px] bg-accent"></span>
      <span class="working-led h-2 w-1 rounded-[1.5px] bg-accent"></span>
    </span>
  {/if}
  <!-- Keep the DOM and initial timer width stable: visibility reserves
       the elapsed column without showing a clock. -->
  <span class="text-fg-muted" data-testid="{testIdPrefix}-label">
    <span data-activity-rail-label>{workingLabel}</span> <span
      class="tabular-nums text-fg"
      class:invisible={!showElapsed}
      aria-hidden={!showElapsed}
      data-testid="{testIdPrefix}-elapsed"
    >{elapsedLabel}</span>
  </span>
</span>
