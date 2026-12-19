// stores/threadDraftPlaceholder.svelte.test.ts
//
// threadDraftPlaceholder.svelte.ts through the pane: staging "+ New" over
// an unsent draft, the placeholder terminals and worktree intent a restage
// or a cwd change must clean up, and materialization into a real thread.

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { createThreadPane } from './thread.svelte';
import { getToasts } from './toast.svelte';
import { openEmptyPane } from './panes.svelte';
import { wsClient } from '../transport/wsClient';
import {
  setAttachBranch,
  setThreadEnvMode,
  worktreeIntentForThread,
} from './worktreeIntent.svelte';
import type { CreateThreadOptions } from './bindings';
import { applyThreadGroupUpdated } from './threadGroups.svelte';
import { type Project, type Thread } from '../types/models';
import { hydrateWorktreeSetupForThread } from './eventsWorktreeSetup';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { buildPane, makeThread } from '../../test/helpers/chat';
import { installThreadPaneTestEnv } from '../../test/helpers/threadPane';
import { noteProject, forgetProject } from '../transport/entityIndex';
import { draftPlaceholderProjectId } from '../utils/draftPlaceholderId';
import { takePinnedBackend } from '../transport/backends';
import { resetStagedBackends, stageBackend } from '../../test/helpers/backends';
import {
  getExistingThreadTerminalState,
  getThreadTerminalState,
} from './terminalStore.svelte';
import { createComposerDraftStore } from './composerDraft.svelte';
import { registerComposerDraft } from './composerDraftRegistry.svelte';
import { getThreads } from './threads.svelte';
import { applyThreadUpdated } from './eventsThreadRows';

