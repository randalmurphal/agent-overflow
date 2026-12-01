<script lang="ts">
  import { HOST_TIER_REASON, settingsComputer } from './settingsComputer';
  const { getSettings, updateSetting, hostTierWritable, backend } = settingsComputer();
  import { assistantsOn } from '../../stores/assistants.svelte';
  import SettingsField from './SettingsField.svelte';
  import SettingsHeader from './SettingsHeader.svelte';
  import ArchivedThreads from './ArchivedThreads.svelte';
  import ClaudeTranscriptRetentionNote from './ClaudeTranscriptRetentionNote.svelte';
  import { INPUT_CLASS } from './styles';

  // Mirrors internal/settings.MaxRetentionDays. Hard-capped on the Go
  // side as well; bounding the input here keeps the UI honest and stops
  // a typo from triggering the load-time clamp.
  const MAX_RETENTION_DAYS = 36500;

  let settings = $derived(getSettings());
  // `retention` is host tier: it decides what THIS backend deletes.
  let hostWritable = $derived(hostTierWritable());
</script>

<div class="settings-sections">
  <section data-testid="settings-retention">
    <SettingsHeader title="Automatic cleanup" />
    <div class="flex flex-col gap-1">
      <SettingsField
        id="storage.retention-days"
        label="Retention (days)"
        hint={settings.retention.days === 0
          ? 'Automatic cleanup is disabled. Nothing will be removed automatically.'
          : assistantsOn(backend)
            ? 'Threads (with their attachments and replay logs), provider-event logs, and bug-report bookmarks older than this are cleaned up automatically. Set to 0 to disable. Assistants and their past threads are never cleaned up. Providers delete their own session files under their own settings; Claude sessions Agent Overflow starts keep theirs at least this long.'
            : 'Threads (with their attachments and replay logs), provider-event logs, and bug-report bookmarks older than this are cleaned up automatically. Set to 0 to disable. Providers delete their own session files under their own settings; Claude sessions Agent Overflow starts keep theirs at least this long.'}
        htmlFor="retention-days"
      >
        <input
          id="retention-days"
          data-testid="settings-retention-days"
          type="number"
          min="0"
          max={MAX_RETENTION_DAYS}
          step="1"
          value={settings.retention.days}
          disabled={!hostWritable}
          title={hostWritable ? undefined : HOST_TIER_REASON}
          onblur={(e) => {
            const raw = (e.target as HTMLInputElement).value;
            const parsed = parseInt(raw, 10);
            let next = Number.isFinite(parsed) && parsed >= 0 ? parsed : 0;
            if (next > MAX_RETENTION_DAYS) next = MAX_RETENTION_DAYS;
            void updateSetting('retention', { days: next });
          }}
          class="{INPUT_CLASS} max-w-[6rem]"
        />
      </SettingsField>
      <ClaudeTranscriptRetentionNote days={settings.retention.days} />
    </div>
  </section>

  <ArchivedThreads />
</div>
