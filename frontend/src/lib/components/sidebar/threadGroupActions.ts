// Thread-group action handlers.
//
// Shaped like stores/threadRowActions.ts and for the same reason: plain TS, no
// runes and no component context, so the group row, the context menus and
// the drop targets all drive one tested code path instead of three copies
// of "await the RPC, then reconcile the store".
//
// Every action reconciles from the RPC's OWN response rather than from
// what the caller asked for — the backend trims names and clears a pin when
// a thread enters or leaves a group, so the returned row is the only
// truthful copy. The matching
// `thread-group:updated` / `thread:updated` events arrive right after and
// re-apply the same values, which is a no-op.
//
// Failures surface as a toast and a falsy return. A caller that has UI to
// roll back (an inline rename) checks the return; the rest can ignore it.

import {
  CreateThreadGroup,
  DeleteThreadGroup,
  RenameThreadGroup,
  SetThreadGroup,
  SetThreadPlacement,
} from '../../stores/bindings';
import {
  deleteThreadGroupLocal,
  replaceThreadGroup,
  requestGroupRename,
  upsertThreadGroup,
} from '../../stores/threadGroups.svelte';
import { updateThreadGroupState } from '../../stores/threads.svelte';
import { openDraftThreadForProject } from '../../stores/threadCreation.svelte';
import type { ThreadPane } from '../../stores/thread.svelte';
import { revealProject } from '../../stores/sidebarEntryContinuity.svelte';
import { holdSidebarPeek, type SidebarPeekHold } from '../../stores/sidebarLayout.svelte';
import { setThreadFilterQuery } from '../../stores/threadFilter.svelte';
import { threadRowFrameMark } from '../../stores/threadRowFrames';
import { addErrorToast, addToast } from '../../stores/toast.svelte';
import { threadBackend } from '../../transport/entityIndex';
import type { BackendKey } from '../../transport/backendKey';
import { userFacingError } from '../../utils/userFacingError';
import type { Thread, ThreadGroup, ThreadPlacement } from '../../types/models';

/** The name a group is born with; the row opens inline rename on top of it. */
export const NEW_THREAD_GROUP_NAME = 'New Group';

function reportGroupFailure(what: string, err: unknown): void {
  console.error(`Failed to ${what}:`, err);
  addErrorToast(userFacingError(err), err);
}

export async function newThreadInGroupAction(group: ThreadGroup, pane: ThreadPane | null): Promise<ThreadPane | null> {
  setThreadFilterQuery('');
  try {
    return await openDraftThreadForProject({ projectId: group.projectId, groupId: group.id, targetPane: pane });
  } catch (err) {
    reportGroupFailure('create thread in group', err);
    return null;
  }
}

async function createThreadGroup(projectId: string, name: string): Promise<ThreadGroup | null> {
  try {
    const created = await CreateThreadGroup(projectId, name) as ThreadGroup;
    upsertThreadGroup(created);
    return created;
  } catch (err) {
    reportGroupFailure('create thread group', err);
    return null;
  }
}

/**
 * Keep an open hover peek alive across group creation and the animation
 * frame `ThreadGroupRow` takes to mount and focus its inline rename input.
 * If the user explicitly dismisses or replaces the peek before the RPC
 * resolves, the hold drops immediately and the stale rename is skipped.
 */
async function withPeekHold<T>(
  fn: (hold: SidebarPeekHold) => Promise<T>,
  willFocusRename: (result: T, hold: SidebarPeekHold) => boolean,
): Promise<T> {
  const hold = holdSidebarPeek();
  let holdForRename = false;
  try {
    const result = await fn(hold);
    holdForRename = willFocusRename(result, hold);
    return result;
  } finally {
    if (holdForRename && typeof requestAnimationFrame === 'function') {
      requestAnimationFrame(() => requestAnimationFrame(hold.release));
    } else {
      hold.release();
    }
  }
}

/**
 * Create, and ask the new row to open inline rename over the "New Group"
 * placeholder. The request is made HERE, never by a caller: the row picks
 * it up on mount or, when it mounted first, when the request lands (the
 * door is reactive).
 */
export async function createThreadGroupAction(
  projectId: string,
  name: string = NEW_THREAD_GROUP_NAME,
): Promise<ThreadGroup | null> {
  return withPeekHold(async (hold) => {
    const created = await createThreadGroup(projectId, name);
    if (created && hold.stillOpen()) requestGroupRename(created.id);
    return created;
  }, (created, hold) => created !== null && hold.stillOpen());
}

/**
 * Create and move threads in, then ask for the rename. The order is the
 * point: the move re-sorts the group by its members' activity, a keyed-each
 * reorder moves the row's DOM node, and a moved node blurs the input inside
 * it — and blur commits the rename. An editor opened before the move
 * closed itself on "New Group" every time the RPC was slow enough.
 */
export async function createThreadGroupAndMoveAction(
  projectId: string,
  threadIds: readonly string[],
): Promise<ThreadGroup | null> {
  return withPeekHold(async (hold) => {
    const created = await createThreadGroup(projectId, NEW_THREAD_GROUP_NAME);
    if (!created) return null;
    await moveThreadsToGroupAction(threadIds, created.id);
    if (hold.stillOpen()) requestGroupRename(created.id);
    return created;
  }, (created, hold) => created !== null && hold.stillOpen());
}

