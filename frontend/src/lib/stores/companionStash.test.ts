// stores/companionStash.test.ts
//
// Companions belong to their thread, per client: a pane leaving a thread
// hides them, the thread's next mount reopens them, an explicit close
// forgets them, and a deleted thread takes them with it. Exercised through
// the real pane registry, so the leave edges (switch, close) and the mount
// observer are the production ones.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { agentScopeForPane, agentStateForPane, openAgentCompanion } from './agentPane.svelte';
import { appStorageGet, appStorageSet } from './appStorage';
import {
  closeCompanion,
  getCompanionPane,
  isCompanionOpen,
  openCompanion,
} from './companionPanes.svelte';
import { stashCompanions } from './companionStash';
import { draftPlaceholderId } from '../utils/draftPlaceholderId';
import { onPaneReveal } from './uiChannels';
import { getPaneLayoutItems, setMainPaneLayoutForTest, setPaneLayoutItemsForTest } from './paneLayout.svelte';
import {
  closePanesShowingThread,
  createPane,
  destroyPane,
  focusPane,
  getFocusedPaneId,
  getPane,
  openThreadInNewPane,
  openThreadInPane,
} from './panes.svelte';
import { keepSideChat, openSideChat } from './sideChat';
import { getThreadById, listThread, removeThread, replaceAllThreads } from './threads.svelte';
import { getToasts } from './toast.svelte';
import type { Thread } from '../types/models';
import { TransportError } from '../transport/wsClient';
import { installPaneMocks, makeThread } from '../../test/helpers/chat';
import { getBindingMock, setBindingMock } from '../../test/mocks/bindings-app';

const A = makeThread({ id: 'thread-a', title: 'A' });
const B = makeThread({ id: 'thread-b', title: 'B' });
const SIDE = makeThread({ id: 'side-1', title: 'Side chat: A', mode: 'scratch' });

function paneIds(): string[] {
  return getPaneLayoutItems().map((item) => item.paneId);
}

function widthOf(paneId: string): number | undefined {
  return getPaneLayoutItems().find((item) => item.paneId === paneId)?.widthPx;
}

function setWidth(paneId: string, widthPx: number): void {
  setPaneLayoutItemsForTest(
    getPaneLayoutItems().map((item) => (item.paneId === paneId ? { ...item, widthPx } : item)),
  );
}

async function mountMain(thread: Thread): Promise<void> {
  await openThreadInPane(thread, 'main');
}

/** A side chat as openSideChat leaves it: a companion pane showing its fork. */
async function openSideChatOn(sourcePaneId: string, thread: Thread = SIDE): Promise<string> {
  const companion = openCompanion(sourcePaneId, 'side-chat');
  if (!companion) throw new Error('side chat did not open');
  await openThreadInPane(thread, createPane(companion.paneId));
  return companion.paneId;
}

beforeEach(() => {
  setMainPaneLayoutForTest();
  installPaneMocks();
  replaceAllThreads([A, B]);
  setBindingMock('DiscardSideChat', async () => ({}));
  setBindingMock('GetThread', async (id: unknown) => (id === SIDE.id ? SIDE : null));
  setPaneLayoutItemsForTest([{ id: 'main', paneId: 'main', kind: 'thread', widthPx: 600 }]);
  createPane('main');
});

afterEach(() => {
  setMainPaneLayoutForTest();
  replaceAllThreads([]);
});

