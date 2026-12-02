<script lang="ts">
  // Settings -> Working indicator: rotating labels and sprite animations for
  // the composer's activity rail.
  //
  // Labels default on (text-only), animations default off (LED chase is stock).
  // The sprite pool is stored as an exclusion list (spinnerDisabledAnimations)
  // so custom sprites dropped into <configDir>/spinners/ join without a write.
  // Custom-label editing commits on blur, like every settings field.

  import { settingsComputer } from './settingsComputer';
  const { getSettings, updateSetting } = settingsComputer();
  import ToggleSwitch from '../shared/ToggleSwitch.svelte';
  import SettingsField from './SettingsField.svelte';
  import WorkingSprite from '../composer/WorkingSprite.svelte';
  import { BUILTIN_WORKING_LABELS } from '../../workingIndicator/builtinLabels';
  import { mergedSprites } from '../../workingIndicator/select';
  import {
    ensureCustomWorkingSprites,
    peekCustomWorkingSprites,
    customWorkingSpritesError,
  } from '../../stores/workingSprites.svelte';
  import FrontendAssetImport from './FrontendAssetImport.svelte';
  import SettingsCallout from './SettingsCallout.svelte';
  import { SELECT_CLASS } from './styles';

  let settings = $derived(getSettings());

  // The pool list wants the custom sprites whether or not animations are
  // currently on: the user is configuring, not running.
  $effect(() => {
    ensureCustomWorkingSprites();
  });

  let customs = $derived(peekCustomWorkingSprites());
  let allSprites = $derived(mergedSprites(customs.sprites));
  let disabled = $derived(new Set(settings.spinnerDisabledAnimations ?? []));

  function setSpriteEnabled(id: string, enabled: boolean): void {
    const next = new Set(settings.spinnerDisabledAnimations ?? []);
    if (enabled) next.delete(id);
    else next.add(id);
    void updateSetting('spinnerDisabledAnimations', [...next].sort());
  }

  let labelsDraft = $state<string | null>(null);
  let labelsText = $derived(labelsDraft ?? (settings.spinnerCustomVerbs ?? []).join('\n'));

  function commitLabels(): void {
    if (labelsDraft === null) return;
    const labels = labelsDraft
      .split('\n')
      .map((label) => label.trim())
      .filter((label) => label !== '');
    labelsDraft = null;
    void updateSetting('spinnerCustomVerbs', labels);
  }
</script>

<section data-testid="settings-working-indicator-section">
  <div class="flex flex-col gap-1">
    <SettingsField
      id="working-indicator.labels"
      label="Working labels"
      hint={'One label per turn in place of "Working", from the built-in list plus yours.'}
    >
      <ToggleSwitch
        checked={settings.spinnerVerbsEnabled}
        ariaLabel="Toggle working labels"
        onToggle={(value) => updateSetting('spinnerVerbsEnabled', value)}
      />
    </SettingsField>

    {#if settings.spinnerVerbsEnabled}
      <SettingsField
        id="working-indicator.builtin-labels"
        label="Built-in labels"
        hint={`Draw from the ${BUILTIN_WORKING_LABELS.length} built-in labels. Off uses only your own.`}
      >
        <ToggleSwitch
          checked={!settings.spinnerBuiltinVerbsDisabled}
          ariaLabel="Toggle built-in labels"
          onToggle={(value) => updateSetting('spinnerBuiltinVerbsDisabled', !value)}
        />
      </SettingsField>

      <SettingsField
        id="working-indicator.custom-labels"
        label="Custom labels"
        hint="One per line. Added to the draw."
        htmlFor="working-indicator-custom-labels"
        stacked
      >
        <textarea
          id="working-indicator-custom-labels"
          data-testid="settings-working-indicator-custom-labels"
          class="min-h-16 w-full resize-y rounded-[var(--radius-field)] border border-border-subtle bg-surface-1 px-2 py-1.5 text-[0.8125rem] text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/35"
          placeholder={'Vibing\nLet me cook'}
          value={labelsText}
          oninput={(e) => (labelsDraft = (e.target as HTMLTextAreaElement).value)}
          onblur={commitLabels}
        ></textarea>
      </SettingsField>
    {/if}

    <SettingsField
      id="working-indicator.animated"
      label="Animated sprite"
      hint="A sprite in place of the LED chase, random per turn from the pool below."
    >
      <ToggleSwitch
        checked={settings.spinnerAnimationsEnabled}
        ariaLabel="Toggle animated sprite"
        onToggle={(value) => updateSetting('spinnerAnimationsEnabled', value)}
      />
    </SettingsField>

    {#if settings.spinnerAnimationsEnabled}
      <SettingsField
        id="working-indicator.pool"
        label="Pool"
        hint="Checked animations are in the per-turn draw."
        stacked
      >
        <div class="grid grid-cols-1 gap-1 sm:grid-cols-2" data-testid="settings-working-indicator-pool">
          {#each allSprites as sprite (sprite.custom ? `custom:${sprite.id}` : sprite.id)}
            <label
              class="flex cursor-pointer items-center gap-2 rounded-[var(--radius-field)] px-2 py-1 hover:bg-surface-2/45"
            >
              <input
                type="checkbox"
                class="cursor-pointer"
                checked={!disabled.has(sprite.id)}
                onchange={(e) => setSpriteEnabled(sprite.id, (e.target as HTMLInputElement).checked)}
              />
              <WorkingSprite {sprite} inRail={false} animate={!settings.lowPowerMode} />
              <span class="truncate text-[0.8125rem] text-fg-muted">
                {sprite.label}{sprite.custom ? ' (custom)' : ''}
              </span>
            </label>
          {/each}
        </div>
      </SettingsField>

      <SettingsField
        id="working-indicator.compaction-animation"
        label="Compaction animation"
        hint="Shown while the provider compacts the thread's context."
        htmlFor="working-indicator-compaction-select"
      >
        <select
          id="working-indicator-compaction-select"
          data-testid="settings-working-indicator-compaction"
          value={settings.spinnerCompactionAnimation}
          onchange={(e) =>
            updateSetting('spinnerCompactionAnimation', (e.target as HTMLSelectElement).value)}
          class={SELECT_CLASS}
        >
          <option value="">Default (hauling paperwork)</option>
          <option value="none">None (random like any turn)</option>
          {#each allSprites as sprite (sprite.custom ? `custom:${sprite.id}` : sprite.id)}
            <option value={sprite.id}>{sprite.label}</option>
          {/each}
        </select>
      </SettingsField>

      <FrontendAssetImport kind="spinners" />

      {#if customs.dir !== ''}
        <p class="px-1 pt-1 text-[0.75rem] text-fg-hint">
          Add your own: drop a strip PNG + JSON pair into
          <span class="select-all font-mono text-fg-muted">{customs.dir}</span>. SPINNERS.md in that
          folder has the format, and any agent can convert a GIF for you.
        </p>
      {/if}

      {#if customs.warnings.length > 0}
        <ul class="flex flex-col gap-0.5 px-1 text-[0.75rem] text-warning" data-testid="settings-working-indicator-warnings">
          {#each customs.warnings as warning (warning)}
            <li>{warning}</li>
          {/each}
        </ul>
      {/if}
    {/if}
    {#if customWorkingSpritesError()}
      <SettingsCallout tone="warn">{customWorkingSpritesError()}</SettingsCallout>
    {/if}
  </div>
</section>
