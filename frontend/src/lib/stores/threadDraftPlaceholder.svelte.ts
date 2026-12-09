// stores/threadDraftPlaceholder.svelte.ts
//
// OWNS the pane's pre-materialization phase: the synthetic
// `DraftThreadPlaceholder`, the edits a user can make to it before any row
// exists (mode, provider/model defaults, workspace), the coalesced
// `CreateThread` that materializes it, the re-keying every id-keyed store
// needs at that moment (worktree intent, terminals, composer draft), and
// the reverse trip back to a placeholder when a materialized draft is
// emptied.
//
// MUST NOT own the mounted thread. It writes `thread` only while the pane
// is in the placeholder phase — seeding the synthetic row, adopting the
// created one — and every real thread switch stays in
// `threadSwitchLoad.svelte.ts`. It owns no timeline rows: the emptiness
// test arrives as a count, and `clearPane` / `snapshotForClose` are the
// pane's own, passed in so "+ New" over a live thread takes exactly the
// leaving-a-thread path a close does.

import type { Project, Thread } from '../types/models';
import type { ContextWindow } from '../types/events';
import { asProviderID } from '../types/providers';
import { CreateThread } from './bindings';
import { requireEntityBackend, withBackendTarget } from '../transport/backends';
import { projectBackend } from '../transport/entityIndex';
import { getThreadById, prependThread, removeDeletedThread } from './threads.svelte';
import { threadReplyRow, threadRowFrameMark } from './threadRowFrames';
import {
  clearWorktreeIntent,
  migrateWorktreeIntent,
  seedDefaultWorktreeIntentForDraft,
} from './worktreeIntent.svelte';
import { getComposerDraftForPane } from './composerDraftRegistry.svelte';
import { adoptDiffSpanOwner } from '../utils/diffSpanCache.svelte';
import { draftPlaceholderId, type DraftPlaceholderMode } from '../utils/draftPlaceholderId';
import {
  cancelDraftDefaultsSeed,
  pendingDraftDefaultsForMaterialize,
} from './newThreadDefaults';
import { errString } from '../utils/errors';
import { sameNormalizedPath } from '../utils/path';
import { seedContextWindow } from './threadContextWindow';
import type { ThreadSwitchLoad } from './threadSwitchLoad.svelte';
import type { DraftPlaceholderDefaults, DraftThreadPlaceholder } from './threadPaneShared';

export interface ThreadDraftPlaceholderOptions {
  paneId: string;
  getThread(): Thread | null;
  setThread(next: Thread | null): void;
  /** Rows in the loaded window — the "is this draft still empty?" test. */
  getItemCount(): number;
  getShowTerminal(): boolean;
  /** `switchGeneration++`: every placeholder edit is a same-thread re-switch. */
  bumpSwitchGeneration(): void;
  setContextWindow(next: ContextWindow | null): void;
  setGeneralError(message: string, err?: unknown): void;
  /** Pane-close snapshot, so "+ New" over a live thread is a warm-restore edge. */
  snapshotForClose(): void;
  /** The pane's own `clear()`. */
  clearPane(): void;
  /** Constructed after this module; read only inside method bodies. */
  switchLoad(): ThreadSwitchLoad;
}

/**
 * CreateThread for a draft with `settings`' provider, model, mode and
 * workspace, on the project's own computer. Materializes a placeholder, and
 * gives text left in a deleted draft thread a new one.
 */
export async function createDraftThread(
  projectId: string,
  fallbackMode: DraftPlaceholderMode,
  settings: Thread | null,
): Promise<Thread> {
  const backend = requireEntityBackend(projectBackend(projectId));
  // An un-seeded placeholder carries the provider fallback
  // startDraftPlaceholder needs to satisfy the Thread type, not a user
  // choice: defaults always arrive with a model, so an empty model is what
  // says "nobody has chosen yet". Sending the fallback would pin the row to
  // Codex when the remembered seed is another provider, so this states
  // neither and lets CreateThread seed the pair it would have seeded.
  const chosen = Boolean(settings?.model);
  return (await withBackendTarget(backend, () => CreateThread({
    projectId,
    groupId: settings?.groupId,
    provider: chosen ? settings?.provider : undefined,
    model: chosen ? settings?.model : undefined,
    mode: settings?.mode ?? fallbackMode,
    reasoningEffort: settings?.reasoningEffort,
    fastMode: settings?.fastMode,
    contextWindow: settings?.contextWindow,
    autoCompactStandardPercent: settings?.autoCompactStandardPercent,
    autoCompactExtendedPercent: settings?.autoCompactExtendedPercent,
    runtimeMode: settings?.runtimeMode,
    worktreePath: settings?.worktreePath,
    workspaceOverride: settings?.workspacePath,
    branch: settings?.branch,
  }))) as Thread;
}

