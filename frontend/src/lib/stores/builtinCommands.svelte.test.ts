// Focused tests for makeCommandContext — keeps palette / keybindings gates
// honest about the live pane / terminal-focus state.

import { isSidebarRail, setSidebarRail } from '../../test/helpers/sidebarLayout';
import {
  getSidebarPeek,
  isSidebarNarrow,
  keepSidebarPeek,
  openSidebarPeek,
  registerSidebarRailNavigator,
  sidebarPresentation,
} from './sidebarLayout.svelte';
import { setAppShellWidth } from './layoutMetrics.svelte';
import { appStorageGet } from './appStorage';
import { makeThread as makeBaseThread } from '../../test/helpers/chat';
import { refreshWatchedThreads } from './watchedThreads';
import { describe, expect, it, afterEach, beforeEach, vi } from 'vitest';
import { tick } from 'svelte';
import { render } from '@testing-library/svelte';
import PaneFindBar from '../components/panes/PaneFindBar.svelte';
import { createThreadPane } from './thread.svelte';
import { resetSidebarCursorStore, setSidebarCursorForTest } from './sidebarCursor.svelte';
import { getCompactScreen, noteCompactPaneShown, setCompactLayoutForTest, showCompactList, showCompactThread } from './layoutMode.svelte';
import { companionForSource, isCompanionOpen, openCompanion } from './companionPanes.svelte';
import { stepBack } from './stepBack';
import {
  getActiveTurn,
  projectSendStarted,
} from './threadStatuses.svelte';
import { makeCommandContext, overlayBesidePalette, registerBuiltinCommands } from './builtinCommands.svelte';
import { grantBackendScopes, pairViewOnly, resetToLocalPage, revokeBackendScopes } from '../../test/helpers/scopes';
import { resetStagedBackends, stageBackend } from '../../test/helpers/backends';
import { __resetEntityIndexForTest, noteThread } from '../transport/entityIndex';
import {
  clearCommandRegistry,
  getCommand,
  isCommandEnabled,
  listCommands,
  runCommand,
  type CommandContext,
} from './commandRegistry.svelte';
import { registerAirspaceSurface, resetAirspaceForTest } from '../utils/paneAirspace.svelte';
import { closePalette, openPalette } from './palette.svelte';
import { focusPane, getFocusedPaneId, registerPaneForTest } from './panes.svelte';
import { PANE_NAV_COMMAND_IDS, TERMINAL_ESCAPE_COMMAND_IDS } from './paneNavCommands';
import { getPaneLayoutItems, getPromotedPaneId, promotePane, setMainPaneLayoutForTest, setPaneLayoutItemsForTest } from './paneLayout.svelte';
import { applyBrowserCompanionState } from './browserCompanion.svelte';
import { closeMessageSearch, isMessageSearchOpen } from './messageSearch.svelte';
import { getToasts } from './toast.svelte';
import { dismissToasts } from '../../test/helpers/toasts';
import {
  PANE_FIND_DETAIL_REGION,
  PANE_FIND_LIST_REGION,
  activatePaneFindRegion,
  declarePaneFindRegions,
  declarePaneFindSurface,
  getPaneFind,
  openPaneFind,
  paneFindDetailKey,
  paneFindListKey,
  paneFindRegionKey,
  registerPaneFindProvider,
  setPaneFindBarFocused,
  type PaneFindProvider,
} from './paneFind.svelte';
import { dispatchKey, eventMatchesKeybindingCommand, resetKeybindingsStore, setKeybindingsForTest } from './keybindings.svelte';
import { KEYBINDING_DEFAULTS } from '../generated/keybindingDefaults';
import { createSurfaceDismissalEvent, isSurfaceDismissalEvent } from '../utils/surfaceDismissal';
import { closeThreadPicker, isThreadPickerOpen } from './threadPicker.svelte';
import { closeAccountSwitcher, isAccountSwitcherOpen } from './accountSwitcher.svelte';
import { setPageGrantsFromBootstrap } from '../transport/scopes';
import {
  notifyTerminalFocus,
  getThreadTerminalState,
  terminalStateKeyForPane,
} from './terminalStore.svelte';
import { setBindingMock, setReviewDiffMock } from '../../test/mocks/bindings-app';
import { attachBrowserPaneForTest } from '../../test/helpers/browserPane';
import { DisconnectedError, TransportError } from '../transport/wsClient';
import { withEmptyDraftCleanup } from './emptyDraftCleanup';
import {
  getPendingThreadActionConfirmation,
} from './threadActionConfirmations.svelte';
import { getSettings, loadSettings } from './settings.svelte';
import {
  getWorkflowsOverlayTop,
  pushWorkflowRunDetail,
} from './workflowsOverlay.svelte';
import { isToolOpen, openTool, registerPaneDetailProbe } from './toolPanes.svelte';
import { registerPullsBackHandler } from './pullsCommands.svelte';
import {
  getSettingsSection,
  isSettingsOpen,
  openSettingsOverlay,
} from './settingsOverlay.svelte';
import { openTerminalThread } from './threadCreation.svelte';
import {
  registerPaneTitleRename,
} from './paneTitleRename';
import type { Project, Thread } from '../types/models';
import type { TerminalSessionSummary } from '../types/terminal';
import { applyTerminalExit } from './eventsTerminal';
import { carryCaretIntoPane, isEditingFocusedIn } from '../components/panes/paneComposerFocus';
import { navigateToAdjacentPane } from '../components/panes/paneNavigation';
import { runTerminalToggle } from '../components/terminal/terminalToggle';
import { flushMicrotasks } from '../../test/helpers/threadPane';

// builtinCommands imports openTerminalThread directly (like runTerminalToggle);
// stub it so terminal.newPane's wiring can be asserted without standing up the
// real StartTerminal binding + pane registry. builtinCommands is the only
// consumer of threadCreation in this test's module graph, so a minimal factory
// is safe.
vi.mock('./threadCreation.svelte', () => ({ openTerminalThread: vi.fn() }));

function readyPane(overrides: Partial<Thread> = {}): ReturnType<typeof createThreadPane> {
  setBindingMock('SwitchThread', async (threadId: unknown) => ({
    id: typeof threadId === 'string' ? threadId : 'thread-1',
  }));
  setBindingMock('ListPendingInteractiveRequests', async () => ({
    approvals: [],
    userInputs: [],
  }));
  setBindingMock('GetThreadLiveState', async (threadId: string) => ({
    threadId,
    activeTurn: null,
    queueItems: [],
    interactive: { approvals: [], userInputs: [] },
    todo: null,
  }));
  setBindingMock('ListRecentTurns', async () => []);
  setBindingMock('ListThreadSliceAround', async () => ({
    items: [],
    oldestTurnIndex: -1,
    hasMore: false,
  }));
  const pane = createThreadPane();
  const thread: Thread = {
    id: 'thread-1',
    title: 'Test thread',
    provider: 'claude',
    workspacePath: '/tmp',
    projectPath: '/tmp',
    mode: 'chat',
    model: 'claude-sonnet-4-6',
    createdAt: 0,
    updatedAt: 0,
    archived: false,
    ...overrides,
  };
  void pane.switchThread(thread);
  return pane;
}

function mountComposerForPane(paneId: string): {
  textarea: HTMLTextAreaElement;
  cleanup: () => void;
} {
  // PaneHost's section.
  const root = document.createElement('section');
  root.setAttribute('data-pane-id', paneId);
  const textarea = document.createElement('textarea');
  textarea.setAttribute('aria-label', 'Message Input');
  root.appendChild(textarea);
  document.body.appendChild(root);

  return {
    textarea,
    cleanup: () => document.body.removeChild(root),
  };
}

function installPromptMock(): {
  promptMock: ReturnType<typeof vi.fn>;
  restore: () => void;
} {
  const previousPrompt = window.prompt;
  const promptMock = vi.fn();
  window.prompt = promptMock;
  return {
    promptMock,
    restore: () => {
      window.prompt = previousPrompt;
    },
  };
}

describe('makeCommandContext', () => {

  // --- Bug D5 regression ---
  it('terminalFocus is false when no terminal is focused', () => {
    const pane = readyPane();
    const ctx = makeCommandContext(pane, {});
    expect(ctx.terminalFocus).toBe(false);
  });

  it('terminalFocus flips to true when the registry reports focus', () => {
    const pane = readyPane();
    notifyTerminalFocus(pane.paneId, true);
    const ctx = makeCommandContext(pane, {});
    expect(ctx.terminalFocus).toBe(true);
  });

  it('terminalFocus flips back to false after a matching unfocus', () => {
    const pane = readyPane();
    notifyTerminalFocus(pane.paneId, true);
    notifyTerminalFocus(pane.paneId, false);
    const ctx = makeCommandContext(pane, {});
    expect(ctx.terminalFocus).toBe(false);
  });

  it('explicit override in `extra` wins over the live registry', () => {
    const pane = readyPane();
    notifyTerminalFocus(pane.paneId, true);
    const ctx = makeCommandContext(pane, { terminalFocus: false });
    expect(ctx.terminalFocus).toBe(false);
  });

  // Pane-scoped registry: a terminal focused in another pane must not leak into
  // this pane's context, and a null pane never reports terminal focus. Both
  // would be true under the old module-global counter — the exact cross-pane
  // suppression this refactor removes.
  it('terminalFocus stays false when only another pane has terminal focus', () => {
    const pane = readyPane();
    notifyTerminalFocus('some-other-pane', true);
    const ctx = makeCommandContext(pane, {});
    expect(ctx.terminalFocus).toBe(false);
  });

  it('terminalFocus is false for a null pane even while another terminal is focused', () => {
    notifyTerminalFocus('some-other-pane', true);
    const ctx = makeCommandContext(null, {});
    expect(ctx.terminalFocus).toBe(false);
  });

  it('turnActive follows the live pane turn state', () => {
    const pane = readyPane();
    expect(makeCommandContext(pane, {}).turnActive).toBe(false);

    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
    expect(makeCommandContext(pane, {}).turnActive).toBe(true);
  });

  // The fork palette/keybinding gate (thread.fork's `when: 'canForkActiveThread'`)
  // ANDs a live session reference with the provider's fork capability. claude-tui
  // drives the real TUI from outside and can't fork from AO, so the flag stays
  // false even with a session — the same providerSupports('fork') gate the
  // sidebar context menu uses.
  it('canForkActiveThread requires a session AND a fork-capable provider', () => {
    expect(makeCommandContext(readyPane(), {}).canForkActiveThread).toBe(false);
    expect(
      makeCommandContext(readyPane({ sessionRef: 'sess-1' }), {}).canForkActiveThread,
    ).toBe(true);
    expect(
      makeCommandContext(readyPane({ provider: 'claude-tui', sessionRef: 'sess-1' }), {})
        .canForkActiveThread,
    ).toBe(false);
  });
});

describe('review.toggle command', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('toggles the review companion on the command context pane', async () => {
    const pane = readyPane({ projectId: 'project-1' });
    // Opening review reads the workspace diff: no changes.
    setReviewDiffMock('OpenWorkspaceDiff', () => '');
    setPaneLayoutItemsForTest([{ id: pane.paneId, paneId: pane.paneId, kind: 'thread', widthPx: 1 }]);
    registerFixtureCommands(pane);

    expect(isCommandEnabled('review.toggle', makeCommandContext(pane, {}))).toBe(true);
    expect(runCommand('review.toggle', makeCommandContext(pane, {}))).toBe(true);
    expect(pane.showReviewPane).toBe(true);

    expect(runCommand('review.toggle', makeCommandContext(pane, {}))).toBe(true);
    expect(pane.showReviewPane).toBe(false);
    // Opening review kicks off a lazy import of reviewPane.svelte via
    // threadPaneCompanions.ts; await it so the isolated worker does not close
    // its Vite module runner while the import is still in flight.
    await import('./reviewPane.svelte');
  });

  it('says so when the thread has no workspace to review', () => {
    const pane = readyPane();
    setPaneLayoutItemsForTest([{ id: pane.paneId, paneId: pane.paneId, kind: 'thread', widthPx: 1 }]);
    registerFixtureCommands(pane);
    const before = getToasts().length;

    expect(runCommand('review.toggle', makeCommandContext(pane, {}))).toBe(true);

    expect(pane.showReviewPane).toBe(false);
    expect(getToasts().slice(before)).toEqual([
      expect.objectContaining({ type: 'warning', message: 'This thread has no workspace.' }),
    ]);
  });
});

