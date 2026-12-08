import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { setBindingMock } from '../../test/mocks/bindings-app';
import { getToasts, removeToast } from './toast.svelte';
import { computerSetupOffer } from './computerSetup.svelte';
import { computerSSH, releaseSSHSetup, SSH_SETUP_POLL_MS, sshSetup, trackSSHSetup } from './computerSSH.svelte';

const started = { id: 'setup', target: 'gpu', state: 'connecting', step: 'installing', binary: 'agent-overflow' };

beforeEach(() => { vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] }); });
afterEach(() => {
  vi.useRealTimers();
  for (const toast of getToasts()) removeToast(toast.id);
});

// A dialog closed after consent: the store follows the setup to its end,
// saves the profile with the executable the setup installed, and says so.
it('saves the installed executable and toasts when the dialog already closed', async () => {
  let state: Record<string, unknown> = started;
  setBindingMock('GetSSHConnection', async () => state);
  trackSSHSetup(started);
  releaseSSHSetup('setup');
  await vi.advanceTimersByTimeAsync(SSH_SETUP_POLL_MS);
  expect(sshSetup('setup')?.shown).toBe(false);
  state = { ...started, state: 'connected', computerId: 'gpu-id', binary: '~/.local/bin/agent-overflow' };
  await vi.advanceTimersByTimeAsync(SSH_SETUP_POLL_MS);
  expect(computerSSH('gpu-id')).toEqual({ target: 'gpu', binary: '~/.local/bin/agent-overflow' });
  expect(getToasts().map((toast) => toast.message)).toEqual(['Connected to gpu']);
  expect(sshSetup('setup')).toBeUndefined();
  // The SSH setup was this window's pairing: it offers to set the computer up.
  expect(computerSetupOffer()).toBe('gpu-id');
});

it('toasts a failure nobody is watching and says nothing of a cancel', async () => {
  setBindingMock('GetSSHConnection', async () => ({ ...started, state: 'error', error: 'gpu did not confirm the pairing' }));
  trackSSHSetup(started);
  releaseSSHSetup('setup');
  await vi.advanceTimersByTimeAsync(SSH_SETUP_POLL_MS);
  expect(getToasts().map((toast) => toast.message)).toEqual(['Could not connect gpu: gpu did not confirm the pairing']);
  removeToast(getToasts()[0].id);

  setBindingMock('GetSSHConnection', async () => ({ ...started, id: 'second', state: 'canceled' }));
  trackSSHSetup({ ...started, id: 'second' });
  releaseSSHSetup('second');
  await vi.advanceTimersByTimeAsync(SSH_SETUP_POLL_MS);
  expect(getToasts()).toEqual([]);
  expect(sshSetup('second')).toBeUndefined();
  expect(computerSetupOffer()).toBeNull();
});

// A shown setup keeps its settled status for the dialog until it closes.
it('keeps a settled setup for the dialog that shows it', async () => {
  setBindingMock('GetSSHConnection', async () => ({ ...started, state: 'connected', computerId: 'gpu-id' }));
  trackSSHSetup(started);
  await vi.advanceTimersByTimeAsync(SSH_SETUP_POLL_MS);
  expect(sshSetup('setup')?.status.state).toBe('connected');
  expect(getToasts()).toEqual([]);
  releaseSSHSetup('setup');
  expect(sshSetup('setup')).toBeUndefined();
});