const MAX_INVALIDATED_DRAFT_TERMINAL_IDS = 64;

function createBoundedStringSet(maxSize: number): Set<string> {
  const set = new Set<string>();
  const origAdd = set.add.bind(set);
  set.add = (value: string): Set<string> => {
    if (set.has(value)) return set;
    origAdd(value);
    if (set.size > maxSize) {
      const oldest = set.values().next().value;
      if (oldest !== undefined) set.delete(oldest);
    }
    return set;
  };
  return set;
}

/** The settings a placeholder row carries: what its CreateThread sends. */
type PlaceholderSettings = DraftPlaceholderDefaults & { worktreePath?: string };

/**
 * The synthetic row a pane shows for `placeholder`: its project and mode,
 * the settings its CreateThread will send, and nothing a stored row holds
 * (a link, a pin, read or turn state, a session). The one shape of a
 * placeholder row, for a New thread and for a draft emptied back to one.
 */
function placeholderThread(
  placeholder: DraftThreadPlaceholder,
  settings: PlaceholderSettings | undefined,
  groupId: string | undefined,
): Thread {
  return {
    id: placeholder.id,
    title: 'New Thread',
    groupId,
    provider: asProviderID(settings?.provider) ?? 'codex',
    workspacePath: settings?.workspacePath || placeholder.projectPath,
    worktreePath: settings?.worktreePath,
    projectPath: placeholder.projectPath,
    projectId: placeholder.projectId,
    mode: placeholder.mode,
    model: settings?.model ?? '',
    reasoningEffort: settings?.reasoningEffort as Thread['reasoningEffort'],
    fastMode: settings?.fastMode,
    contextWindow: settings?.contextWindow,
    autoCompactStandardPercent: settings?.autoCompactStandardPercent,
    autoCompactExtendedPercent: settings?.autoCompactExtendedPercent,
    runtimeMode: settings?.runtimeMode as Thread['runtimeMode'],
    branch: settings?.branch,
    createdAt: placeholder.createdAt,
    updatedAt: placeholder.createdAt,
    archived: false,
    // Match the backend projection: a synthetic placeholder has no
    // items, so isDraft is the truth even before the row exists.
    // Any consumer reading pane.thread?.isDraft gets the right
    // answer in both placeholder and materialized phases.
    isDraft: true,
  };
}