describe('thread.interrupt command', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('is disabled without an active turn and enabled while working', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    expect(getCommand('thread.interrupt')).toBeDefined();

    expect(isCommandEnabled('thread.interrupt', makeCommandContext(pane, {}))).toBe(false);

    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
    expect(isCommandEnabled('thread.interrupt', makeCommandContext(pane, {}))).toBe(true);
  });

  // Esc and the palette's Stop would cancel the prompt and clear the working
  // state here while the turn runs on: an unreachable computer gets neither.
  it('is disabled while the thread\'s computer cannot be reached, whatever its grant', async () => {
    const laptop = stageBackend({ name: 'Laptop' });
    try {
      await grantBackendScopes('laptop', ['threads:read', 'threads:operate', 'approvals:respond']);
      noteThread('thread-1', 'laptop', 0);
      const pane = readyPane();
      registerFixtureCommands(pane);
      pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
      expect(isCommandEnabled('thread.interrupt', makeCommandContext(pane, {}))).toBe(true);
      laptop.setStatus('reconnecting');
      expect(makeCommandContext(pane, {}).flags.threadCallable).toBe(false);
      expect(isCommandEnabled('thread.interrupt', makeCommandContext(pane, {}))).toBe(false);
      laptop.setStatus('connected');
      expect(isCommandEnabled('thread.interrupt', makeCommandContext(pane, {}))).toBe(true);
    } finally {
      revokeBackendScopes('laptop');
      resetStagedBackends();
      __resetEntityIndexForTest();
    }
  });

  it('calls InterruptTurn for the active thread', async () => {
    const pane = readyPane();
    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
    const calls: string[] = [];
    setBindingMock('InterruptTurn', async (id: unknown) => {
      calls.push(id as string);
    });
    registerFixtureCommands(pane);

    const command = getCommand('thread.interrupt');
    if (!command) throw new Error('thread.interrupt was not registered');
    await command.run(makeCommandContext(pane, {}));

    expect(calls).toEqual(['thread-1']);
  });

  it('enabled when sendInFlight is set even without an active turn', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    pane.setSendInFlight(true);
    expect(isCommandEnabled('thread.interrupt', makeCommandContext(pane, {}))).toBe(true);
    pane.setSendInFlight(false);
    expect(isCommandEnabled('thread.interrupt', makeCommandContext(pane, {}))).toBe(false);
  });

  it('enabled when a pending send is waiting for backend turn-start confirmation', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    projectSendStarted('thread-1');
    expect(isCommandEnabled('thread.interrupt', makeCommandContext(pane, {}))).toBe(true);
  });

  it('enabled when a pending prompt exists even without an active turn', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    pane.addUserInput({
      threadId: 'thread-1',
      requestId: 'ui-1',
      toolName: 'AskUserQuestion',
      title: 'Pick scope',
      questions: [{ id: 'scope', header: 'Scope', question: 'Choose', options: [{ label: 'turn', description: 'This turn' }] }],
    });
    expect(isCommandEnabled('thread.interrupt', makeCommandContext(pane, {}))).toBe(true);
  });

  it('cancels a pending user-input request before firing InterruptTurn', async () => {
    const pane = readyPane();
    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
    pane.addUserInput({
      threadId: 'thread-1',
      requestId: 'ui-1',
      occurrence: '41',
      toolName: 'AskUserQuestion',
      title: 'Pick scope',
      questions: [{ id: 'scope', header: 'Scope', question: 'Choose', options: [{ label: 'turn', description: 'This turn' }] }],
    });

    const sequence: string[] = [];
    let userInputArgs: { threadId: string; requestId: string; decision: string; answers: unknown } | null = null;
    setBindingMock('RespondToUserInput', async (threadId: unknown, response: unknown) => {
      const r = response as { requestId: string; decision: string; answers: unknown };
      userInputArgs = { threadId: threadId as string, ...r };
      sequence.push('RespondToUserInput');
    });
    setBindingMock('InterruptTurn', async () => {
      sequence.push('InterruptTurn');
    });
    registerFixtureCommands(pane);

    const command = getCommand('thread.interrupt');
    if (!command) throw new Error('thread.interrupt was not registered');
    await command.run(makeCommandContext(pane, {}));

    expect(sequence).toEqual(['RespondToUserInput', 'InterruptTurn']);
    // The cancel names the prompt it cancels, not a later one under its id.
    expect(userInputArgs).toEqual({
      threadId: 'thread-1',
      requestId: 'ui-1',
      occurrence: '41',
      decision: 'decline',
      answers: {},
    });
  });

  it('cancels a pending approval before firing InterruptTurn', async () => {
    const pane = readyPane();
    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
    pane.addApproval({
      requestId: 'app-1',
      occurrence: '42',
      kind: 'command',
      toolName: 'Bash',
    } as unknown as Parameters<typeof pane.addApproval>[0]);

    const sequence: string[] = [];
    let approvalArgs: { threadId: string; requestId: string; decision: string } | null = null;
    setBindingMock('RespondToApproval', async (threadId: unknown, response: unknown) => {
      const r = response as { requestId: string; decision: string };
      approvalArgs = { threadId: threadId as string, ...r };
      sequence.push('RespondToApproval');
    });
    setBindingMock('InterruptTurn', async () => {
      sequence.push('InterruptTurn');
    });
    registerFixtureCommands(pane);

    const command = getCommand('thread.interrupt');
    if (!command) throw new Error('thread.interrupt was not registered');
    await command.run(makeCommandContext(pane, {}));

    expect(sequence).toEqual(['RespondToApproval', 'InterruptTurn']);
    expect(approvalArgs).toEqual({
      threadId: 'thread-1',
      requestId: 'app-1',
      occurrence: '42',
      decision: 'cancel',
    });
  });

  it('treats "already resolved" as a benign no-op on the cancel path', async () => {
    const pane = readyPane();
    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
    pane.addApproval({
      requestId: 'app-2',
      kind: 'command',
      toolName: 'Bash',
    } as unknown as Parameters<typeof pane.addApproval>[0]);

    setBindingMock('RespondToApproval', async () => {
      throw new Error('claude: approval already resolved: provider: stale interactive request');
    });
    let interruptCalled = false;
    setBindingMock('InterruptTurn', async () => {
      interruptCalled = true;
    });
    registerFixtureCommands(pane);

    const command = getCommand('thread.interrupt');
    if (!command) throw new Error('thread.interrupt was not registered');
    await command.run(makeCommandContext(pane, {}));

    expect(interruptCalled).toBe(true);
    // Clear any unrelated banner the readyPane setup may have left —
    // a separate concern from the cancel path.
    pane.clearGeneralError();
    // Re-run to confirm the cancel path itself doesn't re-introduce
    // an error after clearing.
    await command.run(makeCommandContext(pane, {}));
    expect(pane.generalError).toBeNull();
  });

  it('clears activeTurn synchronously (optimistic stop, claude-code REPL.tsx:2106 pattern)', () => {
    const pane = readyPane();
    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
    expect(getActiveTurn(pane.threadId) !== null).toBe(true);

    let interruptStarted = false;
    setBindingMock('InterruptTurn', () => {
      interruptStarted = true;
      // Resolve on next microtask so we can verify the synchronous
      // clear happens BEFORE this RPC even gets to run.
      return new Promise<void>((resolve) => queueMicrotask(resolve));
    });
    registerFixtureCommands(pane);

    const command = getCommand('thread.interrupt');
    if (!command) throw new Error('thread.interrupt was not registered');

    // The runner is now synchronous-effectively: it dispatches
    // fire-and-forget RPCs and clears state without awaiting. We do
    // NOT await command.run(...) here — that's the point.
    void command.run(makeCommandContext(pane, {}));

    // activeTurn must be cleared in the same tick as the keystroke.
    expect(getActiveTurn(pane.threadId) !== null).toBe(false);
    // Yet the InterruptTurn RPC was still dispatched.
    expect(interruptStarted).toBe(true);
  });

  it('removes a pending user-input from the panel synchronously (no await on RPC)', () => {
    const pane = readyPane();
    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
    pane.addUserInput({
      threadId: 'thread-1',
      requestId: 'ui-stop-1',
      toolName: 'AskUserQuestion',
      title: 'Pick scope',
      questions: [{ id: 'scope', header: 'Scope', question: 'Choose', options: [{ label: 'turn', description: 'This turn' }] }],
    });
    expect(pane.pendingUserInputs.length).toBe(1);

    setBindingMock('RespondToUserInput', () => new Promise<void>(() => {}));
    setBindingMock('InterruptTurn', () => new Promise<void>(() => {}));
    registerFixtureCommands(pane);

    const command = getCommand('thread.interrupt');
    if (!command) throw new Error('thread.interrupt was not registered');
    void command.run(makeCommandContext(pane, {}));

    // Panel cleared without waiting for the backend.
    expect(pane.pendingUserInputs.length).toBe(0);
    expect(getActiveTurn(pane.threadId) !== null).toBe(false);
  });

  it('treats "no active turn" from InterruptTurn as a benign no-op', async () => {
    const pane = readyPane();
    // Wait one microtask so switchThread's lazy item-load settles before
    // we assert on generalError — readyPane spawns it without awaiting.
    await Promise.resolve();
    // sendInFlight gate without active turn — typical of the dispatch
    // window between user-Send and provider:turn_started.
    pane.setSendInFlight(true);

    setBindingMock('InterruptTurn', async () => {
      throw new Error('codex: no active turn to interrupt');
    });
    registerFixtureCommands(pane);

    pane.clearGeneralError();
    const command = getCommand('thread.interrupt');
    if (!command) throw new Error('thread.interrupt was not registered');
    await command.run(makeCommandContext(pane, {}));

    expect(pane.generalError).toBeNull();
  });
});

// --- search.messages wiring ---
//
// The mod+shift+f default keybinding landed before the command was registered.
// These tests lock in that the command opens / closes the MessageSearch store
// and that the close variant is gated on `messageSearchOpen`.

type BuiltinHooks = Parameters<typeof registerBuiltinCommands>[0];

/**
 * Every hook stubbed to a no-op, with per-test overrides on top. One factory
 * so adding a hook to BuiltinCommandHooks touches this file once instead of
 * once per registration site.
 */
function makeBuiltinHooks(overrides: Partial<BuiltinHooks> = {}): BuiltinHooks {
  return {
    openThreadForm: () => {},
    openGitDialog: () => {},
    focusThreadSearch: () => {},
    requestThreadJump: () => {},
    requestNextAttention: () => {},
    // The DOM capabilities App.svelte passes, real: the commands' tests
    // drive focus and the terminal drawer through them.
    isEditingFocusedIn,
    carryCaretIntoPane,
    navigateToAdjacentPane,
    toggleTerminal: runTerminalToggle,
    ...overrides,
  };
}

function registerFixtureCommands(pane: ReturnType<typeof createThreadPane>): void {
  void pane;
  registerBuiltinCommands(makeBuiltinHooks());
}

describe('git push and pull commands', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  for (const [id, binding, noun, done] of [
    ['git.push', 'GitPush', 'push', 'Pushed.'],
    ['git.pull', 'GitPull', 'pull', 'Pulled.'],
  ] as const) {
    it(`${id} reports a write whose answer was lost from the computer's record of it`, async () => {
      const pane = readyPane({ projectId: 'project-1' });
      registerFixtureCommands(pane);
      const write = setBindingMock(binding, async () => {
        throw new DisconnectedError('socket closed');
      });
      const outcome = setBindingMock('GetGitActionOutcome', async () => ({
        state: 'succeeded',
        result: { action: noun },
      }));
      const command = getCommand(id);
      if (!command) throw new Error(`${id} was not registered`);
      await command.run(makeCommandContext(pane, { hasActiveThread: true }));
      await vi.waitFor(() => expect(getToasts().at(-1)?.message).toBe(done));
      expect(write).toHaveBeenCalledTimes(1);
      const [workspace, attemptId] = write.mock.calls[0]!;
      expect(outcome).toHaveBeenCalledWith(workspace, noun, attemptId);
    });

    it(`${id} says the same thing for a failure answered at once and one answered from the record`, async () => {
      const pane = readyPane({ projectId: 'project-1' });
      registerFixtureCommands(pane);
      const message = `${noun} exited with code 1: pre-push: lint found 3 problems in main.go`;
      const chain = [`${noun} exited with code 1`, 'pre-push: lint found 3 problems in main.go'];
      const command = getCommand(id);
      if (!command) throw new Error(`${id} was not registered`);

      setBindingMock(binding, async () => {
        throw new TransportError('method_error', message, { detail: { ref: 'r1', method: binding, at: 1, chain } });
      });
      await command.run(makeCommandContext(pane, { hasActiveThread: true }));
      await vi.waitFor(() => expect(getToasts()).toHaveLength(1));
      const direct = getToasts()[0]!.message;

      dismissToasts();
      setBindingMock(binding, async () => {
        throw new DisconnectedError('socket closed');
      });
      setBindingMock('GetGitActionOutcome', async () => ({ state: 'failed', code: 'method_error', message, chain }));
      await command.run(makeCommandContext(readyPane({ projectId: 'project-1' }), { hasActiveThread: true }));
      await vi.waitFor(() => expect(getToasts()).toHaveLength(1));
      expect(getToasts()[0]!.message).toBe(direct);
      expect(direct).toContain('lint found 3 problems');
    });
  }
});

describe('thread rename command', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('opens the rename editor registered for the command target pane', () => {
    const target = readyPane();
    const targetStart = vi.fn();
    const otherStart = vi.fn();
    registerPaneTitleRename(target.paneId, { start: targetStart });
    registerPaneTitleRename('other-pane', { start: otherStart });
    registerFixtureCommands(target);

    expect(runCommand('thread.rename', makeCommandContext(target, {}))).toBe(true);
    expect(targetStart).toHaveBeenCalledOnce();
    expect(otherStart).not.toHaveBeenCalled();
  });

  it('keeps a replacement handle registered when the older handle releases', () => {
    const pane = readyPane();
    const oldStart = vi.fn();
    const currentStart = vi.fn();
    const releaseOld = registerPaneTitleRename(pane.paneId, { start: oldStart });
    registerPaneTitleRename(pane.paneId, { start: currentStart });
    releaseOld();
    registerFixtureCommands(pane);

    expect(runCommand('thread.rename', makeCommandContext(pane, {}))).toBe(true);
    expect(oldStart).not.toHaveBeenCalled();
    expect(currentStart).toHaveBeenCalledOnce();
  });

  it('warns when the target pane has no mounted rename editor', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const before = getToasts().length;

    expect(runCommand('thread.rename', makeCommandContext(pane, {}))).toBe(true);

    expect(getToasts().slice(before)).toEqual([
      expect.objectContaining({
        type: 'warning',
        message: 'The thread title is not editable here.',
      }),
    ]);
  });
});

describe('thread archive/delete command safety', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('routes thread.archive through the confirmation flow before archiving', () => {
    const pane = readyPane();
    const archiveMock = setBindingMock('ArchiveThread', async () => ({}));
    registerFixtureCommands(pane);

    runCommand('thread.archive', makeCommandContext(pane, {}));

    const pending = getPendingThreadActionConfirmation();
    expect(pending?.kind).toBe('archive');
    expect(pending?.ctx.thread.id).toBe('thread-1');
    expect(archiveMock).not.toHaveBeenCalled();
  });

  it('routes thread.delete through the confirmation flow before deleting', () => {
    const pane = readyPane();
    setBindingMock('GetDeleteDependents', async () => ({ pastThreads: 0, helpers: 0, workers: 0 }));
    const deleteMock = setBindingMock('DeleteThreads', async () => ({}));
    registerFixtureCommands(pane);

    runCommand('thread.delete', makeCommandContext(pane, {}));

    const pending = getPendingThreadActionConfirmation();
    expect(pending?.kind).toBe('delete');
    expect(pending?.ctx.thread.id).toBe('thread-1');
    expect(deleteMock).not.toHaveBeenCalled();
  });

  it('deletes directly when delete confirmations are disabled', async () => {
    const pane = readyPane();
    setBindingMock('GetDeleteDependents', async () => ({ pastThreads: 0, helpers: 0, workers: 0 }));
    const deleteMock = setBindingMock('DeleteThreads', async () => ({}));
    setBindingMock('StopSession', async () => {});
    setBindingMock('GetSettings', async () => ({ confirmDelete: false }));
    await loadSettings();
    registerFixtureCommands(pane);

    runCommand('thread.delete', makeCommandContext(pane, {}));

    expect(getPendingThreadActionConfirmation()).toBeNull();
    await vi.waitFor(() => expect(deleteMock).toHaveBeenCalledWith(['thread-1']));
  });
});

describe('terminal.newPane command', () => {
  beforeEach(() => {
    clearCommandRegistry();
    vi.mocked(openTerminalThread).mockClear();
  });

  it('opens a fresh terminal rooted at the active thread project + workspace', () => {
    const pane = readyPane({ projectId: 'proj-9', workspacePath: '/ws/9' });
    registerFixtureCommands(pane);

    const ran = runCommand('terminal.newPane', makeCommandContext(pane, {}));

    expect(ran).toBe(true);
    expect(vi.mocked(openTerminalThread)).toHaveBeenCalledWith({
      projectId: 'proj-9',
      cwd: '/ws/9',
    });
  });

  it('is disabled with no thread context (a project-less terminal would have no sidebar surface)', () => {
    // ctx.pane is null (no focused pane, no focused terminal). Running here
    // used to mint a home terminal for the standalone Terminals group; that
    // group is gone, so the command gates on hasActiveThread instead and must
    // not create a thread nothing in the sidebar can ever show.
    registerFixtureCommands(readyPane());
    const ctx = makeCommandContext(null, {}) as CommandContext;

    expect(isCommandEnabled('terminal.newPane', ctx)).toBe(false);
    runCommand('terminal.newPane', ctx);
    expect(vi.mocked(openTerminalThread)).not.toHaveBeenCalled();
  });
});