/**
 * Create from the project header (its menu item and its folder-plus
 * button). Clears the sidebar search first and expands the project: a new
 * group is empty and named "New Group", so an active query drops it from
 * the project's bucket and a collapsed project never mounts the row, and
 * either way the rename the user is about to type into would never open.
 */
export async function newThreadGroupInProject(projectId: string): Promise<ThreadGroup | null> {
  setThreadFilterQuery('');
  revealProject(projectId);
  return createThreadGroupAction(projectId);
}

/**
 * Rename. A blank or unchanged name is not sent: the backend rejects a
 * blank one, and turning "the user pressed Enter on the same text" into an
 * error toast would be wrong.
 */
export async function renameThreadGroupAction(
  group: ThreadGroup,
  name: string,
): Promise<ThreadGroup | null> {
  const trimmed = name.trim();
  if (!trimmed || trimmed === group.name) return null;
  try {
    const renamed = await RenameThreadGroup(group.id, trimmed) as ThreadGroup;
    replaceThreadGroup(renamed);
    return renamed;
  } catch (err) {
    reportGroupFailure('rename thread group', err);
    return null;
  }
}

/**
 * Delete. Deleting a group never deletes a thread: SQLite nulls each
 * member's `group_id` (ON DELETE SET NULL) and the members return to the
 * project's top level. That half emits no thread rows, so the local
 * membership is cleared here.
 */
export async function deleteThreadGroupAction(groupId: string): Promise<boolean> {
  try {
    await DeleteThreadGroup(groupId);
    deleteThreadGroupLocal(groupId);
    return true;
  } catch (err) {
    reportGroupFailure('delete thread group', err);
    return false;
  }
}

/**
 * Move threads into a group. The response carries every row the call
 * touched, and a moved row comes back unpinned: a thread starts unpinned in
 * its new group.
 */
export async function moveThreadsToGroupAction(
  threadIds: readonly string[],
  groupId: string,
): Promise<boolean> {
  return setThreadGroupMembership(threadIds, groupId, 'move threads into group');
}

/** Ungroup: the same RPC with an empty group id. A row that left a group
 * comes back unpinned. */
export async function removeThreadsFromGroupAction(
  threadIds: readonly string[],
): Promise<boolean> {
  return setThreadGroupMembership(threadIds, '', 'remove threads from group');
}

/**
 * Hand threads back to the thread that spawned them (owned: no sidebar
 * row), or make them plain rows of their project, out of any group they
 * were in (docs/specs/standing-agents.md ruling 36). Grouped is a group
 * move. A row whose placement changes comes back unpinned. The reply's row
 * moves the sidebar: an owned row leaves it and a pane showing it stays.
 */
export async function setThreadPlacementAction(
  threadIds: readonly string[],
  placement: Exclude<ThreadPlacement, 'grouped'>,
): Promise<boolean> {
  if (threadIds.length === 0) return false;
  if (spansBackends(threadIds)) {
    addToast('error', CROSS_MACHINE_GROUP_REFUSAL);
    return false;
  }
  try {
    const mark = threadRowFrameMark();
    const rows = await SetThreadPlacement([...threadIds], placement) as Thread[];
    updateThreadGroupState(rows, mark);
    return true;
  } catch (err) {
    reportGroupFailure(placement === 'owned' ? 'remove thread from the sidebar' : 'show thread in the sidebar', err);
    return false;
  }
}

/** Shown when a batch names threads on two machines. A group belongs to one
 * project and a project to one machine, so there is no group that could
 * hold them and nothing to do but say so. */
export const CROSS_MACHINE_GROUP_REFUSAL =
  'Threads on different computers cannot share a group. Select threads from one computer and try again.';

/**
 * Whether this batch names threads on more than one machine.
 *
 * `SetThreadGroup` takes a LIST, and the `threadList` id family reads the
 * FIRST id to name the backend, so a mixed list would send every id to
 * whichever machine the first one happens to live on and the rest would
 * come back unknown. The sidebar cannot assemble one today: every door into
 * the group actions is gated on the selection sharing a project, and a
 * project lives on exactly one machine. But that gate is a derived value in
 * one component, while this module is the exported seam all four doors go
 * through, so the check belongs here where it holds for callers that do not
 * exist yet.
 *
 * An id the index has never seen disagrees with nobody: it routes where it
 * always did, which is what the family table already does with it.
 */
function spansBackends(threadIds: readonly string[]): boolean {
  let seen: BackendKey | undefined;
  for (const id of threadIds) {
    const owner = threadBackend(id);
    if (owner === undefined) continue;
    if (seen === undefined) seen = owner;
    else if (seen !== owner) return true;
  }
  return false;
}

async function setThreadGroupMembership(
  threadIds: readonly string[],
  groupId: string,
  what: string,
): Promise<boolean> {
  if (threadIds.length === 0) return false;
  if (spansBackends(threadIds)) {
    addToast('error', CROSS_MACHINE_GROUP_REFUSAL);
    return false;
  }
  try {
    const mark = threadRowFrameMark();
    const rows = await SetThreadGroup([...threadIds], groupId) as Thread[];
    updateThreadGroupState(rows, mark);
    return true;
  } catch (err) {
    reportGroupFailure(what, err);
    return false;
  }
}
