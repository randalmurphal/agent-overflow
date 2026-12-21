import { afterEach, describe, expect, it, beforeEach, vi } from 'vitest';
import {
  createComposerDraftStore,
  type ComposerDraftStore,
  type DraftStoreOptions,
} from './composerDraft.svelte';
import type { Attachment } from '../types/attachment';
import { getToasts } from './toast.svelte';
import { flushFrontendErrors, resetFrontendErrorCaptureForTest, setFrontendErrorSink } from '../utils/frontendErrorCapture';
import { frontendErrorLog } from './frontendErrorLog';
import { DraftThreadDeletedError, forgetDraftSnapshot, getRememberedDraftSnapshot } from './composerDraftSnapshots';
import { setBindingMock } from '../../test/mocks/bindings-app';

function installMocks(draft: {
  content: string;
  attachmentIds: string[];
  terminalChips: Array<{ id: string; label: string; preview: string; content: string; createdAt: number }>;
}) {
  setBindingMock('GetDraft', async (id: string) => ({
    threadId: id,
    content: draft.content,
    attachmentIds: draft.attachmentIds,
    terminalChips: draft.terminalChips,
    updatedAt: 1,
  }));
  setBindingMock('SaveDraft', async () => {});
  setBindingMock('ListAttachments', async () => [
    sampleAttachment('att-1'),
    sampleAttachment('att-2'),
  ]);
}

// A debounced save a test leaves pending would otherwise run during a later
// test, against that test's SaveDraft mock and toast list. Abandon every
// store's pending save where its test ends.
const stores: ComposerDraftStore[] = [];
function createStore(options?: DraftStoreOptions): ComposerDraftStore {
  const store = createComposerDraftStore(options);
  stores.push(store);
  return store;
}
afterEach(() => {
  for (const store of stores.splice(0)) store.clearLocalForSend();
  vi.useRealTimers();
});

// The save debounce runs on `setTimeout`; a test that crosses it fakes only
// that timer and advances past the debounce it configured.
function fakeDebounceTimers(): void {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
}

function sampleAttachment(id: string): Attachment {
  return {
    id,
    threadId: 'thread-1',
    filename: `${id}.png`,
    mimeType: 'image/png',
    size: 100,
    relativePath: `thread-1/${id}.png`,
    createdAt: 1,
    kind: 'image',
  };
}

