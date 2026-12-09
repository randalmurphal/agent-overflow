<script lang="ts">
  import { untrack } from 'svelte';
  import Modal from '../primitives/Modal.svelte';
  import Button from '../primitives/Button.svelte';
  import AddProjectModal from '../sidebar/AddProjectModal.svelte';
  import ConversationTransferStatus from './ConversationTransferStatus.svelte';
  import {
    closeConversationTransfer, computerTransfers, submitConversationTransfer,
    supportsConversationTransfer, type TransferRequest, type TransferKind,
  } from '../../stores/conversationTransfers.svelte';
  import { backendDisplayName, backendReachable, getAttachedBackends } from '../../stores/attachedBackends.svelte';
  import { getProject, getProjects, projectSiblingOn } from '../../stores/projects.svelte';
  import { projectBackend } from '../../transport/entityIndex';
  import { scopeGrant } from '../../transport/scopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import type { BackendKey } from '../../transport/backendKey';
  import type { Project } from '../../types/models';

  let { request }: { request: TransferRequest } = $props();
  let computers = $derived(getAttachedBackends().filter((entry) => entry.id !== request.source));
  let destination = $state<BackendKey>(untrack(() => request.destination ?? computers.find((entry) => backendReachable(entry.id) && supportsConversationTransfer(entry.id) && scopeGrant('threads:operate', entry.id) === 'granted')?.id ?? ''));
  // An assistant stays on its computer with its home, so its current
  // thread is only copied; the source refuses a move as well.
  let moveRefused = $derived(request.standingAgent ?? Boolean(request.thread.agentId));
  let chosen = $state<TransferKind>(untrack(() => request.kind ?? 'move'));
  let kind = $derived<TransferKind>(moveRefused ? 'copy' : chosen);
  // A thread outside every project runs in its assistant's home, which
  // stays on this computer: there is no workspace to carry.
  let hasWorkspace = $derived(Boolean(request.thread.projectId));
  let includeWorkspace = $state(untrack(() => Boolean(request.thread.projectId) && (request.includeWorkspace ?? true)));
  let projectID = $state(untrack(() => request.projectID ?? sibling(destination)));
  let adding = $state(false);
  let projects = $derived(getProjects().filter((entry) => projectBackend(entry.project.id) === destination));
  let row = $derived(computerTransfers(request.source).rows.find((row) => row.id === request.operationID));
  let running = $derived(Boolean(row && (!row.needsDestination || row.cancelRequested || row.phase === 'canceled')));
  let locked = $derived(request.submitted || Boolean(request.intent));
  let recurringJobs = $derived((request.recurringJobs ?? []).map((job) => `${job.cron} (${job.id})`).join(', '));
  // Carrying the workspace, and adding a project there, ride `git:operate` on the destination.
  let workspaceGrant = $derived(destination ? scopeGrant('git:operate', destination) : 'granted');
  let ready = $derived(Boolean(destination && projectID) && backendReachable(request.source) && backendReachable(destination) &&
    supportsConversationTransfer(destination) && scopeGrant('threads:operate', request.source) === 'granted'
    && scopeGrant('threads:operate', destination) === 'granted' && (!includeWorkspace || workspaceGrant === 'granted'));
  const fieldClass = 'min-w-0 w-full rounded-[var(--radius-field)] border border-border-subtle bg-surface-1 px-2 py-2 text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40';

  function sibling(backend: BackendKey): string {
    return request.thread.projectId ? projectSiblingOn(request.thread.projectId, backend)?.project.id ?? '' : '';
  }
  function selectDestination(value: BackendKey): void {
    destination = value;
    projectID = sibling(value);
  }
  function useProject(project: Project): void {
    if (projectBackend(project.id) === destination) projectID = project.id;
    adding = false;
  }
</script>

