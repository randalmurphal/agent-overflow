<script lang="ts">
  import {
    CUSTOM_MIN_PANE_WIDTH_MAX_PX,
    CUSTOM_MIN_PANE_WIDTH_MIN_PX,
    PANE_DENSITY_MIN_WIDTHS,
    getCustomMinPaneWidth,
    getPaneDensityMode,
    isCustomMinPaneWidthActive,
    setCustomMinPaneWidth,
    setCustomMinPaneWidthActive,
    setPaneDensityMode,
    type PaneDensityMode,
  } from '../../stores/paneDensity.svelte';
  import { clampToRange } from '../../utils/settingRange';
  import SettingsHeader from './SettingsHeader.svelte';
  import SettingsField from './SettingsField.svelte';
  import ToggleSwitch from '../shared/ToggleSwitch.svelte';
  import { settingsComputer } from './settingsComputer';
  import { linkSidebarZoomToPanes } from '../../stores/zoom';
  import { INPUT_CLASS } from './styles';

  const { getSettings, updateSetting } = settingsComputer();

  const OPTIONS: Array<{
    mode: PaneDensityMode;
    label: string;
    description: string;
  }> = [
    {
      mode: 'compact',
      label: 'Compact',
      description: '560px panes. Best when you want more panes visible on laptops.',
    },
    {
      mode: 'comfortable',
      label: 'Comfortable',
      description: '880px panes. Keeps companion panes beside the chat.',
    },
    {
      mode: 'spacious',
      label: 'Spacious',
      description: '1400px panes. Built for ultrawide screens and roomy chat columns.',
    },
  ];

  let currentMode = $derived(getPaneDensityMode());
  let customActive = $derived(isCustomMinPaneWidthActive());
  let customWidth = $derived(getCustomMinPaneWidth());

  function handleCustomWidthChange(e: Event): void {
    const el = e.target as HTMLInputElement;
    const next = clampToRange(el.value, customWidth, [
      CUSTOM_MIN_PANE_WIDTH_MIN_PX,
      CUSTOM_MIN_PANE_WIDTH_MAX_PX,
    ]);
    // An out-of-range entry that clamps to the stored value writes nothing,
    // so reset the field to the accepted value explicitly.
    el.value = String(next);
    setCustomMinPaneWidth(next);
  }
</script>

<section
  data-testid="settings-pane-density"
  data-settings-field="chat.pane-density"
  data-settings-label="Pane density"
>
  <SettingsHeader
    title="Pane density"
    description="Choose the minimum width each workspace pane keeps before horizontal scrolling starts."
  />
  <div
    class="grid gap-2"
    role="radiogroup"
    aria-label="Pane Density"
    data-testid="pane-density-radiogroup"
  >
    {#each OPTIONS as option (option.mode)}
      {@const checked = !customActive && currentMode === option.mode}
      <label
        class={[
          'flex cursor-pointer items-start gap-3 rounded-[var(--radius-field)] border px-3 py-2 transition-colors',
          checked
            ? 'border-accent/50 bg-accent/10 text-fg'
            : 'border-border-subtle bg-surface-1/30 text-fg-muted hover:border-border hover:text-fg',
        ].join(' ')}
        data-testid={`pane-density-option-${option.mode}`}
      >
        <input
          type="radio"
          name="pane-density"
          value={option.mode}
          {checked}
          onchange={() => void setPaneDensityMode(option.mode)}
          class="mt-1 h-3.5 w-3.5 accent-accent"
        />
        <span class="min-w-0">
          <span class="flex items-center gap-2 text-[0.8125rem] font-medium">
            {option.label}
            <span class="font-mono text-[0.6875rem] text-fg-hint">
              {PANE_DENSITY_MIN_WIDTHS[option.mode]}px
            </span>
          </span>
          <span class="mt-0.5 block text-[0.75rem] leading-5 text-fg-muted">
            {option.description}
          </span>
        </span>
      </label>
    {/each}

    <div
      class={[
        'rounded-[var(--radius-field)] border px-3 py-2 transition-colors',
        customActive
          ? 'border-accent/50 bg-accent/10 text-fg'
          : 'border-border-subtle bg-surface-1/30 text-fg-muted hover:border-border hover:text-fg',
      ].join(' ')}
      data-testid="pane-density-option-custom"
    >
      <label class="flex cursor-pointer items-start gap-3">
        <input
          type="radio"
          name="pane-density"
          value="custom"
          checked={customActive}
          onchange={() => setCustomMinPaneWidthActive(true)}
          class="mt-1 h-3.5 w-3.5 accent-accent"
        />
        <span class="min-w-0">
          <span class="flex items-center gap-2 text-[0.8125rem] font-medium">
            Custom
            <span class="font-mono text-[0.6875rem] text-fg-hint">
              {customWidth}px
            </span>
          </span>
          <span class="mt-0.5 block text-[0.75rem] leading-5 text-fg-muted">
            Set your own minimum pane width ({CUSTOM_MIN_PANE_WIDTH_MIN_PX}–{CUSTOM_MIN_PANE_WIDTH_MAX_PX}px).
          </span>
        </span>
      </label>
      {#if customActive}
        <div class="mt-2 flex items-center gap-2 pl-6.5">
          <input
            id="pane-density-custom-width"
            data-testid="pane-density-custom-width"
            aria-label="Custom minimum pane width in pixels"
            type="number"
            min={CUSTOM_MIN_PANE_WIDTH_MIN_PX}
            max={CUSTOM_MIN_PANE_WIDTH_MAX_PX}
            step="10"
            value={customWidth}
            onchange={handleCustomWidthChange}
            class="{INPUT_CLASS} max-w-[6rem] tabular-nums"
          />
          <span class="text-[0.75rem] text-fg-muted">px</span>
        </div>
      {/if}
    </div>
  </div>
  <SettingsField
    id="chat.full-width"
    label="Full-width chat"
    hint="Let the transcript fill the pane with 16px margins instead of capping it at the reading width."
  >
    <ToggleSwitch
      checked={getSettings().chatFullWidth}
      ariaLabel="Toggle Full-Width Chat"
      onToggle={(value) => updateSetting('chatFullWidth', value)}
    />
  </SettingsField>
  <SettingsField
    id="chat.separate-sidebar-zoom"
    label="Separate sidebar zoom"
    hint="Ctrl+scroll and Ctrl+0 zoom only the sidebar or the panes, whichever is under the pointer."
  >
    <ToggleSwitch
      checked={getSettings().separateSidebarZoom}
      ariaLabel="Toggle Separate Sidebar Zoom"
      onToggle={(value) => {
        if (!value) linkSidebarZoomToPanes();
        void updateSetting('separateSidebarZoom', value);
      }}
    />
  </SettingsField>
</section>
