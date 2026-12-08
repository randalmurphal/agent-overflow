<script lang="ts">
  // Clone projects: the source's projects with a verified GitHub or GitLab
  // identity, cloned on the destination into a folder there, one at a time.
  // Only the repository identity and name travel; the destination finds the
  // repository through its own sign-in. The run belongs to the store, so it
  // continues, and reports, when this dialog closes.
  import { onDestroy, onMount, untrack } from 'svelte';
  import Button from '../primitives/Button.svelte';
  import DirectoryBrowser from '../sidebar/DirectoryBrowser.svelte';
  import { INPUT_CLASS } from './styles';
  import type { BackendKey } from '../../transport/backendKey';
  import { errString } from '../../utils/errors';
  import {
    defaultCloneFolder,
    setupCloneRun,
    setupCloneSummary,
    setupProjects,
    showSetupCloneRun,
    startSetupClone,
    stopSetupClone,
    type SetupProject,
  } from '../../stores/computerSetup.svelte';
  import { cloneResultText } from './setupText';

  let { source, destination: destinationProp, sourceName, destinationName }: {
    source: BackendKey; destination: BackendKey; sourceName: string; destinationName: string;
  } = $props();
  const destination = untrack(() => destinationProp);

  let candidates = $derived(setupProjects(source, destination));
  let ready = $derived(candidates.filter((p) => p.state === 'ready'));
  let selected = $state.raw<ReadonlySet<string>>(new Set());
  let chosen = $derived(ready.filter((p) => selected.has(p.repositoryID)));
  let run = $derived(setupCloneRun(destination));
  let running = $derived(run?.running ?? false);

  // The folder the clones go to: `repos` in the destination's home unless
  // the person picks another; `create` when only its last folder is missing.
  let folder = $state<{ path: string; create: boolean } | null>(null);
  let folderError = $state('');
  let choosing = $state(false);
  let browsed = $state('');
  let newFolder = $state('');
  let newFolderProblem = $derived(folderNameProblem(newFolder));

  onMount(() => {
    showSetupCloneRun(destination, true);
    void defaultCloneFolder(destination)
      .then((found) => { folder ??= { path: found.path, create: !found.exists }; })
      .catch((err: unknown) => { folderError = errString(err); });
  });
  onDestroy(() => showSetupCloneRun(destination, false));

  function folderNameProblem(name: string): string {
    const trimmed = name.trim();
    if (trimmed === '') return '';
    if (/[\\/\0]/.test(trimmed) || trimmed === '.' || trimmed === '..' || trimmed.startsWith('-')) {
      return 'Use one folder name, without slashes.';
    }
    return trimmed.length > 255 ? 'Use a shorter name.' : '';
  }

  function useBrowsed(): void {
    const name = newFolder.trim();
    if (!browsed || newFolderProblem) return;
    const base = browsed.replace(/[\\/]+$/, '');
    const separator = browsed.includes('\\') && !browsed.includes('/') ? '\\' : '/';
    folder = name ? { path: `${base}${separator}${name}`, create: true } : { path: browsed, create: false };
    choosing = false;
    newFolder = '';
  }

  function choose(ids: Iterable<string>): void {
    selected = new Set(ids);
  }

  function toggle(project: SetupProject, on: boolean): void {
    const next = new Set(selected);
    if (on) next.add(project.repositoryID);
    else next.delete(project.repositoryID);
    selected = next;
  }

  function stateText(project: SetupProject): string {
    switch (project.state) {
      case 'registered': return `Already on ${destinationName}`;
      case 'unverified': return `Not verified on ${sourceName}${project.detail ? `: ${project.detail}` : ''}`;
      case 'no-identity': return 'No GitHub or GitLab origin';
      case 'ready': return '';
    }
  }

  function clone(): void {
    if (!folder || chosen.length === 0) return;
    startSetupClone(destination, folder.path, folder.create, chosen);
    selected = new Set();
  }
</script>