describe('terminal tab management commands', () => {
  function termSummary(terminalID: string): TerminalSessionSummary {
    return {
      terminalID,
      threadID: 'thread-1',
      shell: '/bin/bash',
      cwd: '/tmp',
      rows: 24,
      cols: 80,
      pid: 1,
      startedAt: 0,
      running: true,
      exitCode: 0,
      exitReason: '',
    };
  }

  // The commands resolve the focused pane's terminal handle the same way
  // terminal.refresh does (terminalStateKeyForPane). Returns the live handle so
  // a test can seed tabs before running a command and assert against it after.
  function handleForPane(pane: ReturnType<typeof createThreadPane>) {
    return getThreadTerminalState(terminalStateKeyForPane(pane.threadId, pane.paneId));
  }

  beforeEach(() => {
    clearCommandRegistry();
  });

  // Escape-set membership (below) lets a chord bubble out of the xterm, but
  // App.svelte only dispatches editable-target chords for editableReachable
  // commands, and a chord escapes only when its `when` holds under a
  // terminalFocus-only context (terminal.newPane's terminalFocus arm). Both are
  // pinned on the real registrations.
  it('newTab/closeTab/nextTab/prevTab/clear/newPane are registered, editableReachable, and enabled under terminalFocus', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const ctx = makeCommandContext(pane, { terminalFocus: true }) as CommandContext;
    for (const id of ['terminal.newTab', 'terminal.closeTab', 'terminal.nextTab', 'terminal.prevTab', 'terminal.clear', 'terminal.newPane']) {
      expect(getCommand(id)?.editableReachable, id).toBe(true);
      expect(isCommandEnabled(id, ctx), id).toBe(true);
    }
  });

  it('all of them are members of TERMINAL_ESCAPE_COMMAND_IDS (so they escape a focused xterm)', () => {
    for (const id of [
      'terminal.newTab',
      'terminal.closeTab',
      'terminal.nextTab',
      'terminal.prevTab',
      'terminal.clear',
      'terminal.newPane',
    ]) {
      expect(TERMINAL_ESCAPE_COMMAND_IDS.has(id)).toBe(true);
    }
  });

  it('terminal.clear wipes the focused pane’s active xterm and nothing else', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const handle = handleForPane(pane);
    handle.addTab(termSummary('term-a'));
    handle.addTab(termSummary('term-b')); // active
    const clears = { a: 0, b: 0 };
    handle.attachXterm('term-a', { clear: () => { clears.a += 1; } });
    handle.attachXterm('term-b', { clear: () => { clears.b += 1; } });

    expect(runCommand('terminal.clear', makeCommandContext(pane, { terminalFocus: true }))).toBe(true);
    expect(clears).toEqual({ a: 0, b: 1 });
  });

  it('terminal.newTab opens a tab in the focused pane and adds it to the surface', async () => {
    const pane = readyPane({ workspacePath: '/ws/9' });
    registerFixtureCommands(pane);
    const handle = handleForPane(pane);
    handle.addTab(termSummary('term-existing'));
    const openMock = setBindingMock('OpenTerminal', async () => ({
      terminalID: 'term-new',
      summary: termSummary('term-new'),
    }));

    const ran = runCommand('terminal.newTab', makeCommandContext(pane, { terminalFocus: true }));
    expect(ran).toBe(true);
    expect(openMock).toHaveBeenCalledOnce();
    // OpenTerminal resolves on a microtask; addTab runs in its .then.
    await Promise.resolve();
    await Promise.resolve();
    expect(handle.tabs.map((t) => t.terminalID)).toEqual(['term-existing', 'term-new']);
    // The new tab is now active → focus is requested so the cursor lands in it.
    expect(pane.consumeTerminalFocusRequest()?.current).toBe(true);
  });

  it('terminal.newTab adds no tab for a shell whose exit overtook the OpenTerminal reply', async () => {
    const pane = readyPane({ workspacePath: '/ws/9' });
    registerFixtureCommands(pane);
    const handle = handleForPane(pane);
    handle.addTab(termSummary('term-existing'));
    setBindingMock('OpenTerminal', async () => {
      applyTerminalExit({ terminalID: 'term-new', threadID: pane.threadId!, code: 1 } as never);
      return { terminalID: 'term-new', summary: termSummary('term-new') };
    });

    runCommand('terminal.newTab', makeCommandContext(pane, { terminalFocus: true }));
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(handle.tabs.map((t) => t.terminalID)).toEqual(['term-existing']);
    expect(handle.activeTerminalID).toBe('term-existing');
    expect(pane.consumeTerminalFocusRequest()).toBeNull();
  });

  it('terminal.newTab removes the tab when the exit follows the reply', async () => {
    const pane = readyPane({ workspacePath: '/ws/9' });
    registerFixtureCommands(pane);
    const handle = handleForPane(pane);
    handle.addTab(termSummary('term-existing'));
    setBindingMock('OpenTerminal', async () => ({ terminalID: 'term-new', summary: termSummary('term-new') }));

    runCommand('terminal.newTab', makeCommandContext(pane, { terminalFocus: true }));
    await vi.waitFor(() => expect(handle.tabs.map((t) => t.terminalID)).toEqual(['term-existing', 'term-new']));
    applyTerminalExit({ terminalID: 'term-new', threadID: pane.threadId!, code: 0 } as never);
    expect(handle.tabs.map((t) => t.terminalID)).toEqual(['term-existing']);
  });

  it('terminal.closeTab closes the active tab and removes it from the surface', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const handle = handleForPane(pane);
    handle.addTab(termSummary('term-a'));
    handle.addTab(termSummary('term-b')); // addTab activates the newest
    const closeMock = setBindingMock('CloseTerminal', async () => {});

    runCommand('terminal.closeTab', makeCommandContext(pane, { terminalFocus: true }));
    expect(closeMock).toHaveBeenCalledWith('term-b');
    expect(handle.tabs.map((t) => t.terminalID)).toEqual(['term-a']);
    // term-a is promoted to active → focus follows the user into it.
    expect(pane.consumeTerminalFocusRequest()?.current).toBe(true);
  });

  it('terminal.closeTab does not request focus when the last tab is closed', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const handle = handleForPane(pane);
    handle.addTab(termSummary('only'));
    setBindingMock('CloseTerminal', async () => {});

    runCommand('terminal.closeTab', makeCommandContext(pane, { terminalFocus: true }));
    expect(handle.tabs).toHaveLength(0);
    // Nothing remains to focus (the surface collapses instead), so no intent.
    expect(pane.consumeTerminalFocusRequest()).toBeNull();
  });

  it('terminal.nextTab / prevTab cycle the active tab with wraparound', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const handle = handleForPane(pane);
    handle.addTab(termSummary('a'));
    handle.addTab(termSummary('b'));
    handle.addTab(termSummary('c')); // active = c (last)
    const ctx = makeCommandContext(pane, { terminalFocus: true });

    runCommand('terminal.nextTab', ctx); // c → wrap → a
    expect(handle.activeTerminalID).toBe('a');
    runCommand('terminal.prevTab', ctx); // a → wrap → c
    expect(handle.activeTerminalID).toBe('c');
    runCommand('terminal.prevTab', ctx); // c → b
    expect(handle.activeTerminalID).toBe('b');
    // A switch remounts the body, so the cursor must follow into the new tab.
    expect(pane.consumeTerminalFocusRequest()?.current).toBe(true);
  });

  it('terminal.nextTab is a no-op with a single tab', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const handle = handleForPane(pane);
    handle.addTab(termSummary('only'));

    runCommand('terminal.nextTab', makeCommandContext(pane, { terminalFocus: true }));
    expect(handle.activeTerminalID).toBe('only');
    // No switch happened (< 2 tabs), so no focus intent is set.
    expect(pane.consumeTerminalFocusRequest()).toBeNull();
  });

  it('newTab/closeTab/nextTab are safe no-ops when the pane has no terminal state', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    // No handleForPane(pane) call → getExistingThreadTerminalState returns null,
    // exercising the `if (!state) return` guards. The commands stay enabled and
    // run, but must no-op without throwing or hitting a binding.
    const openMock = setBindingMock('OpenTerminal', async () => ({
      terminalID: 'unexpected',
      summary: termSummary('unexpected'),
    }));
    const closeMock = setBindingMock('CloseTerminal', async () => {});
    const ctx = makeCommandContext(pane, { terminalFocus: true });

    expect(() => {
      expect(runCommand('terminal.nextTab', ctx)).toBe(true);
      expect(runCommand('terminal.closeTab', ctx)).toBe(true);
      expect(runCommand('terminal.newTab', ctx)).toBe(true);
    }).not.toThrow();
    expect(openMock).not.toHaveBeenCalled();
    expect(closeMock).not.toHaveBeenCalled();
    // Every command bailed at its state guard before mutating, so none of them
    // requested terminal focus.
    expect(pane.consumeTerminalFocusRequest()).toBeNull();
  });
});

// search.messages opens MessageSearch and mod+p's thread.search opens the
// unified thread picker. Each `.close` variant is gated on its context flag so
// the palette doesn't let the user run close while nothing is open.
describe('search.messages and thread.search commands', () => {
  beforeEach(() => {
    clearCommandRegistry();
    closeMessageSearch();
    closeThreadPicker();
  });

  it.each([
    { id: 'search.messages', isOpen: isMessageSearchOpen, flag: 'messageSearchOpen' },
    { id: 'thread.search', isOpen: isThreadPickerOpen, flag: 'threadPickerOpen' },
  ])('$id opens its surface when run, and its close command runs only while the surface is open', ({ id, isOpen, flag }) => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    expect(isOpen()).toBe(false);
    expect(isCommandEnabled(`${id}.close`, makeCommandContext(pane, { [flag]: false }) as CommandContext)).toBe(false);

    expect(runCommand(id, makeCommandContext(pane, {}) as CommandContext)).toBe(true);
    expect(isOpen()).toBe(true);
    const openCtx = makeCommandContext(pane, { [flag]: true }) as CommandContext;
    expect(isCommandEnabled(`${id}.close`, openCtx)).toBe(true);
    runCommand(`${id}.close`, openCtx);
    expect(isOpen()).toBe(false);
  });
});

// --- find.in-pane wiring ---
//
// mod+f opens the focused layout pane's own find bar. A pane with no find
// provider has no find: the command is disabled and its chord falls through.

