import { afterEach, describe, expect, it, vi } from 'vitest';
import { flushSync } from 'svelte';
import {
  __resetBackendNicknamesForTest, backendDisplayName, getAttachedBackends, setBackendNickname,
  threadMachine, threadMachineUnreachable, threadMachineUnreachableSettled, verifiedThreadMachine,
} from './attachedBackends.svelte';
import {
  __setTransportStatusForTest, backendUnreachableSettled, UNREACHABLE_SETTLE_MS,
} from './transportStatus.svelte';
import { draftPlaceholderId } from '../utils/draftPlaceholderId';
import { __resetEntityIndexForTest, noteProject, noteThread } from '../transport/entityIndex';
import { HOME_BACKEND } from '../transport/backendKey';
import { DisconnectedError } from '../transport/wsClient';
import { __resetBackendIdentityForTest, setBackendIdentityFromBootstrap } from '../transport/backendIdentity';
import { forgetRememberedIdentity, rememberIdentity } from '../transport/rememberedIdentity';
import { setHostWindowFromBootstrap } from '../transport/pageHost';
import { userFacingError } from '../utils/userFacingError';
import { REMOTE_BACKEND_UUID, resetStagedBackends, stageBackend } from '../../test/helpers/backends';
import { probeReactivity } from '../../test/helpers/reactivity.svelte';

afterEach(__resetEntityIndexForTest);

it('places a draft placeholder on the computer of the project its id names', () => {
  noteProject('remote-project', 'laptop');
  const draft = draftPlaceholderId('main', 'remote-project', 'chat');
  expect(threadMachine(draft, null)).toBe('laptop');
  expect(threadMachine(draft, 'remote-project')).toBe('laptop');
});

it('places a thread by its own row before any project', () => {
  noteProject('remote-project', 'laptop');
  noteThread('thread-1', HOME_BACKEND, 0);
  expect(threadMachine('thread-1', 'remote-project')).toBe(HOME_BACKEND);
  expect(threadMachine('unknown-thread', 'remote-project')).toBe('laptop');
});

describe('verifiedThreadMachine', () => {
  const DESK_UUID = '11111111-2222-4333-8444-555555555555';

  function stageTwo(): void {
    resetStagedBackends();
    stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID });
    stageBackend({ id: 'desk', backendId: DESK_UUID });
  }

  afterEach(resetStagedBackends);

  it('answers a known owner', () => {
    stageTwo();
    noteThread('owned', 'desk', 2);
    expect(verifiedThreadMachine('owned')).toBe('desk');
  });

  it('answers a draft placeholder through the project its id names', () => {
    stageTwo();
    noteProject('remote-project', 'laptop');
    expect(verifiedThreadMachine(draftPlaceholderId('main', 'remote-project', 'chat'))).toBe('laptop');
    expect(verifiedThreadMachine(draftPlaceholderId('main', 'unknown-project', 'chat'))).toBeNull();
  });

  it('answers the sole attached computer for an unknown owner, and no computer with several', () => {
    resetStagedBackends();
    // The page's own computer is the one attached.
    expect(verifiedThreadMachine('unknown')).toBe(HOME_BACKEND);
    stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID });
    // Never HOME, which `threadMachine` answers for display.
    expect(threadMachine('unknown', null)).toBe(HOME_BACKEND);
    expect(verifiedThreadMachine('unknown')).toBeNull();
  });

  it('answers no computer for a thread two computers claim at one epoch', () => {
    stageTwo();
    noteThread('contested', 'laptop', 3);
    noteThread('contested', 'desk', 3);
    expect(threadMachine('contested', null)).toBe('laptop');
    expect(verifiedThreadMachine('contested')).toBeNull();
    // A higher epoch settles it.
    noteThread('contested', 'desk', 4);
    expect(verifiedThreadMachine('contested')).toBe('desk');
  });

  it('follows attach, detach and ownership reactively', () => {
    resetStagedBackends();
    const probe = probeReactivity(() => verifiedThreadMachine('thread'));
    try {
      expect(probe.latest).toBe(HOME_BACKEND);
      stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID });
      flushSync();
      expect(probe.latest).toBeNull();
      noteThread('thread', 'laptop', 0);
      flushSync();
      expect(probe.latest).toBe('laptop');
      noteThread('thread', HOME_BACKEND, 0);
      flushSync();
      expect(probe.latest).toBeNull();
      resetStagedBackends();
      flushSync();
      expect(probe.latest).toBe(HOME_BACKEND);
    } finally {
      probe.dispose();
    }
  });
});