describe('threadDraftPlaceholder', () => {
  beforeEach(installThreadPaneTestEnv);

  it('materializes on its project’s computer even when another pane has focus', async () => {
    const pane = createThreadPane();
    const project: Project = { id: 'remote-project', path: '/remote/repo', name: 'Repo', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
    noteProject(project.id, 'remote-mac');
    try {
      pane.startDraftPlaceholder(project, 'chat');
      let target: string | null | undefined;
      setBindingMock('CreateThread', async () => {
        target = takePinnedBackend();
        return makeThread({ id: 'created-remote', projectId: project.id, projectPath: project.path, workspacePath: project.path, isDraft: true });
      });
      expect(await pane.ensureMaterializedThread()).toBe('created-remote');
      expect(target).toBe('remote-mac');
    } finally { pane.clear(); forgetProject(project.id); }
  });

  it('refuses to create a draft whose project no computer is known to own', async () => {
    stageBackend();
    const pane = createThreadPane();
    const create = setBindingMock('CreateThread', async () => makeThread({ id: 'created-home' }));
    try {
      pane.startDraftPlaceholder({ id: 'unowned-project', path: '/repo', name: 'Repo', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false }, 'chat');
      expect(await pane.ensureMaterializedThread()).toBeNull();
      expect(create).not.toHaveBeenCalled();
      expect(pane.generalError).toContain('computer that owns');
    } finally { pane.clear(); resetStagedBackends(); }
  });

  it('keeps the create failure behind its banner', async () => {
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});
    const pane = createThreadPane();
    setBindingMock('CreateThread', async () => {
      throw new Error('disk full');
    });
    try {
      pane.startDraftPlaceholder({ id: 'project-1', path: '/repo', name: 'Repo', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false }, 'chat');
      expect(await pane.ensureMaterializedThread()).toBeNull();
      expect(pane.generalError).toBe('Failed to create thread: disk full');
      const report = pane.paneErrorList.find((e) => e.kind === 'general')?.captured?.report;
      expect(report?.context).toBe('Failed to create thread: disk full');
      expect(report?.chain).toEqual(['disk full']);
    } finally { pane.clear(); consoleError.mockRestore(); }
  });

  it.each(['switch', 'replace'])('drops the placeholder worktree intent on %s', async (action) => {
    // Repeated "+ New" without typing would otherwise leak worktree
    // entries keyed by the prior placeholder id — they're unreachable
    // (no Thread points at them) but stay in the store until reset.
    // Verify startDraftPlaceholder cleans them up before staging the
    // next placeholder.
    const pane = createThreadPane();
    const projectA: Project = {
      id: 'p-1',
      path: '/tmp/p1',
      name: 'p1',
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    };
    const projectB: Project = {
      ...projectA,
      id: 'p-2',
      path: '/tmp/p2',
      name: 'p2',
    };

    pane.startDraftPlaceholder(projectA, 'chat');
    const firstPlaceholder = pane.thread;
    expect(firstPlaceholder).not.toBeNull();
    expect(draftPlaceholderProjectId(firstPlaceholder!.id)).toBe(projectA.id);

    setThreadEnvMode(firstPlaceholder!, 'new-worktree');
    setAttachBranch(firstPlaceholder!, 'feature/x');

    expect(worktreeIntentForThread(firstPlaceholder!).attachBranch).toBe(
      'feature/x',
    );

    if (action === 'switch') await pane.switchThread(makeThread());
    else pane.startDraftPlaceholder(projectB, 'chat');
    expect(pane.thread?.id).not.toBe(firstPlaceholder!.id);

    // The intent stores key by thread.id: query against the prior
    // placeholder thread to confirm the entries are gone.
    expect(worktreeIntentForThread(firstPlaceholder!).mode).toBe('local');
    expect(worktreeIntentForThread(firstPlaceholder!).attachBranch).toBe('');
  });

  it('closes placeholder terminals when "+ New" replaces an unsent draft', () => {
    const pane = createThreadPane();
    const projectA: Project = {
      id: 'p-1',
      path: '/tmp/p1',
      name: 'p1',
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    };
    const projectB: Project = {
      ...projectA,
      id: 'p-2',
      path: '/tmp/p2',
      name: 'p2',
    };

    pane.startDraftPlaceholder(projectA, 'chat');
    const firstPlaceholderId = pane.thread!.id;
    getThreadTerminalState(firstPlaceholderId).addTab({
      terminalID: 'term-1',
      threadID: firstPlaceholderId,
      shell: '/bin/sh',
      cwd: '/tmp/p1',
      rows: 24,
      cols: 80,
      pid: 123,
      startedAt: 1,
      running: true,
      exitCode: 0,
      exitReason: '',
    });
    pane.setShowTerminal(true);
    const close = setBindingMock('CloseThreadTerminals', async () => undefined);

    pane.startDraftPlaceholder(projectB, 'chat');

    expect(close.mock.calls[0]).toEqual([firstPlaceholderId]);
    expect(getExistingThreadTerminalState(firstPlaceholderId)).toBeNull();
    expect(pane.showTerminal).toBe(false);
    expect(pane.thread?.projectId).toBe('p-2');
  });

  it('closes placeholder terminals when the placeholder workspace cwd changes', () => {
    const pane = createThreadPane();
    const project: Project = {
      id: 'p-1',
      path: '/tmp/project',
      name: 'project',
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    };

    pane.startDraftPlaceholder(project, 'chat');
    const placeholderId = pane.thread!.id;
    getThreadTerminalState(placeholderId).addTab({
      terminalID: 'term-1',
      threadID: placeholderId,
      shell: '/bin/sh',
      cwd: '/tmp/project',
      rows: 24,
      cols: 80,
      pid: 123,
      startedAt: 1,
      running: true,
      exitCode: 0,
      exitReason: '',
    });
    pane.setShowTerminal(true);
    const close = setBindingMock('CloseThreadTerminals', async () => undefined);

    pane.applyDraftPlaceholderWorkspace({
      workspacePath: '/tmp/project-worktree',
      worktreePath: '/tmp/project-worktree',
      branch: 'feature/x',
    });

    expect(close.mock.calls[0]).toEqual([placeholderId]);
    expect(getExistingThreadTerminalState(placeholderId)).toBeNull();
    expect(pane.showTerminal).toBe(false);
    expect(pane.thread?.workspacePath).toBe('/tmp/project-worktree');
  });

  it('rejects late terminal opens after a placeholder cwd change starts cleanup', () => {
    const pane = createThreadPane();
    const project: Project = {
      id: 'p-1',
      path: '/tmp/project',
      name: 'project',
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    };

    pane.startDraftPlaceholder(project, 'chat');
    const placeholderId = pane.thread!.id;
    pane.setShowTerminal(true);
    const close = setBindingMock('CloseThreadTerminals', async () => undefined);

    expect(pane.canAdoptOpenedTerminal(placeholderId, '/tmp/project')).toBe(
      true,
    );
    pane.applyDraftPlaceholderWorkspace({
      workspacePath: '/tmp/project-worktree',
      worktreePath: '/tmp/project-worktree',
      branch: 'feature/x',
    });

    expect(close.mock.calls[0]).toEqual([placeholderId]);
    expect(pane.canAdoptOpenedTerminal(placeholderId, '/tmp/project')).toBe(
      false,
    );

    pane.setShowTerminal(true);
    expect(pane.canAdoptOpenedTerminal(placeholderId, '/tmp/project')).toBe(false);
    expect(pane.canAdoptOpenedTerminal(placeholderId, '/tmp/project-worktree')).toBe(true);
  });

  it('migrates placeholder terminals when content materializes the thread', async () => {
    const pane = createThreadPane();
    const project: Project = {
      id: 'p-1',
      path: '/tmp/project',
      name: 'project',
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    };

    pane.startDraftPlaceholder(project, 'chat', {
      provider: 'claude',
      model: 'm',
      workspacePath: '/tmp/project',
      branch: 'main',
    });
    const placeholderId = pane.thread!.id;
    getThreadTerminalState(placeholderId).addTab({
      terminalID: 'term-1',
      threadID: placeholderId,
      shell: '/bin/sh',
      cwd: '/tmp/project',
      rows: 24,
      cols: 80,
      pid: 123,
      startedAt: 1,
      running: true,
      exitCode: 0,
      exitReason: '',
    });
    pane.setShowTerminal(true);
    setBindingMock('CreateThread', async () =>
      makeThread({
        id: 'thread-real',
        projectId: 'p-1',
        projectPath: '/tmp/project',
        workspacePath: '/tmp/project',
        branch: 'main',
        isDraft: true,
      }),
    );
    const move = setBindingMock('MoveThreadTerminals', async () => [
      {
        terminalID: 'term-1',
        threadID: 'thread-real',
        shell: '/bin/sh',
        cwd: '/tmp/project',
        rows: 24,
        cols: 80,
        pid: 123,
        startedAt: 1,
        running: true,
        exitCode: 0,
        exitReason: '',
      },
    ]);

    const threadId = await pane.ensureMaterializedThread();

    expect(threadId).toBe('thread-real');
    expect(move.mock.calls[0]).toEqual([placeholderId, 'thread-real']);
    expect(getExistingThreadTerminalState(placeholderId)).toBeNull();
    const migrated = getExistingThreadTerminalState('thread-real');
    expect(migrated?.tabs).toHaveLength(1);
    expect(migrated?.tabs[0]?.summary.threadID).toBe('thread-real');
    expect(pane.threadId).toBe('thread-real');
    expect(pane.showTerminal).toBe(true);
  });

  it('keeps selected workspace fields when applying placeholder model defaults', () => {
    const pane = createThreadPane();
    const project: Project = {
      id: 'p-1',
      path: '/tmp/project',
      name: 'project',
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    };

    pane.startDraftPlaceholder(project, 'chat');
    pane.applyDraftPlaceholderWorkspace({
      workspacePath: '/tmp/project-worktree',
      worktreePath: '/tmp/project-worktree',
      branch: 'feature/x',
    });
    pane.applyDraftPlaceholderDefaults({
      provider: 'codex',
      model: 'gpt-5.4',
      reasoningEffort: 'high',
      fastMode: true,
      contextWindow: 200000,
      runtimeMode: 'full-access',
      workspacePath: '/tmp/other',
      branch: 'main',
    });

    expect(pane.thread?.provider).toBe('codex');
    expect(pane.thread?.model).toBe('gpt-5.4');
    expect(pane.thread?.workspacePath).toBe('/tmp/project-worktree');
    expect(pane.thread?.worktreePath).toBe('/tmp/project-worktree');
    expect(pane.thread?.branch).toBe('feature/x');
  });

  it('applies the defaults branch when the placeholder still sits on that workspace', () => {
    // The placeholder is painted before GetThreadDefaults answers, so the
    // branch arrives late and must still land on an untouched placeholder.
    const pane = createThreadPane();
    const project: Project = {
      id: 'p-1',
      path: '/tmp/project',
      name: 'project',
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    };

    pane.startDraftPlaceholder(project, 'chat');
    expect(pane.thread?.branch).toBeUndefined();

    pane.applyDraftPlaceholderDefaults({
      provider: 'codex',
      model: 'gpt-5.4',
      workspacePath: '/tmp/project',
      branch: 'main',
    });

    expect(pane.thread?.workspacePath).toBe('/tmp/project');
    expect(pane.thread?.branch).toBe('main');
  });

  it('sends the placeholder model and provider only once something chose them', async () => {
    const project: Project = {
      id: 'p-1',
      path: '/tmp/project',
      name: 'project',
      sortPosition: 0,
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    };
    const seen: CreateThreadOptions[] = [];
    setBindingMock('CreateThread', async (opts: CreateThreadOptions) => {
      seen.push(opts);
      return makeThread({
        id: `created-${seen.length}`,
        projectId: project.id,
        projectPath: project.path,
        workspacePath: project.path,
        provider: 'claude',
        model: 'backend-seed',
        isDraft: true,
      });
    });

    // Defaults have not landed: the placeholder's provider is the fallback
    // startDraftPlaceholder needs to satisfy the Thread type, and the empty
    // model says nobody chose. CreateThread seeds the remembered pair.
    const pending = openEmptyPane();
    pending.startDraftPlaceholder(project, 'chat');
    expect(pending.thread?.provider).toBe('codex');
    expect(pending.thread?.model).toBe('');
    expect(await pending.ensureMaterializedThread()).toBe('created-1');
    expect(seen[0].provider).toBeUndefined();
    expect(seen[0].model).toBeUndefined();
    expect(pending.thread?.provider).toBe('claude');
    expect(pending.thread?.model).toBe('backend-seed');

    // Defaults landed: the pair is a statement and travels with the create.
    const seeded = openEmptyPane();
    seeded.startDraftPlaceholder(project, 'chat');
    seeded.applyDraftPlaceholderDefaults({ provider: 'codex', model: 'gpt-5.4' });
    expect(await seeded.ensureMaterializedThread()).toBe('created-2');
    expect(seen[1].provider).toBe('codex');
    expect(seen[1].model).toBe('gpt-5.4');
  });

  it('migrates worktree intent when an empty materialized draft returns to a placeholder', async () => {
    const pane = await buildPane(
      makeThread({
        id: 'materialized-draft',
        projectId: 'p-1',
        projectPath: '/tmp/project',
        workspacePath: '/tmp/project',
        mode: 'chat',
        isDraft: true,
      }),
    );

    setThreadEnvMode(pane.thread!, 'new-worktree');
    setAttachBranch(pane.thread!, 'feature/x');
    expect(worktreeIntentForThread(pane.thread!).attachBranch).toBe(
      'feature/x',
    );

    const oldThread = pane.thread!;
    expect(pane.dematerializeEmptyDraftThread()).toBe(true);
    expect(pane.thread?.id).not.toBe(oldThread.id);
    expect(draftPlaceholderProjectId(pane.thread!.id)).toBe('p-1');
    expect(worktreeIntentForThread(oldThread).mode).toBe('local');
    expect(worktreeIntentForThread(pane.thread!).attachBranch).toBe(
      'feature/x',
    );
  });

  it('builds the placeholder an emptied draft returns to from its settings alone, with nothing its row held', async () => {
    const settings = {
      provider: 'claude', model: 'opus', mode: 'plan', reasoningEffort: 'high', fastMode: true, contextWindow: 1_000_000,
      autoCompactStandardPercent: 70, autoCompactExtendedPercent: 80, runtimeMode: 'read-only', branch: 'main',
      workspacePath: '/tmp/project', groupId: 'g-1',
    } as const;
    const pane = await buildPane(makeThread({
      id: 'materialized-draft', projectId: 'p-1', projectPath: '/tmp/project', isDraft: true, ...settings,
      title: 'A title', sessionRef: 'session-1', ownershipEpoch: 3, lastReadAt: 5, pinnedAt: 9, pinGroup: 1,
      latestTurnCompletedAt: 7, hasFailedTurn: true, hasIncompleteTurn: true, hasActionableProposedPlan: true,
      worktreeSetupState: 'failed', importSource: 'claude', forkedFromThreadId: 'parent',
      attention: { kind: 'review', reason: 'Look', at: 4 },
      ticketLink: { kind: 'jira', site: 'https://example.atlassian.net', issueId: '10101', key: 'WEB-1', title: 'First story', state: 'current' },
    } as Partial<Thread>));
    expect(pane.dematerializeEmptyDraftThread()).toBe(true);
    const { id, createdAt, updatedAt, ...row } = pane.thread!;
    expect(draftPlaceholderProjectId(id)).toBe('p-1');
    expect(updatedAt).toBe(createdAt);
    expect(Object.fromEntries(Object.entries(row).filter(([, value]) => value !== undefined))).toEqual({
      ...settings, title: 'New Thread', projectId: 'p-1', projectPath: '/tmp/project', archived: false, isDraft: true,
    });
  });
});

