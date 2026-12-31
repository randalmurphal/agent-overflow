<script lang="ts">
  import { projectScopeGrant } from '../../transport/entityScopes';
  import { grantBlockedTitle } from '../../transport/scopeRefusal';
  // Popover-anchored Rename / Archive / Delete menu for a project row.
  // The Archive and Delete confirmation dialogs live here. Rename is
  // the only action the parent drives.
  //
  // Everything here acts on `target`, the project frozen at the gesture
  // that opened the menu (./sidebarEntries.ts). A row is keyed by its
  // repository and outlives a change of which checkout represents it, so a
  // menu reading a live row would archive or delete whichever checkout
  // represents the entry when its confirmation, preview or reply arrives.
  //
  // An action takes the target again when the user chooses it, as one run
  // that owns everything it collects and ends in (./projectActions.svelte.ts).
  // The row's runs are shared with its rename, so the newest gesture is the
  // only one that can still show a dialog or send a call.

  import type { ProjectTarget } from './sidebarEntries';
  import {
    archiveSummary,
    currentRunOf,
    deleteSummary,
    type ProjectActionRun,
    type ProjectActions,
    type ProjectRunOf,
  } from './projectActions.svelte';
  import {
    ArchiveProject,
    DeleteProject,
    ProjectDeletionPreview as fetchDeletionPreview,
  } from '../../stores/bindings';
  import { openWorkspaceInEditor } from '../../stores/openInEditor';
  import { deleteProjectLocal, removeProjectLocal } from '../../stores/projects.svelte';
  import { closePanesShowingThreads } from '../../stores/panes.svelte';
  import { removeDeletedThread } from '../../stores/threads.svelte';
  import { addErrorToast, addToast } from '../../stores/toast.svelte';
  import { retainedNotice } from '../../utils/projectCleanup';
  import { userFacingError } from '../../utils/userFacingError';
  import ConfirmDialog from '../shared/ConfirmDialog.svelte';
  import ProjectIconDialog from './ProjectIconDialog.svelte';
  import ProjectDeleteDialog from './ProjectDeleteDialog.svelte';
  import Popover from '../primitives/Popover.svelte';
  import type { PopoverCloseReason } from '../../utils/popoverOwnership';
  import Menu from '../primitives/Menu.svelte';
  import MenuItem from '../primitives/MenuItem.svelte';
  import MenuDivider from '../primitives/MenuDivider.svelte';
  import { allOfGrants, hasScope } from '../../transport/scopes';
  import { isCompactLayout } from '../../stores/layoutMode.svelte';
  import { newThreadGroupInProject } from './threadGroupActions';
  import { assistantsOn } from '../../stores/assistants.svelte';

  interface Props {
    target: ProjectTarget;
    /** The row's action runs, shared with its inline rename. */
    actions: ProjectActions;
    anchor: HTMLElement | undefined;
    open: boolean;
    onClose: (reason?: PopoverCloseReason) => void;
    /** Fires when the user selects Rename from the menu — the parent row
     * owns the inline rename UI so the input can render in place of the
     * project name, and starts its run on the target given here. Absent
     * where there is no row (a rail tile), which offers no Rename. */
    onRename?: (target: ProjectTarget) => void;
    /** Shows the project's rows before New Group adds one to be named. */
    onRevealRows?: () => void;
    /** The header's hover-revealed create controls, in the menu where no
     *  hover reveals them: on compact, and on a rail tile. */
    onNewThread?: () => void;
    onNewAssistant?: () => void;
    onNewTerminal?: () => void;
  }

  let { target, actions, anchor, open, onClose, onRename, onRevealRows, onNewThread, onNewAssistant, onNewTerminal }: Props = $props();
  // The menu outlives a gesture: a second right-click on the row replaces
  // the target. What the menu DISPLAYS follows the current one; an action
  // takes the one in hand when it starts and never reads the prop again.
  let newAssistantGrant = $derived(projectScopeGrant('threads:autonomy', target.id));
  let createItems = $derived(isCompactLayout() || onRename === undefined);
  // The same gates the header's own controls use: visible, inert, and saying why.
  // Rename, New Group, Archive and Delete all ride `threads:operate`; Delete
  // first asks ProjectDeletionPreview, which rides `git:operate`.
  let operateGrant = $derived(projectScopeGrant('threads:operate', target.id));
  let operateUngranted = $derived(operateGrant !== 'granted');
  let deleteGrant = $derived(allOfGrants([operateGrant, projectScopeGrant('git:operate', target.id)]));
  let ungrantedTitle = $derived(grantBlockedTitle(operateGrant));
  let newTerminalGrant = $derived(projectScopeGrant('terminal:operate', target.id));
  // The one gated entry here opens an editor on the host desktop.
  let noHost = $derived(!hasScope('host'));

  // What this menu's dialogs show: the row's current run, whose target and
  // preview are its own. A run the user replaced is not here to be shown.
  let iconTarget = $state.raw<ProjectTarget | null>(null);
  let archiveRun = $derived(currentRunOf(actions, 'archive'));
  let deleteRun = $derived(currentRunOf(actions, 'delete'));
  let deletePreview = $derived(deleteRun?.preview ?? null);
  // The preview reads the project's runs and worktrees, which on a remote
  // computer is not instant: the menu stays open with the item in a
  // disabled checking state until there is something to say, as
  // ThreadContextMenu's provider check does. A menu reopened on another
  // project (the entry changed hands) offers Delete for that one.
  let checkingDelete = $derived(
    deleteRun !== null
      && deleteRun.target.id === target.id
      && !deleteRun.confirming
      && deleteRun.preview === null,
  );

  async function doNewGroup(): Promise<void> {
    const project = target;
    await newThreadGroupInProject(project.id);
  }

  async function doArchive(run: ProjectActionRun): Promise<void> {
    if (!run.beginSubmit()) return;
    const project = run.target;
    run.end();
    try {
      await ArchiveProject(project.id);
      removeProjectLocal(project.id);
      addToast('info', `Archived project "${project.label}".`);
    } catch (err) {
      console.error('Failed to archive project:', err);
      addErrorToast(userFacingError(err), err);
    }
  }

  async function doOpenInEditor(): Promise<void> {
    if (noHost) return;
    try {
      // Project path is already absolute; workspacePath is unused.
      // Empty editorID → the user's default editor.
      const project = target;
      await openWorkspaceInEditor(project.backend, project.path, '');
    } catch (err) {
      addErrorToast(userFacingError(err), err);
    }
  }

  // Delete asks the backend what deletion involves before offering anything.
  // A preview that fails stops here rather than falling through to the plain
  // confirm: that dialog would describe a project with runs as if it had none.
  async function startDelete(): Promise<void> {
    const run = actions.start('delete', target);
    try {
      await previewDelete(run);
    } finally {
      // Unless a later Delete took the row over and is checking in turn.
      const current = currentRunOf(actions, 'delete');
      if (current === null || current === run) onClose();
    }
  }

  async function previewDelete(run: ProjectActionRun): Promise<void> {
    try {
      const preview = await fetchDeletionPreview(run.target.id);
      // Only this run's own answer, and only while it is still the run:
      // the preview of a project the user has moved on from must not be
      // shown, let alone be what a later confirmation deletes.
      if (preview.hasWork) run.offer(preview);
      else run.confirm();
    } catch (err) {
      console.error('Failed to inspect project before delete:', err);
      run.end();
      addErrorToast(
        userFacingError(err, 'Could not work out what deleting this project involves.'),
        err,
      );
    }
  }

  async function doDelete(run: ProjectRunOf<'delete'>): Promise<void> {
    if (!run.beginSubmit()) return;
    const project = run.target;
    // The one-line confirmation is answered and gone at the press. The
    // preview dialog stays up instead, showing that its deletion is under
    // way, so the run it is rendered from has to outlive the call.
    if (run.preview === null) run.end();
    try {
      const result = await DeleteProject(project.id);
      for (const id of result.threadIds) removeDeletedThread(id);
      deleteProjectLocal(project.id);
      closePanesShowingThreads(result.threadIds);
      addToast('info', `Deleted project "${project.label}".`);
      // A checkout git declined to remove is reported separately and stays on
      // screen as a warning: the deletion succeeded, but there is something on
      // disk the user has to finish themselves, and folding that into the
      // success line is how it goes unread.
      const notice = retainedNotice(result.retainedWorktrees);
      if (notice) addToast('warning', notice, 12000);
      run.end();
    } catch (err) {
      console.error('Failed to delete project:', err);
      addErrorToast(userFacingError(err), err);
      // The dialog the user is looking at stays, to try again. That try is
      // its own run on the same project and the same answer, because this
      // one has spent itself on the call that failed. Nothing comes back if
      // the user closed that dialog or started something else meanwhile.
      actions.reraiseDelete(run);
    }
  }
