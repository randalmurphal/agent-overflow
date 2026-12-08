<script lang="ts">
  // Copy preferences: compare first, untick any preference to keep, then
  // copy. The preview names the two computers it compared and is what the
  // copy writes; choosing another source drops it.
  import Button from '../primitives/Button.svelte';
  import type { BackendKey } from '../../transport/backendKey';
  import { errString } from '../../utils/errors';
  import {
    applyPreferenceCopy,
    previewPreferenceCopy,
    setupComputerName,
    type PreferencePreview,
  } from '../../stores/computerSetup.svelte';
  import { portableSettingLabel, portableSettingText } from '../../stores/portableSettings';

  let { source, destination }: { source: BackendKey; destination: BackendKey } = $props();

  let busy = $state(false);
  let error = $state('');
  let preview = $state.raw<PreferencePreview | null>(null);
  let chosen = $state.raw<ReadonlySet<string>>(new Set());
  let outcome = $state('');

  // A preview belongs to the source it read.
  $effect(() => {
    if (preview && preview.source !== source) {
      preview = null;
      outcome = '';
    }
  });

  let changes = $derived(preview?.rows.filter((row) => row.status === 'change') ?? []);
  let skipped = $derived(preview?.rows.filter((row) => row.status !== 'change' && row.status !== 'same') ?? []);
  let unchanged = $derived(preview?.rows.filter((row) => row.status === 'same').length ?? 0);
  let count = $derived(changes.filter((row) => chosen.has(row.key)).length);

  function skipText(status: string, destinationName: string): string {
    switch (status) {
      case 'older': return `${destinationName} runs an older version without it`;
      case 'withheld': return 'it uses custom text, which is not copied';
      default: return 'this window does not copy it';
    }
  }

  function toggle(key: string, on: boolean): void {
    const next = new Set(chosen);
    if (on) next.add(key);
    else next.delete(key);
    chosen = next;
  }

  async function compare(): Promise<void> {
    const from = source;
    const to = destination;
    busy = true;
    error = '';
    outcome = '';
    try {
      const read = await previewPreferenceCopy(from, to);
      if (from !== source) return;
      preview = read;
      chosen = new Set(read.rows.filter((row) => row.status === 'change').map((row) => row.key));
    } catch (err) {
      error = errString(err);
    } finally {
      busy = false;
    }
  }

  async function copy(): Promise<void> {
    const plan = preview;
    if (!plan) return;
    busy = true;
    error = '';
    try {
      const result = await applyPreferenceCopy(plan, chosen);
      const lacking = result.skipped.length
        ? ` ${setupComputerName(plan.destination)} does not have: ${result.skipped.map(portableSettingLabel).join(', ')}.`
        : '';
      outcome = `Copied ${result.applied.length} ${result.applied.length === 1 ? 'preference' : 'preferences'} to ${setupComputerName(plan.destination)}.${lacking}`;
      preview = null;
    } catch (err) {
      error = errString(err);
    } finally {
      busy = false;
    }
  }
</script>

<section class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-3" data-testid="setup-preferences">
  <div class="flex flex-wrap items-center justify-between gap-2">
    <div class="min-w-0">
      <h3 class="text-sm font-medium text-fg">Copy preferences</h3>
      <p class="text-xs text-fg-muted">
        Commit message style, the model that writes titles and commit messages, auto-compact, Claude thinking
        and output style, provider memory, and account auto-switching. Prompts, notes, profiles, tool limits,
        paths, editors and credentials stay on each computer.
      </p>
    </div>
    <Button variant="secondary" size="xs" disabled={busy} onclick={() => void compare()}>
      {busy && !preview ? 'Comparing…' : 'Compare'}
    </Button>
  </div>
  {#if preview}
    {@const toName = setupComputerName(preview.destination)}
    <p class="mt-3 text-xs text-fg" data-testid="setup-preferences-direction">
      From {setupComputerName(preview.source)} to {toName}
    </p>
    {#if changes.length}
      <ul class="mt-2 flex flex-col gap-1" aria-label="Preferences that would change">
        {#each changes as row (row.key)}
          <li class="flex items-start gap-2 text-xs" data-testid="setup-preference-change" data-key={row.key}>
            <input
              type="checkbox"
              class="mt-0.5"
              aria-label={row.label}
              checked={chosen.has(row.key)}
              disabled={busy}
              onchange={(e) => toggle(row.key, (e.currentTarget as HTMLInputElement).checked)}
            />
            <span class="flex min-w-0 flex-1 flex-wrap items-baseline justify-between gap-x-3">
              <span class="text-fg">{row.label}</span>
              <span class="text-fg-muted wrap-anywhere">
                {portableSettingText(row.key, row.current)} → <span class="text-fg">{portableSettingText(row.key, row.incoming)}</span>
              </span>
            </span>
          </li>
        {/each}
      </ul>
    {:else}
      <p class="mt-2 text-xs text-fg-muted" role="status">
        {toName} already has the same preferences as {setupComputerName(preview.source)}.
      </p>
    {/if}
    {#if unchanged}
      <p class="mt-2 text-xs text-fg-hint">{unchanged} already {unchanged === 1 ? 'matches' : 'match'}.</p>
    {/if}
    {#if skipped.length}
      <ul class="mt-2 flex flex-col gap-0.5 text-xs text-fg-muted" aria-label="Preferences not copied">
        {#each skipped as row (row.key)}
          <li data-testid="setup-preference-skip" data-key={row.key}>{row.label}: {skipText(row.status, toName)}</li>
        {/each}
      </ul>
    {/if}
    {#if changes.length}
      <Button class="mt-3" variant="primary" size="xs" disabled={busy || count === 0} onclick={() => void copy()}>
        {busy ? 'Copying…' : `Copy ${count} ${count === 1 ? 'preference' : 'preferences'}`}
      </Button>
    {/if}
  {/if}
  {#if outcome}<p class="mt-2 text-xs text-fg" role="status">{outcome}</p>{/if}
  {#if error}<p class="mt-2 text-xs text-error" role="alert">{error}</p>{/if}
</section>