// Thread rows dim and relabel a computer's threads only once it has been
// in an outage for UNREACHABLE_SETTLE_MS without a break, so a spotty
// connection never flips them. The composer's answer does not wait.
describe('threadMachineUnreachableSettled', () => {
  let laptop: ReturnType<typeof stageBackend>;
  let probe: ReturnType<typeof probeReactivity<boolean>> | null = null;

  function stage(status: 'connected' | 'disconnected' = 'connected'): void {
    vi.useFakeTimers();
    resetStagedBackends();
    laptop = stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID, status });
    noteThread('remote-thread', 'laptop', 0);
    probe = probeReactivity(() => threadMachineUnreachableSettled('remote-thread', null));
  }
  function settled(): boolean {
    flushSync();
    return probe!.latest;
  }

  afterEach(() => {
    probe?.dispose();
    probe = null;
    vi.useRealTimers();
  });

  it('never dims for a drop shorter than the settle time', () => {
    stage();
    laptop.setStatus('reconnecting');
    expect(threadMachineUnreachable('remote-thread', null)).toBe(true);
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 1);
    expect(settled()).toBe(false);
    laptop.setStatus('connected');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS * 4);
    expect(settled()).toBe(false);
  });

  it('dims once a drop lasts the settle time, and clears the moment it reconnects', () => {
    stage();
    laptop.setStatus('reconnecting');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
    expect(settled()).toBe(true);
    laptop.setStatus('connected');
    expect(settled()).toBe(false);
    expect(threadMachineUnreachable('remote-thread', null)).toBe(false);
    // The next drop counts from its own start.
    laptop.setStatus('reconnecting');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 1);
    expect(settled()).toBe(false);
    vi.advanceTimersByTime(1);
    expect(settled()).toBe(true);
  });

  it('never dims through repeated short drops', () => {
    stage();
    for (let i = 0; i < 6; i++) {
      laptop.setStatus('reconnecting');
      vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 5_000);
      expect(settled()).toBe(false);
      laptop.setStatus('connected');
      vi.advanceTimersByTime(1_000);
      expect(settled()).toBe(false);
    }
  });

  it('counts one drop from its start through each attempt it reports, and leaves nothing armed past a reconnect', () => {
    stage();
    laptop.setStatus('reconnecting');
    vi.advanceTimersByTime(10_000);
    // The ladder reports each attempt while the computer stays down.
    laptop.setStatus('reconnecting');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 10_000);
    expect(settled()).toBe(true);
    laptop.setStatus('connected');
    laptop.setStatus('reconnecting');
    vi.advanceTimersByTime(10_000);
    laptop.setStatus('reconnecting');
    laptop.setStatus('connected');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS * 2);
    expect(settled()).toBe(false);
  });

  // The first dial in flight is not an outage yet; its failure starts one.
  it('counts a computer that never connects from its first failed dial', () => {
    stage('disconnected');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS * 2);
    expect(settled()).toBe(false);
    laptop.setStatus('reconnecting');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 1);
    expect(settled()).toBe(false);
    vi.advanceTimersByTime(1);
    expect(settled()).toBe(true);
  });

  // A computer that answered it is starting (a cold attach, a long
  // migration) is not unreachable, however long it starts.
  it('never dims a computer while it is starting, and starting ends a drop', () => {
    stage('disconnected');
    laptop.setStatus('starting');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS * 3);
    expect(settled()).toBe(false);
    // A drop, then the computer answers that it is starting for 40 s.
    laptop.setStatus('connected');
    laptop.setStatus('reconnecting');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 5_000);
    laptop.setStatus('starting');
    vi.advanceTimersByTime(40_000);
    expect(settled()).toBe(false);
    // Starting also clears a drop that had already settled.
    laptop.setStatus('reconnecting');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
    expect(settled()).toBe(true);
    laptop.setStatus('starting');
    expect(settled()).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('counts a refusal as an outage', () => {
    stage();
    laptop.setStatus('unauthorized');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
    expect(settled()).toBe(true);
  });

  it('forgets a detached computer, with nothing left to fire', () => {
    stage();
    laptop.setStatus('reconnecting');
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS - 1);
    resetStagedBackends();
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS * 2);
    expect(backendUnreachableSettled('laptop')).toBe(false);
    expect(vi.getTimerCount()).toBe(0);
  });

  it('never dims on a page with one computer: the banner explains that outage', () => {
    vi.useFakeTimers();
    resetStagedBackends();
    __setTransportStatusForTest({ status: 'reconnecting', nextAttemptAt: null });
    vi.advanceTimersByTime(UNREACHABLE_SETTLE_MS);
    expect(backendUnreachableSettled(HOME_BACKEND)).toBe(true);
    expect(threadMachineUnreachableSettled('home-thread', null)).toBe(false);
    __setTransportStatusForTest({ status: 'connected', nextAttemptAt: null });
    expect(backendUnreachableSettled(HOME_BACKEND)).toBe(false);
  });
});

