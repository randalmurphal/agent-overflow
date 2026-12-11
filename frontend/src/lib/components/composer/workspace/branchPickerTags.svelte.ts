// The branch picker's tag list. Held only while the picker is open: the
// owner calls `ensure` while it is open and `clear` on close, and a reply
// that lands after a clear or a newer read is dropped. The list belongs to
// one workspace: a read for another workspace supersedes everything in
// flight, so a reply for one repository never lands as another's tags.

import { GitListTags, GitRefreshTags } from '../../../stores/bindings';
import { addErrorToast } from '../../../stores/toast.svelte';
import type { GitTag, WorkspaceRef } from '../../../types/git';
import { userFacingError } from '../../../utils/userFacingError';
import { workspaceKeyForRef } from '../../../utils/workspaceKey';

export interface PickerTags {
  readonly tags: readonly GitTag[];
  /** Why the last read failed, until a read succeeds. */
  readonly error: string | null;
  readonly refreshing: boolean;
  /** Reads the list for `ws` unless it is already held or being read. */
  ensure(ws: WorkspaceRef): void;
  /** Reads the list for `ws` again, after a fetch that may have brought tags. */
  reload(ws: WorkspaceRef): void;
  /** Forced fetch from origin, then the fresh list. Failure is a toast. */
  refresh(ws: WorkspaceRef): Promise<void>;
  clear(): void;
}

export function createPickerTags(): PickerTags {
  let tags = $state.raw<GitTag[]>([]);
  let error = $state<string | null>(null);
  let refreshing = $state(false);
  // Bumped by every read and every clear; a reply from an older one is dropped.
  let generation = 0;
  // The workspace the held list and any read in flight belong to.
  let heldKey: string | null = null;

  function clear(): void {
    generation++;
    heldKey = null;
    tags = [];
    error = null;
    refreshing = false;
  }

  // Binds the state to `ws`, dropping whatever another workspace held.
  function bind(ws: WorkspaceRef): void {
    const key = workspaceKeyForRef(ws);
    if (key !== heldKey) clear();
    heldKey = key;
  }

  async function read(ws: WorkspaceRef): Promise<void> {
    if (workspaceKeyForRef(ws) === null) return;
    bind(ws);
    // A refresh in flight for this workspace answers with a fresher list.
    if (refreshing) return;
    const at = ++generation;
    try {
      const res = (await GitListTags(ws)) as GitTag[] | null;
      if (at !== generation) return;
      tags = Array.isArray(res) ? res : [];
      error = null;
    } catch (err) {
      if (at !== generation) return;
      tags = [];
      error = userFacingError(err);
    }
  }

  return {
    get tags() {
      return tags;
    },
    get error() {
      return error;
    },
    get refreshing() {
      return refreshing;
    },
    ensure(ws) {
      const key = workspaceKeyForRef(ws);
      if (key === null || key === heldKey) return;
      void read(ws);
    },
    reload(ws) {
      void read(ws);
    },
    async refresh(ws) {
      if (workspaceKeyForRef(ws) === null) return;
      bind(ws);
      if (refreshing) return;
      refreshing = true;
      const at = ++generation;
      try {
        const res = (await GitRefreshTags(ws)) as GitTag[] | null;
        if (at !== generation) return;
        tags = Array.isArray(res) ? res : [];
        error = null;
      } catch (err) {
        addErrorToast(`Failed to refresh tags: ${userFacingError(err)}`, err);
      } finally {
        if (at === generation) refreshing = false;
      }
    },
    clear,
  };
}