<section class="rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 px-3 py-3" data-testid="setup-projects">
  <h3 class="text-sm font-medium text-fg">Clone projects</h3>
  <p class="text-xs text-fg-muted">
    {destinationName} clones each repository with its own GitHub or GitLab sign-in, so a private repository
    needs that sign-in there. An existing checkout of the same repository in the folder is added as it is.
  </p>
  {#if candidates.length === 0}
    <p class="mt-2 text-xs text-fg-muted" role="status">{sourceName} has no projects.</p>
  {:else}
    {#if ready.length > 1}
      <div class="mt-2 flex gap-1.5" role="group" aria-label="Select projects">
        <Button variant="ghost" size="xs" disabled={running} onclick={() => choose(ready.map((p) => p.repositoryID))}>All</Button>
        <Button variant="ghost" size="xs" disabled={running} onclick={() => choose([])}>None</Button>
      </div>
    {/if}
    <ul class="mt-2 flex max-h-56 flex-col gap-1 overflow-y-auto" aria-label="Projects on {sourceName}">
      {#each candidates as project (project.id)}
        <li class="flex items-start gap-2 text-xs" data-testid="setup-project" data-state={project.state}>
          <input
            type="checkbox"
            class="mt-0.5"
            aria-label={project.name}
            disabled={project.state !== 'ready' || running}
            checked={project.state === 'ready' && selected.has(project.repositoryID)}
            onchange={(e) => toggle(project, (e.currentTarget as HTMLInputElement).checked)}
          />
          <span class="min-w-0 flex-1">
            <span class="text-fg">{project.name}</span>
            {#if stateText(project)}<span class="block text-fg-hint wrap-anywhere">{stateText(project)}</span>{/if}
          </span>
        </li>
      {/each}
    </ul>
    {#if ready.length}
      <div class="mt-3 flex flex-col gap-2">
        <div class="flex flex-wrap items-center gap-2 text-xs">
          <span class="text-fg">Folder on {destinationName}:</span>
          <span class="min-w-0 flex-1 truncate font-mono text-fg-muted" data-testid="setup-clone-parent">
            {folder?.path ?? (folderError ? 'Choose a folder' : 'Finding the home folder…')}
          </span>
          {#if folder?.create}<span class="text-fg-hint" data-testid="setup-clone-parent-new">(will be created)</span>{/if}
          <Button variant="ghost" size="xs" disabled={running} onclick={() => { choosing = !choosing; }}>
            {choosing ? 'Cancel' : 'Change…'}
          </Button>
        </div>
        {#if choosing}
          <div class="flex flex-col gap-2 rounded-[var(--radius-field)] border border-border-subtle p-2">
            <DirectoryBrowser backend={destination} initialPath={folder?.create ? '~' : folder?.path ?? '~'} onSelect={(path) => { browsed = path; }} />
            <label class="flex flex-col gap-1 text-xs text-fg-muted">
              New folder inside it (optional)
              <input class={INPUT_CLASS} bind:value={newFolder} placeholder="repos" autocomplete="off" spellcheck={false} />
            </label>
            {#if newFolderProblem}<p class="text-xs text-error" role="alert">{newFolderProblem}</p>{/if}
            <Button variant="secondary" size="xs" class="self-start" disabled={!browsed || !!newFolderProblem} onclick={useBrowsed}>
              Use this folder
            </Button>
          </div>
        {/if}
        <div class="flex flex-wrap items-center gap-2">
          <Button variant="primary" size="xs" disabled={running || !folder || chosen.length === 0} onclick={clone}>
            {`Clone ${chosen.length} ${chosen.length === 1 ? 'project' : 'projects'}`}
          </Button>
          {#if running}
            <span class="text-xs text-fg-muted" role="status" data-testid="setup-clone-progress">
              Cloning {run?.current} ({(run?.results.length ?? 0) + 1} of {run?.total})…
            </span>
            <Button variant="ghost" size="xs" disabled={run?.stopping} onclick={() => stopSetupClone(destination)}>
              {run?.stopping ? 'Stopping…' : 'Stop'}
            </Button>
          {/if}
        </div>
      </div>
    {/if}
  {/if}
  {#if run && run.results.length}
    <ul class="mt-3 flex flex-col gap-1 text-xs" aria-label="Clone results" data-testid="setup-clone-results">
      {#each run.results as row (row.repositoryID)}
        <li
          data-testid="setup-clone-result"
          data-status={row.status}
          class="wrap-anywhere {row.status === 'failed' ? 'text-error' : row.status === 'skipped' ? 'text-fg-muted' : 'text-fg'}"
        >
          <span class="font-medium">{row.name}</span>: {cloneResultText(row, destinationName)}
        </li>
      {/each}
    </ul>
    {#if !running}<p class="mt-2 text-xs text-fg" role="status" data-testid="setup-clone-summary">{setupCloneSummary(run.results)}</p>{/if}
  {/if}
  {#if folderError && !folder}<p class="mt-2 text-xs text-error" role="alert">{folderError}</p>{/if}
</section>
