<script lang="ts">
  // Settings → Chat → Chat width: the transcript column's maximum content
  // width. A frontend preference, so it reads and writes this client's
  // settings whatever computer the page shows.
  import { getChatContentWidthPx, getSettings, updateSetting } from '../../stores/settings.svelte';
  import type { ChatWidthMode } from '../../types/settings';
  import {
    CHAT_WIDTH_CUSTOM_MAX_PX,
    CHAT_WIDTH_CUSTOM_MIN_PX,
  } from '../../utils/chatWidth';
  import { clampToRange, settingRange } from '../../utils/settingRange';
  import Segmented from '../primitives/Segmented.svelte';
  import SettingsHeader from './SettingsHeader.svelte';
  import { INPUT_CLASS } from './styles';

  const OPTIONS: Array<{ value: ChatWidthMode; label: string }> = [
    { value: 'narrow', label: 'Narrow' },
    { value: 'standard', label: 'Standard' },
    { value: 'wide', label: 'Wide' },
    { value: 'full', label: 'Full' },
    { value: 'custom', label: 'Custom' },
  ];

  let mode = $derived(getSettings().chatWidth);
  let customPx = $derived(getSettings().chatWidthCustomPx);
  let widthPx = $derived(getChatContentWidthPx());

  function handleCustomChange(e: Event): void {
    const el = e.target as HTMLInputElement;
    const next = clampToRange(el.value, customPx, settingRange('chatWidthCustomPx'));
    // An out-of-range entry that clamps to the stored value writes nothing,
    // so reset the field to the accepted value explicitly.
    el.value = String(next);
    if (next !== customPx) void updateSetting('chatWidthCustomPx', next);
  }
</script>

<section
  data-testid="settings-chat-width"
  data-settings-field="chat.chat-width"
  data-settings-label="Chat width"
>
  <SettingsHeader
    title="Chat width"
    description="The widest the conversation column grows in a wide pane. Narrower panes always fill."
  />
  <div class="flex flex-wrap items-center gap-x-3 gap-y-2">
    <Segmented
      options={OPTIONS}
      value={mode}
      onChange={(next) => void updateSetting('chatWidth', next)}
      ariaLabel="Chat width"
    />
    {#if mode === 'custom'}
      <span class="flex items-center gap-2">
        <input
          id="chat-width-custom"
          data-testid="chat-width-custom"
          aria-label="Custom chat width in pixels"
          type="number"
          min={CHAT_WIDTH_CUSTOM_MIN_PX}
          max={CHAT_WIDTH_CUSTOM_MAX_PX}
          step="10"
          value={customPx}
          onchange={handleCustomChange}
          class="{INPUT_CLASS} max-w-[6rem] tabular-nums"
        />
        <span class="text-[0.75rem] text-fg-muted">px</span>
      </span>
    {/if}
    <span class="font-mono text-[0.6875rem] text-fg-hint" data-testid="chat-width-readout">
      {widthPx === null ? 'Fills the pane' : `${widthPx}px at 100% scale`}
    </span>
  </div>
</section>