describe('composerDraft store', () => {
  beforeEach(() => {
    installMocks({ content: '', attachmentIds: [], terminalChips: [] });
  });

  it('warns when loading uncertain text without putting the warning in the message', async () => {
    const store = createStore({ debounceMs: 0 });
    const before = getToasts().length;
    await store.setThread('thread-1');
    expect(store.showRecoveryWarning).toBe(false);
    setBindingMock('GetDraft', async () => ({ content: 'Recovered', unconfirmedSend: true }));
    await store.reloadFromBackend();
    expect(store.content).toBe('Recovered');
    expect(store.showRecoveryWarning).toBe(true);
    expect(getToasts()).toHaveLength(before);
    store.applyHistoryPreview('Previous');
    expect(store.showRecoveryWarning).toBe(false);
    store.applyHistoryPreview('Recovered');
    expect(store.showRecoveryWarning).toBe(true);
    store.dismissRecoveryWarning();
    expect(store.content).toBe('Recovered');
    expect(store.showRecoveryWarning).toBe(false);
    await store.reloadFromBackend();
    expect(store.showRecoveryWarning).toBe(true);
    store.clearLocalForSend();
    expect(store.showRecoveryWarning).toBe(false);
  });

  it('keeps the warning off a draft changed while recovery loads', async () => {
    const store = createStore();
    setBindingMock('GetDraft', async () => ({ content: 'Review [Image #1]', attachmentIds: ['att-1'], unconfirmedSend: true }));
    const loading = store.setThread('thread-1');
    store.setContentAndAttachments('Review [Image #1]', [sampleAttachment('att-2')]);
    await loading;
    expect(store.attachments[0]?.id).toBe('att-2');
    expect(store.showRecoveryWarning).toBe(false);
  });

  it('hydrates content and attachments from the backend on setThread', async () => {
    installMocks({
      content: 'hello',
      attachmentIds: ['att-1'],
      terminalChips: [
        { id: 'chip-1', label: 'sh', preview: '$ ls', content: '$ ls', createdAt: 0 },
      ],
    });
    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');
    expect(store.content).toBe('hello [Image #1]');
    expect(store.attachments.map((a) => a.id)).toEqual(['att-1']);
    expect(store.terminalChips.map((c) => c.id)).toEqual(['chip-1']);
  });

  it('loads images in saved draft order and refuses missing images instead of renumbering them', async () => {
    setBindingMock('GetDraft', async () => ({ content: 'second upload [Image #1], first upload [Image #2]', attachmentIds: ['b', 'a'], terminalChips: [] }));
    setBindingMock('ListAttachments', async () => [sampleAttachment('a'), sampleAttachment('b')]);
    const store = createStore();
    const loaded = await store.loadPersistedSnapshot('thread-1');
    expect(loaded.attachments.map((attachment) => attachment.id)).toEqual(['b', 'a']);
    expect(loaded.content).toBe('second upload [Image #1], first upload [Image #2]');
    setBindingMock('ListAttachments', async () => [sampleAttachment('a')]);
    await expect(store.loadPersistedSnapshot('thread-1')).rejects.toThrow(/attachment is unavailable/);
  });

  it('does not carry local cleanup ownership into another thread or acquire it from remote refreshes', async () => {
    const store = createStore();
    store.adoptThread('local-created');
    expect(store.ownsEmptyThreadCleanup).toBe(true);
    await store.setThread('remote-created');
    expect(store.ownsEmptyThreadCleanup).toBe(false);
    installMocks({ content: 'written elsewhere', attachmentIds: [], terminalChips: [] });
    await store.reloadFromBackend();
    installMocks({ content: '', attachmentIds: [], terminalChips: [] });
    await store.reloadFromBackend();
    expect(store.ownsEmptyThreadCleanup).toBe(false);
    store.setContent('');
    await store.flush();
    expect(store.ownsEmptyThreadCleanup).toBe(true);
  });

  it('debounced setContent calls SaveDraft with the latest content', async () => {
    const saveMock = setBindingMock('SaveDraft', async () => {});
    const store = createStore({ debounceMs: 5 });
    await store.setThread('thread-1');
    fakeDebounceTimers();

    store.setContent('a');
    store.setContent('ab');
    store.setContent('abc');

    await vi.advanceTimersByTimeAsync(5);
    // With debouncing, only the final value should persist.
    expect(saveMock).toHaveBeenCalledTimes(1);
    const last = saveMock.mock.calls[saveMock.mock.calls.length - 1];
    expect(last[1]).toBe('abc');
  });

  it('applyHistoryPreview paints without persisting; the next edit takes over', async () => {
    const saveMock = setBindingMock('SaveDraft', async () => {});
    const store = createStore({ debounceMs: 5 });
    await store.setThread('thread-1');

    // The recall controller flushes before previewing, so the ordinary
    // paint happens with no save pending.
    store.setContent('typed');
    await store.flush();
    saveMock.mockClear();
    fakeDebounceTimers();

    store.applyHistoryPreview('a past message');
    expect(store.content).toBe('a past message');
    await vi.advanceTimersByTimeAsync(5);
    expect(saveMock).not.toHaveBeenCalled();

    // The next real edit persists as usual — the takeover semantics.
    store.setContent('a past message, edited');
    await vi.advanceTimersByTimeAsync(5);
    const last = saveMock.mock.calls[saveMock.mock.calls.length - 1];
    expect(last[1]).toBe('a past message, edited');
  });

  it('applyHistoryPreview refuses to paint over a pending save', async () => {
    const saveMock = setBindingMock('SaveDraft', async () => {});
    const store = createStore({ debounceMs: 5 });
    await store.setThread('thread-1');

    // A queued save means the durable row does not yet hold the typed
    // text. Painting a preview here would let the switch-flush persist
    // the PREVIEW, so the paint is refused and the queued save lands
    // with what the user typed.
    fakeDebounceTimers();
    store.setContent('typed');
    store.applyHistoryPreview('a past message');
    expect(store.content).toBe('typed');

    await vi.advanceTimersByTimeAsync(5);
    const last = saveMock.mock.calls[saveMock.mock.calls.length - 1];
    expect(last[1]).toBe('typed');
  });

  it('setContentAndAttachments queues one save with matching content and attachment ids', async () => {
    const saveMock = setBindingMock('SaveDraft', async () => {});
    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');
    fakeDebounceTimers();
    store.setContentAndAttachments('[Image #1]', [sampleAttachment('att-new')]);
    await vi.advanceTimersByTimeAsync(0);
    const last = saveMock.mock.calls[saveMock.mock.calls.length - 1];
    expect(last[1]).toBe('[Image #1]');
    expect(last[2]).toContain('att-new');
  });

  it('removeAttachment drops it from the local list', async () => {
    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');
    store.setContentAndAttachments('[Image #1]', [sampleAttachment('att-x')]);
    expect(store.attachments).toHaveLength(1);
    store.removeAttachment('att-x');
    expect(store.attachments).toHaveLength(0);
  });

  it('retains the saved draft if the frontend closes before its send is accepted', async () => {
    let persisted = { threadId: 'thread-1', content: 'send [Image #1]', attachmentIds: ['att-1'], terminalChips: [], updatedAt: 1 };
    setBindingMock('GetDraft', async () => persisted);
    setBindingMock('ListAttachments', async () => [sampleAttachment('att-1')]);
    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');
    store.clearLocalForSend();
    expect(store.content).toBe('');
    expect(store.attachments).toHaveLength(0);

    // The page dies before SendMessageWithOptions reaches the host. A new store loads
    // the saved draft rather than relying on the lost optimistic snapshot.
    forgetDraftSnapshot('thread-1');
    const reopened = createStore({ debounceMs: 0 });
    await reopened.setThread('thread-1');
    expect(reopened.content).toBe('send [Image #1]');
    expect(reopened.attachments.map((attachment) => attachment.id)).toEqual(['att-1']);
  });

  it('composeOutgoingMessage appends chips and keeps visible image placeholders structured', async () => {
    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');
    store.setContent('look at this:');
    store.addTerminalChip({
      id: 'chip-1',
      label: 'sh',
      preview: '$ ls',
      content: '$ ls\nREADME',
      createdAt: 0,
    });
    store.setContentAndAttachments('look at this: [Image #1]', [sampleAttachment('att-1')]);
    const outgoing = store.composeOutgoingMessage();
    expect(outgoing).toContain('look at this: [Image #1]');
    expect(outgoing).toContain('```terminal');
    expect(outgoing).toContain('README');
    expect(outgoing).not.toContain('attachment://att-1');
    expect(store.attachments.map((attachment) => attachment.id)).toEqual(['att-1']);
  });

  it('persists pending saves when switching threads', async () => {
    const saveMock = setBindingMock('SaveDraft', async () => {});
    const store = createStore({ debounceMs: 50 });
    await store.setThread('thread-A');
    store.setContent('A-typed');

    await store.setThread('thread-B');

    expect(saveMock).toHaveBeenCalledWith('thread-A', 'A-typed', [], [], null);
  });

  it('switches local thread state immediately even when saving the previous draft is slow', async () => {
    let resolveSave: (() => void) | undefined;
    const saveStarted = new Promise<void>((resolve) => {
      setBindingMock('SaveDraft', async () => {
        resolve();
        await new Promise<void>((finish) => {
          resolveSave = finish;
        });
      });
    });
    const store = createStore({ debounceMs: 50 });
    await store.setThread('thread-A');
    store.setContent('A-typed');

    // The save never answers, so a switch that waited for it never ends.
    let switched = false;
    void store.setThread('thread-B').then(() => { switched = true; });
    await saveStarted;
    await vi.waitFor(() => expect(switched).toBe(true));

    expect(store.threadId).toBe('thread-B');
    expect(store.content).toBe('');

    resolveSave?.();
  });

  it('uses backend draft state after a local draft has saved cleanly', async () => {
    const store = createStore({ debounceMs: 0 });
    const saveMock = setBindingMock('SaveDraft', async () => {});
    await store.setThread('thread-A');
    store.setContent('saved draft');
    await store.flush();
    expect(saveMock).toHaveBeenCalledWith('thread-A', 'saved draft', [], [], null);

    setBindingMock('GetDraft', async (id: string) => ({
      threadId: id,
      content: 'backend changed',
      attachmentIds: [],
      terminalChips: [],
      updatedAt: 2,
    }));

    await store.setThread(null);
    await store.setThread('thread-A');

    expect(store.content).toBe('backend changed');
  });

  it('reloadFromBackend discards an active local snapshot and hydrates the persisted draft', async () => {
    const store = createStore({ debounceMs: 50 });
    await store.setThread('thread-A');
    store.setContent('local stale draft');

    setBindingMock('GetDraft', async (id: string) => ({
      threadId: id,
      content: 'selected checkpoint prompt',
      attachmentIds: [],
      terminalChips: [],
      updatedAt: 2,
    }));

    await store.reloadFromBackend('thread-A');

    expect(store.content).toBe('selected checkpoint prompt');
    expect(store.hasPendingSave).toBe(false);
  });

  it('prepareForExternalDraftReplace waits for active saves and cancels queued stale saves', async () => {
    let resolveSave: (() => void) | undefined;
    let resolveSaveStarted: (() => void) | undefined;
    const saveStarted = new Promise<void>((resolve) => {
      resolveSaveStarted = resolve;
    });
    const blockingSave = new Promise<void>((resolve) => {
      resolveSave = resolve;
    });
    const saveCalls: string[] = [];
    setBindingMock('SaveDraft', (threadId: string, nextContent: string) => {
      if (threadId !== 'thread-A') {
        return Promise.resolve();
      }
      saveCalls.push(nextContent);
      resolveSaveStarted?.();
      return blockingSave;
    });

    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-A');
    store.setContent('in flight');
    const activeFlush = store.flush();
    await saveStarted;

    fakeDebounceTimers();
    store.setContent('queued stale');
    const prepared = store.prepareForExternalDraftReplace('thread-A').then(() => 'done');
    await Promise.resolve();

    let settled = false;
    void prepared.then(() => { settled = true; });
    await vi.advanceTimersByTimeAsync(0);
    expect(settled).toBe(false);

    resolveSave?.();
    await activeFlush;
    await expect(prepared).resolves.toBe('done');
    // The cancelled save's debounce would have run by now.
    await vi.runAllTimersAsync();

    expect(saveCalls).toEqual(['in flight']);
    expect(store.hasPendingSave).toBe(false);
  });

  it('ignores stale hydrate responses from superseded thread switches', async () => {
    const pendingA: Array<(draft: {
      threadId: string;
      content: string;
      attachmentIds: string[];
      terminalChips: [];
      updatedAt: number;
    }) => void> = [];
    setBindingMock('GetDraft', async (id: string) => {
      if (id !== 'thread-A') {
        return {
          threadId: id,
          content: '',
          attachmentIds: [],
          terminalChips: [],
          updatedAt: 1,
        };
      }
      return await new Promise((resolve) => {
        pendingA.push(resolve);
      });
    });
    setBindingMock('ListAttachments', async () => []);
    const store = createStore({ debounceMs: 0 });

    const firstSwitch = store.setThread('thread-A');
    await store.setThread('thread-B');
    const secondSwitch = store.setThread('thread-A');

    pendingA[1]?.({
      threadId: 'thread-A',
      content: 'current A',
      attachmentIds: [],
      terminalChips: [],
      updatedAt: 2,
    });
    await secondSwitch;
    expect(store.content).toBe('current A');

    pendingA[0]?.({
      threadId: 'thread-A',
      content: 'stale A',
      attachmentIds: [],
      terminalChips: [],
      updatedAt: 1,
    });
    await firstSwitch;

    expect(store.content).toBe('current A');
  });

  it('restores a pending draft from memory before the debounce save completes', async () => {
    const saveMock = setBindingMock('SaveDraft', async () => {});
    const firstStore = createStore({ debounceMs: 10_000 });
    await firstStore.setThread('thread-A');
    firstStore.setContent('fast switch draft');

    const secondStore = createStore({ debounceMs: 10_000 });
    await secondStore.setThread('thread-A');

    expect(secondStore.content).toBe('fast switch draft');
    expect(saveMock).not.toHaveBeenCalled();

    await firstStore.flushPending();
  });

  it('flush writes current state immediately (bypassing debounce)', async () => {
    const saveMock = setBindingMock('SaveDraft', async () => {});
    const store = createStore({ debounceMs: 10_000 });
    await store.setThread('thread-1');
    store.setContent('unflushed');
    const preFlushCalls = saveMock.mock.calls.length;
    await store.flush();
    expect(saveMock.mock.calls.length).toBeGreaterThan(preFlushCalls);
  });

  it.each(['edit', 'send'] as const)('does not restore an obsolete draft after a late save failure and %s', async (action) => {
    let reject!: (error: Error) => void;
    setBindingMock('SaveDraft', () => new Promise<void>((_, fail) => { reject = fail; }));
    const store = createStore({ debounceMs: 60_000 });
    await store.setThread('thread-1');
    store.setContent('old text');
    const saving = store.flush();
    if (action === 'edit') store.setContent('new text');
    else store.clearLocalForSend();
    reject(new Error('connection lost'));
    await saving;

    expect(store.content).toBe(action === 'edit' ? 'new text' : '');
    expect(getRememberedDraftSnapshot('thread-1')?.content).toBe(action === 'edit' ? 'new text' : undefined);
    expect(store.hasPendingSave).toBe(action === 'edit');
    store.clearLocalForSend();
  });

  it('toasts once per failing streak when the debounced save rejects', async () => {
    // The debounced path swallows the rejection (the text is safe in the
    // remembered snapshot), so the toast is the only way the user learns
    // the draft is not durably saved. Edge-triggered: a failing backend
    // provokes a retry per keystroke, and toasting each one is spam.
    setBindingMock('SaveDraft', async () => {
      throw new Error('offline');
    });
    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');
    const preexisting = new Set(getToasts().map((t) => t.id));
    const fresh = () => getToasts().filter((t) => !preexisting.has(t.id));
    fakeDebounceTimers();

    store.setContent('boom');
    await vi.advanceTimersByTimeAsync(0);
    expect(fresh()).toHaveLength(1);
    expect(fresh()[0].type).toBe('error');
    expect(fresh()[0].message).toMatch(/Failed to save draft.*offline/);

    // Retries while the backend stays down are quiet…
    store.setContent('boom again');
    await vi.advanceTimersByTimeAsync(0);
    expect(fresh()).toHaveLength(1);

    // …and a successful save re-arms the next failure.
    setBindingMock('SaveDraft', async () => {});
    store.setContent('recovered');
    await vi.advanceTimersByTimeAsync(0);
    setBindingMock('SaveDraft', async () => {
      throw new Error('offline again');
    });
    store.setContent('down again');
    await vi.advanceTimersByTimeAsync(0);
    expect(fresh()).toHaveLength(2);
    expect(fresh()[1].message).toMatch(/offline again/);
  });

  it('hasDraft reflects non-empty content / attachments / chips', async () => {
    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');
    expect(store.hasDraft).toBe(false);
    store.setContent('hi');
    expect(store.hasDraft).toBe(true);
    store.setContent('');
    store.setContentAndAttachments('[Image #1]', [sampleAttachment('att-1')]);
    expect(store.hasDraft).toBe(true);
    store.removeAttachment('att-1');
    store.setContent('');
    expect(store.hasDraft).toBe(false);
  });

  // --- sourceProposedPlan lifecycle ---
  //
  // Drafts seeded by "Implement plan in new thread" persist a back-reference
  // to the source plan so the eventual send marks the original plan
  // Accepted. The store must hydrate it, persist it, surface it, clear it
  // on send, and restore it on a failed send.

  it('hydrates sourceProposedPlan from the backend draft and surfaces it', async () => {
    setBindingMock('GetDraft', async (id: string) => ({
      threadId: id,
      content: 'PLEASE IMPLEMENT THIS PLAN:\n# Plan',
      attachmentIds: [],
      terminalChips: [],
      sourceProposedPlan: { threadId: 'src', itemId: 'plan-1', payloadId: 'pl-1' },
      updatedAt: 1,
    }));
    setBindingMock('ListAttachments', async () => []);

    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-impl');
    expect(store.sourceProposedPlan).toEqual({
      threadId: 'src',
      itemId: 'plan-1',
      payloadId: 'pl-1',
    });
  });

  it('clearLocalForSend resets sourceProposedPlan so subsequent turns are regular turns', async () => {
    setBindingMock('GetDraft', async (id: string) => ({
      threadId: id,
      content: 'seed',
      attachmentIds: [],
      terminalChips: [],
      sourceProposedPlan: { threadId: 'src', itemId: 'plan-1' },
      updatedAt: 1,
    }));
    setBindingMock('ListAttachments', async () => []);

    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-impl');
    expect(store.sourceProposedPlan).not.toBeNull();

    await store.clearLocalForSend();
    expect(store.sourceProposedPlan).toBeNull();
  });

  it.each(['visible', 'saved elsewhere'] as const)('restores an unsent message ahead of the %s next draft with correct image references', async (location) => {
    const store = createStore({ debounceMs: 60_000 });
    await store.setThread('thread-1');
    const nextImage = sampleAttachment('next');
    const oldImage = sampleAttachment('submitted');
    const chip = { id: 'old-chip', label: 'sh', preview: '$ old', content: '$ old', createdAt: 1 };
    if (location === 'visible') store.setContentAndAttachments('next [Image #1]', [nextImage]);
    else {
      await store.setThread('thread-2');
      setBindingMock('GetDraft', async () => ({ content: 'next [Image #1]', attachmentIds: ['next'], terminalChips: [] }));
      setBindingMock('ListAttachments', async () => [oldImage, nextImage]);
    }
    const save = setBindingMock('SaveDraft', async () => {});
    await store.restoreUnsentDraftFor('thread-1', {
      content: 'submitted [Image #1]', attachments: [oldImage], terminalChips: [chip], sourceProposedPlan: null,
    });
    expect(save).toHaveBeenLastCalledWith('thread-1', 'submitted [Image #1]\n\nnext [Image #2]', ['submitted', 'next'], [chip], null);
    expect(store.content).toBe(location === 'visible' ? 'submitted [Image #1]\n\nnext [Image #2]' : '');
  });

  it('does not duplicate an unsent draft that is already saved on the previous thread', async () => {
    const store = createStore();
    await store.setThread('thread-2');
    setBindingMock('GetDraft', async () => ({ content: 'same', attachmentIds: [], terminalChips: [] }));
    const save = setBindingMock('SaveDraft', async () => {});
    await store.restoreUnsentDraftFor('thread-1', { content: 'same', attachments: [], terminalChips: [] });
    expect(save).toHaveBeenLastCalledWith('thread-1', 'same', [], [], null);
    expect(store.content).toBe('');
  });

  it('restoreDraftFor preserves sourceProposedPlan from the snapshot', async () => {
    setBindingMock('ListAttachments', async () => []);

    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-impl');

    await store.restoreDraftFor('thread-impl', {
      content: 'seed',
      attachments: [],
      terminalChips: [],
      sourceProposedPlan: { threadId: 'src', itemId: 'plan-1' },
    });
    expect(store.sourceProposedPlan).toEqual({ threadId: 'src', itemId: 'plan-1' });
  });

  it('keeps restored text pending and refuses preparation if its save fails', async () => {
    let reject!: (err: Error) => void;
    const pending = new Promise<void>((_, fail) => { reject = fail; });
    setBindingMock('SaveDraft', () => pending);
    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');
    const restoration = store.restoreDraftFor('thread-1', {
      content: 'failed send', attachments: [], terminalChips: [],
    });
    const restoreFailure = expect(restoration).rejects.toThrow(/offline/);
    expect(store.content).toBe('failed send');
    expect(store.hasPendingSave).toBe(true);
    const preparationFailure = expect(store.prepareForSend()).rejects.toThrow(/offline/);
    reject(new Error('offline'));
    await Promise.all([restoreFailure, preparationFailure]);
    expect(store.content).toBe('failed send');
    expect(store.hasPendingSave).toBe(true);
  });

  it('a failed restore leaves an ordinary unsaved draft', async () => {
    // A reload discards it, exactly as it does for any other unsaved local
    // draft.
    installMocks({ content: 'backend prompt', attachmentIds: [], terminalChips: [] });
    setBindingMock('SaveDraft', async () => {
      throw new Error('offline');
    });
    const store = createStore({ debounceMs: 50 });
    await store.setThread('thread-1');
    const snapshot = {
      content: 'interrupted prompt',
      attachments: [],
      terminalChips: [],
      sourceProposedPlan: null,
    };

    await expect(store.restoreDraftFor('thread-1', snapshot)).rejects.toThrow(/offline/);
    store.setContent('edited prompt');
    await store.reloadFromBackend('thread-1');

    expect(store.content).toBe('backend prompt');
    await store.flushPending();
  });

  it('loadPersistedSnapshot reads the row and its attachment records', async () => {
    // Same loader hydration uses, placeholder normalization included, so a
    // caller merging against the row cannot disagree with what a hydrate
    // would have shown.
    installMocks({ content: 'row text', attachmentIds: ['att-2'], terminalChips: [] });
    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');

    const loaded = await store.loadPersistedSnapshot('thread-other');

    expect(loaded.content).toBe('row text [Image #1]');
    expect(loaded.attachments.map((a) => a.id)).toEqual(['att-2']);
    // A pure read: the store's own state is untouched.
    expect(store.threadId).toBe('thread-1');
  });

  it('loadPersistedSnapshot rejects rather than reporting an empty draft', async () => {
    // An empty snapshot would read as "the row holds nothing", which is a
    // different fact from "we could not read the row".
    setBindingMock('GetDraft', async () => {
      throw new Error('no such thread');
    });
    const store = createStore({ debounceMs: 0 });

    await expect(store.loadPersistedSnapshot('thread-1')).rejects.toThrow(/no such thread/);
  });

  it('persists sourceProposedPlan via SaveDraft and resets on thread switch', async () => {
    setBindingMock('GetDraft', async (id: string) => ({
      threadId: id,
      content: 'seed',
      attachmentIds: [],
      terminalChips: [],
      sourceProposedPlan: { threadId: 'src', itemId: 'plan-1' },
      updatedAt: 1,
    }));
    setBindingMock('ListAttachments', async () => []);
    const saveMock = setBindingMock('SaveDraft', async () => {});

    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-impl');
    store.setContent('typing more');
    await store.flush();

    const lastSaveArgs = saveMock.mock.calls.at(-1);
    expect(lastSaveArgs?.[4]).toMatchObject({ threadId: 'src', itemId: 'plan-1' });

    // Switching thread away resets the in-memory ref so the next pane's
    // composer doesn't inherit the previous one's link.
    setBindingMock('GetDraft', async (id: string) => ({
      threadId: id,
      content: '',
      attachmentIds: [],
      terminalChips: [],
      updatedAt: 1,
    }));
    await store.setThread('thread-other');
    expect(store.sourceProposedPlan).toBeNull();
  });

  // prepareForSend is what the send paths call before the row is deleted. The
  // backend runs a connection's RPCs concurrently, so a SaveDraft still on
  // the wire can land AFTER the send's delete and resurrect the text the
  // user just sent — a composer that will not clear.
  it('prepareForSend persists the pending edit before consuming its captured draft', async () => {
    installMocks({ content: 'a', attachmentIds: [], terminalChips: [] });
    const writes = setBindingMock('SaveDraft', async () => {});
    const store = createStore({ debounceMs: 60_000 });
    await store.setThread('thread-consume');
    await store.prepareForSend();
    expect(writes).not.toHaveBeenCalled(); // A clean hydrated draft is not rewritten.
    store.setContent('ab');
    const ready = store.prepareForSend();
    store.clearLocalForSend();
    await ready;
    expect(writes).toHaveBeenCalledOnce();
    expect(writes.mock.calls[0].slice(0, 2)).toEqual(['thread-consume', 'ab']);
  });

  it('prepareForSend waits for a SaveDraft already on the wire', async () => {
    let resolveSave: (() => void) | undefined;
    let resolveSaveStarted: (() => void) | undefined;
    const saveStarted = new Promise<void>((resolve) => {
      resolveSaveStarted = resolve;
    });
    const blockingSave = new Promise<void>((resolve) => {
      resolveSave = resolve;
    });
    setBindingMock('SaveDraft', () => {
      resolveSaveStarted?.();
      return blockingSave;
    });

    const store = createStore({ debounceMs: 0 });
    await store.setThread('thread-1');
    store.setContent('in flight');
    const flushing = store.flush();
    await saveStarted;

    const quiesced = store.prepareForSend().then(() => 'done');
    await expect(Promise.race([
      quiesced,
      new Promise<'waiting'>((resolve) => setTimeout(() => resolve('waiting'), 0)),
    ])).resolves.toBe('waiting');

    resolveSave?.();
    await flushing;
    await expect(quiesced).resolves.toBe('done');
  });

  it('prepareForSend resolves at once with no thread, and for a local store', async () => {
    // A store with nothing to save has nothing to wait for. The local case
    // is the sharper one: it shares its thread with the real composer, so a
    // save IS in flight for that id — and it belongs to a row this store
    // does not own and must not block on.
    let resolveSave: (() => void) | undefined;
    let resolveSaveStarted: (() => void) | undefined;
    const saveStarted = new Promise<void>((resolve) => {
      resolveSaveStarted = resolve;
    });
    setBindingMock('SaveDraft', () => {
      resolveSaveStarted?.();
      return new Promise<void>((resolve) => {
        resolveSave = resolve;
      });
    });

    const unpointed = createStore({ debounceMs: 0 });
    await expect(Promise.race([
      unpointed.prepareForSend().then(() => 'quiesced'),
      new Promise<'slow'>((resolve) => setTimeout(() => resolve('slow'), 0)),
    ])).resolves.toBe('quiesced');

    const backend = createStore({ debounceMs: 0 });
    await backend.setThread('thread-1');
    backend.setContent('the real composer, mid-save');
    const flushing = backend.flush();
    await saveStarted;

    const local = createStore({ debounceMs: 0, persistence: 'none' });
    local.seedLocalSnapshot('thread-1', {
      content: 'an edit copy',
      attachments: [],
      terminalChips: [],
      sourceProposedPlan: null,
    });
    await expect(Promise.race([
      local.prepareForSend().then(() => 'quiesced'),
      new Promise<'slow'>((resolve) => setTimeout(() => resolve('slow'), 0)),
    ])).resolves.toBe('quiesced');

    resolveSave?.();
    await flushing;
  });
});

