import { describe, expect, it } from 'vitest';
import { writeFailure } from './lostWrite';
import { DisconnectedError, TransportError } from '../transport/wsClient';
import { installComputerNamer } from '../transport/disconnectWording';

describe('writeFailure', () => {
  it('says a write refused before it left this page did not happen, naming the computer', () => {
    installComputerNamer((key) => (key === 'nexus' ? { name: 'Nexus', local: false } : null));
    const refused = new DisconnectedError('computer offline', { backend: 'nexus', reason: 'offline' });
    expect(writeFailure(refused)).toEqual({ unconfirmed: false, sentence: 'Nexus is offline.' });
  });

  it('keeps a write whose answer was lost unconfirmed', () => {
    const dropped = new DisconnectedError('socket closed', { backend: 'nexus', reason: 'lost' });
    expect(writeFailure(dropped).unconfirmed).toBe(true);
    expect(writeFailure(new TransportError('timeout', 'RPC 7 timed out after 60000ms')).unconfirmed).toBe(true);
  });
});
