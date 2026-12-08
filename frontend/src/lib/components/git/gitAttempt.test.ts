import { describe, expect, it, vi } from 'vitest';
import { runGitAttempt } from './gitAttempt';
import { DisconnectedError } from '../../transport/wsClient';
import { installComputerNamer } from '../../transport/disconnectWording';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import type { WorkspaceRef } from '../../types/git';

const workspace = { backend: 'nexus', path: '/repo' } as unknown as WorkspaceRef;

describe('runGitAttempt', () => {
  it('reports a write refused before it left this page as failed, without asking for its outcome', async () => {
    installComputerNamer((key) => (key === 'nexus' ? { name: 'Nexus', local: false } : null));
    const refused = new DisconnectedError('computer offline', { backend: 'nexus', reason: 'offline' });
    // No GetGitActionOutcome mock: asking would fail this test.
    const answer = await runGitAttempt(workspace, 'push', async () => { throw refused; });
    expect(answer).toEqual({ kind: 'failed', message: 'Nexus is offline.', error: refused });
  });

  it('asks what a write did when its answer was lost', async () => {
    const ask = vi.fn(async () => ({ state: 'unknown' }));
    setBindingMock('GetGitActionOutcome', ask);
    const dropped = new DisconnectedError('socket closed', { backend: 'nexus', reason: 'lost' });
    await expect(runGitAttempt(workspace, 'push', async () => { throw dropped; })).resolves.toEqual({ kind: 'unknown' });
    expect(ask).toHaveBeenCalledOnce();
  });
});