// Screen A empties a new thread and its cleanup asks the backend to delete
// it; A types while that is in flight. Screen B may have saved a draft into
// the thread first, which is why the backend refuses. The writes queued
// behind the cleanup reach the thread only when B's draft is proven absent.
describe('empty-draft cleanup of a thread another screen may hold', () => {
  const THREAD = 'shared-draft';
  let stored: Record<string, string>;
  let reports: string[];

  beforeEach(() => {
    installMocks({ content: '', attachmentIds: [], terminalChips: [] });
    stored = {};
    setBindingMock('SaveDraft', async (id: string, content: string) => { stored[id] = content; });
    reports = [];
    setBindingMock('ReportFrontendErrorBatch', async (lines: string[]) => { reports.push(...lines); });
    setFrontendErrorSink(frontendErrorLog);
  });
  afterEach(resetFrontendErrorCaptureForTest);

  function storedDraftIs(content: string) {
    setBindingMock('GetDraft', async (id: string) => ({ threadId: id, content, attachmentIds: [], terminalChips: [], updatedAt: 1 }));
  }

  function readFails(id: string) {
    setBindingMock('GetDraft', async (threadId: string) => {
      if (threadId === id) throw new Error('temporary read failure');
      return { threadId, content: '', attachmentIds: [], terminalChips: [], updatedAt: 1 };
    });
  }

  /** A's store on the emptied thread, its cleanup waiting on the delete answer, A's typing queued behind it. */
  async function cleanupWithTyping(options: { moveOn?: boolean; erase?: boolean; debounceMs?: number; flush?: boolean } = {}) {
    const store = createStore({ debounceMs: options.debounceMs ?? 60_000 });
    await store.setThread(THREAD);
    let answer!: (deleted: boolean) => void;
    let fail!: (err: unknown) => void;
    const cleanup = store.deleteEmptyThread(THREAD, () => new Promise<boolean>((resolve, reject) => {
      answer = resolve;
      fail = reject;
    }));
    store.setContent('this screen text');
    if (options.erase) store.setContent('');
    const saved = options.flush === false ? Promise.resolve() : store.flush();
    if (options.moveOn) await store.setThread('elsewhere');
    // B's save landed before the delete looked.
    stored[THREAD] = 'other screen text';
    return { store, cleanup, saved, answer: (deleted: boolean) => answer(deleted), fail: (err: unknown) => fail(err) };
  }

  async function diagnostics(): Promise<string[]> {
    await flushFrontendErrors();
    return reports.map((line) => (JSON.parse(line) as { message: string }).message);
  }
  const errorToasts = () => getToasts().filter((toast) => toast.type === 'error').map((toast) => toast.message);

  it('keeps B’s draft and A’s text when the read of the kept draft fails', async () => {
    const run = await cleanupWithTyping();
    readFails(THREAD);
    run.answer(false);
    await expect(run.cleanup).resolves.toEqual({ outcome: 'unknown', unsaved: null });
    await run.saved;

    expect(stored[THREAD]).toBe('other screen text');
    // The store let go of the thread and carries the text to the next one.
    expect(run.store.threadId).toBeNull();
    expect(run.store.content).toBe('this screen text');
    expect(getRememberedDraftSnapshot(THREAD)).toBeUndefined();
    expect(errorToasts()).toEqual([expect.stringContaining('temporary read failure')]);
    expect(await diagnostics()).toEqual(['Empty-draft cleanup: Could not read the draft another screen may have saved']);
  });

  it('returns A’s text for a new thread when the read fails after A moved on', async () => {
    const run = await cleanupWithTyping({ moveOn: true });
    readFails(THREAD);
    run.answer(false);
    const result = await run.cleanup;
    await run.saved;

    expect(result).toEqual({ outcome: 'unknown', unsaved: expect.objectContaining({ content: 'this screen text' }) });
    expect(stored[THREAD]).toBe('other screen text');
    expect(run.store.threadId).toBe('elsewhere');
    expect(errorToasts()).toHaveLength(1);
  });

  it('keeps A’s text off the thread when the delete itself fails', async () => {
    const run = await cleanupWithTyping();
    run.fail(new Error('delete failed'));
    await expect(run.cleanup).resolves.toEqual({ outcome: 'unknown', unsaved: null });
    await run.saved;

    expect(stored[THREAD]).toBe('other screen text');
    expect(run.store.threadId).toBeNull();
    expect(run.store.content).toBe('this screen text');
    expect(errorToasts()).toEqual([expect.stringContaining('delete failed')]);
    expect(await diagnostics()).toEqual(['Empty-draft cleanup: Could not remove an emptied new thread']);
  });

  it('passes a failed delete to the caller when nothing typed here waits on the thread', async () => {
    const store = createStore({ debounceMs: 60_000 });
    await store.setThread(THREAD);
    await expect(store.deleteEmptyThread(THREAD, async () => { throw new Error('delete failed'); }))
      .rejects.toThrow('delete failed');
    expect(store.threadId).toBe(THREAD);
    expect(stored).toEqual({});
    expect(errorToasts()).toEqual([]);
  });

  it('saves A’s text to the kept thread when its stored draft is read and empty', async () => {
    const run = await cleanupWithTyping();
    stored[THREAD] = '';
    storedDraftIs('');
    run.answer(false);
    await expect(run.cleanup).resolves.toEqual({ outcome: 'kept' });
    await run.saved;

    expect(stored[THREAD]).toBe('this screen text');
    expect(run.store.threadId).toBe(THREAD);
    expect(errorToasts()).toEqual([]);
  });

  it('keeps the thread without reading when nothing typed here waits on it', async () => {
    const store = createStore({ debounceMs: 60_000 });
    await store.setThread(THREAD);
    const read = setBindingMock('GetDraft', async () => { throw new Error('not expected'); });
    await expect(store.deleteEmptyThread(THREAD, async () => false)).resolves.toEqual({ outcome: 'kept' });
    expect(read).not.toHaveBeenCalled();
    expect(store.threadId).toBe(THREAD);
  });

  it('yields to B’s draft when the read shows it', async () => {
    const run = await cleanupWithTyping();
    storedDraftIs('other screen text');
    run.answer(false);
    await expect(run.cleanup).resolves.toEqual({ outcome: 'contested', unsaved: null });
    await run.saved;

    expect(stored[THREAD]).toBe('other screen text');
    expect(run.store.threadId).toBeNull();
    expect(run.store.content).toBe('this screen text');
    expect(errorToasts()).toEqual([]);
  });

  it('never sends A’s writes to a thread the delete removed', async () => {
    const run = await cleanupWithTyping();
    delete stored[THREAD];
    run.answer(true);
    await expect(run.cleanup).resolves.toEqual({ outcome: 'deleted', unsaved: null });
    await run.saved;

    expect(stored).toEqual({});
    expect(run.store.threadId).toBeNull();
    expect(run.store.content).toBe('this screen text');
    expect(errorToasts()).toEqual([]);
  });

  it('a second cleanup behind an unknown one finds nothing of A’s waiting and keeps the thread', async () => {
    const run = await cleanupWithTyping({ moveOn: true });
    readFails(THREAD);
    const again = run.store.deleteEmptyThread(THREAD, async () => false);
    run.answer(false);

    expect((await run.cleanup).outcome).toBe('unknown');
    await expect(again).resolves.toEqual({ outcome: 'kept' });
    await run.saved;
    expect(stored[THREAD]).toBe('other screen text');
    expect(errorToasts()).toHaveLength(1);
  });

  // A typed and then erased everything while the delete was pending: the
  // queued save is empty, and empty still overwrites.
  describe('when A typed and erased everything', () => {
    it('drops the erasing save and shows B’s draft when the read shows it', async () => {
      const run = await cleanupWithTyping({ erase: true });
      storedDraftIs('other screen text');
      run.answer(false);
      await expect(run.cleanup).resolves.toEqual({ outcome: 'yielded' });
      await run.saved;

      expect(stored[THREAD]).toBe('other screen text');
      expect(run.store.threadId).toBe(THREAD);
      await vi.waitFor(() => expect(run.store.content).toBe('other screen text'));
      expect(run.store.hasPendingSave).toBe(false);
      expect(errorToasts()).toEqual([]);
    });

    it('drops an erasing save its debounce has not admitted yet', async () => {
      fakeDebounceTimers();
      const run = await cleanupWithTyping({ erase: true, debounceMs: 5, flush: false });
      storedDraftIs('other screen text');
      run.answer(false);
      await expect(run.cleanup).resolves.toEqual({ outcome: 'yielded' });
      // Past the debounce: the erasing save would have been sent by now.
      await vi.runAllTimersAsync();

      expect(stored[THREAD]).toBe('other screen text');
    });

    it('lets the erasing save drain when the kept thread is read and empty', async () => {
      const run = await cleanupWithTyping({ erase: true });
      stored[THREAD] = '';
      storedDraftIs('');
      run.answer(false);
      await expect(run.cleanup).resolves.toEqual({ outcome: 'kept' });
      await run.saved;

      expect(stored[THREAD]).toBe('');
      expect(run.store.threadId).toBe(THREAD);
      expect(errorToasts()).toEqual([]);
    });

    it('drops the erasing save and reports when the read fails', async () => {
      const run = await cleanupWithTyping({ erase: true });
      readFails(THREAD);
      run.answer(false);
      await expect(run.cleanup).resolves.toEqual({ outcome: 'yielded' });
      await run.saved;

      expect(stored[THREAD]).toBe('other screen text');
      expect(run.store.threadId).toBe(THREAD);
      expect(run.store.content).toBe('');
      expect(errorToasts()).toEqual([expect.stringContaining('temporary read failure')]);
      expect(await diagnostics()).toEqual(['Empty-draft cleanup: Could not read the draft another screen may have saved']);
    });

    it('drops the erasing save before passing on a failed delete', async () => {
      const run = await cleanupWithTyping({ erase: true });
      run.fail(new Error('delete failed'));
      await expect(run.cleanup).rejects.toThrow('delete failed');
      await run.saved;

      expect(stored[THREAD]).toBe('other screen text');
      expect(run.store.threadId).toBe(THREAD);
    });
  });

  it('a second cleanup behind a deletion is refused because the thread is gone', async () => {
    const run = await cleanupWithTyping();
    const again = run.store.deleteEmptyThread(THREAD, async () => false);
    run.answer(true);

    expect((await run.cleanup).outcome).toBe('deleted');
    await expect(again).rejects.toBeInstanceOf(DraftThreadDeletedError);
    await run.saved;
    expect(stored[THREAD]).toBe('other screen text');
  });
});