describe('connection errors name their computer', () => {
  afterEach(resetStagedBackends);

  // installConnectionErrorNaming runs before each test that loads this
  // store (testResets.ts), as src/main.ts runs it at boot.
  it('reads the attached computer’s name, and says “The computer” once it has detached', () => {
    resetStagedBackends();
    stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID, name: 'Nexus' });
    const err = new DisconnectedError('computer offline', { backend: 'laptop', reason: 'offline' });
    expect(userFacingError(err)).toBe('Nexus is offline.');
    expect(new DisconnectedError('gone', { backend: 'detached', reason: 'closed' }).message)
      .toBe('The computer is no longer connected.');
  });

  it('names a computer offline since the page opened as its row does', () => {
    resetStagedBackends();
    __resetBackendIdentityForTest();
    // No live identity: the computer has not answered since this page
    // opened. It was last seen as Nexus; its pairing called it Laptop.
    rememberIdentity('laptop', { backendId: REMOTE_BACKEND_UUID, generation: 'generation-1', name: 'Nexus' });
    stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID, name: 'Laptop' });
    const entry = getAttachedBackends().find((candidate) => candidate.id === 'laptop')!;
    const offline = () => new DisconnectedError('computer offline', { backend: 'laptop', reason: 'offline' }).message;
    expect(backendDisplayName(entry)).toBe('Nexus');
    expect(offline()).toBe('Nexus is offline.');
    // This page's nickname for it wins, as on its row.
    expect(setBackendNickname('laptop', 'Lab box')).toBe(true);
    expect(backendDisplayName(entry)).toBe('Lab box');
    expect(offline()).toBe('Lab box is offline.');
    __resetBackendNicknamesForTest();
    forgetRememberedIdentity('laptop');
  });

  it('calls the computer the host window runs on “This computer”, and names it on any other page', () => {
    resetStagedBackends();
    stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID, name: 'Nexus' });
    const homeOffline = () => new DisconnectedError('computer offline', { backend: HOME_BACKEND, reason: 'offline' }).message;
    // The test setup pins the page as the host's own window.
    expect(homeOffline()).toBe('This computer is not responding.');
    expect(new DisconnectedError('computer offline', { backend: 'laptop', reason: 'offline' }).message).toBe('Nexus is offline.');
    // A browser tab or phone on another computer: its home is a computer
    // like any other.
    setHostWindowFromBootstrap(false);
    const home = getAttachedBackends().find((entry) => entry.id === HOME_BACKEND)!;
    expect(homeOffline()).toBe(`${backendDisplayName(home)} is offline.`);
    setHostWindowFromBootstrap(true);
  });

  it('does not subscribe an effect that builds the error', () => {
    resetStagedBackends();
    stageBackend({ id: 'laptop', backendId: REMOTE_BACKEND_UUID, name: 'Nexus' });
    // Connected, so its name is read through this page's nicknames.
    setBackendIdentityFromBootstrap(REMOTE_BACKEND_UUID, 'generation-1', 'Nexus', 'laptop');
    const probe = probeReactivity(() => new DisconnectedError('computer offline', { backend: 'laptop', reason: 'offline' }).message);
    expect(probe.latest).toBe('Nexus is offline.');
    expect(setBackendNickname('laptop', 'Lab box')).toBe(true);
    flushSync();
    expect(probe.evaluations).toBe(1);
    // The next failure reads the new name.
    expect(new DisconnectedError('computer offline', { backend: 'laptop', reason: 'offline' }).message).toBe('Lab box is offline.');
    probe.dispose();
    __resetBackendNicknamesForTest();
    __resetBackendIdentityForTest();
  });
});