describe('find.in-pane command', () => {
  const providerFor = (): PaneFindProvider => ({
    noun: 'thread',
    result: { count: 0, current: -1, pending: false },
    search: vi.fn(),
    clear: vi.fn(),
  });

  beforeEach(() => {
    clearCommandRegistry();
    closeMessageSearch();
    setPaneLayoutItemsForTest([
      { id: 'a', paneId: 'a', kind: 'thread', widthPx: 600 },
      { id: 'b', paneId: 'b', kind: 'thread', widthPx: 600 },
    ]);
  });

  afterEach(() => {
    setMainPaneLayoutForTest();
    resetKeybindingsStore();
    document.body.replaceChildren();
  });

  it('opens the focused pane\'s bar, never the message search', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    registerPaneFindProvider('a', providerFor());
    registerPaneFindProvider('b', providerFor());
    focusPane('b');
    const ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(isCommandEnabled('find.in-pane', ctx)).toBe(true);
    expect(runCommand('find.in-pane', ctx)).toBe(true);
    expect(getPaneFind('b')?.open).toBe(true);
    expect(getPaneFind('a')).toBeNull();
    expect(isMessageSearchOpen()).toBe(false);
  });

  it('is a no-op with no provider for the focused pane', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    registerPaneFindProvider('a', providerFor());
    focusPane('b');
    const ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(ctx.flags.paneFindAvailable).toBe(false);
    expect(runCommand('find.in-pane', ctx)).toBe(false);
    expect(getPaneFind('b')).toBeNull();
    expect(isMessageSearchOpen()).toBe(false);
  });

  it('fires mod+f from the composer textarea and from inside the bar', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
    registerPaneFindProvider('a', providerFor());
    focusPane('a');
    const section = document.createElement('section');
    section.dataset.paneId = 'a';
    const composer = document.createElement('textarea');
    section.appendChild(composer);
    document.body.appendChild(section);
    composer.focus();
    const press = (target: HTMLElement) => {
      const event = new KeyboardEvent('keydown', { key: 'f', code: 'KeyF', ctrlKey: true, bubbles: true });
      Object.defineProperty(event, 'target', { value: target });
      const ctx = makeCommandContext(pane, {}) as CommandContext;
      // App.svelte lets an editable target through only for these commands.
      const reachable = new Set(['find.in-pane']);
      return eventMatchesKeybindingCommand(event, ctx, reachable, { isMac: false })
        && dispatchKey(event, ctx, { isMac: false });
    };
    expect(getCommand('find.in-pane')?.editableReachable).toBe(true);
    expect(press(composer)).toBe(true);
    expect(getPaneFind('a')).toMatchObject({ open: true, returnFocus: composer });
    const request = getPaneFind('a')!.focusRequest;
    expect(press(composer)).toBe(true);
    expect(getPaneFind('a')!.focusRequest).toBe(request + 1);
  });

  // A chord from the browser pane's native view is replayed on the window
  // with the companion focused (browserPageChords.replayBrowserAccelerator)
  // while the document has no keyboard focus. The context is the source
  // thread pane's, whose terminal may still hold DOM focus: that focus is
  // stale and must not gate the chord, while a terminal the user is typing
  // in still keeps mod+f.
  it('fires a replayed mod+f for a browser companion while a source terminal holds stale DOM focus', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
    setPaneLayoutItemsForTest([
      { id: 'a', paneId: 'a', kind: 'thread', widthPx: 600 },
      { id: 'browser-a', paneId: 'browser-a', kind: 'browser', widthPx: 600 },
    ]);
    const openNative = vi.fn();
    registerPaneFindProvider('browser-a', { ...providerFor(), openNative });
    focusPane('browser-a');
    const press = () => {
      const event = new KeyboardEvent('keydown', { key: 'f', code: 'KeyF', ctrlKey: true, cancelable: true });
      return dispatchKey(event, makeCommandContext(pane, {}) as CommandContext, { isMac: false });
    };
    notifyTerminalFocus(pane.paneId, true);
    const hasFocus = vi.spyOn(document, 'hasFocus');
    try {
      hasFocus.mockReturnValue(false);
      expect(press()).toBe(true);
      expect(openNative).toHaveBeenCalledTimes(1);
      hasFocus.mockReturnValue(true);
      expect(press()).toBe(false);
      expect(openNative).toHaveBeenCalledTimes(1);
    } finally {
      hasFocus.mockRestore();
      notifyTerminalFocus(pane.paneId, false);
    }
  });

  it('fires mod+f for a focused browser companion, gated only by a focused source terminal', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
    setPaneLayoutItemsForTest([
      { id: 'a', paneId: 'a', kind: 'thread', widthPx: 600 },
      { id: 'browser-a', paneId: 'browser-a', kind: 'browser', widthPx: 600 },
    ]);
    const openNative = vi.fn();
    registerPaneFindProvider('browser-a', { ...providerFor(), openNative });
    focusPane('browser-a');
    const press = () => {
      const event = new KeyboardEvent('keydown', { key: 'f', code: 'KeyF', ctrlKey: true, cancelable: true });
      return dispatchKey(event, makeCommandContext(pane, {}) as CommandContext, { isMac: false });
    };
    expect(press()).toBe(true);
    expect(openNative).toHaveBeenCalledTimes(1);
    expect(getPaneFind('browser-a')).toBeNull();

    notifyTerminalFocus(pane.paneId, true);
    try {
      expect(press()).toBe(false);
      expect(openNative).toHaveBeenCalledTimes(1);
    } finally {
      notifyTerminalFocus(pane.paneId, false);
    }
  });

  // Escape pressed in the SPA with the browser companion focused reaches
  // find.close for the shared bar. An engine's own find UI closes without
  // telling AO, so after an open of it Escape is never find.close's: it
  // stays with the page and the engine.
  it('Escape closes a focused browser companion\'s bar and is never taken for an engine UI', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
    setPaneLayoutItemsForTest([
      { id: 'a', paneId: 'a', kind: 'thread', widthPx: 600 },
      { id: 'browser-a', paneId: 'browser-a', kind: 'browser', widthPx: 600 },
    ]);
    focusPane('browser-a');
    const escape = () => dispatchKey(
      new KeyboardEvent('keydown', { key: 'escape', cancelable: true }),
      makeCommandContext(pane, {}) as CommandContext,
      { isMac: false },
    );

    const bar = providerFor();
    const release = registerPaneFindProvider('browser-a', bar);
    openPaneFind('browser-a');
    expect(escape()).toBe(true);
    expect(getPaneFind('browser-a')?.open).toBe(false);
    expect(bar.clear).toHaveBeenCalledTimes(1);
    release();

    const engine = { ...providerFor(), openNative: vi.fn() };
    registerPaneFindProvider('browser-a', engine);
    for (let round = 0; round < 2; round++) {
      openPaneFind('browser-a');
      expect(engine.openNative).toHaveBeenCalledTimes(round + 1);
      expect(escape()).toBe(false);
    }
    expect(engine.clear).not.toHaveBeenCalled();
  });

  it('seeds the query from text selected inside the pane', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    registerPaneFindProvider('a', providerFor());
    focusPane('a');
    const section = document.createElement('section');
    section.dataset.paneId = 'a';
    section.innerHTML = '<p>pick this word</p>';
    document.body.appendChild(section);
    const range = document.createRange();
    const text = section.querySelector('p')!.firstChild!;
    range.setStart(text, 5);
    range.setEnd(text, 9);
    window.getSelection()!.removeAllRanges();
    window.getSelection()!.addRange(range);
    runCommand('find.in-pane', makeCommandContext(pane, {}) as CommandContext);
    expect(getPaneFind('a')?.query).toBe('this');
    window.getSelection()!.removeAllRanges();
  });

  it('closes the focused bar on Back through the dismissal ladder', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const provider = providerFor();
    registerPaneFindProvider('a', provider);
    focusPane('a');
    openPaneFind('a');
    const ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(ctx.flags.paneFindOpen).toBe(true);
    expect(getCommand('find.close')?.dismissesSurface).toBe(true);
    expect(dispatchKey(createSurfaceDismissalEvent(), ctx)).toBe(true);
    expect(getPaneFind('a')?.open).toBe(false);
    expect(provider.clear).toHaveBeenCalled();
    expect(dispatchKey(createSurfaceDismissalEvent(), makeCommandContext(pane, {}) as CommandContext)).toBe(false);
  });

  // The shipped rules through the real resolver: Escape closes an open find
  // from the transcript and from the composer before it can interrupt the
  // live turn, and interrupts once the bar is closed.
  it('Escape closes the open find before it interrupts a live turn', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
    const interrupt = vi.spyOn(getCommand('thread.interrupt')!, 'run').mockImplementation(() => {});
    registerPaneFindProvider('a', providerFor());
    focusPane('a');
    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 1 });
    const section = document.createElement('section');
    section.dataset.paneId = 'a';
    const transcript = document.createElement('div');
    const composer = document.createElement('textarea');
    section.append(transcript, composer);
    document.body.appendChild(section);
    const reachable = new Set(listCommands().filter((c) => c.editableReachable).map((c) => c.id));
    const escape = (target: HTMLElement, editable: boolean) => {
      const event = new KeyboardEvent('keydown', { key: 'Escape', code: 'Escape', bubbles: true });
      Object.defineProperty(event, 'target', { value: target });
      const ctx = makeCommandContext(pane, {}) as CommandContext;
      if (editable && !eventMatchesKeybindingCommand(event, ctx, reachable, { isMac: false })) return false;
      return dispatchKey(event, ctx, { isMac: false });
    };

    for (const [target, editable] of [[transcript, false], [composer, true]] as const) {
      openPaneFind('a');
      expect(escape(target, editable)).toBe(true);
      expect(getPaneFind('a')?.open).toBe(false);
      expect(interrupt).not.toHaveBeenCalled();
    }
    expect(escape(transcript, false)).toBe(true);
    expect(interrupt).toHaveBeenCalledTimes(1);
  });

  // The thread terminal is a find surface nested in the pane, with one find
  // per tab (TerminalSurface). mod+f inside a focused xterm is the shell's
  // (readline forward-char, a pager's page): it opens nothing and is left to
  // the terminal. From the terminal's own bar, the find commands, Escape and
  // Back act on that bar; from the rest of the pane, on the pane's own.
  describe('in a thread terminal', () => {
    function terminalPane() {
      const pane = readyPane();
      registerFixtureCommands(pane);
      setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
      setPaneLayoutItemsForTest([{ id: pane.paneId, paneId: pane.paneId, kind: 'thread', widthPx: 600 }]);
      focusPane(pane.paneId);
      const tab = paneFindRegionKey(pane.paneId, 'terminal:t1');
      const own = providerFor();
      const terminal = providerFor();
      registerPaneFindProvider(pane.paneId, own);
      registerPaneFindProvider(tab, terminal);
      const surface = declarePaneFindSurface(pane.paneId, () => tab, true);
      const ctx = () => makeCommandContext(pane, {}) as CommandContext;
      const key = (init: KeyboardEventInit, target?: HTMLElement) => {
        const event = new KeyboardEvent('keydown', { bubbles: true, cancelable: true, ...init });
        if (target) Object.defineProperty(event, 'target', { value: target });
        return dispatchKey(event, ctx(), { isMac: false });
      };
      return { pane, tab, own, terminal, surface, ctx, key };
    }

    it('leaves ctrl+f in a focused xterm to the shell and opens no bar', () => {
      const { pane, tab, key } = terminalPane();
      notifyTerminalFocus(pane.paneId, true);
      try {
        expect(key({ key: 'f', code: 'KeyF', ctrlKey: true })).toBe(false);
        expect(getPaneFind(tab)).toBeNull();
        expect(getPaneFind(pane.paneId)).toBeNull();
        // Nor does the escape predicate let the chord out of the xterm.
        expect(TERMINAL_ESCAPE_COMMAND_IDS.has('find.in-pane')).toBe(false);
      } finally {
        notifyTerminalFocus(pane.paneId, false);
      }
    });

    it('gives ctrl+f back to find from the terminal\'s focused bar, which is terminal focus but no shell', () => {
      const { pane, tab, key, ctx } = terminalPane();
      openPaneFind(tab);
      // The bar's input holds focus: the pane's terminal has focus.
      notifyTerminalFocus(pane.paneId, true);
      setPaneFindBarFocused(tab, true);
      try {
        expect(ctx().flags.terminalFocus).toBe(false);
        const request = getPaneFind(tab)!.focusRequest;
        expect(key({ key: 'f', code: 'KeyF', ctrlKey: true })).toBe(true);
        expect(getPaneFind(tab)!.focusRequest).toBe(request + 1);
      } finally {
        setPaneFindBarFocused(tab, false);
        notifyTerminalFocus(pane.paneId, false);
      }
    });

    it('opens, refocuses and closes the terminal\'s bar from it, and the pane\'s from the rest of the pane', () => {
      const { pane, tab, own, terminal, surface, ctx, key } = terminalPane();
      expect(ctx().flags.paneFindAvailable).toBe(true);
      expect(runCommand('find.in-pane', ctx())).toBe(true);
      expect(getPaneFind(tab)?.open).toBe(true);
      expect(getPaneFind(pane.paneId)).toBeNull();
      const request = getPaneFind(tab)!.focusRequest;
      expect(key({ key: 'f', code: 'KeyF', ctrlKey: true })).toBe(true);
      expect(getPaneFind(tab)!.focusRequest).toBe(request + 1);

      openPaneFind(pane.paneId);
      expect(key({ key: 'Escape', code: 'Escape' })).toBe(true);
      expect(getPaneFind(tab)?.open).toBe(false);
      expect(terminal.clear).toHaveBeenCalledTimes(1);
      expect(getPaneFind(pane.paneId)?.open).toBe(true);

      surface.setActive(false);
      expect(key({ key: 'Escape', code: 'Escape' })).toBe(true);
      expect(getPaneFind(pane.paneId)?.open).toBe(false);
      expect(own.clear).toHaveBeenCalledTimes(1);
    });

    it('Back closes the terminal\'s bar before anything else', () => {
      const { tab, ctx } = terminalPane();
      openPaneFind(tab);
      expect(ctx().flags.paneFindOpen).toBe(true);
      expect(dispatchKey(createSurfaceDismissalEvent(), ctx())).toBe(true);
      expect(getPaneFind(tab)?.open).toBe(false);
      expect(dispatchKey(createSurfaceDismissalEvent(), ctx())).toBe(false);
    });
  });

  // An overlay (settings, a dialog) is on top of the pane: mod+f does not
  // open a bar behind it and Back closes the overlay, not the hidden bar.
  // The palette counts for a key pressed in it; the palette's own list
  // does not count it, because a command picked there runs after it closes.
  it('yields to an overlay above the panes, keyboard and Back alike', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    registerPaneFindProvider('a', providerFor());
    focusPane('a');
    const overlay = document.createElement('div');
    const release = registerAirspaceSurface(overlay);
    let ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(ctx.flags.overlayOpen).toBe(true);
    expect(runCommand('find.in-pane', ctx)).toBe(false);
    expect(getPaneFind('a')).toBeNull();
    release();

    openPaneFind('a');
    openSettingsOverlay('theme');
    const settings = registerAirspaceSurface(document.createElement('div'));
    ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(dispatchKey(createSurfaceDismissalEvent(), ctx)).toBe(true);
    expect(isSettingsOpen()).toBe(false);
    expect(getPaneFind('a')?.open).toBe(true);
    settings();
    expect(dispatchKey(createSurfaceDismissalEvent(), makeCommandContext(pane, {}) as CommandContext)).toBe(true);
    expect(getPaneFind('a')?.open).toBe(false);

    openPalette();
    const palette = registerAirspaceSurface(document.createElement('div'));
    const keyboard = makeCommandContext(pane, {}) as CommandContext;
    expect(keyboard.flags.overlayOpen).toBe(true);
    expect(runCommand('find.in-pane', keyboard)).toBe(false);
    expect(getPaneFind('a')?.open).toBe(false);
    const listed = makeCommandContext(pane, { overlayOpen: overlayBesidePalette() }) as CommandContext;
    expect(isCommandEnabled('find.in-pane', listed)).toBe(true);
    const dialog = registerAirspaceSurface(document.createElement('div'));
    expect(overlayBesidePalette()).toBe(true);
    dialog();
    palette();
    closePalette();
  });
});

// A pane with regions (the Pull requests page's list beside its detail):
// find acts on the region last focused or clicked, or the one on screen
// under compact, and an open find closes before the detail's own Escape.
describe('find.in-pane over pane regions', () => {
  const PULLS = 'tool-pulls';
  const providerFor = (): PaneFindProvider => ({
    noun: 'merge requests',
    result: { count: 0, current: -1, pending: false },
    search: vi.fn(),
    clear: vi.fn(),
  });
  let releases: (() => void)[] = [];

  beforeEach(() => {
    clearCommandRegistry();
    setPaneLayoutItemsForTest([{ id: PULLS, paneId: PULLS, kind: 'pulls', widthPx: 900 }]);
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
  });

  afterEach(() => {
    for (const release of releases) release();
    releases = [];
    setCompactLayoutForTest(false);
    showCompactList();
    setMainPaneLayoutForTest();
    resetKeybindingsStore();
    document.body.replaceChildren();
  });

  function escape(): boolean {
    const event = new KeyboardEvent('keydown', { key: 'Escape', code: 'Escape', bubbles: true });
    Object.defineProperty(event, 'target', { value: document.body });
    return dispatchKey(event, makeCommandContext(null, {}) as CommandContext, { isMac: false });
  }

  it('opens the active region\'s bar; a detail with no find falls through; Escape closes the list find before the detail', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const back = vi.fn(() => true);
    releases.push(registerPullsBackHandler(back));
    releases.push(registerPaneDetailProbe(PULLS, () => true));
    releases.push(declarePaneFindRegions(PULLS, { initial: PANE_FIND_LIST_REGION }));
    const list = paneFindListKey(PULLS);
    const detail = paneFindDetailKey(PULLS);
    const listProvider = providerFor();
    releases.push(registerPaneFindProvider(list, listProvider));
    focusPane(PULLS);

    let ctx = makeCommandContext(null, {}) as CommandContext;
    expect(ctx.flags.paneFindAvailable).toBe(true);
    expect(runCommand('find.in-pane', ctx)).toBe(true);
    expect(getPaneFind(list)?.open).toBe(true);
    expect(getPaneFind(PULLS)).toBeNull();

    // The reader clicked into the detail, which has no find yet.
    activatePaneFindRegion(detail);
    ctx = makeCommandContext(null, {}) as CommandContext;
    expect(ctx.flags.paneFindAvailable).toBe(false);
    expect(ctx.flags.paneFindOpen).toBe(false);
    expect(runCommand('find.in-pane', ctx)).toBe(false);
    // Escape there is the detail's: the list's find stays open.
    expect(escape()).toBe(true);
    expect(back).toHaveBeenCalledTimes(1);
    expect(getPaneFind(list)?.open).toBe(true);

    // A detail find, once registered, opens under its own key.
    const detailProvider = providerFor();
    releases.push(registerPaneFindProvider(detail, detailProvider));
    expect(runCommand('find.in-pane', makeCommandContext(null, {}) as CommandContext)).toBe(true);
    expect(getPaneFind(detail)?.open).toBe(true);

    // Back in the list: Escape closes the list find first, then the detail.
    activatePaneFindRegion(list);
    expect(escape()).toBe(true);
    expect(getPaneFind(list)?.open).toBe(false);
    expect(listProvider.clear).toHaveBeenCalledTimes(1);
    expect(getPaneFind(detail)?.open).toBe(true);
    expect(back).toHaveBeenCalledTimes(1);
    expect(escape()).toBe(true);
    expect(back).toHaveBeenCalledTimes(2);
  });

  it('under compact targets the region on screen', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    let shown = PANE_FIND_LIST_REGION;
    releases.push(declarePaneFindRegions(PULLS, { initial: PANE_FIND_LIST_REGION, shown: () => shown }));
    releases.push(registerPaneFindProvider(paneFindListKey(PULLS), providerFor()));
    focusPane(PULLS);
    setCompactLayoutForTest(true);
    showCompactThread();
    noteCompactPaneShown(PULLS);

    // The reader last touched the detail, but the list is on screen.
    activatePaneFindRegion(paneFindDetailKey(PULLS));
    let ctx = makeCommandContext(null, {}) as CommandContext;
    expect(ctx.flags.paneFindAvailable).toBe(true);
    expect(runCommand('find.in-pane', ctx)).toBe(true);
    expect(getPaneFind(paneFindListKey(PULLS))?.open).toBe(true);
    // The detail replaced the list: its find is the target, and it has none.
    shown = PANE_FIND_DETAIL_REGION;
    ctx = makeCommandContext(null, {}) as CommandContext;
    expect(ctx.flags.paneFindAvailable).toBe(false);
    expect(ctx.flags.paneFindOpen).toBe(false);
  });
});

