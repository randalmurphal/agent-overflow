<script lang="ts">
  import { settingsComputer } from './settingsComputer';
  const { backend, scopeGrant } = settingsComputer();
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  // Per-project settings. Today that is one thing — the worktree setup recipe
  // — so the section is a project picker over a single editor rather than a
  // nested tab set.
  //
  // The binding behind the editor carries //ao:stepup (it configures argv
  // commands that run unattended on every worktree this project cuts), so no
  // standing grant reaches it from a remote session. The picker says so instead of
  // rendering an editor whose every save would fail.

  import { getProjects, isLoaded } from '../../stores/projects.svelte';
  import { disambiguatedPathLabels, formatPathLabel } from '../../utils/pathDisplay';

  import SettingsField from './SettingsField.svelte';
  import WorktreeSetupEditor from './WorktreeSetupEditor.svelte';
  import { SELECT_CLASS } from './styles';

  import { HOME_BACKEND } from '../../transport/backendKey';
  import { projectBackend } from '../../transport/entityIndex';
  let projects = $derived(getProjects().filter((row) => (projectBackend(row.project.id) ?? HOME_BACKEND) === backend));
  let labels = $derived(disambiguatedPathLabels(projects.map((row) => row.project)));
  let loaded = $derived(isLoaded());
  // The editable half is the worktree setup command, which runs in a PTY.
  let grant = $derived(scopeGrant('terminal:operate'));
  let ungranted = $derived(grant !== 'granted');
  let selectedId = $state('');

  // No read of its own. The projects are one tree with the threads under
  // them (stores/sidebarCatalogs.ts), read from boot and from every hello
  // and gap, and this page opens only from a control in an already mounted
  // surface, so a round has always begun before it mounts. A failed round
  // is retried by the catalog state, and `loaded` shows its loading row
  // meanwhile.

  // Keep the selection valid without stealing it: only fall back to the first
  // project when the current pick is gone (or was never made). A prune of
  // its own value, not a derived: a derived would jump back to a pick that
  // reappears, or follow whichever project sorts first.
  $effect(() => {
    selectedId = projects.some((p) => p.project.id === selectedId) ? selectedId : (projects[0]?.project.id ?? '');
  });
</script>

<div class="settings-sections">
  {#if ungranted}
    <p class="text-[0.75rem] text-fg-muted" data-testid="settings-projects-local-only">
      {grant === 'refused' ? 'This connection does not have permission to configure projects on this computer.' : grantBlockedTitle(grant)}
    </p>
  {:else if loaded && projects.length === 0}
    <p class="text-[0.75rem] text-fg-muted" data-testid="settings-projects-empty">
      No projects yet. Add one from the sidebar first.
    </p>
  {:else}
    <SettingsField
      id="projects.project"
      label="Project"
      hint="Choose which project these settings apply to."
      htmlFor="settings-projects-select"
    >
      <select
        id="settings-projects-select"
        data-testid="settings-projects-select"
        class={SELECT_CLASS}
        value={selectedId}
        onchange={(e) => (selectedId = (e.target as HTMLSelectElement).value)}
      >
        {#each projects as entry (entry.project.id)}
          <option value={entry.project.id}>{formatPathLabel(labels.get(entry.project.id)!)}</option>
        {/each}
      </select>
    </SettingsField>

    {#if selectedId}
      {#key selectedId}
        <WorktreeSetupEditor projectId={selectedId} />
      {/key}
    {/if}
  {/if}
</div>
