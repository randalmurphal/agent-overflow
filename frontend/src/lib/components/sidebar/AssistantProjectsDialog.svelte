<script lang="ts">
  import { untrack } from 'svelte';
  // An assistant's Projects dialog (docs/specs/standing-agents.md,
  // "Projects"), from its menu: the projects it serves, or all of them,
  // saved through SetAssistantProjects. The answer's row broadcast updates
  // the card. The dialog follows the assistant, not one of its threads: a
  // handoff while it is open saves to the successor, a rename retitles it,
  // and it closes once the assistant has no current thread in the list.
  import Modal from '../primitives/Modal.svelte';
  import Button from '../primitives/Button.svelte';
  import { SetAssistantProjects } from '../../stores/bindings';
  import {
    closeAssistantProjectsDialog,
    getAssistantProjectsOpening,
    isAssistantProjectsOpening,
    type AssistantProjectsOpening,
  } from '../../stores/newAssistant.svelte';
  import type { Thread } from '../../types/models';
  import { assistantCurrentThread } from '../../stores/threads.svelte';
  import { assistantsOn, threadComputer } from '../../stores/assistants.svelte';
  import { requireEntityBackend, withBackendTarget } from '../../transport/backends';
  import { threadBackend } from '../../transport/entityIndex';
  import { threadScopeGrant } from '../../transport/entityScopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  import { userFacingError } from '../../utils/userFacingError';
  import AssistantProjectsPicker from './AssistantProjectsPicker.svelte';

  let opening = $derived(getAssistantProjectsOpening());
  let agentId = $derived(opening?.agentId ?? null);
  let thread = $derived(agentId === null ? undefined : assistantCurrentThread(agentId));
  // Each opening starts from what the assistant serves. Only the opening
  // is tracked: a row frame for the assistant while the dialog is open
  // must not undo the choice being made.
  function served(opened: AssistantProjectsOpening | null): Thread | undefined {
    return opened === null ? undefined : untrack(() => assistantCurrentThread(opened.agentId));
  }
  let all = $derived(served(opening)?.agentAllProjects === true);
  let selected: string[] = $derived([...(served(opening)?.agentProjectIds ?? [])]);
  let saving = $derived.by(() => (void opening, false));
  let error = $derived.by((): string | null => (void opening, null));

  let backend = $derived(thread ? threadBackend(thread.id) : undefined);
  // No thread, no Save: `canSave` already holds it off without a reason.
  let grant = $derived(thread === undefined ? 'granted' : threadScopeGrant('threads:autonomy', thread.id));
  let ungranted = $derived(grant !== 'granted');
  let canSave = $derived(thread !== undefined && (all || selected.length > 0) && !ungranted && !saving);

  // Archived, deleted or detached with its computer: nothing to save to.
  // Assistants turned off on its computer: nothing of them shows.
  $effect(() => {
    if (opening !== null && (thread === undefined || !assistantsOn(threadComputer(thread.id)))) closeAssistantProjectsDialog(opening);
  });

  async function save(): Promise<void> {
    const current = thread;
    const opened = opening;
    if (!current || !opened || !canSave) return;
    saving = true;
    error = null;
    try {
      const target = requireEntityBackend(backend);
      await withBackendTarget(target, () => SetAssistantProjects(current.id, all, all ? [] : selected));
      // The row broadcast updates the card whatever became of this opening.
      closeAssistantProjectsDialog(opened);
    } catch (err) {
      console.error('Failed to set the assistant\'s projects:', err);
      // A later opening's form, of this assistant or another, is not this one's to mark.
      if (!isAssistantProjectsOpening(opened)) return;
      error = userFacingError(err);
      saving = false;
    }
  }
</script>

<Modal open={thread !== undefined} title={thread ? `${thread.title}'s projects` : 'Projects'} onClose={() => closeAssistantProjectsDialog()} width="md">
  {#snippet children()}
    <div class="flex flex-col gap-3 text-xs text-fg-muted" data-testid="assistant-projects-dialog">
      <p>The projects this assistant serves. Its next session gets their folders and their memory.</p>
      <AssistantProjectsPicker
        {backend}
        {all}
        {selected}
        disabled={saving}
        onChange={(nextAll, nextSelected) => { all = nextAll; selected = nextSelected; error = null; }}
      />
      {#if error}
        <p role="alert" data-testid="assistant-projects-error" class="rounded-md border border-error/40 bg-error/10 px-3 py-1.5 text-xs text-error">
          {error}
        </p>
      {/if}
    </div>
  {/snippet}
  {#snippet footer()}
    <Button variant="secondary" size="sm" onclick={() => closeAssistantProjectsDialog()} testId="assistant-projects-cancel">
      {#snippet children()}Cancel{/snippet}
    </Button>
    <Button
      variant="primary"
      size="sm"
      onclick={() => void save()}
      disabled={!canSave}
      loading={saving}
      title={grantBlockedTitle(grant)}
      testId="assistant-projects-save"
    >
      {#snippet children()}{saving ? 'Saving…' : 'Save'}{/snippet}
    </Button>
  {/snippet}
</Modal>