// Compact shows one pane, and opening a companion leaves focus on its
// source thread: find commands act on the pane on screen, so Back never
// closes a find nobody can see.
describe('pane find under compact', () => {
  const providerFor = (): PaneFindProvider => ({
    noun: 'thread',
    result: { count: 0, current: -1, pending: false },
    search: vi.fn(),
    clear: vi.fn(),
  });
  let release: (() => void) | null = null;

  function mountStrip(onScreen: string, paneIds: string[]): void {
    document.body.replaceChildren();
    const rect = (left: number) => ({ left, right: left + 412, top: 0, bottom: 800, width: 412, height: 800, x: left, y: 0, toJSON: () => ({}) });
    const strip = document.createElement('div');
    strip.className = 'compact-screen-thread';
    strip.getBoundingClientRect = () => rect(0);
    for (const paneId of paneIds) {
      const section = document.createElement('section');
      section.dataset.paneId = paneId;
      section.getBoundingClientRect = () => rect(paneId === onScreen ? 0 : 412);
      strip.appendChild(section);
    }
    document.body.appendChild(strip);
    // PaneHost's report of the strip's centre, which the keyboard targets.
    noteCompactPaneShown(onScreen);
  }

  beforeEach(() => {
    clearCommandRegistry();
    setPaneLayoutItemsForTest([{ id: 'a', paneId: 'a', kind: 'thread', widthPx: 412 }]);
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
  });

  afterEach(() => {
    release?.();
    release = null;
    setCompactLayoutForTest(false);
    showCompactList();
    setMainPaneLayoutForTest();
    resetKeybindingsStore();
    document.body.replaceChildren();
  });

  it('acts on the pane on screen: Back closes its find and leaves an off-screen one', () => {
    const pane = readyPane();
    registerPaneForTest('a', pane);
    registerFixtureCommands(pane);
    focusPane('a');
    registerPaneFindProvider('a', providerFor());
    const plan = openCompanion('a', 'plan')!;
    registerPaneFindProvider(plan.paneId, providerFor());
    focusPane('a');
    setCompactLayoutForTest(true);
    showCompactThread();
    // The app's window handler: Back's Escape reaches dispatch with a fresh context.
    const onKey = (event: KeyboardEvent) => {
      if (isSurfaceDismissalEvent(event) && dispatchKey(event, makeCommandContext(pane, {}) as CommandContext)) event.preventDefault();
    };
    window.addEventListener('keydown', onKey);
    release = () => window.removeEventListener('keydown', onKey);

    // The source's find is open; the plan is on screen with focus left on the source.
    openPaneFind('a');
    mountStrip(plan.paneId, ['a', plan.paneId]);
    let ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(ctx.flags.paneFindOpen).toBe(false);
    expect(runCommand('find.in-pane', ctx)).toBe(true);
    expect(getPaneFind(plan.paneId)?.open).toBe(true);

    // Back closes the plan's find, then the plan; the source's find stays.
    expect(stepBack()).toBe(true);
    expect(getPaneFind(plan.paneId)?.open).toBe(false);
    expect(isCompanionOpen('a', 'plan')).toBe(true);
    expect(stepBack()).toBe(true);
    expect(isCompanionOpen('a', 'plan')).toBe(false);
    expect(getPaneFind('a')?.open).toBe(true);

    // Back on the source closes its own find, then leaves for the list.
    mountStrip('a', ['a']);
    ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(ctx.flags.paneFindOpen).toBe(true);
    expect(stepBack()).toBe(true);
    expect(getPaneFind('a')?.open).toBe(false);
    expect(stepBack()).toBe(true);
    expect(getCompactScreen()).toBe('list');

    // The list screen shows no pane: no find to open or close.
    openPaneFind('a');
    ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(ctx.flags.paneFindOpen).toBe(false);
    expect(ctx.flags.paneFindAvailable).toBe(false);
  });

  // The bar's input keeps DOM focus while a swipe shows the companion:
  // Back must close the companion on screen, not the bar behind it.
  it('a focused bar\'s Escape goes through the same target: Back passes an off-screen bar, desktop Escape closes it', async () => {
    const pane = readyPane();
    registerPaneForTest('a', pane);
    registerFixtureCommands(pane);
    focusPane('a');
    registerPaneFindProvider('a', providerFor());
    const plan = openCompanion('a', 'plan')!;
    focusPane('a');
    setCompactLayoutForTest(true);
    showCompactThread();

    let onScreen = 'a';
    const rect = (left: number) => ({ left, right: left + 412, top: 0, bottom: 800, width: 412, height: 800, x: left, y: 0, toJSON: () => ({}) });
    const strip = document.createElement('div');
    strip.className = 'compact-screen-thread';
    strip.getBoundingClientRect = () => rect(0);
    const sections = new Map<string, HTMLElement>();
    for (const paneId of ['a', plan.paneId]) {
      const section = document.createElement('section');
      section.dataset.paneId = paneId;
      section.getBoundingClientRect = () => rect(paneId === onScreen ? 0 : 412);
      strip.appendChild(section);
      sections.set(paneId, section);
    }
    document.body.appendChild(strip);
    noteCompactPaneShown(onScreen);
    render(PaneFindBar, { target: sections.get('a')!, props: { paneId: 'a', title: 'A', fallbackFocus: () => null } });

    // App.svelte's window handler, reduced to its dispatch rules.
    const reachable = new Set(listCommands().filter((c) => c.editableReachable).map((c) => c.id));
    const onKey = (event: KeyboardEvent) => {
      const ctx = makeCommandContext(pane, {}) as CommandContext;
      const target = event.target as HTMLElement;
      const editable = target.tagName === 'INPUT' || target.tagName === 'TEXTAREA';
      if (!isSurfaceDismissalEvent(event) && editable && !eventMatchesKeybindingCommand(event, ctx, reachable, { isMac: false })) return;
      if (dispatchKey(event, ctx, { isMac: false })) event.preventDefault();
    };
    window.addEventListener('keydown', onKey);
    release = () => window.removeEventListener('keydown', onKey);

    openPaneFind('a');
    await tick();
    const input = sections.get('a')!.querySelector<HTMLInputElement>('[data-testid="pane-find-input"]')!;
    await vi.waitFor(() => expect(document.activeElement).toBe(input));

    // A swipe shows the plan; DOM focus stays in A's input.
    onScreen = plan.paneId;
    noteCompactPaneShown(onScreen);
    expect(document.activeElement).toBe(input);

    // Back closes the plan on screen; A's bar, off screen, stays open.
    expect(stepBack()).toBe(true);
    expect(isCompanionOpen('a', 'plan')).toBe(false);
    expect(getPaneFind('a')?.open).toBe(true);

    // On desktop, Escape in the focused bar closes it.
    setCompactLayoutForTest(false);
    focusPane('a');
    input.focus();
    const escape = new KeyboardEvent('keydown', { key: 'Escape', code: 'Escape', bubbles: true, cancelable: true });
    input.dispatchEvent(escape);
    expect(escape.defaultPrevented).toBe(true);
    expect(getPaneFind('a')?.open).toBe(false);
  });
});

// --- provider.switchAccount wiring ---
//
// mod+shift+u toggles the account-switcher picker. Unlike thread.search there
// is no `.close` twin — Modal's own Escape closes it — so the single command
// has to toggle. Its `when` is the view-only gate: every provider-account RPC
// needs `access:admin`, so the command must be DISABLED in a
// view-only session rather than opening a picker that can't act.

describe('provider.switchAccount command', () => {
  beforeEach(() => {
    clearCommandRegistry();
    closeAccountSwitcher();
    setPageGrantsFromBootstrap(false);
  });

  afterEach(() => {
    closeAccountSwitcher();
    setPageGrantsFromBootstrap(false);
  });

  it('toggles the picker open and closed on repeated runs', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    const ctx = makeCommandContext(pane, {}) as CommandContext;

    expect(isAccountSwitcherOpen()).toBe(false);
    expect(runCommand('provider.switchAccount', ctx)).toBe(true);
    expect(isAccountSwitcherOpen()).toBe(true);
    expect(runCommand('provider.switchAccount', ctx)).toBe(true);
    expect(isAccountSwitcherOpen()).toBe(false);
  });

  it('stays reachable from an editable target, like the composer pickers', () => {
    registerFixtureCommands(readyPane());
    expect(getCommand('provider.switchAccount')?.editableReachable).toBe(true);
  });

  it('is disabled — and refuses to run — without the access:admin grant', () => {
    const pane = readyPane();
    registerFixtureCommands(pane);
    // A page served over the network holds no grant of its own, so the
    // provider-account surface is out of reach.
    setPageGrantsFromBootstrap(true);
    const ctx = makeCommandContext(pane, {}) as CommandContext;

    expect(ctx.flags.accessAdmin).toBe(false);
    expect(isCommandEnabled('provider.switchAccount', ctx)).toBe(false);
    expect(runCommand('provider.switchAccount', ctx)).toBe(false);
    expect(isAccountSwitcherOpen()).toBe(false);
  });
});

// --- mode.cycle wiring ---
//
// Shift+Tab toggles the active chat thread between chat and plan modes
// (a side chat is a no-op).
// The command reads the current mode from the pane's thread and calls
// UpdateThreadMode. Disabled while any modal or the palette is open
// because Shift+Tab is the native "focus previous" chord inside those
// surfaces.

describe('mode.cycle command', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('is registered and reports enabled when a thread is active', () => {
    const pane = readyPane({ mode: 'chat' });
    registerFixtureCommands(pane);
    expect(getCommand('mode.cycle')).toBeDefined();
    const ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(isCommandEnabled('mode.cycle', ctx)).toBe(true);
  });

  it('is disabled while the palette is open', () => {
    const pane = readyPane({ mode: 'chat' });
    registerFixtureCommands(pane);
    const ctx = makeCommandContext(pane, { paletteOpen: true }) as CommandContext;
    expect(isCommandEnabled('mode.cycle', ctx)).toBe(false);
  });

  it('toggles plan → chat via UpdateThreadMode', async () => {
    const pane = readyPane({ mode: 'plan' });
    const calls: Array<[string, string]> = [];
    setBindingMock('UpdateThreadMode', async (id: unknown, mode: unknown) => {
      calls.push([id as string, mode as string]);
      return {
        id: id as string,
        title: 'Test thread',
        provider: 'claude',
        workspacePath: '/tmp',
        projectPath: '/tmp',
        mode: mode as string,
        model: 'claude-sonnet-4-6',
        createdAt: 0,
        updatedAt: 0,
        archived: false,
      };
    });
    registerFixtureCommands(pane);
    const ctx = makeCommandContext(pane, {}) as CommandContext;
    runCommand('mode.cycle', ctx);
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    expect(calls[0]).toEqual(['thread-1', 'chat']);
  });

  it('is a no-op on a side chat: only Keep moves a scratch thread', async () => {
    const pane = readyPane({ mode: 'scratch' });
    const calls: Array<[string, string]> = [];
    setBindingMock('UpdateThreadMode', async (id: unknown, mode: unknown) => {
      calls.push([id as string, mode as string]);
      return {
        id: id as string,
        title: 'Side chat: Test thread',
        provider: 'claude',
        workspacePath: '/tmp',
        projectPath: '/tmp',
        mode: mode as string,
        model: 'claude-sonnet-4-6',
        createdAt: 0,
        updatedAt: 0,
        archived: false,
      };
    });
    registerFixtureCommands(pane);
    const ctx = makeCommandContext(pane, {}) as CommandContext;
    runCommand('mode.cycle', ctx);
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    // UpdateThreadMode refuses to move a scratch thread; the command must not
    // reach it and collect a backend error for a chord the user pressed.
    expect(calls.length).toBe(0);
  });

  it('waits for an empty-draft delete, then sets the mode on the placeholder it leaves', async () => {
    const pane = createThreadPane();
    pane.replaceThread({
      id: 'emptied', title: 'New Thread', provider: 'claude', workspacePath: '/tmp', projectPath: '/tmp',
      projectId: 'project-1', mode: 'chat', model: 'claude-sonnet-4-6', createdAt: 0, updatedAt: 0, archived: false, isDraft: true,
    });
    const update = setBindingMock('UpdateThreadMode', async () => { throw new Error('the deleted thread was written'); });
    let answer!: () => void;
    const answered = new Promise<void>((resolve) => { answer = resolve; });
    const cleanup = withEmptyDraftCleanup('emptied', async () => { await answered; return true; }, async () => {
      pane.dematerializeEmptyDraftThread();
    });
    registerFixtureCommands(pane);
    runCommand('mode.cycle', makeCommandContext(pane, {}) as CommandContext);
    await flushMicrotasks();
    expect(update).not.toHaveBeenCalled();
    answer();
    await cleanup;
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(update).not.toHaveBeenCalled();
    expect(pane.hasDraftPlaceholder).toBe(true);
    expect(pane.thread?.mode).toBe('plan');
  });
});

describe('command palette icon', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it.each([
    ['MacIntel', '⌘'],
    ['Win32', '⌃'],
    ['Linux x86_64', '⌃'],
  ])('shows the mod key of %s', (platform, icon) => {
    vi.stubGlobal('navigator', { ...navigator, platform });
    registerBuiltinCommands(makeBuiltinHooks());
    expect(getCommand('palette.open')?.icon).toBe(icon);
  });
});

describe('git commit/PR command safety', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('is not registered as git.ship', () => {
    registerBuiltinCommands(makeBuiltinHooks());
    expect(getCommand('git.ship')).toBeUndefined();
  });

  it.each([
    { id: 'git.commit', dialog: 'commit', binding: 'GitCommit' },
    { id: 'git.openPR', dialog: 'createPR', binding: 'GitCreatePR' },
  ])('opens the $dialog dialog for $id instead of prompting and calling $binding directly', ({ id, dialog, binding }) => {
    const pane = readyPane();
    const opened: Array<[string, string]> = [];
    const { promptMock, restore } = installPromptMock();
    const bindingMock = setBindingMock(binding, async () => ({}));
    registerBuiltinCommands(makeBuiltinHooks({
      openGitDialog: (paneId, opens) => {
        opened.push([paneId, opens]);
      },
    }));

    try {
      runCommand(id, makeCommandContext(pane, {}));

      expect(opened).toEqual([[pane.paneId, dialog]]);
      expect(promptMock).not.toHaveBeenCalled();
      expect(bindingMock).not.toHaveBeenCalled();
    } finally {
      restore();
    }
  });
});

// --- thread.fork wiring ---
//
// Regression for the user-reported bug: forking via the slash command
// produced a thread that didn't surface in the sidebar. Forks now
// expand the parent project so the new row is visible inline rather
// than only via the collapsed-project active-pin slot, which renders
// at most one thread.

describe('thread.fork command', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('expands the fork parent project so the new thread is visible', async () => {
    // Reset the persisted "expanded projects" set so the assertion
    // proves the command did the expansion (not a leftover from an
    // earlier test).
    const continuity = await import('./sidebarEntryContinuity.svelte');
    continuity.setEntryExpanded('project-fork', false);

    const forked = {
      id: 'fork-1',
      title: 'Test thread (fork)',
      provider: 'claude',
      projectId: 'project-fork',
      workspacePath: '/tmp',
      projectPath: '/tmp',
      mode: 'chat',
      model: 'claude-sonnet-4-6',
      createdAt: 1,
      updatedAt: 1,
      archived: false,
    };
    setBindingMock('SwitchThread', async () => forked);
    // The new thread is auto-pinned.
    setBindingMock('PinThread', async () => forked);

    const pane = readyPane({ projectId: 'project-fork' });
    pane.setActiveTurn({ turnId: 'turn-1', turnIndex: 0, startedAt: 123 });
    setBindingMock('ForkThread', async () => forked);

    registerFixtureCommands(pane);
    const command = getCommand('thread.fork');
    if (!command) throw new Error('thread.fork was not registered');

    await command.run(makeCommandContext(pane, {}));

    const isExpanded = continuity.entryRecordForTest('project-fork').expanded;
    expect(isExpanded).toBe(true);
  });
});

// --- terminal.toggle (VS Code-style visibility toggle) ---
//
// The mod+` chord is a two-state toggle: closed → open + focus the
// terminal; open → close it, regardless of where focus currently sits.
// On close, focus returns to the composer ONLY when the terminal itself
// held focus — so the caret doesn't strand on <body> after the drawer
// unmounts, and isn't yanked away when the user toggled from elsewhere.

describe('terminal.toggle command', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('opens the terminal drawer and latches a focus request when closed', () => {
    const pane = readyPane();
    pane.setShowTerminal(false);
    registerFixtureCommands(pane);

    runCommand('terminal.toggle', makeCommandContext(pane, {}) as CommandContext);
    expect(pane.showTerminal).toBe(true);
    // Opening latches a one-shot focus intent synchronously (no rAF). The
    // drawer consumes it in onMount — whenever its lazily-loaded chunk
    // resolves — so the intent survives the cold-open mount delay.
    expect(pane.consumeTerminalFocusRequest()?.current).toBe(true);
    // Read-and-clear: a second consume (e.g. a drawer remount) returns false,
    // so focus is never re-grabbed without a fresh open.
    expect(pane.consumeTerminalFocusRequest()).toBeNull();
  });

  it('closes the terminal and returns focus to the composer when the terminal was focused', () => {
    const pane = readyPane();
    pane.setShowTerminal(true);
    notifyTerminalFocus(pane.paneId, true);
    registerFixtureCommands(pane);

    const composer = mountComposerForPane(pane.paneId);

    try {
      runCommand('terminal.toggle', makeCommandContext(pane, {}) as CommandContext);
      expect(pane.showTerminal).toBe(false);
      // Focus handed back to the composer so the unmount doesn't orphan it.
      expect(document.activeElement).toBe(composer.textarea);
      // A close never latches a focus request — it only ever closes.
      expect(pane.consumeTerminalFocusRequest()).toBeNull();
    } finally {
      composer.cleanup();
    }
  });

  it('closes the terminal without stealing focus when the terminal was not focused', () => {
    const pane = readyPane();
    pane.setShowTerminal(true);
    notifyTerminalFocus(pane.paneId, false);
    registerFixtureCommands(pane);

    // A composer exists, but focus is parked on an unrelated element. The
    // toggle must NOT pull focus into the composer here — the terminal
    // didn't hold focus, so there's nothing to rescue. This guards the
    // `if (terminalHadFocus)` condition against being dropped.
    const composer = mountComposerForPane(pane.paneId);
    const sentinel = document.createElement('button');
    document.body.appendChild(sentinel);
    sentinel.focus();

    try {
      runCommand('terminal.toggle', makeCommandContext(pane, {}) as CommandContext);
      expect(pane.showTerminal).toBe(false);
      expect(document.activeElement).toBe(sentinel);
      expect(pane.consumeTerminalFocusRequest()).toBeNull();
    } finally {
      document.body.removeChild(sentinel);
      composer.cleanup();
    }
  });
});