describe('companion stash', () => {
  it('hides companions when the pane switches away and reopens them as they were', async () => {
    await mountMain(A);
    openCompanion('main', 'plan');
    openCompanion('main', 'review');
    setWidth('review-main', 720);
    openAgentCompanion('main', A.id, 'launch-1', 'reviewer');
    agentStateForPane('main', A.id).pushScope('launch-2', 'angle-b');
    expect(paneIds()).toEqual(['main', 'plan-main', 'review-main', 'agent-main']);

    await mountMain(B);
    expect(paneIds()).toEqual(['main']);

    // They reopen without revealing them or moving focus.
    const revealed: string[] = [];
    const onReveal = (paneId: string) => {
      revealed.push(paneId);
    };
    const offReveal = onPaneReveal(onReveal);
    try {
      await mountMain(A);
    } finally {
      offReveal();
    }
    expect(paneIds()).toEqual(['main', 'plan-main', 'review-main', 'agent-main']);
    expect(isCompanionOpen('main', 'plan')).toBe(true);
    expect(revealed).toEqual(['main']);
    expect(getFocusedPaneId()).toBe('main');
    expect(widthOf('review-main')).toBe(720);
    expect(agentScopeForPane('main', A.id)).toEqual({
      scopeItemId: 'launch-2',
      breadcrumb: [
        { itemId: '', label: 'main' },
        { itemId: 'launch-1', label: 'reviewer' },
        { itemId: 'launch-2', label: 'angle-b' },
      ],
    });
  });

  it('does not carry one thread\'s companions to the next', async () => {
    await mountMain(A);
    openCompanion('main', 'plan');

    await mountMain(B);
    openCompanion('main', 'review');
    await mountMain(A);

    expect(paneIds()).toEqual(['main', 'plan-main']);
    await mountMain(B);
    expect(paneIds()).toEqual(['main', 'review-main']);
  });

  it('forgets a companion closed explicitly', async () => {
    await mountMain(A);
    openCompanion('main', 'plan');
    openCompanion('main', 'review');
    closeCompanion('review-main');

    await mountMain(B);
    await mountMain(A);

    expect(paneIds()).toEqual(['main', 'plan-main']);
  });

  it('reopens them in whichever pane next shows the thread, after the pane closed', async () => {
    await mountMain(A);
    openCompanion('main', 'plan');

    destroyPane('main');
    expect(paneIds()).toEqual([]);

    const pane = await openThreadInNewPane(A);
    expect(paneIds()).toEqual([pane.paneId, `plan-${pane.paneId}`]);
  });

  it.each([
    ['leaves the browser companion to the backend state that reopens it', 'browser'],
    ['closes an agent pane that has no scope to reopen at', 'agent'],
  ] as const)('%s', async (_name, kind) => {
    await mountMain(A);
    openCompanion('main', kind);

    await mountMain(B);
    await mountMain(A);

    expect(isCompanionOpen('main', kind)).toBe(false);
  });

  it('closes a draft placeholder\'s companions, since nothing mounts it again', () => {
    setPaneLayoutItemsForTest([{ id: 'main', paneId: 'main', kind: 'thread', widthPx: 600 }]);
    openCompanion('main', 'review');
    const placeholder = makeThread({ id: draftPlaceholderId('main', 'p-1', 'chat'), isDraft: true });

    stashCompanions('main', placeholder);

    expect(paneIds()).toEqual(['main']);
    expect(appStorageGet(`companionStash:${placeholder.id}`)).toBeNull();
  });

  const tui = makeThread({ id: 'thread-tui', provider: 'claude-tui' });
  const persistedForTui = [
    { kind: 'plan', widthPx: 600 },
    {
      kind: 'agent',
      widthPx: 600,
      agentScope: {
        scopeItemId: 'launch-1',
        breadcrumb: [{ itemId: '', label: 'main' }, { itemId: 'launch-1', label: 'reviewer' }],
      },
    },
  ];

  it('persists plan, review and agent for the next session, and nothing session-bound', async () => {
    replaceAllThreads([A, B, tui]);
    await mountMain(tui);
    openCompanion('main', 'take-control');
    openCompanion('main', 'plan');
    openAgentCompanion('main', tui.id, 'launch-1', 'reviewer');
    await openSideChatOn('main');

    await mountMain(B);

    expect(JSON.parse(appStorageGet('companionStash:thread-tui') ?? 'null')).toEqual(persistedForTui);
  });

  it('reopens what an earlier session persisted, and forgets it once reopened', async () => {
    // A new session: no in-memory stash, only what appStorage kept.
    replaceAllThreads([A, B, tui]);
    appStorageSet('companionStash:thread-tui', JSON.stringify(persistedForTui));

    await mountMain(tui);

    expect(paneIds()).toEqual(['main', 'plan-main', 'agent-main']);
    expect(appStorageGet('companionStash:thread-tui')).toBeNull();
  });
});

