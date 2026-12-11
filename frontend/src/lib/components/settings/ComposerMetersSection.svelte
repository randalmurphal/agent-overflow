<script lang="ts">
  import { settingsComputer } from './settingsComputer';
  import type { ComposerMeterLabel, ComposerMeterStyle } from '../../types/settings';
  import ToggleSwitch from '../shared/ToggleSwitch.svelte';
  import SettingsField from './SettingsField.svelte';
  import SettingsHeader from './SettingsHeader.svelte';
  import { SELECT_CLASS } from './styles';

  const { getSettings, updateSetting } = settingsComputer();
  let settings = $derived(getSettings());
</script>

<section data-testid="settings-composer-meters">
  <SettingsHeader
    title="Usage meters"
    description="Rate-limit, context, and spend telemetry in the desktop status strip. On compact, the context ring sits on the rail and rate limits live in the usage popover."
  />
  <div class="flex flex-col gap-1">
    <SettingsField
      id="chat.composer-meter-style"
      label="Meter style"
      hint="Render rate-limit and context meters as mini rings or mini progress bars."
      htmlFor="composer-meter-style-select"
    >
      <select
        id="composer-meter-style-select"
        data-testid="settings-composer-meter-style"
        value={settings.composerMeterStyle}
        onchange={(e) =>
          updateSetting(
            'composerMeterStyle',
            (e.target as HTMLSelectElement).value as ComposerMeterStyle,
          )}
        class={SELECT_CLASS}
      >
        <option value="rings">Rings</option>
        <option value="bars">Mini bars</option>
      </select>
    </SettingsField>

    <SettingsField
      id="chat.composer-meter-label"
      label="Rate-limit labels"
      hint="Show window names (5h / 7d), window names with percent, or icons with percent."
      htmlFor="composer-meter-label-select"
    >
      <select
        id="composer-meter-label-select"
        data-testid="settings-composer-meter-label"
        value={settings.composerMeterLabel}
        onchange={(e) =>
          updateSetting(
            'composerMeterLabel',
            (e.target as HTMLSelectElement).value as ComposerMeterLabel,
          )}
        class={SELECT_CLASS}
      >
        <option value="window">Window (5h / 7d)</option>
        <option value="percent">Window + percent</option>
        <option value="icon-percent">Icons + percent</option>
      </select>
    </SettingsField>

    <SettingsField
      id="chat.composer-meter-context-icon"
      label="Context meter icon"
      hint="Show an icon beside the context-window meter."
    >
      <ToggleSwitch
        checked={settings.composerMeterContextIcon}
        ariaLabel="Toggle Context Meter Icon"
        onToggle={(value) => updateSetting('composerMeterContextIcon', value)}
      />
    </SettingsField>

    <SettingsField
      id="chat.composer-show-meter-5h"
      label="5-hour limit meter"
      hint="Show the 5-hour rate-limit meter when reported by the provider."
    >
      <ToggleSwitch
        checked={settings.composerShowMeter5h}
        ariaLabel="Toggle 5-Hour Limit Meter"
        onToggle={(value) => updateSetting('composerShowMeter5h', value)}
      />
    </SettingsField>

    <SettingsField
      id="chat.composer-show-meter-7d"
      label="7-day limit meter"
      hint="Show the 7-day rate-limit meter when reported by the provider."
    >
      <ToggleSwitch
        checked={settings.composerShowMeter7d}
        ariaLabel="Toggle 7-Day Limit Meter"
        onToggle={(value) => updateSetting('composerShowMeter7d', value)}
      />
    </SettingsField>

    <SettingsField
      id="chat.composer-show-meter-context"
      label="Context window meter"
      hint="Show the current thread's context-window fill meter."
    >
      <ToggleSwitch
        checked={settings.composerShowMeterContext}
        ariaLabel="Toggle Context Window Meter"
        onToggle={(value) => updateSetting('composerShowMeterContext', value)}
      />
    </SettingsField>

    <SettingsField
      id="chat.composer-show-usage-tokens"
      label="Output tokens"
      hint="Show the thread's output token count in the usage chip."
    >
      <ToggleSwitch
        checked={settings.composerShowUsageTokens}
        ariaLabel="Toggle Output Tokens"
        onToggle={(value) => updateSetting('composerShowUsageTokens', value)}
      />
    </SettingsField>

    <SettingsField
      id="chat.composer-show-usage-cost"
      label="Thread cost"
      hint="Show the thread's cost in the usage chip."
    >
      <ToggleSwitch
        checked={settings.composerShowUsageCost}
        ariaLabel="Toggle Thread Cost"
        onToggle={(value) => updateSetting('composerShowUsageCost', value)}
      />
    </SettingsField>
  </div>
</section>