</script>

<Popover
  {anchor}
  {open}
  {onClose}
  dismissOnAnchorClick
  placement="bottom-start"
  role="none"
>
  {#snippet children()}
    <Menu ariaLabel="Project Actions" onClose={() => onClose('escape')}>
      {#snippet children()}
        {#if createItems}
          <MenuItem
            label="New Thread"
            disabled={operateUngranted}
            title={ungrantedTitle}
            onSelect={() => {
              onClose();
              onNewThread?.();
            }}
          />
          <MenuItem
            label="New Terminal"
            disabled={newTerminalGrant !== 'granted'}
            title={grantBlockedTitle(newTerminalGrant)}
            onSelect={() => {
              onClose();
              onNewTerminal?.();
            }}
          />
        {/if}
        {#if assistantsOn(target.backend)}
          <MenuItem
            label="New Assistant…"
            disabled={newAssistantGrant !== 'granted'}
            title={grantBlockedTitle(newAssistantGrant)}
            onSelect={() => {
              onClose();
              onNewAssistant?.();
            }}
          />
        {/if}
        <MenuDivider />
        {#if onRename}
          <MenuItem
            label="Rename Project"
            disabled={operateUngranted}
            title={ungrantedTitle}
            onSelect={() => {
              onClose();
              onRename(target);
            }}
          />
        {/if}
        <MenuItem
          label="Project Icon…"
          onSelect={() => {
            iconTarget = target;
            onClose();
          }}
        />
        {#if !noHost}
          <MenuItem
            label="Open in Editor"
            onSelect={() => {
              onClose();
              void doOpenInEditor();
            }}
          />
        {/if}
        <MenuItem
          label="New Group…"
          disabled={operateUngranted}
          title={ungrantedTitle}
          onSelect={() => {
            // While the menu is still open: closing it lets go of its anchor.
            onRevealRows?.();
            onClose();
            void doNewGroup();
          }}
        />
        <MenuItem
          label="Archive Project"
          disabled={operateUngranted}
          title={ungrantedTitle}
          onSelect={() => {
            onClose();
            actions.start('archive', target).confirm();
          }}
        />
        <MenuDivider />
        <MenuItem
          label={checkingDelete ? 'Checking Project…' : 'Delete Project'}
          variant="danger"
          disabled={checkingDelete || deleteGrant !== 'granted'}
          title={grantBlockedTitle(deleteGrant)}
          onSelect={() => void startDelete()}
        />
      {/snippet}
    </Menu>
  {/snippet}
</Popover>

<!-- Every line a dialog shows is its run's own target, not the row's
     current one: the user is answering about the project they chose. -->
{#if iconTarget}
  <ProjectIconDialog projectId={iconTarget.id} name={iconTarget.name} label={iconTarget.label} onClose={() => iconTarget = null} />
{/if}
{#if archiveRun?.confirming}
  {@const run = archiveRun}
  <ConfirmDialog
    open={true}
    title="Archive Project"
    description={archiveSummary(run.target)}
    confirmLabel="Archive"
    onConfirm={() => {
      void doArchive(run);
    }}
    onCancel={() => {
      run.end();
    }}
  />
{/if}

{#if deleteRun?.confirming}
  {@const run = deleteRun}
  <ConfirmDialog
    open={true}
    title="Delete Project"
    description={`${deleteSummary(run.target)} This cannot be undone.`}
    confirmLabel="Delete"
    destructive={true}
    onConfirm={() => {
      void doDelete(run);
    }}
    onCancel={() => {
      run.end();
    }}
  />
{/if}

{#if deleteRun && deletePreview}
  {@const run = deleteRun}
  <ProjectDeleteDialog
    open={true}
    summary={deleteSummary(run.target)}
    preview={deletePreview}
    submitting={run.submitting}
    onConfirm={() => {
      void doDelete(run);
    }}
    onCancel={() => {
      run.end();
    }}
  />
{/if}
