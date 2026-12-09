<script lang="ts" module>
  import {
    GetWSLDistroPreference,
    IsWSL,
    ListWSLDistros,
    type WSLDistro,
  } from '../../stores/bindings';

  // SettingsView destroys/recreates this component each time the user
  // tabs back to the Performance page. The module-scoped Promise caches
  // the cold-load result so the wsl.exe spawn + JSON read happen once
  // per app session — subsequent mounts re-await the cached value.
  type LoadResult = {
    supported: boolean;
    distros: WSLDistro[];
    saved: string;
  };
  let cachedLoad: Promise<LoadResult> | null = null;

  export function resetWSLSectionCache(): void {
    cachedLoad = null;
  }

  async function loadOnce(): Promise<LoadResult> {
    const isWsl = !!(await IsWSL());
    if (!isWsl) {
      return { supported: false, distros: [], saved: '' };
    }
    const [listResult, currentResult] = await Promise.allSettled([
      ListWSLDistros(),
      GetWSLDistroPreference(),
    ]);
    if (listResult.status === 'rejected') {
      throw listResult.reason;
    }
    return {
      supported: true,
      distros: listResult.value ?? [],
      // A failed preference read is not fatal: render the radio list
      // with no current selection rather than blocking the whole panel.
      saved: currentResult.status === 'fulfilled' ? currentResult.value ?? '' : '',
    };
  }

  function ensureLoad(): Promise<LoadResult> {
    if (!cachedLoad) {
      cachedLoad = loadOnce();
    }
    return cachedLoad;
  }
</script>

<script lang="ts">
  import { SetWSLDistroPreference } from '../../stores/bindings';
  import { addErrorToast } from '../../stores/toast.svelte';
  import { errString } from '../../utils/errors';
  import { isClientMode } from '../../transport/runMode';
  import { hasScope } from '../../transport/scopes';
  import SettingsHeader from './SettingsHeader.svelte';

  const clientMode = isClientMode();
  // Which distro the LAUNCHER boots into is a fact about the Windows
  // machine, so `ListWSLDistros` and `GetWSLDistroPreference` carry
  // `//ao:scope host` and no session holds it. The mount's load spent two
  // refusals learning that, and the answer was already knowable (found by
  // the harness, 2026-08-31; stores/AGENTS.md § A PASSIVE load asks
  // before it fires). Renders nothing when ungranted, exactly as it
  // renders nothing off Windows: there is no host here to configure.
  let localOnly = $derived(clientMode || !hasScope('host'));

  let loading = $state(true);
  let supported = $state(false);
  let distros = $state.raw<WSLDistro[]>([]);
  let saved = $state<string>('');
  let selected = $state<string>('');
  let saving = $state(false);

  async function load(): Promise<void> {
    if (localOnly) {
      loading = false;
      return;
    }
    loading = true;
    try {
      const result = await ensureLoad();
      supported = result.supported;
      distros = result.distros;
      saved = result.saved;
      selected = saved;
    } catch (err) {
      // Drop the cache on failure so the next mount retries instead
      // of replaying the same rejection forever.
      resetWSLSectionCache();
      addErrorToast(`Failed to load WSL distros: ${errString(err)}`, err);
    } finally {
      loading = false;
    }
  }

  async function selectDistro(name: string): Promise<void> {
    if (saving || name === '' || name === saved) return;
    const previous = saved;
    saving = true;
    selected = name;
    try {
      const persisted = await SetWSLDistroPreference(name);
      saved = persisted;
      selected = persisted;
    } catch (err) {
      selected = previous;
      addErrorToast(`Failed to set WSL distro: ${errString(err)}`, err);
    } finally {
      saving = false;
    }
  }

  $effect(() => {
    void load();
  });
</script>

{#if localOnly}
  <!-- Hidden in --connect mode and off-host entirely; nothing to render. -->
{:else if loading}
  <section data-testid="wsl-section-loading">
    <SettingsHeader title="WSL distro" />
    <p class="text-[0.75rem] text-fg-hint" role="status" aria-live="polite">
      Detecting WSL…
    </p>
  </section>
{:else if !supported}
  <!-- Not running under WSL — nothing to render. -->
{:else}
  <section
    data-testid="wsl-section"
    data-settings-field="performance.wsl-distro"
    data-settings-label="WSL distro"
  >
    <SettingsHeader
      title="WSL distro"
      description="Pick which WSL distribution the launcher boots into the next time you open Agent Overflow. The change takes effect on next launch — this session keeps running in its current distro until you close and reopen the app."
    />

    {#if distros.length === 0}
      <p
        class="text-[0.75rem] text-fg-hint"
        data-testid="wsl-section-no-distros"
      >
        No WSL distros reported by
        <code class="font-mono text-[0.6875rem]">wsl.exe</code>. Install one from
        PowerShell with
        <code class="font-mono text-[0.6875rem]">wsl --install -d Ubuntu</code> and
        reopen Settings to refresh the list.
      </p>
    {:else}
      <fieldset
        class="flex flex-col gap-0.5"
        role="radiogroup"
        aria-label="Preferred WSL distro"
        data-testid="wsl-section-radiogroup"
      >
        {#each distros as distro (distro.name)}
          <label
            class="flex items-center gap-2.5 rounded-[var(--radius-field)] px-2 py-1.5 cursor-pointer transition-colors hover:bg-surface-2/30"
            data-testid="wsl-option-{distro.name}"
          >
            <input
              type="radio"
              name="wsl-distro-preference"
              value={distro.name}
              checked={selected === distro.name}
              disabled={saving}
              onchange={() => void selectDistro(distro.name)}
              class="accent-accent"
            />
            <span class="text-[0.8125rem] font-medium text-fg">{distro.name}</span>
            {#if distro.default}
              <span class="text-[0.6875rem] text-fg-hint">(default)</span>
            {/if}
            {#if distro.state && distro.state !== 'Running'}
              <span class="text-[0.6875rem] italic text-fg-hint">({distro.state})</span>
            {/if}
            {#if distro.version === 1}
              <span class="text-[0.6875rem] text-warning">(WSL1 — agent-overflow needs WSL2)</span>
            {/if}
          </label>
        {/each}
      </fieldset>

      {#if saved && selected !== saved}
        <p
          class="mt-2 text-[0.6875rem] text-fg-hint"
          aria-live="polite"
          data-testid="wsl-section-pending-hint"
        >
          Currently saved: <code class="font-mono">{saved}</code>
        </p>
      {/if}
    {/if}
  </section>
{/if}
