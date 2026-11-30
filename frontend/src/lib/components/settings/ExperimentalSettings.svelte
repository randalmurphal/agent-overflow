<script module lang="ts">
  import type { SettingsFieldId } from './fields';

  /**
   * Declarative list of experimental toggles on this page. Each entry binds
   * directly to a top-level boolean key on `Settings` (default false), so
   * moving a feature out to another settings page or graduating it off a
   * toggle requires no schema migration and preserves opt-ins.
   */
  export interface ExperimentalFeature {
    readonly fieldId: SettingsFieldId;
    readonly key: 'assistantsEnabled' | 'issueTrackersEnabled';
    readonly label: string;
    readonly ariaLabel: string;
    readonly hint: string;
    readonly detail: string;
    readonly lacks: string;
  }

  export const EXPERIMENTAL_FEATURES: readonly ExperimentalFeature[] = [
    {
      fieldId: 'experimental.assistants',
      key: 'assistantsEnabled',
      label: 'Assistants',
      ariaLabel: 'Toggle assistants',
      hint: "Show this computer's assistants and let them run. Off hides them in every window and pauses them; nothing is deleted.",
      detail:
        "While they are off, none of this computer's assistants' loops, watches or reminders fires and none of their sessions runs; a running one is stopped. Turning them on brings back every assistant, thread, loop and draft as it was, and what came due meanwhile runs once, a loop or watch saying how many runs it missed.",
      lacks: 'assistants',
    },
    {
      fieldId: 'experimental.issue-trackers',
      key: 'issueTrackersEnabled',
      label: 'Issue trackers (Jira and Linear)',
      ariaLabel: 'Toggle issue trackers',
      hint: 'Show Jira, Tempo and Linear integrations on this computer: the Issues pane, Issues settings, ticket links and agent tracker tools.',
      detail:
        'While off, Issues surfaces are hidden, background ticket sync and activity recording stop, and agent sessions do not receive tracker tools. Existing connections, boards and thread links are kept.',
      lacks: 'issue trackers',
    },
  ];
</script>

<script lang="ts">
  // Experimental feature flags: one per-computer switch per unfinished or
  // unvetted feature, all off by default. A standalone frontend's own home is
  // an administrative controller with no backend features, so its switches stay
  // disabled and never write there. A computer on an older release that lacks
  // a key gets no switch for it.
  import { HOME_BACKEND } from '../../transport/backendKey';
  import { isFrontendOnly } from '../../transport/runMode';
  import { computerHasSetting } from '../../stores/settings.svelte';
  import ToggleSwitch from '../shared/ToggleSwitch.svelte';
  import SettingsField from './SettingsField.svelte';
  import SettingsOlderComputer from './SettingsOlderComputer.svelte';
  import { settingsComputer } from './settingsComputer';

  const { backend, getSettings, updateSetting } = settingsComputer();
  let settings = $derived(getSettings());
  const controller = isFrontendOnly() && backend === HOME_BACKEND;
  let available = $derived(EXPERIMENTAL_FEATURES.filter((feature) => computerHasSetting(feature.key, backend)));
</script>

<div class="settings-sections" data-testid="settings-experimental">
  {#if EXPERIMENTAL_FEATURES.length === 0}
    <p class="text-[0.75rem] text-fg-muted">No experimental features are available in this release.</p>
  {:else if available.length === 0}
    <section>
      <SettingsOlderComputer {backend} lacks="experimental features" />
    </section>
  {:else}
    {#each EXPERIMENTAL_FEATURES as feature (feature.key)}
      <section>
        {#if !computerHasSetting(feature.key, backend)}
          <SettingsOlderComputer {backend} lacks={feature.lacks} />
        {:else}
          <div class="flex flex-col gap-1">
            <SettingsField id={feature.fieldId} label={feature.label} hint={feature.hint}>
              <ToggleSwitch
                checked={settings[feature.key]}
                disabled={controller}
                ariaLabel={feature.ariaLabel}
                onToggle={(value) => updateSetting(feature.key, value)}
              />
            </SettingsField>
          </div>
          {#if feature.detail}
            <p class="mt-2 text-[0.75rem] text-fg-muted">{feature.detail}</p>
          {/if}
        {/if}
      </section>
    {/each}
  {/if}
</div>