<Modal open={!adding} title="Move or copy conversation" onClose={closeConversationTransfer} width="md">
  <div class="flex flex-col gap-4 text-sm min-w-0">
    <p class="truncate text-fg-muted" title={request.thread.title}>{request.thread.title || 'Untitled conversation'}</p>
    {#if running && row}
      <ConversationTransferStatus backend={request.source} {row} showTitle={false} />
    {:else}
      <fieldset class="grid grid-cols-2 gap-2" disabled={locked}>
        <legend class="sr-only">Transfer type</legend>
        {#each ['move', 'copy'] as const as option}
          {@const refused = option === 'move' && moveRefused}
          <label class={['flex cursor-pointer items-center gap-2 rounded-[var(--radius-field)] border px-3 py-2', kind === option ? 'border-accent bg-accent/10' : 'border-border-subtle', locked || refused ? 'cursor-default' : '', refused ? 'text-fg-muted' : ''].join(' ')}>
            <input type="radio" name="transfer-kind" value={option} checked={kind === option} disabled={refused} onchange={() => { chosen = option; }} class="accent-accent" />
            {option === 'move' ? 'Move' : 'Copy / fork'}
          </label>
        {/each}
      </fieldset>
      <p class="text-xs text-fg-muted">{kind === 'move' ? 'Continue the same conversation on another computer. It stays in your sidebar and follows its new home.' : 'Create an independent conversation on another computer. Keep using the original here.'}</p>
      {#if request.recurringJobs?.length}
        <p class="break-words text-xs text-warning" data-testid="transfer-recurring-jobs">
          The transfer stops this conversation’s running session, which ends {request.recurringJobs.length === 1 ? 'its recurring job' : `its ${request.recurringJobs.length} recurring jobs`}: {recurringJobs}.
        </p>
      {:else if request.recurringJobsError}
        <p class="break-words text-xs text-warning">Could not check this conversation’s recurring jobs: {request.recurringJobsError}</p>
      {/if}
      {#if moveRefused}
        <p class="text-xs text-warning" data-testid="transfer-standing-agent">
          This conversation is the assistant "{request.thread.title}", which stays on this computer with its home, memory, loops and watches, so it can only be copied. The copy is an ordinary conversation.
        </p>
      {/if}
      {#if request.standingAgentError}
        <p class="break-words text-xs text-warning">Could not check whether this conversation is a standing agent: {request.standingAgentError}</p>
      {/if}
      <label class="flex flex-col gap-1.5 text-xs text-fg-muted">
        Computer
        <select class={fieldClass} value={destination} disabled={locked} onchange={(event) => selectDestination(event.currentTarget.value)}>
          <option value="" disabled>Choose a computer</option>
          {#each computers as computer (computer.id)}
            {@const offline = !backendReachable(computer.id)}
            {@const supported = supportsConversationTransfer(computer.id)}
            {@const grant = scopeGrant('threads:operate', computer.id)}
            <option value={computer.id} disabled={offline || !supported || grant !== 'granted'} title={offline || !supported ? undefined : grantBlockedTitle(grant)}>
              {backendDisplayName(computer)}{offline ? ' · Offline' : !supported ? ' · Update required' : grant === 'refused' ? ' · No access' : ''}
            </option>
          {/each}
        </select>
      </label>
      <label class="flex flex-col gap-1.5 text-xs text-fg-muted">
        Project on destination
        <select class={fieldClass} bind:value={projectID} disabled={request.submitted || !destination}>
          <option value="" disabled>Choose a project</option>
          {#each projects as entry (entry.project.id)}
            <option value={entry.project.id}>{entry.project.name} · {entry.project.path}</option>
          {/each}
        </select>
      </label>
      {#if !request.submitted && destination && workspaceGrant === 'granted'}
        <div><Button variant="ghost" size="xs" disabled={!backendReachable(destination)} onclick={() => { adding = true; }}>Add an existing project…</Button></div>
      {/if}
      {#if hasWorkspace}
        <label class="flex items-start gap-2 text-xs text-fg">
          <input type="checkbox" bind:checked={includeWorkspace} disabled={locked} class="mt-0.5 accent-accent" />
          <span>Include workspace changes<span class="mt-1 block text-fg-muted">Creates a separate worktree with commits, staged changes and untracked files. Ignored files stay on this computer.</span></span>
        </label>
      {/if}
      {#if !includeWorkspace}<p class="text-xs text-fg-muted">The conversation will use the destination project’s existing checkout.</p>{/if}
      {#if includeWorkspace && destination && workspaceGrant === 'refused'}<p class="text-xs text-warning">Workspace access is needed on the destination to include these changes.</p>{:else if includeWorkspace && destination && workspaceGrant !== 'granted'}<p class="text-xs text-warning">{grantBlockedTitle(workspaceGrant)}</p>{/if}
      {#if !backendReachable(request.source) || (destination && !backendReachable(destination))}<p role="status" class="text-xs text-warning">Reconnect both computers to finish setup.</p>{/if}
    {/if}
    {#if request.error}<p role="alert" class="break-words text-xs text-error">{request.error}</p>{/if}
  </div>
  {#snippet footer()}
    <Button variant="secondary" size="sm" onclick={closeConversationTransfer}>Close</Button>
    {#if !running}
      <Button variant="primary" size="sm" disabled={!ready} loading={request.submitting} onclick={() => void submitConversationTransfer(destination, projectID, kind, includeWorkspace)}>
        {request.submitting ? 'Starting…' : request.submitted || request.intent ? 'Finish setup' : kind === 'move' ? 'Move conversation' : 'Copy conversation'}
      </Button>
    {/if}
  {/snippet}
</Modal>

{#if adding}
  <AddProjectModal open={true} initialBackend={destination} lockBackend onClose={() => { adding = false; }} onCreated={useProject} onDuplicate={(id) => { const project = getProject(id)?.project; if (project) useProject(project); }} />
{/if}