export function createThreadDraftPlaceholder(
  options: ThreadDraftPlaceholderOptions,
) {
  const { paneId } = options;
  let draftPlaceholder: DraftThreadPlaceholder | null = $state.raw(null);
  // Set once applyDraftPlaceholderWorkspace updates the branch explicitly
  // (e.g., an in-place branch checkout or worktree pick) so a late
  // GetThreadDefaults or defaults event for the same workspace path cannot
  // revert the placeholder back to an older branch.
  let explicitWorkspaceBranch = false;
  // materializingThread coalesces concurrent ensureMaterializedThread callers
  // for the SAME placeholder id into a single CreateThread call. Keyed by
  // placeholderId so replacing a draft while a prior materialization is still
  // waiting on recovery never hands the prior draft's promise to its successor.
  let materializingThread: { placeholderId: string; token: object; promise: Promise<string | null> } | null = null;
  const invalidatedDraftTerminalIds = createBoundedStringSet(MAX_INVALIDATED_DRAFT_TERMINAL_IDS);

  function setDraftPlaceholderMode(mode: DraftPlaceholderMode): boolean {
    const thread = options.getThread();
    if (!draftPlaceholder || !thread) return false;
    const now = Date.now();
    draftPlaceholder = { ...draftPlaceholder, mode };
    options.setThread({
      ...thread,
      mode,
      updatedAt: now,
    });
    options.bumpSwitchGeneration();
    return true;
  }

  function applyDraftPlaceholderDefaults(
    defaults: DraftPlaceholderDefaults,
  ): boolean {
    const thread = options.getThread();
    if (!draftPlaceholder || !thread) return false;
    const provider = asProviderID(defaults.provider) ?? thread.provider;
    // The branch rides along only while the placeholder still sits on the
    // workspace the defaults describe. Defaults arriving for the project root
    // say nothing about a placeholder the user has since pointed at a
    // worktree, and the workspace pick owns the branch there.
    const sameWorkspace = Boolean(defaults.workspacePath)
      && sameNormalizedPath(defaults.workspacePath!, thread.workspacePath);
    const adoptBranch = !explicitWorkspaceBranch && sameWorkspace;
    const next: Thread = {
      ...thread,
      provider,
      model: defaults.model ?? thread.model,
      reasoningEffort: (defaults.reasoningEffort ??
        thread.reasoningEffort) as Thread['reasoningEffort'],
      fastMode: defaults.fastMode ?? thread.fastMode,
      contextWindow: defaults.contextWindow ?? thread.contextWindow,
      autoCompactStandardPercent: defaults.autoCompactStandardPercent ?? thread.autoCompactStandardPercent,
      autoCompactExtendedPercent: defaults.autoCompactExtendedPercent ?? thread.autoCompactExtendedPercent,
      runtimeMode: (defaults.runtimeMode ??
        thread.runtimeMode) as Thread['runtimeMode'],
      branch: adoptBranch ? (defaults.branch ?? thread.branch) : thread.branch,
      updatedAt: Date.now(),
    };
    options.setThread(next);
    options.setContextWindow(seedContextWindow(next));
    options.bumpSwitchGeneration();
    return true;
  }

  function applyDraftPlaceholderWorkspace(workspace: {
    workspacePath: string;
    worktreePath?: string;
    branch?: string;
  }): boolean {
    const thread = options.getThread();
    if (!draftPlaceholder || !thread) return false;
    const workspacePath = workspace.workspacePath.trim();
    if (!workspacePath) return false;
    if (!sameNormalizedPath(workspacePath, thread.workspacePath)) {
      options.switchLoad().closeDraftPlaceholderTerminals(draftPlaceholder.id);
    }
    if (workspace.branch !== undefined) {
      explicitWorkspaceBranch = true;
    }
    options.setThread({
      ...thread,
      workspacePath,
      worktreePath: workspace.worktreePath ?? '',
      branch: workspace.branch ?? thread.branch,
      updatedAt: Date.now(),
    });
    options.bumpSwitchGeneration();
    return true;
  }

  function dematerializeEmptyDraftThread(): boolean {
    const current = options.getThread();
    if (draftPlaceholder || !current || options.getItemCount() > 0) return false;
    if (current.mode !== 'chat' && current.mode !== 'plan') return false;
    if (!current.projectId || !current.projectPath) return false;
    const now = Date.now();
    const mode = current.mode as DraftPlaceholderMode;
    const placeholder: DraftThreadPlaceholder = {
      id: draftPlaceholderId(paneId, current.projectId, mode),
      projectId: current.projectId,
      projectName: '',
      projectPath: current.projectPath,
      mode,
      createdAt: now,
    };
    migrateWorktreeIntent(current.id, placeholder.id);
    draftPlaceholder = placeholder;
    explicitWorkspaceBranch = false;
    // The settings carry over; what the removed row held goes with it.
    options.setThread(placeholderThread(placeholder, {
      provider: current.provider,
      model: current.model,
      reasoningEffort: current.reasoningEffort,
      fastMode: current.fastMode,
      contextWindow: current.contextWindow,
      autoCompactStandardPercent: current.autoCompactStandardPercent,
      autoCompactExtendedPercent: current.autoCompactExtendedPercent,
      runtimeMode: current.runtimeMode,
      branch: current.branch,
      workspacePath: current.workspacePath,
      worktreePath: current.worktreePath,
    }, current.groupId));
    removeDeletedThread(current.id);
    options.bumpSwitchGeneration();
    return true;
  }

  function startDraftPlaceholder(
    project: Project,
    mode: DraftPlaceholderMode = 'chat',
    defaults?: DraftPlaceholderDefaults,
    groupId?: string,
  ): void {
    // clearPane() drops any intent staged against the prior placeholder id,
    // so "+ New" on top of an existing placeholder doesn't leak entries.
    // "+ New" on a pane showing a thread is a leaving-the-thread edge
    // like close: cache the window first so returning to that thread
    // is a warm restore.
    options.snapshotForClose();
    options.clearPane();
    const now = Date.now();
    const placeholder: DraftThreadPlaceholder = {
      id: draftPlaceholderId(paneId, project.id, mode),
      projectId: project.id,
      projectName: project.name,
      projectPath: project.path,
      mode,
      createdAt: now,
    };
    draftPlaceholder = placeholder;
    explicitWorkspaceBranch = false;
    // Seed defaults mirror what CreateThread would have used. When the
    // caller couldn't fetch them (offline, race, etc.) we still render
    // a usable placeholder — the toolbar pickers fall back to their
    // own resolution paths.
    options.setThread(placeholderThread(placeholder, defaults, groupId));
    options.bumpSwitchGeneration();
  }

  async function materializeDraftPlaceholder(): Promise<Thread | null> {
    const placeholder = draftPlaceholder;
    if (!placeholder) return options.getThread();
    const pending = pendingDraftDefaultsForMaterialize(placeholder.id, placeholder.projectId);
    if (pending) {
      await pending;
      if (draftPlaceholder?.id !== placeholder.id) return null;
    }
    return createDraftThread(placeholder.projectId, placeholder.mode, options.getThread());
  }

  function adoptMaterializedDraftThread(materializedThread: Thread): void {
    if (!draftPlaceholder) return;
    const priorId = draftPlaceholder.id;
    draftPlaceholder = null;
    explicitWorkspaceBranch = false;
    cancelDraftDefaultsSeed(priorId);
    options.setThread(materializedThread);
    options.setContextWindow(seedContextWindow(materializedThread));
    options.bumpSwitchGeneration();
  }

  /**
   * Materialize a draft placeholder into a real thread row, or return the
   * existing thread id when one is already present. Coalesces concurrent
   * callers so composer-input, paste/upload, and send don't each race
   * to `CreateThread`. Resolves to null when the pane
   * has neither a thread nor a placeholder, or when the placeholder was
   * replaced (e.g. another "+ New" click) before the create resolved —
   * the stale-create guard checks the placeholder id at completion.
   *
   * Side effects on success: seeds the default worktree intent for the
   * new thread, prepends it to the sidebar threads registry when the
   * composer holds content, adopts it
   * on the pane, and points the pane's registered composer-draft store
   * at the new thread id (so typed text saved against the placeholder
   * id flushes through to the real thread row).
   */
  async function ensureMaterializedThread(): Promise<string | null> {
    const existingId = draftPlaceholder
      ? null
      : (options.getThread()?.id ?? null);
    if (existingId) return existingId;
    const placeholder = draftPlaceholder;
    if (!placeholder) return null;
    const placeholderId = placeholder.id;
    if (materializingThread?.placeholderId === placeholderId) {
      return materializingThread.promise;
    }
    const token = {};
    const run = (async () => {
      try {
        const mark = threadRowFrameMark();
        let created = await materializeDraftPlaceholder();
        if (!created) return null;
        if (draftPlaceholder?.id !== placeholderId) return null;
        await options.switchLoad().migrateDraftPlaceholderTerminals(
          placeholderId,
          created.id,
        );
        if (draftPlaceholder?.id !== placeholderId) return null;
        // A group deletion may arrive during creation or terminal migration.
        if (created.groupId && !options.getThread()?.groupId) {
          created = { ...created, groupId: undefined };
        }
        // Re-key any intent staged against the placeholder id BEFORE we
        // adopt the real thread. Worktree/branch picks made on the
        // placeholder otherwise become orphaned when lookups switch to
        // the materialized thread id.
        migrateWorktreeIntent(placeholderId, created.id);
        // Same re-keying for the diff-span cache's OWNERSHIP records: a
        // review pane open on the placeholder filed its entries under the
        // synthetic id, and switch/close/delete only ever evict the real
        // one. The cached spans themselves are keyed by their workspace
        // subject, which this transition does not change, so the
        // remounted review companion re-reads them without a refetch.
        adoptDiffSpanOwner(placeholderId, created.id);
        // A thread:updated frame for the new row that arrived during
        // creation (its `listed` echo, a later write) is newer.
        const listed = getThreadById(created.id);
        created = threadReplyRow(created, mark, listed) ?? listed ?? created;
        seedDefaultWorktreeIntentForDraft(created);
        const draftStore = getComposerDraftForPane(paneId);
        // The sidebar lists a never-sent thread once it is real
        // (store.sidebarListedClause). Typed text makes it real with the
        // save that follows, so this screen lists it now rather than a
        // debounce later; a row created already real arrived as `listed`.
        // One materialized for anything else (a staged workspace choice) is
        // listed by the write that makes it real, on every screen at once.
        if (draftStore?.hasDraft) prependThread(created);
        adoptMaterializedDraftThread(created);
        if (draftStore) draftStore.adoptThread(created.id);
        return created.id;
      } catch (err) {
        console.error('Failed to create draft thread:', err);
        options.setGeneralError(`Failed to create thread: ${errString(err)}`, err);
        return null;
      } finally {
        if (materializingThread?.token === token) {
          materializingThread = null;
        }
      }
    })();
    materializingThread = { placeholderId, token, promise: run };
    return run;
  }

  function canAdoptOpenedTerminal(
    threadID: string,
    workspacePath: string | undefined,
  ): boolean {
    if (!threadID) return false;
    if (invalidatedDraftTerminalIds.has(threadID)) return false;
    const thread = options.getThread();
    if (draftPlaceholder?.id === threadID) {
      if (!options.getShowTerminal() || !thread) return false;
      if (
        workspacePath !== undefined &&
        !sameNormalizedPath(workspacePath, thread.workspacePath)
      ) {
        return false;
      }
      return true;
    }
    return thread?.id === threadID;
  }

  return {
    get placeholder(): DraftThreadPlaceholder | null {
      return draftPlaceholder;
    },
    /**
     * Ids of terminals opened against a placeholder whose cwd then changed:
     * a late open must not be adopted. Shared with the switch/load pipeline,
     * which is the other writer.
     */
    invalidatedDraftTerminalIds,
    /**
     * The pane's `clear()` half that belongs to the placeholder: any intent
     * staged against the (about-to-be-discarded) placeholder id must die
     * with it — otherwise repeated "+ New" clicks, thread switches, or pane
     * closes leak entries keyed by ids the rest of the app no longer reads.
     * Cleanup is keyed on the placeholder id because real threads keep their
     * entries until the thread itself is removed by the backend.
     */
    closePlaceholderIntents(): void {
      if (!draftPlaceholder) return;
      options.switchLoad().closeDraftPlaceholderTerminals(draftPlaceholder.id);
      clearWorktreeIntent(draftPlaceholder.id);
    },
    /**
     * Drop the placeholder's terminals without asking its computer to close
     * them: the computer has detached, and no other one owns them.
     */
    dropPlaceholderTerminals(): void {
      if (!draftPlaceholder) return;
      options.switchLoad().dropDraftPlaceholderTerminals(draftPlaceholder.id);
    },
    /** Drop the placeholder without touching intents (the pane's `clear()`). */
    reset(): void {
      const priorId = draftPlaceholder?.id;
      draftPlaceholder = null;
      explicitWorkspaceBranch = false;
      materializingThread = null;
      if (priorId) cancelDraftDefaultsSeed(priorId);
    },
    setDraftPlaceholderMode,
    applyDraftPlaceholderDefaults,
    applyDraftPlaceholderWorkspace,
    dematerializeEmptyDraftThread,
    startDraftPlaceholder,
    materializeDraftPlaceholder,
    adoptMaterializedDraftThread,
    ensureMaterializedThread,
    canAdoptOpenedTerminal,
  };
}