// --- composer.picker.* toggle chords ---
//
// Each chord calls into composerPickerRegistry; this pins that the
// command is registered, gated on hasActiveThread, and routes to the
// handle published by the focused pane's picker component.

describe('composer.picker.* commands', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('registers a command per picker id with the same when clause', () => {
    registerFixtureCommands(readyPane());
    for (const id of ['model', 'effort', 'access', 'branch'] as const) {
      const cmd = getCommand(`composer.picker.${id}`);
      expect(cmd).toBeDefined();
      expect(cmd?.when).toBe('hasActiveThread');
    }
  });

  it.each([
    { picker: 'model', state: 'a closed', initiallyOpen: false, called: 'open' },
    { picker: 'effort', state: 'an open', initiallyOpen: true, called: 'close' },
  ] as const)('toggling the chord calls $called() on $state handle', async ({ picker, initiallyOpen, called }) => {
    const { registerComposerPicker } = await import('./composerPickerRegistry.svelte');
    const pane = readyPane();
    registerFixtureCommands(pane);
    let isOpen: boolean = initiallyOpen;
    const calls: string[] = [];
    registerComposerPicker(pane.paneId, picker, {
      isOpen: () => isOpen,
      open: () => { calls.push('open'); isOpen = true; },
      close: () => { calls.push('close'); isOpen = false; },
    });
    runCommand(`composer.picker.${picker}`, makeCommandContext(pane, {}) as CommandContext);
    expect(calls).toEqual([called]);
  });
});

// --- sidebar.cursor.open clear-after-open ---
//
// Both activation commands must clear the cursor after dispatching the
// open so the visual highlight does not linger on the previously
// focused row (the user has moved on to the newly opened thread).

describe('sidebar.cursor.open commands', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it('clears the cursor after opening (current pane)', async () => {
    const { setSidebarCursorForTest, getSidebarCursorThreadId, resetSidebarCursorStore } =
      await import('./sidebarCursor.svelte');
    const threads = await import('./threads.svelte');
    threads.prependThread({
      id: 'thread-target',
      title: 'Target',
      provider: 'claude',
      workspacePath: '/tmp',
      projectPath: '/tmp',
      mode: 'chat',
      model: 'claude-sonnet-4-6',
      createdAt: 0,
      updatedAt: 0,
      archived: false,
    });
    const row = document.createElement('div');
    row.setAttribute('data-sidebar-thread-id', 'thread-target');
    document.body.appendChild(row);
    try {
      setSidebarCursorForTest('thread-target');
      const pane = readyPane();
      registerFixtureCommands(pane);

      runCommand('sidebar.cursor.open', makeCommandContext(pane, {}) as CommandContext);

      expect(getSidebarCursorThreadId()).toBeNull();
    } finally {
      row.remove();
      resetSidebarCursorStore();
    }
  });

  it('is gated on sidebarCursorActive so it is unenabled when no cursor exists', async () => {
    const { resetSidebarCursorStore } = await import('./sidebarCursor.svelte');
    resetSidebarCursorStore();
    const pane = readyPane();
    registerFixtureCommands(pane);
    const ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(isCommandEnabled('sidebar.cursor.open', ctx)).toBe(false);
    expect(isCommandEnabled('sidebar.cursor.openInNewPane', ctx)).toBe(false);
  });
});

// --- placeholder command gating ---
//
// `terminal.toggle` / `terminal.new` may run on placeholders and bind to the synthetic
// placeholder id. Diff still requires a materialized row because its backend
// bindings hit persisted thread data.

function placeholderPane(
  paneId = 'placeholder-cmd',
): ReturnType<typeof createThreadPane> {
  const pane = createThreadPane({ paneId });
  const project: Project = {
    id: 'project-placeholder-cmd',
    path: '/tmp/placeholder-cmd',
    name: 'Placeholder',
    sortPosition: 0,
    createdAt: 0,
    updatedAt: 0,
    archived: false,
  };
  pane.startDraftPlaceholder(project, 'chat');
  return pane;
}

describe('thread-bound commands on placeholders', () => {
  beforeEach(() => {
    clearCommandRegistry();
  });

  it.each([
    ['terminal.toggle', 'term-toggle-draft'],
    ['terminal.new', 'term-new-draft'],
  ])('%s on a placeholder opens without creating a thread', (id, paneId) => {
    const pane = placeholderPane(paneId);
    // The shared teardown closes the placeholder, which closes the terminal it opened.
    setBindingMock('CloseThreadTerminals', async () => undefined);
    const create = setBindingMock('CreateThread', async () => {
      throw new Error(`CreateThread must not be called for ${id} on a placeholder`);
    });
    registerFixtureCommands(pane);

    expect(pane.threadId).toBeNull();
    expect(pane.thread?.isDraft).toBe(true);
    expect(pane.showTerminal).toBe(false);

    const ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(ctx.hasActiveThread).toBe(true);
    runCommand(id, ctx);

    expect(create).not.toHaveBeenCalled();
    expect(pane.threadId).toBeNull();
    expect(pane.showTerminal).toBe(true);
  });

  it('terminal.toggle on a real thread does not call CreateThread', async () => {
    const pane = readyPane();
    const create = setBindingMock('CreateThread', async () => {
      throw new Error('CreateThread must not be called when the pane already has a real thread');
    });
    registerFixtureCommands(pane);

    expect(pane.threadId).toBe('thread-1');
    expect(pane.showTerminal).toBe(false);

    runCommand('terminal.toggle', makeCommandContext(pane, {}) as CommandContext);

    await vi.waitFor(() => expect(pane.showTerminal).toBe(true));
    expect(create).not.toHaveBeenCalled();
  });

  it('diff.panel.toggle on a placeholder does not create a thread', () => {
    const pane = placeholderPane('diff-toggle-draft');
    const create = setBindingMock('CreateThread', async () => {
      throw new Error('CreateThread must not be called for diff.panel.toggle on a placeholder');
    });
    registerFixtureCommands(pane);

    expect(pane.threadId).toBeNull();
    expect(pane.showReviewPane).toBe(false);

    runCommand('diff.panel.toggle', makeCommandContext(pane, {}) as CommandContext);

    expect(create).not.toHaveBeenCalled();
    expect(pane.threadId).toBeNull();
    expect(pane.showReviewPane).toBe(false);
  });
});

// --- pane.focusLeft / focusRight: focus-into-terminal ---
//
// Navigating INTO a terminal pane must latch the pane's terminal-focus intent
// so the xterm grabs the keyboard (a terminal has no composer for the editable-
// focus helper to target). Navigating into a chat pane must NOT latch it.
describe('pane navigation into a terminal pane', () => {
  function makeFixtureThread(over: Partial<Thread> = {}): Thread {
    return makeBaseThread({
      id: 'thread-x',
      title: 'T',
      workspacePath: '/w',
      projectPath: '/p',
      projectId: 'p1',
      ...over,
    });
  }

  // main (chat, focused) | right (caller-supplied). focusRight lands on `right`.
  function twoPaneLayout(rightThread: Thread) {
    const left = createThreadPane({ paneId: 'main' });
    left.replaceThread(makeFixtureThread({ id: 'left', mode: 'chat' }));
    const right = createThreadPane({ paneId: 'right' });
    right.replaceThread(rightThread);
    registerPaneForTest('main', left);
    registerPaneForTest('right', right);
    setPaneLayoutItemsForTest([
      { id: 'i-main', paneId: 'main', kind: 'thread', widthPx: 1 },
      { id: 'i-right', paneId: 'right', kind: 'thread', widthPx: 1 },
    ]);
    focusPane('main');
    registerFixtureCommands(left);
    return { left, right };
  }

  beforeEach(() => {
    clearCommandRegistry();
    setMainPaneLayoutForTest();
  });

  it('latches terminal focus when focusRight lands on a terminal pane', () => {
    const { left, right } = twoPaneLayout(makeFixtureThread({ id: 'term', mode: 'terminal' }));
    const ran = runCommand('pane.focusRight', makeCommandContext(left, {}));
    expect(ran).toBe(true);
    // requestTerminalFocus was called → the read-and-clear intent is set.
    expect(right.consumeTerminalFocusRequest()?.current).toBe(true);
  });

  // A side chat and an agent thread host a conversation under the companion
  // pane's own id, with their own composer: typing after the move goes there.
  for (const kind of ['agent-thread', 'side-chat'] as const) {
    it(`carries the caret to the composer of the ${kind} pane focusRight lands on`, () => {
      const left = createThreadPane({ paneId: 'main' });
      left.replaceThread(makeFixtureThread({ id: 'left', mode: 'chat' }));
      const hosted = createThreadPane({ paneId: `${kind}-main` });
      hosted.replaceThread(makeFixtureThread({ id: 'hosted', mode: 'chat' }));
      registerPaneForTest('main', left);
      registerPaneForTest(`${kind}-main`, hosted);
      setPaneLayoutItemsForTest([
        { id: 'i-main', paneId: 'main', kind: 'thread', widthPx: 1 },
        { id: `i-${kind}`, paneId: `${kind}-main`, kind, sourcePaneId: 'main', widthPx: 1 },
      ]);
      focusPane('main');
      registerFixtureCommands(left);
      const leftComposer = mountComposerForPane('main');
      const hostedComposer = mountComposerForPane(`${kind}-main`);
      try {
        leftComposer.textarea.focus();
        runCommand('pane.focusRight', makeCommandContext(left, {}));
        expect(getFocusedPaneId()).toBe(`${kind}-main`);
        expect(document.activeElement).toBe(hostedComposer.textarea);
      } finally {
        leftComposer.cleanup();
        hostedComposer.cleanup();
      }
    });

    // A blocking approval disables the composer; a side chat still
    // preparing has none. The caret must not stay where Enter sends to
    // the pane logical focus left.
    it(`takes the caret out of the pane it left when the ${kind} pane's composer is disabled or absent`, () => {
      const left = createThreadPane({ paneId: 'main' });
      left.replaceThread(makeFixtureThread({ id: 'left', mode: 'chat' }));
      registerPaneForTest('main', left);
      const hosted = createThreadPane({ paneId: `${kind}-main` });
      hosted.replaceThread(makeFixtureThread({ id: 'hosted', mode: 'chat' }));
      registerPaneForTest(`${kind}-main`, hosted);
      setPaneLayoutItemsForTest([
        { id: 'i-main', paneId: 'main', kind: 'thread', widthPx: 1 },
        { id: `i-${kind}`, paneId: `${kind}-main`, kind, sourcePaneId: 'main', widthPx: 1 },
      ]);
      registerFixtureCommands(left);
      const leftComposer = mountComposerForPane('main');
      const hostedComposer = mountComposerForPane(`${kind}-main`);
      const hostedSection = hostedComposer.textarea.parentElement!;
      try {
        hostedComposer.textarea.disabled = true;
        focusPane('main');
        leftComposer.textarea.focus();
        runCommand('pane.focusRight', makeCommandContext(left, {}));
        expect(getFocusedPaneId()).toBe(`${kind}-main`);
        expect(document.activeElement).toBe(hostedSection);

        hostedComposer.textarea.remove();
        focusPane('main');
        leftComposer.textarea.focus();
        runCommand('pane.focusRight', makeCommandContext(left, {}));
        expect(getFocusedPaneId()).toBe(`${kind}-main`);
        expect(document.activeElement).toBe(hostedSection);
      } finally {
        leftComposer.cleanup();
        hostedComposer.cleanup();
      }
    });

    it(`takes the caret out of the pane it left when the ${kind} pane has no registered pane yet`, () => {
      const left = createThreadPane({ paneId: 'main' });
      left.replaceThread(makeFixtureThread({ id: 'left', mode: 'chat' }));
      registerPaneForTest('main', left);
      setPaneLayoutItemsForTest([
        { id: 'i-main', paneId: 'main', kind: 'thread', widthPx: 1 },
        { id: `i-${kind}`, paneId: `${kind}-main`, kind, sourcePaneId: 'main', widthPx: 1 },
      ]);
      focusPane('main');
      registerFixtureCommands(left);
      const leftComposer = mountComposerForPane('main');
      // PaneHost renders the companion's section, with no composer yet.
      const preparing = mountComposerForPane(`${kind}-main`);
      preparing.textarea.remove();
      const section = document.querySelector(`[data-pane-id="${kind}-main"]`);
      try {
        leftComposer.textarea.focus();
        runCommand('pane.focusRight', makeCommandContext(left, {}));
        expect(getFocusedPaneId()).toBe(`${kind}-main`);
        expect(document.activeElement).toBe(section);
      } finally {
        leftComposer.cleanup();
        preparing.cleanup();
      }
    });

    // Mod+W from the composer of the pane it closes: the caret goes to the
    // pane focus falls to, not to <body>, and a caret elsewhere stays.
    it(`pane.close carries a caret typing in the closed ${kind} pane to the pane focus falls to`, () => {
      const left = createThreadPane({ paneId: 'main' });
      left.replaceThread(makeFixtureThread({ id: 'left', mode: 'chat' }));
      registerPaneForTest('main', left);
      setPaneLayoutItemsForTest([{ id: 'i-main', paneId: 'main', kind: 'thread', widthPx: 1 }]);
      const companion = openCompanion('main', kind)!;
      expect(companion.kind).toBe(kind);
      const hosted = createThreadPane({ paneId: companion.paneId });
      hosted.replaceThread(makeFixtureThread({ id: 'hosted', mode: kind === 'side-chat' ? 'scratch' : 'chat' }));
      registerPaneForTest(companion.paneId, hosted);
      // A side chat's close deletes its fork.
      const discard = setBindingMock('DiscardSideChat', async () => ({}));
      registerFixtureCommands(left);
      const leftComposer = mountComposerForPane('main');
      const hostedComposer = mountComposerForPane(companion.paneId);
      try {
        focusPane(companion.paneId);
        hostedComposer.textarea.focus();
        runCommand('pane.close', makeCommandContext(left, {}));
        expect(companionForSource('main', kind)).toBeNull();
        expect(discard.mock.calls).toEqual(kind === 'side-chat' ? [['hosted']] : []);
        expect(getFocusedPaneId()).toBe('main');
        expect(document.activeElement).toBe(leftComposer.textarea);
      } finally {
        leftComposer.cleanup();
        hostedComposer.cleanup();
      }
    });
  }

  it('does not latch terminal focus when focusRight lands on a chat pane', () => {
    const { left, right } = twoPaneLayout(makeFixtureThread({ id: 'chat2', mode: 'chat' }));
    runCommand('pane.focusRight', makeCommandContext(left, {}));
    expect(right.consumeTerminalFocusRequest()).toBeNull();
  });

  it('pane.togglePromoted promotes the focused pane, restores it on the second run, and is off under compact', () => {
    const { left } = twoPaneLayout(makeFixtureThread({ id: 'chat2', mode: 'chat' }));
    focusPane('right');
    expect(runCommand('pane.togglePromoted', makeCommandContext(left, {}))).toBe(true);
    expect(getPromotedPaneId()).toBe('right');
    expect(getFocusedPaneId()).toBe('right');
    runCommand('pane.togglePromoted', makeCommandContext(left, {}));
    expect(getPromotedPaneId()).toBeNull();

    setCompactLayoutForTest(true);
    try {
      expect(isCommandEnabled('pane.togglePromoted', makeCommandContext(left, {}))).toBe(false);
    } finally {
      setCompactLayoutForTest(false);
    }
    expect(TERMINAL_ESCAPE_COMMAND_IDS.has('pane.togglePromoted')).toBe(true);
  });

  it('every TERMINAL_ESCAPE_COMMAND_IDS entry is a registered builtin command', () => {
    // The terminal key handler lets exactly these ids bubble out of a focused
    // xterm: PANE_NAV_COMMAND_IDS (which the Go un-gated alt-chord defaults
    // also key off), terminal.refresh, promotion and tab management. If one
    // were renamed in builtinCommands without updating its set (or vice versa),
    // its chord would silently fall back to the PTY — pin the sets to the
    // registry so drift fails.
    expect([...PANE_NAV_COMMAND_IDS].filter((id) => !TERMINAL_ESCAPE_COMMAND_IDS.has(id))).toEqual([]);
    registerFixtureCommands(createThreadPane({ paneId: 'reg' }));
    const missing = [...TERMINAL_ESCAPE_COMMAND_IDS].filter((id) => !getCommand(id));
    expect(missing).toEqual([]);
  });

  it('terminal.refresh nudges the focused pane\'s active terminal via RefreshTerminal', async () => {
    registerFixtureCommands(createThreadPane({ paneId: 'reg' }));

    // Seed the focused pane's terminal state under the same key the surface uses
    // (pane id here, since the bare pane has no thread) with TWO tabs, then make
    // the first one active. addTab activates the last-added tab, so selecting
    // term-1 here proves refresh targets the *active* terminal, not "the only
    // tab" or "the last tab".
    const pane = createThreadPane({ paneId: 'term-pane' });
    const state = getThreadTerminalState(pane.threadId ?? pane.paneId);
    const seedTab = (terminalID: string) =>
      state.addTab({
        terminalID,
        threadID: 'thread-x',
        shell: '/bin/bash',
        cwd: '/tmp',
        rows: 24,
        cols: 80,
        pid: 1,
        startedAt: 0,
        running: true,
        exitCode: 0,
        exitReason: '',
      });
    seedTab('term-1');
    seedTab('term-2');
    state.setActive('term-1');
    expect(state.activeTerminalID).toBe('term-1');

    let refreshedID: string | null = null;
    setBindingMock('RefreshTerminal', async (id: unknown) => {
      refreshedID = id as string;
    });

    getCommand('terminal.refresh')!.run(makeCommandContext(pane, {}));
    await Promise.resolve();

    expect(refreshedID).toBe('term-1');
  });

  it('terminal.refresh is a no-op when the focused pane has no terminal open', () => {
    registerFixtureCommands(createThreadPane({ paneId: 'reg' }));

    const pane = createThreadPane({ paneId: 'empty-pane' });
    let called = false;
    setBindingMock('RefreshTerminal', async () => {
      called = true;
    });

    getCommand('terminal.refresh')!.run(makeCommandContext(pane, {}));
    expect(called).toBe(false);
  });
});