describe('side chats in the stash', () => {
  it('leaves a late Keep listed without replacing a reused slot or reopening the kept side chat', async () => {
    await mountMain(A);
    const id = await openSideChatOn('main');
    let finish!: (thread: Thread) => void;
    setBindingMock('PromoteScratchThread', () => new Promise<Thread>((resolve) => { finish = resolve; }));
    const keeping = keepSideChat(id);
    await mountMain(B);
    const other = makeThread({ ...SIDE, id: 'other' });
    await openSideChatOn('main', other);
    focusPane('main');
    const kept = makeThread({ ...SIDE, mode: 'chat' });
    listThread(kept);
    finish(kept);
    await keeping;

    expect(getPane(id)?.threadId).toBe(other.id);
    expect(getFocusedPaneId()).toBe('main');
    expect(getThreadById(SIDE.id)?.mode).toBe('chat');
    expect(paneIds()).toEqual(['main', id]);
    await mountMain(A);
    expect(getCompanionPane(id)).toBeNull();
    expect(getBindingMock('GetThread')?.mock.calls ?? []).toEqual([]);
  });

  it('keeps focus on the pane selected while Keep was running', async () => {
    await mountMain(A);
    const id = await openSideChatOn('main');
    let finish!: (thread: Thread) => void;
    setBindingMock('PromoteScratchThread', () => new Promise<Thread>((resolve) => { finish = resolve; }));
    const keeping = keepSideChat(id);
    const next = await openThreadInNewPane(B);
    finish(makeThread({ ...SIDE, mode: 'chat' }));
    await keeping;
    expect(getFocusedPaneId()).toBe(next.paneId);
    expect(paneIds()).toEqual(['main', next.paneId]);
    expect(getBindingMock('DiscardSideChat')?.mock.calls ?? []).toEqual([]);
  });

  it('retires a pending reopen when Keep wins before its stale scratch read', async () => {
    await mountMain(A);
    const id = await openSideChatOn('main');
    let finish!: (thread: Thread) => void;
    setBindingMock('PromoteScratchThread', () => new Promise<Thread>((resolve) => { finish = resolve; }));
    const keeping = keepSideChat(id);
    await mountMain(B);
    let answer!: (thread: Thread) => void;
    setBindingMock('GetThread', () => new Promise<Thread>((resolve) => { answer = resolve; }));
    await mountMain(A);
    expect(getCompanionPane(id)).not.toBeNull();
    finish(makeThread({ ...SIDE, mode: 'chat' }));
    await keeping;
    answer(SIDE);
    await Promise.resolve();
    expect(getCompanionPane(id)).toBeNull();
    expect(getFocusedPaneId()).toBe('main');
    expect(getBindingMock('DiscardSideChat')?.mock.calls ?? []).toEqual([]);
  });

  it('discards a side chat closed during its second reopen even after the first read settles', async () => {
    await mountMain(A);
    const id = await openSideChatOn('main');
    const reads: Array<(thread: Thread) => void> = [];
    setBindingMock('GetThread', () => new Promise<Thread>((resolve) => reads.push(resolve)));
    await mountMain(B);
    await mountMain(A);
    await mountMain(B);
    await mountMain(A);
    expect(reads).toHaveLength(2);
    reads[0]!(SIDE);
    await Promise.resolve();
    closeCompanion(id);
    reads[1]!(SIDE);
    await Promise.resolve();
    expect(getBindingMock('DiscardSideChat')?.mock.calls).toEqual([[SIDE.id]]);
    expect(getPane(id)).toBeUndefined();
  });

  it('rejects a promoted side chat on return even if the Keep reply was lost', async () => {
    await mountMain(A);
    const id = await openSideChatOn('main');
    await mountMain(B);
    setBindingMock('GetThread', async () => makeThread({ ...SIDE, mode: 'chat' }));
    await mountMain(A);
    await vi.waitFor(() => expect(getCompanionPane(id)).toBeNull());
    expect(getPane(id)).toBeUndefined();
    expect(getBindingMock('DiscardSideChat')?.mock.calls ?? []).toEqual([]);
  });

  it('hides a side chat with its thread and reopens the same conversation', async () => {
    await mountMain(A);
    const sidePaneId = await openSideChatOn('main');
    openAgentCompanion(sidePaneId, SIDE.id, 'launch-9', 'worker');
    expect(paneIds()).toEqual(['main', 'side-chat-main', 'agent-side-chat-main']);

    await mountMain(B);
    expect(paneIds()).toEqual(['main']);
    expect(getBindingMock('DiscardSideChat')?.mock.calls ?? []).toEqual([]);

    focusPane('main');
    await mountMain(A);
    await vi.waitFor(() => {
      expect(paneIds()).toEqual(['main', 'side-chat-main', 'agent-side-chat-main']);
    });
    expect(getPane('side-chat-main')?.threadId).toBe(SIDE.id);
    expect(agentScopeForPane('side-chat-main', SIDE.id)?.scopeItemId).toBe('launch-9');
    expect(getFocusedPaneId()).toBe('main');
    expect(getBindingMock('DiscardSideChat')?.mock.calls ?? []).toEqual([]);
    // A scratch thread's companions are never persisted: it does not outlive
    // the session.
    expect(appStorageGet(`companionStash:${SIDE.id}`)).toBeNull();
  });

  it('hides the side chat when its source pane closes, too', async () => {
    await mountMain(A);
    await openSideChatOn('main');

    destroyPane('main');

    expect(getBindingMock('DiscardSideChat')?.mock.calls ?? []).toEqual([]);
    const pane = await openThreadInNewPane(A);
    await vi.waitFor(() => {
      expect(getPane(`side-chat-${pane.paneId}`)?.threadId).toBe(SIDE.id);
    });
  });

  it('keeps a side chat that is leaving again before its reopen settles', async () => {
    await mountMain(A);
    await openSideChatOn('main');
    await mountMain(B);
    let answer: (thread: Thread) => void = () => {};
    setBindingMock('GetThread', () => new Promise<Thread>((resolve) => { answer = resolve; }));

    await mountMain(A);
    expect(getCompanionPane('side-chat-main')).not.toBeNull();
    await mountMain(B);
    answer(SIDE);
    await Promise.resolve();

    expect(paneIds()).toEqual(['main']);
    expect(getBindingMock('DiscardSideChat')?.mock.calls ?? []).toEqual([]);
    setBindingMock('GetThread', async () => SIDE);
    await mountMain(A);
    await vi.waitFor(() => {
      expect(getPane('side-chat-main')?.threadId).toBe(SIDE.id);
    });
  });

  it('drops a side chat whose computer swept it, without an error', async () => {
    await mountMain(A);
    await openSideChatOn('main');
    await mountMain(B);
    setBindingMock('GetThread', async () => {
      throw new TransportError('not_found', 'thread not found');
    });

    await mountMain(A);

    await vi.waitFor(() => {
      expect(paneIds()).toEqual(['main']);
    });
    expect(getToasts()).toEqual([]);
    await mountMain(B);
    await mountMain(A);
    expect(getBindingMock('GetThread')?.mock.calls).toHaveLength(1);
  });

  it.each(['read', 'mount'])('keeps a side chat for the next visit after a failed %s', async (step) => {
    await mountMain(A);
    await openSideChatOn('main');
    openCompanion('main', 'plan');
    await mountMain(B);
    setBindingMock('GetThread', async () => {
      if (step === 'read') throw new Error('backend unreachable');
      // A switch can publish the incoming thread and then reject.
      const pane = getPane('side-chat-main')!;
      const mount = pane.switchThread;
      vi.spyOn(pane, 'switchThread').mockImplementationOnce(async (thread) => {
        await mount(thread);
        throw new Error('window installation failed');
      });
      return SIDE;
    });
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});

    await mountMain(A);

    await vi.waitFor(() => {
      expect(getToasts().some((toast) => toast.type === 'error')).toBe(true);
    });
    expect(paneIds()).toEqual(['main', 'plan-main']);
    const fork = setBindingMock('ForkSideChat', async () => SIDE);
    expect(await openSideChat(getPane('main')!)).toEqual({
      error: 'This thread already has a side chat. Switch away and back to retry opening it.',
    });
    expect(fork).not.toHaveBeenCalled();
    expect(getBindingMock('DiscardSideChat')?.mock.calls ?? []).toEqual([]);
    consoleError.mockRestore();

    expect(getPane('side-chat-main')).toBeUndefined();
    setBindingMock('GetThread', async () => SIDE);
    await mountMain(B);
    await mountMain(A);
    await vi.waitFor(() => {
      expect(getPane('side-chat-main')?.threadId).toBe(SIDE.id);
      expect(paneIds()).toEqual(['main', 'side-chat-main', 'plan-main']);
    });
  });

  it('carries the side chat\'s own companions to the pane Keep opens', async () => {
    await mountMain(A);
    const sidePaneId = await openSideChatOn('main');
    openCompanion(sidePaneId, 'plan');
    setBindingMock('PromoteScratchThread', async () => makeThread({ ...SIDE, mode: 'chat' }));

    await keepSideChat(sidePaneId);

    const kept = getPaneLayoutItems().find((item) => item.kind === 'thread' && getPane(item.paneId)?.threadId === SIDE.id);
    expect(kept).toBeDefined();
    expect(isCompanionOpen(kept!.paneId, 'plan')).toBe(true);
    expect(getBindingMock('DiscardSideChat')?.mock.calls ?? []).toEqual([]);
  });
});