// The sidebar lists a never-sent thread once it is real (draft content, a
// worktree, an item). The creating screen lists typed text at once, a row
// the backend already listed stays listed, and anything else waits for the
// write that makes it real.
describe('sidebar row of a materialized draft', () => {
  beforeEach(installThreadPaneTestEnv);
  const project: Project = { id: 'p-list', path: '/tmp/list-project', name: 'Listed', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
  const created = makeThread({ id: 'materialized-list', projectId: project.id, projectPath: project.path, workspacePath: project.path, isDraft: true });

  async function materialize(content: string, onCreate?: () => void): Promise<string[]> {
    const pane = openEmptyPane();
    const draft = createComposerDraftStore({ persistence: 'none' });
    const dispose = registerComposerDraft(pane.paneId, draft);
    try {
      pane.startDraftPlaceholder(project, 'chat');
      draft.setContent(content);
      setBindingMock('CreateThread', async () => { onCreate?.(); return created; });
      expect(await pane.ensureMaterializedThread()).toBe(created.id);
      expect(pane.thread?.id).toBe(created.id);
      return getThreads().map((t) => t.id);
    } finally { dispose(); pane.clear(); }
  }

  it('lists the thread when the composer holds text', async () => {
    expect(await materialize('typed')).toEqual([created.id]);
  });

  it('leaves an empty thread off the list until a write makes it real', async () => {
    expect(await materialize('')).toEqual([]);
  });

  it('keeps a row the backend listed during creation', async () => {
    expect(await materialize('', () => applyThreadUpdated({ action: 'listed', thread: created }))).toEqual([created.id]);
  });
});

// Returning an empty materialized draft to a placeholder leaves its row
// behind: nothing scheduled for that row may reach the backend under the
// placeholder's id.
describe('dematerializing an empty draft', () => {
  beforeEach(installThreadPaneTestEnv);
  const emptyDraft = (overrides: Partial<Thread> = {}): Thread => makeThread({
    id: 'materialized-draft', projectId: 'p-1', projectPath: '/tmp/project',
    workspacePath: '/tmp/project', mode: 'chat', isDraft: true, ...overrides,
  });

  it('drops a history refresh queued for the row it left', async () => {
    const pane = await buildPane(emptyDraft());
    const read: string[] = [];
    let release!: () => void;
    const held = new Promise<void>((resolve) => { release = resolve; });
    setBindingMock('ListThreadSliceAround', async (threadId: string) => {
      read.push(threadId);
      if (read.length === 1) await held;
      return { items: [], oldestTurnIndex: -1, hasMore: false };
    });

    const running = pane.refreshFromBackend();
    await vi.waitFor(() => expect(read).toHaveLength(1));
    const queued = pane.refreshFromBackend();
    expect(pane.dematerializeEmptyDraftThread()).toBe(true);
    release();
    await Promise.all([running, queued]);

    expect(read).toEqual(['materialized-draft']);
  });

  it('does not carry the row\'s worktree setup into the placeholder', async () => {
    const pane = await buildPane(emptyDraft({ worktreeSetupState: 'failed' }));
    const setup = setBindingMock('GetThreadWorktreeSetup', async () => ({ threadId: 'materialized-draft', state: 'failed' }));

    expect(pane.dematerializeEmptyDraftThread()).toBe(true);
    // What ChatView hydrates for the pane's row.
    hydrateWorktreeSetupForThread(pane.thread);

    expect(setup).not.toHaveBeenCalled();
    expect(pane.thread?.worktreeSetupState).toBeUndefined();
  });
});

// The watched-thread set is what admits a thread's entity-filtered frames
// (`provider:item_event` above all) on this connection. A placeholder pane
// contributes nothing to it, so the recompute has to happen the moment the
// pane adopts the real row: without it the backend keeps withholding every
// item of the first turn until some unrelated pane change restates the set.
describe('threadDraftPlaceholder watch set', () => {
  beforeEach(() => {
    installThreadPaneTestEnv();
  });

  it('re-sends the watched set with the real thread id once the placeholder materializes', async () => {
    const pushed: string[][] = [];
    vi.spyOn(wsClient, 'setWatchedThreads').mockImplementation((ids) => {
      pushed.push([...ids]);
    });
    try {
      const pane = openEmptyPane();
      const project: Project = {
        id: 'p-1',
        path: '/tmp/project',
        name: 'project',
        sortPosition: 0,
        createdAt: 0,
        updatedAt: 0,
        archived: false,
      };
      pane.startDraftPlaceholder(project, 'chat', {
        provider: 'claude',
        model: 'm',
        workspacePath: '/tmp/project',
        branch: 'main',
      });
      setBindingMock('CreateThread', async () =>
        makeThread({
          id: 'thread-real',
          projectId: 'p-1',
          projectPath: '/tmp/project',
          workspacePath: '/tmp/project',
          branch: 'main',
          isDraft: true,
        }),
      );

      expect(await pane.ensureMaterializedThread()).toBe('thread-real');

      expect(pushed.at(-1)).toContain('thread-real');
      // And the synthetic placeholder id was never something to watch.
      expect(pushed.flat().some((id) => id.startsWith('draft:'))).toBe(false);
    } finally {
      vi.restoreAllMocks();
    }
  });
});

describe('grouped draft lifecycle', () => {
  beforeEach(installThreadPaneTestEnv);
  const project: Project = { id: 'p-group', path: '/tmp/group-project', name: 'Grouped', sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };

  it('closes an opening drawer when switching to a thread before its first tab arrives', async () => {
    const pane = openEmptyPane();
    pane.startDraftPlaceholder(project);
    const id = pane.thread!.id;
    pane.setShowTerminal(true);
    const close = setBindingMock('CloseThreadTerminals', async () => {});
    await pane.switchThread(makeThread());
    expect(close.mock.calls).toEqual([[id]]);
    expect(pane.showTerminal).toBe(false);
  });

  it('closes the old terminal key when a move fails during adoption', async () => {
    const pane = openEmptyPane();
    pane.startDraftPlaceholder(project);
    const id = pane.thread!.id;
    pane.setShowTerminal(true);
    const close = setBindingMock('CloseThreadTerminals', async () => {});
    setBindingMock('CreateThread', async () => makeThread({ id: 'new' }));
    setBindingMock('MoveThreadTerminals', async () => { throw new Error('move failed'); });
    expect(await pane.ensureMaterializedThread()).toBe('new');
    expect(close.mock.calls).toEqual([[id]]);
    expect(pane.showTerminal).toBe(false);
    expect(getToasts().some(t => t.message.includes('move failed'))).toBe(true);
  });

  it('keeps a late creation error off the replacement draft', async () => {
    const pane = openEmptyPane();
    pane.startDraftPlaceholder(project);
    setBindingMock('CreateThread', async () => { throw new Error('Old draft'); });
    const creating = pane.ensureMaterializedThread();
    pane.startDraftPlaceholder(project);
    expect(await creating).toBeNull();
    expect(pane.generalError).toBeNull();
  });

  it('keeps the replacement drawer open when a terminal move fails late', async () => {
    const pane = openEmptyPane();
    pane.startDraftPlaceholder(project);
    pane.setShowTerminal(true);
    const oldId = pane.thread!.id;
    setBindingMock('CloseThreadTerminals', async () => {});
    setBindingMock('CreateThread', async () => makeThread({ id: 'late', isDraft: true }));
    const remove = setBindingMock('DeleteEmptyDraftThread', async () => true);
    let reject!: (error: Error) => void;
    const move = setBindingMock('MoveThreadTerminals', () => new Promise<never>((_, fail) => { reject = fail; }));
    const creating = pane.ensureMaterializedThread();
    await vi.waitFor(() => expect(move).toHaveBeenCalledOnce());
    expect(pane.canAdoptOpenedTerminal(oldId, project.path)).toBe(false);
    pane.startDraftPlaceholder(project);
    pane.setShowTerminal(true);
    reject(new Error('Old terminal'));
    expect(await creating).toBeNull();
    expect(pane.showTerminal).toBe(true);
    expect(getToasts().some(t => t.message.includes('Old terminal'))).toBe(false);
    expect(remove.mock.calls).toEqual([['late']]);
    pane.clear();
  });

  it('keeps membership through materialization, clearing, and retyping', async () => {
    const pane = openEmptyPane();
    const create = setBindingMock('CreateThread', async (opts: CreateThreadOptions) => makeThread({
      id: 'grouped-draft', projectId: project.id, projectPath: project.path,
      workspacePath: project.path, groupId: opts.groupId, isDraft: true,
    }));
    pane.startDraftPlaceholder(project, 'chat', undefined, 'group-1');
    expect(pane.thread?.groupId).toBe('group-1');
    await Promise.all([pane.ensureMaterializedThread(), pane.ensureMaterializedThread()]);
    expect(create).toHaveBeenCalledTimes(1);
    expect(create.mock.calls[0][0]).toMatchObject({ projectId: project.id, groupId: 'group-1' });
    expect(pane.thread?.groupId).toBe('group-1');
    expect(pane.dematerializeEmptyDraftThread()).toBe(true);
    expect(pane.thread?.groupId).toBe('group-1');
    await pane.ensureMaterializedThread();
    expect(create.mock.calls[1][0]).toMatchObject({ groupId: 'group-1' });
    pane.clear();
  });

  it('ungroups open placeholders when the group is deleted', async () => {
    const pane = openEmptyPane();
    pane.startDraftPlaceholder(project, 'chat', undefined, 'group-1');
    applyThreadGroupUpdated({ action: 'delete', group: { id: 'group-1', projectId: project.id, name: 'Gone', createdAt: 0, updatedAt: 0 } });
    expect(pane.thread?.groupId).toBeUndefined();
    const create = setBindingMock('CreateThread', async (opts: CreateThreadOptions) => makeThread({ id: 'ungrouped', projectId: project.id, groupId: opts.groupId }));
    await pane.ensureMaterializedThread();
    expect(create.mock.calls[0][0]).toMatchObject({ groupId: undefined });
    pane.clear();
  });

  it('does not restore deleted membership from an in-flight creation response', async () => {
    const pane = openEmptyPane();
    pane.startDraftPlaceholder(project, 'chat', undefined, 'group-1');
    let finish!: (thread: ReturnType<typeof makeThread>) => void;
    setBindingMock('CreateThread', () => new Promise((resolve) => { finish = resolve; }));
    const creating = pane.ensureMaterializedThread();
    applyThreadGroupUpdated({ action: 'delete', group: { id: 'group-1', projectId: project.id, name: 'Gone', createdAt: 0, updatedAt: 0 } });
    finish(makeThread({ id: 'created-before-delete', projectId: project.id, groupId: 'group-1' }));
    expect(await creating).toBe('created-before-delete');
    expect(pane.thread?.groupId).toBeUndefined();
    pane.clear();
  });

  it.each(['delete', 'switch'])('respects a group %s during terminal migration', async (action) => {
    setBindingMock('CloseThreadTerminals', async () => {});
    const pane = openEmptyPane();
    pane.startDraftPlaceholder(project, 'chat', undefined, 'group-1');
    const placeholderId = pane.thread!.id;
    getThreadTerminalState(placeholderId).addTab({
      terminalID: 'term-group', threadID: placeholderId, shell: '/bin/sh', cwd: project.path,
      rows: 24, cols: 80, pid: 123, startedAt: 1, running: true, exitCode: 0, exitReason: '',
    });
    const remove = setBindingMock('DeleteEmptyDraftThread', async () => false);
    setBindingMock('CreateThread', async () => makeThread({ id: 'group-terminal-draft', isDraft: true, projectId: project.id, groupId: 'group-1' }));
    let release!: () => void;
    let started!: () => void;
    const migrating = new Promise<void>((resolve) => { started = resolve; });
    setBindingMock('MoveThreadTerminals', () => {
      started();
      return new Promise<[]>((resolve) => { release = () => resolve([]); });
    });
    const creating = pane.ensureMaterializedThread();
    await migrating;
    if (action === 'delete') {
      applyThreadGroupUpdated({ action: 'delete', group: { id: 'group-1', projectId: project.id, name: 'Gone', createdAt: 0, updatedAt: 0 } });
    } else {
      pane.startDraftPlaceholder(project, 'chat', undefined, 'group-2');
    }
    release();
    expect(await creating).toBe(action === 'delete' ? 'group-terminal-draft' : null);
    expect(remove.mock.calls).toEqual(action === 'switch' ? [['group-terminal-draft']] : []);
    expect(pane.thread?.groupId).toBe(action === 'delete' ? undefined : 'group-2');
    pane.clear();
  });

  it('keeps the grouped composer on creation failure and retries with its group', async () => {
    const pane = openEmptyPane();
    pane.startDraftPlaceholder(project, 'chat', undefined, 'group-1');
    setBindingMock('CreateThread', async () => { throw new Error('Group unavailable'); });
    expect(await pane.ensureMaterializedThread()).toBeNull();
    expect(pane.thread?.groupId).toBe('group-1');
    expect(pane.generalError).toContain('Group unavailable');
    const create = setBindingMock('CreateThread', async (opts: CreateThreadOptions) => makeThread({ id: 'retry', projectId: project.id, groupId: opts.groupId }));
    expect(await pane.ensureMaterializedThread()).toBe('retry');
    expect(create.mock.calls[0][0]).toMatchObject({ groupId: 'group-1' });
    pane.clear();
  });

  it('does not adopt a stale creation after switching groups in the same millisecond', async () => {
    const now = vi.spyOn(Date, 'now').mockReturnValue(1000);
    const pane = openEmptyPane();
    try {
      pane.startDraftPlaceholder(project, 'chat', undefined, 'group-1');
      const firstId = pane.thread?.id;
      let finish!: (thread: ReturnType<typeof makeThread>) => void;
      setBindingMock('CreateThread', () => new Promise((resolve) => { finish = resolve; }));
      const remove = setBindingMock('DeleteEmptyDraftThread', async () => true);
      const creating = pane.ensureMaterializedThread();
      pane.startDraftPlaceholder(project, 'chat', undefined, 'group-2');
      expect(pane.thread?.id).not.toBe(firstId);
      finish(makeThread({ id: 'old', isDraft: true, projectId: project.id, groupId: 'group-1' }));
      expect(await creating).toBeNull();
      expect(remove.mock.calls).toEqual([['old']]);
      expect(pane.thread?.groupId).toBe('group-2');
    } finally {
      now.mockRestore();
      pane.clear();
    }
  });
});