// --- sidebar.toggle + the sidebar-relative command guard (t3 7.2) ---
//
// Collapsing unmounts the sidebar's rendered tree, which is what
// `getVisibleSidebarThreadIds` walks and what the search input lives
// in. Commands that target either must bring the sidebar back rather
// than act on rows nobody can see.

describe('sidebar.toggle command', () => {
  function register(hooks: Partial<BuiltinHooks> = {}): void {
    registerBuiltinCommands(makeBuiltinHooks(hooks));
  }

  beforeEach(() => {
    clearCommandRegistry();
    resetSidebarCursorStore();
  });

  it('is registered and toggles the collapsed state both ways', () => {
    register();
    expect(getCommand('sidebar.toggle')).toBeDefined();
    const ctx = makeCommandContext(null, {}) as CommandContext;

    expect(isSidebarRail()).toBe(false);
    runCommand('sidebar.toggle', ctx);
    expect(isSidebarRail()).toBe(true);
    runCommand('sidebar.toggle', ctx);
    expect(isSidebarRail()).toBe(false);
  });

  it('is enabled with no thread open — the sidebar is app chrome', () => {
    register();
    expect(isCommandEnabled('sidebar.toggle', makeCommandContext(null, {}) as CommandContext))
      .toBe(true);
  });

  it.each(['sidebar.focus-search', 'search.threads'])('%s on the rail opens the peek before focusing, and leaves the rail choice alone', async (id) => {
    let focusCount = 0;
    let presentationAtFocus: string | null = null;
    register({
      focusThreadSearch: () => {
        focusCount += 1;
        presentationAtFocus = sidebarPresentation();
      },
    });
    setSidebarRail(true);

    runCommand(id, makeCommandContext(null, {}) as CommandContext);
    expect(focusCount).toBe(0); // deferred until the peek has mounted
    await tick();
    expect(focusCount).toBe(1);
    expect(presentationAtFocus).toBe('peek');
    expect(appStorageGet('sidebar:collapsed')).toBe('1');
  });

  it('stepping the sidebar cursor from the rail delegates to the rail navigator without docking', () => {
    register();
    const steps: Array<{ kind: 'tile' | 'cursor'; delta: -1 | 1; fallback?: string | null }> = [];
    const release = registerSidebarRailNavigator({
      stepTile: (delta) => steps.push({ kind: 'tile', delta }),
      jumpTile: () => {},
      stepCursor: (delta, fallback) => steps.push({ kind: 'cursor', delta, fallback }),
    });
    try {
      setSidebarRail(true);
      runCommand('sidebar.cursor.down', makeCommandContext(null, {}) as CommandContext);
      runCommand('sidebar.cursor.up', makeCommandContext(null, {}) as CommandContext);
      expect(sidebarPresentation()).toBe('rail');
      expect(steps).toEqual([
        { kind: 'cursor', delta: 1, fallback: null },
        { kind: 'cursor', delta: -1, fallback: null },
      ]);
    } finally {
      release();
    }
  });

  it.each(['wide', 'narrow'] as const)('stepping the sidebar cursor from an open peek delegates without docking (%s window)', (width) => {
    register();
    const calls: Array<{ delta: -1 | 1; fallback: string | null }> = [];
    const release = registerSidebarRailNavigator({
      stepTile: () => {},
      jumpTile: () => {},
      stepCursor: (delta, fallback) => calls.push({ delta, fallback }),
    });
    try {
      setAppShellWidth(width === 'wide' ? 1600 : 600);
      if (width === 'wide') setSidebarRail(true);
      expect(isSidebarNarrow()).toBe(width === 'narrow');
      openSidebarPeek();
      expect(sidebarPresentation()).toBe('peek');
      runCommand('sidebar.cursor.down', makeCommandContext(null, {}) as CommandContext);
      expect(sidebarPresentation()).toBe('peek');
      expect(calls).toEqual([{ delta: 1, fallback: null }]);
    } finally {
      release();
    }
  });

  it('registers sidebar.rail.next, sidebar.rail.previous, and thread.nextAttention as modal- and overlay-gated terminal-escape commands', () => {
    const attentionCalls: unknown[] = [];
    register({ requestNextAttention: (pane) => attentionCalls.push(pane) });
    const tileSteps: number[] = [];
    const tileJumps: number[] = [];
    const release = registerSidebarRailNavigator({
      stepTile: (delta) => tileSteps.push(delta),
      jumpTile: (index) => tileJumps.push(index),
      stepCursor: () => {},
    });
    try {
      for (const id of ['sidebar.rail.next', 'sidebar.rail.previous', 'thread.nextAttention']) {
        const cmd = getCommand(id);
        expect(cmd, id).toBeDefined();
        expect(cmd?.editableReachable, id).toBe(true);
        expect(TERMINAL_ESCAPE_COMMAND_IDS.has(id), id).toBe(true);
        expect(PANE_NAV_COMMAND_IDS.has(id), id).toBe(false);
        expect(isCommandEnabled(id, makeCommandContext(null, { anyModalOpen: false, overlayOpen: false }) as CommandContext), id).toBe(true);
        expect(isCommandEnabled(id, makeCommandContext(null, { anyModalOpen: true }) as CommandContext), id).toBe(false);
        expect(isCommandEnabled(id, makeCommandContext(null, { overlayOpen: true }) as CommandContext), id).toBe(false);
      }
      // Direct rail jumps 0..9 are editable-reachable, modal/overlay-gated, and yield to terminals.
      for (let i = 0; i <= 9; i += 1) {
        const id = `sidebar.rail.jump.${i}`;
        const cmd = getCommand(id);
        expect(cmd, id).toBeDefined();
        expect(cmd?.editableReachable, id).toBe(true);
        expect(TERMINAL_ESCAPE_COMMAND_IDS.has(id), id).toBe(false);
        expect(isCommandEnabled(id, makeCommandContext(null, { anyModalOpen: false, overlayOpen: false }) as CommandContext), id).toBe(true);
        expect(isCommandEnabled(id, makeCommandContext(null, { anyModalOpen: true }) as CommandContext), id).toBe(false);
        expect(isCommandEnabled(id, makeCommandContext(null, { overlayOpen: true }) as CommandContext), id).toBe(false);
        runCommand(id, makeCommandContext(null, {}) as CommandContext);
      }
      expect(tileJumps).toEqual([0, 1, 2, 3, 4, 5, 6, 7, 8, 9]);
      // Cursor stepping is also blocked while an overlay/modal is open.
      for (const id of ['sidebar.cursor.down', 'sidebar.cursor.up']) {
        expect(isCommandEnabled(id, makeCommandContext(null, { overlayOpen: true }) as CommandContext), id).toBe(false);
        expect(isCommandEnabled(id, makeCommandContext(null, { anyModalOpen: true }) as CommandContext), id).toBe(false);
      }
      runCommand('sidebar.rail.next', makeCommandContext(null, {}) as CommandContext);
      runCommand('sidebar.rail.previous', makeCommandContext(null, {}) as CommandContext);
      runCommand('thread.nextAttention', makeCommandContext(null, {}) as CommandContext);
      expect(tileSteps).toEqual([1, -1]);
      expect(attentionCalls).toEqual([null]);
    } finally {
      release();
    }
  });

  it('sidebar.focus-search from an open peek focuses at once and keeps the peek', () => {
    let focusCount = 0;
    register({ focusThreadSearch: () => { focusCount += 1; } });
    setSidebarRail(true);
    openSidebarPeek();
    runCommand('sidebar.focus-search', makeCommandContext(null, {}) as CommandContext);
    expect(focusCount).toBe(1);
    expect(sidebarPresentation()).toBe('peek');
  });

  it('sidebar.focus-search from a peek at one project opens the whole sidebar, which has the search', async () => {
    let peekAtFocus: string | undefined;
    register({ focusThreadSearch: () => { peekAtFocus = getSidebarPeek()?.kind; } });
    setSidebarRail(true);
    openSidebarPeek({ kind: 'project', rowKey: 'one' });
    runCommand('sidebar.focus-search', makeCommandContext(null, {}) as CommandContext);
    expect(peekAtFocus).toBeUndefined();
    await tick();
    expect(peekAtFocus).toBe('all');
  });

  it('sidebar.focus-search stays synchronous when already expanded', () => {
    let focusCount = 0;
    register({ focusThreadSearch: () => { focusCount += 1; } });
    runCommand('sidebar.focus-search', makeCommandContext(null, {}) as CommandContext);
    expect(focusCount).toBe(1);
  });

  it('thread.jump.N asks for the Nth pin and leaves a collapsed sidebar collapsed', async () => {
    const jumps: number[] = [];
    register({ requestThreadJump: (index) => jumps.push(index) });
    setSidebarRail(true);

    runCommand('thread.jump.3', makeCommandContext(null, {}) as CommandContext);
    expect(jumps).toEqual([3]);
    await tick();
    expect(jumps).toEqual([3]);
    expect(isSidebarRail()).toBe(true);
  });

  it.each([
    { kind: 'project', rowKey: 'other' },
    { kind: 'assistants' },
  ] as const)('sidebar cursor activate chords require a rendered row, scoped permission, and no overlay ($kind)', (part) => {
    register();
    const row = document.createElement('div');
    row.setAttribute('data-sidebar-thread-id', 'thread-9');
    document.body.appendChild(row);
    try {
      setSidebarCursorForTest('thread-9');
      const enabled = (extra: Partial<CommandContext['flags']> = {}) => ['sidebar.cursor.open', 'sidebar.cursor.openInNewPane']
        .map((id) => isCommandEnabled(id, makeCommandContext(null, extra) as CommandContext));
      setSidebarRail(true);
      openSidebarPeek(part);
      expect(sidebarPresentation()).toBe('peek');
      expect(enabled()).toEqual([false, false]);
      // Cursor scoped to this peek activates cleanly when its row is rendered.
      setSidebarCursorForTest('thread-9', part);
      expect(enabled()).toEqual([true, true]);
      // Behind an overlay/dialog: inert.
      expect(enabled({ overlayOpen: true })).toEqual([false, false]);
      // Held alive for an open dialog: inert again.
      keepSidebarPeek(part);
      expect(enabled()).toEqual([false, false]);
      keepSidebarPeek(null);
      // The whole sidebar shows its list, and the cursor in it.
      openSidebarPeek();
      expect(enabled()).toEqual([true, true]);
      // Row hidden (e.g. folded project or search filter): inert even in full peek/docked.
      row.remove();
      expect(enabled()).toEqual([false, false]);
    } finally {
      row.remove();
    }
  });

  it('sidebar cursor activate chords go inert while the sidebar is hidden', () => {
    register();
    const row = document.createElement('div');
    row.setAttribute('data-sidebar-thread-id', 'thread-9');
    document.body.appendChild(row);
    try {
      setSidebarCursorForTest('thread-9');
      expect(
        (makeCommandContext(null, {}) as CommandContext).flags.sidebarCursorActive,
      ).toBe(true);

      setSidebarRail(true);
      expect(
        (makeCommandContext(null, {}) as CommandContext).flags.sidebarCursorActive,
      ).toBe(false);

      // Expanding hands the cursor back when its row is rendered.
      setSidebarRail(false);
      expect(
        (makeCommandContext(null, {}) as CommandContext).flags.sidebarCursorActive,
      ).toBe(true);
    } finally {
      row.remove();
    }
  });
});

// --- settings.open / settings.close wiring ---
//
// Settings moved from a PaneHost globalSurface to a layered overlay, which is
// what gave it an Esc close at all. The chord is `esc` gated on `settingsOpen`
// (internal/keybindings Defaults), so the gate and the editable-target opt-in
// are the two properties that decide whether Esc actually works.

describe('settings commands', () => {
  beforeEach(() => {
    clearCommandRegistry();
    setPaneLayoutItemsForTest([]);
    registerBuiltinCommands(makeBuiltinHooks());
  });

  afterEach(() => {
    setMainPaneLayoutForTest();
  });

  it('opens the settings overlay on its General tab', () => {
    expect(runCommand('settings.open', makeCommandContext(null, {}) as CommandContext)).toBe(true);
    expect(isSettingsOpen()).toBe(true);
    expect(getSettingsSection()).toBe('theme');
  });

  // `settingsOpen` is DERIVED in makeCommandContext, not supplied by the
  // caller: `settings.close` is gated on it, so a builder that forgot to pass
  // it would leave Esc silently inert on an open surface.
  it('derives settingsOpen from the store and gates settings.close on it', () => {
    const closedCtx = makeCommandContext(null, {}) as CommandContext;
    expect(closedCtx.flags.settingsOpen).toBe(false);
    expect(isCommandEnabled('settings.close', closedCtx)).toBe(false);
    expect(runCommand('settings.close', closedCtx)).toBe(false);

    openSettingsOverlay('theme');
    const openCtx = makeCommandContext(null, {}) as CommandContext;
    expect(openCtx.flags.settingsOpen).toBe(true);
    expect(isCommandEnabled('settings.close', openCtx)).toBe(true);

    expect(runCommand('settings.close', openCtx)).toBe(true);
    expect(isSettingsOpen()).toBe(false);
  });

  // Settings is mostly text fields; App.svelte only dispatches editable-target
  // chords for editableReachable commands, so without the flag Esc would be
  // inert from inside every input on the surface.
  it('keeps settings.close reachable from a focused text field', () => {
    expect(getCommand('settings.close')?.editableReachable).toBe(true);
  });

  // Settings is a layer over the pane strip; a tool pane is IN the strip. A
  // tool opened under settings would be invisible, so opening one closes
  // settings (armed by the settings store at module init). Settings opening
  // over a tool pane leaves the pane where it is.
  it('closes settings when a tool pane opens, and keeps the pane under settings', () => {
    openSettingsOverlay('theme');
    runCommand('workflows.toggle', makeCommandContext(null, {}) as CommandContext);
    expect(isToolOpen('workflows')).toBe(true);
    expect(isSettingsOpen()).toBe(false);

    runCommand('settings.open', makeCommandContext(null, {}) as CommandContext);
    expect(isSettingsOpen()).toBe(true);
    expect(isToolOpen('workflows')).toBe(true);
  });
});