describe('a removed thread takes its companions with it', () => {
  it('forgets a hidden stash and deletes the side chat hidden with it', async () => {
    await mountMain(A);
    openCompanion('main', 'plan');
    await openSideChatOn('main');
    await mountMain(B);
    expect(appStorageGet(`companionStash:${A.id}`)).not.toBeNull();

    removeThread(A.id);

    expect(getBindingMock('DiscardSideChat')?.mock.calls).toEqual([[SIDE.id]]);
    expect(appStorageGet(`companionStash:${A.id}`)).toBeNull();
    replaceAllThreads([A, B]);
    await mountMain(A);
    expect(paneIds()).toEqual(['main']);
  });

  it('closes the companions of a pane still showing it, deleting its side chat', async () => {
    await mountMain(A);
    openCompanion('main', 'plan');
    await openSideChatOn('main');

    // The order every delete and archive flow uses.
    removeThread(A.id);
    closePanesShowingThread(A.id);

    expect(paneIds()).toEqual([]);
    expect(getBindingMock('DiscardSideChat')?.mock.calls).toEqual([[SIDE.id]]);
    expect(appStorageGet(`companionStash:${A.id}`)).toBeNull();
    const pane = await openThreadInNewPane(A);
    expect(paneIds()).toEqual([pane.paneId]);
  });

  it('drops a deleted side chat from the stash of the thread it was hidden with', async () => {
    await mountMain(A);
    await openSideChatOn('main');
    await mountMain(B);

    removeThread(SIDE.id);
    await mountMain(A);

    expect(paneIds()).toEqual(['main']);
    expect(getBindingMock('GetThread')?.mock.calls ?? []).toEqual([]);
  });
});
