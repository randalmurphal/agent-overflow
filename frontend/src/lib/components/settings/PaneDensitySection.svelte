<script lang="ts">
  import {
    getPaneDensityMode,
    PANE_DENSITY_MIN_WIDTHS,
    setPaneDensityMode,
    type PaneDensityMode,
  } from '../../stores/paneDensity.svelte';
  import SettingsHeader from './SettingsHeader.svelte';
  import SettingsField from './SettingsField.svelte';
  import ToggleSwitch from '../shared/ToggleSwitch.svelte';
  import { settingsComputer } from './settingsComputer';
  import { linkSidebarZoomToPanes } from '../../stores/zoom';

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
      {@const checked = currentMode === option.mode}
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
          checked={checked}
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