// --- tool pane flags ---
//
// The workflows chords gate on the RAW focused pane being the workflows pane,
// and its surface-dismissal Escape additionally on `toolDetailOpen`. Derived
// in makeCommandContext so every builder sees one answer.
describe('tool pane command flags', () => {
  beforeEach(() => {
    clearCommandRegistry();
    setPaneLayoutItemsForTest([]);
  });

  afterEach(() => {
    setMainPaneLayoutForTest();
  });

  it('derives tool focus and the detail step from the focused pane', () => {
    let flags = makeCommandContext(null, {}).flags;
    expect(flags.toolPaneFocused).toBe(false);
    expect(flags.workflowsPaneFocused).toBe(false);
    expect(flags.toolDetailOpen).toBe(false);

    openTool('workflows');
    flags = makeCommandContext(null, {}).flags;
    expect(flags.toolPaneFocused).toBe(true);
    expect(flags.workflowsPaneFocused).toBe(true);
    expect(flags.toolDetailOpen).toBe(false);
    expect(flags.workflowsRunDetail).toBe(false);

    pushWorkflowRunDetail('run-1');
    flags = makeCommandContext(null, {}).flags;
    expect(flags.toolDetailOpen).toBe(true);
    expect(flags.workflowsRunDetail).toBe(true);

    // Another tool focused: the workflows chords and its detail step go quiet.
    openTool('pulls', { newPane: true });
    flags = makeCommandContext(null, {}).flags;
    expect(flags.toolPaneFocused).toBe(true);
    expect(flags.workflowsPaneFocused).toBe(false);
    expect(flags.toolDetailOpen).toBe(false);
    expect(flags.workflowsRunDetail).toBe(false);
  });

  // Settings opened over a run detail owns Escape, Back and the bare keys:
  // the detail behind it is neither stepped back nor driven.
  it('a tool pane surface yields to an overlay above it', () => {
    registerBuiltinCommands(makeBuiltinHooks());
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
    openTool('workflows');
    pushWorkflowRunDetail('run-1');
    openSettingsOverlay('theme');
    const release = registerAirspaceSurface(document.createElement('div'));
    const ctx = makeCommandContext(null, {}) as CommandContext;
    expect(ctx.flags.workflowsRunDetail).toBe(false);
    expect(isCommandEnabled('workflows.escape', ctx)).toBe(false);
    const escape = new KeyboardEvent('keydown', { key: 'Escape', code: 'Escape' });
    expect(dispatchKey(escape, ctx, { isMac: false })).toBe(true);
    expect(isSettingsOpen()).toBe(false);
    expect(getWorkflowsOverlayTop().level).toBe('run');
    release();
    resetKeybindingsStore();
    resetAirspaceForTest();
  });
});

// --- sound.toggleMute ---
//
// The palette + alt+shift+m half of the quick mute. `notificationSoundsEnabled`
// is device tier: the command silences THIS screen's cue and leaves the
// notifications, and every other device, alone.

describe('sound.toggleMute command', () => {
  beforeEach(() => {
    clearCommandRegistry();
    registerBuiltinCommands(makeBuiltinHooks());
  });

  afterEach(() => {
    resetToLocalPage();
  });

  it('flips the sound setting in both directions', () => {
    const ctx = makeCommandContext(null, {}) as CommandContext;
    expect(getSettings().notificationSoundsEnabled).toBe(true);

    expect(runCommand('sound.toggleMute', ctx)).toBe(true);
    expect(getSettings().notificationSoundsEnabled).toBe(false);

    expect(runCommand('sound.toggleMute', ctx)).toBe(true);
    expect(getSettings().notificationSoundsEnabled).toBe(true);
  });

  // alt+shift+m is a mid-sentence press, and App.svelte only dispatches
  // editable-target chords for editableReachable commands.
  it('stays reachable from a focused text field', () => {
    expect(getCommand('sound.toggleMute')?.editableReachable).toBe(true);
  });

  // The key is device tier, so it needs no host presence and no grant: a
  // view-only device owns its own speaker and keeps the command.
  it('stays enabled with no thread and for a view-only session', async () => {
    expect(isCommandEnabled('sound.toggleMute', makeCommandContext(null, {}) as CommandContext)).toBe(true);
    await pairViewOnly();
    expect(isCommandEnabled('sound.toggleMute', makeCommandContext(null, {}) as CommandContext)).toBe(true);
  });
});

// Compact shows one thread pane. The two commands that open a second one
// are disabled there, so Back from a thread always reaches the list.
describe('compact-gated commands', () => {
  beforeEach(() => {
    clearCommandRegistry();
    registerBuiltinCommands(makeBuiltinHooks());
  });
  afterEach(() => {
    setCompactLayoutForTest(false);
    resetSidebarCursorStore();
  });

  it('disables the new-pane commands under the compact layout only', () => {
    const pane = readyPane();
    const row = document.createElement('div');
    row.setAttribute('data-sidebar-thread-id', 'thread-1');
    document.body.appendChild(row);
    try {
      setSidebarCursorForTest('thread-1');
      const desktop = makeCommandContext(pane, {}) as CommandContext;
      expect(desktop.flags.compactLayout).toBe(false);
      expect(isCommandEnabled('thread.newPane', desktop)).toBe(true);
      expect(isCommandEnabled('sidebar.cursor.openInNewPane', desktop)).toBe(true);

      setCompactLayoutForTest(true);
      const compact = makeCommandContext(pane, {}) as CommandContext;
      expect(compact.flags.compactLayout).toBe(true);
      expect(isCommandEnabled('thread.newPane', compact)).toBe(false);
      expect(isCommandEnabled('sidebar.cursor.openInNewPane', compact)).toBe(false);
      // The single-pane siblings stay available.
      expect(isCommandEnabled('thread.new', compact)).toBe(true);
      expect(isCommandEnabled('sidebar.cursor.open', compact)).toBe(true);
    } finally {
      row.remove();
    }
  });

  // The list screen shows no pane, and the thread screen only the one its
  // strip shows: pane.close closes that one, whichever pane holds focus.
  it('closes the pane the screen shows, and none on the compact list', () => {
    const pane = readyPane();
    registerPaneForTest('a', pane);
    setPaneLayoutItemsForTest([{ id: 'a', paneId: 'a', kind: 'thread', widthPx: 640 }]);
    const plan = openCompanion('a', 'plan')!;
    focusPane('a');
    expect(isCommandEnabled('pane.close', makeCommandContext(pane, {}) as CommandContext)).toBe(true);

    setCompactLayoutForTest(true);
    expect(getCompactScreen()).toBe('list');
    const onList = makeCommandContext(pane, {}) as CommandContext;
    expect(onList.flags.noPaneTarget).toBe(true);
    expect(isCommandEnabled('pane.close', onList)).toBe(false);
    expect(isCompanionOpen('a', 'plan')).toBe(true);

    // Focus stays on the source; the screen shows the plan.
    showCompactThread();
    noteCompactPaneShown(plan.paneId);
    expect(runCommand('pane.close', makeCommandContext(pane, {}) as CommandContext)).toBe(true);
    expect(isCompanionOpen('a', 'plan')).toBe(false);
    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['a']);
  });

  // Focus a browser on the desktop, then the compact list covers it: the
  // close chord is not the browser's, nor any pane's.
  it('sends neither a tab close nor a pane close from the compact list while a browser holds focus', async () => {
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
    const pane = readyPane();
    registerPaneForTest('a', pane);
    // A pane registered here composes no watched set; the browser keeps
    // state only for the threads one names.
    refreshWatchedThreads();
    setPaneLayoutItemsForTest([{ id: 'a', paneId: 'a', kind: 'thread', widthPx: 640 }]);
    const browser = openCompanion('a', 'browser')!;
    applyBrowserCompanionState({
      kind: 'state', threadId: 'thread-1', activePageId: 'p1', visible: true, seq: 1,
      pages: [{ id: 'p1', url: 'https://example.test/', title: 'P1', canGoBack: false, canGoForward: false }],
    });
    const attached = await attachBrowserPaneForTest('thread-1', 'mount-1');
    const act = setBindingMock('BrowserCompanionDo', vi.fn(async () => ({ kind: 'state', threadId: 'thread-1', seq: 2, pages: [] })));
    const close = () => dispatchKey(new KeyboardEvent('keydown', { key: 'w', ctrlKey: true, cancelable: true }), makeCommandContext(pane, {}) as CommandContext, { isMac: false });
    focusPane(browser.paneId);

    setCompactLayoutForTest(true);
    expect(close()).toBe(false);
    expect(act).not.toHaveBeenCalled();
    expect(isCompanionOpen('a', 'browser')).toBe(true);
    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['a', browser.paneId]);

    // The same chord on the desktop closes the browser's tab.
    setCompactLayoutForTest(false);
    expect(close()).toBe(true);
    expect(act).toHaveBeenCalledWith('thread-1', expect.objectContaining({ kind: 'close', pageId: 'p1', mount: 'mount-1' }));
    attached.release();
    resetKeybindingsStore();
  });

  // Before its attach answers a browser pane shows its tabs but has no
  // place in its mount's order: Mod+W is not taken, closing neither a tab
  // nor the pane, and is the browser's once the attach answers.
  it('leaves Mod+W untaken on a browser pane whose attach has not answered', async () => {
    setKeybindingsForTest([...KEYBINDING_DEFAULTS]);
    const pane = readyPane();
    registerPaneForTest('a', pane);
    // A pane registered here composes no watched set; the browser keeps
    // state only for the threads one names.
    refreshWatchedThreads();
    setPaneLayoutItemsForTest([{ id: 'a', paneId: 'a', kind: 'thread', widthPx: 640 }]);
    const browser = openCompanion('a', 'browser')!;
    applyBrowserCompanionState({
      kind: 'state', threadId: 'thread-1', activePageId: 'p1', visible: true, seq: 1,
      pages: [{ id: 'p1', url: 'https://example.test/', title: 'P1', canGoBack: false, canGoForward: false }],
    });
    const act = setBindingMock('BrowserCompanionDo', vi.fn(async () => ({ kind: 'state', threadId: 'thread-1', seq: 2, pages: [] })));
    focusPane(browser.paneId);
    const chord = new KeyboardEvent('keydown', { key: 'w', ctrlKey: true, cancelable: true });
    expect(dispatchKey(chord, makeCommandContext(pane, {}) as CommandContext, { isMac: false })).toBe(false);
    expect(chord.defaultPrevented).toBe(false);
    expect(act).not.toHaveBeenCalled();
    expect(isCompanionOpen('a', 'browser')).toBe(true);

    const attached = await attachBrowserPaneForTest('thread-1', 'mount-1');
    expect(dispatchKey(new KeyboardEvent('keydown', { key: 'w', ctrlKey: true, cancelable: true }), makeCommandContext(pane, {}) as CommandContext, { isMac: false })).toBe(true);
    expect(act).toHaveBeenCalledWith('thread-1', expect.objectContaining({ kind: 'close', pageId: 'p1', mount: 'mount-1' }));

    // Mod+W pressed in page p1 reaches the window after the user switched
    // to p2: the close names p1, the page the keys were pressed in.
    applyBrowserCompanionState({
      kind: 'state', threadId: 'thread-1', activePageId: 'p2', visible: true, seq: 3,
      pages: ['p1', 'p2'].map((id) => ({ id, url: `https://example.test/${id}`, title: id, canGoBack: false, canGoForward: false })),
    });
    const dispatcher = (event: KeyboardEvent): void => {
      dispatchKey(event, makeCommandContext(pane, {}) as CommandContext, { isMac: false });
    };
    window.addEventListener('keydown', dispatcher);
    try {
      applyBrowserCompanionState({ kind: 'accelerator', threadId: 'thread-1', mount: 'mount-1', pageId: 'p1', accelerator: { key: 'w', ctrl: true } } as never);
    } finally {
      window.removeEventListener('keydown', dispatcher);
    }
    expect(act).toHaveBeenLastCalledWith('thread-1', expect.objectContaining({ kind: 'close', pageId: 'p1', mount: 'mount-1' }));
    attached.release();
    resetKeybindingsStore();
  });

  // A promoted pane covers the strip: the keyboard's pane is the one shown.
  it('closes the promoted pane on the desktop while focus is on one it covers', () => {
    const pane = readyPane();
    registerPaneForTest('a', pane);
    setPaneLayoutItemsForTest([{ id: 'a', paneId: 'a', kind: 'thread', widthPx: 640 }]);
    const plan = openCompanion('a', 'plan')!;
    expect(promotePane(plan.paneId)).toBe(true);
    focusPane('a');
    expect(runCommand('pane.close', makeCommandContext(pane, {}) as CommandContext)).toBe(true);
    expect(isCompanionOpen('a', 'plan')).toBe(false);
    expect(getPaneLayoutItems().map((item) => item.paneId)).toEqual(['a']);
  });
});

// Capability gating: a command whose RPCs ride an execute-tier scope is
// DISABLED without the grant — absent from the palette, chord falling
// through — rather than running and reporting a refusal.
describe('capability-gated commands', () => {
  beforeEach(() => {
    registerBuiltinCommands(makeBuiltinHooks());
  });
  afterEach(() => {
    resetToLocalPage();
  });

  it('enables the create/git/terminal commands on the local page', () => {
    const pane = readyPane();
    const ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(isCommandEnabled('thread.new', ctx)).toBe(true);
    expect(isCommandEnabled('thread.delete', ctx)).toBe(true);
    expect(isCommandEnabled('git.push', ctx)).toBe(true);
    expect(isCommandEnabled('terminal.new', ctx)).toBe(true);
  });

  it('disables them for a view-only session', async () => {
    await pairViewOnly();
    const pane = readyPane();
    const ctx = makeCommandContext(pane, {}) as CommandContext;
    expect(ctx.flags.threadsOperate).toBe(false);
    expect(ctx.flags.gitOperate).toBe(false);
    expect(ctx.flags.terminalOperate).toBe(false);
    expect(isCommandEnabled('thread.new', ctx)).toBe(false);
    expect(isCommandEnabled('thread.newPane', ctx)).toBe(false);
    expect(isCommandEnabled('thread.delete', ctx)).toBe(false);
    expect(isCommandEnabled('thread.fork', ctx)).toBe(false);
    expect(isCommandEnabled('git.commit', ctx)).toBe(false);
    expect(isCommandEnabled('git.push', ctx)).toBe(false);
    expect(isCommandEnabled('git.openPR', ctx)).toBe(false);
    expect(isCommandEnabled('terminal.new', ctx)).toBe(false);
    expect(isCommandEnabled('terminal.toggle', ctx)).toBe(false);
  });

  // The xterm escape predicate evaluates `when` against a synthetic context
  // carrying only terminalFocus, so a capability term on a tab command would
  // trap the chord in the PTY for everybody. terminal.newPane keeps its
  // escape arm un-gated for the same reason.
  it('keeps the terminal-escape commands enabled under the focused-only context', () => {
    const focusedOnly = { flags: { terminalFocus: true } } as unknown as CommandContext;
    for (const id of TERMINAL_ESCAPE_COMMAND_IDS) {
      expect(isCommandEnabled(id, focusedOnly)).toBe(true);
    }
  });
});
