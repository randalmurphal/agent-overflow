import { describe, expect, it, vi } from 'vitest';
import { disconnectSentence, installComputerNamer, noVerifiedRouteFor, noVerifiedRouteSentence, type ComputerName, type DisconnectReason } from './disconnectWording';
import { DisconnectedError } from './wsClient';
import { errString } from '../utils/errors';
import { userFacingError } from '../utils/userFacingError';
import { errorLayers, errorReport } from '../utils/errorReport';

const names: Record<string, string> = { nexus: 'Nexus', colon: 'Lab: GPU box' };
const namer = (key: string): ComputerName | null => (key in names ? { name: names[key], local: false } : null);

describe('disconnectSentence', () => {
  it('names the computer in every reason, as the subject', () => {
    installComputerNamer(namer);
    const expected: Record<DisconnectReason, string> = {
      unreachable: 'Nexus is unreachable.',
      offline: 'Nexus is offline.',
      lost: 'Nexus disconnected before answering.',
      starting: 'Nexus is still starting.',
      closed: 'Nexus is no longer connected.',
      unauthorized: "Nexus did not accept this browser's sign-in. Open a new link from Agent Overflow on that computer.",
      'pairing-required': 'Nexus needs this device to be paired with it. Open a pairing link on this device.',
    };
    for (const [reason, sentence] of Object.entries(expected)) {
      expect(disconnectSentence(reason as DisconnectReason, 'nexus')).toBe(sentence);
    }
    expect(noVerifiedRouteSentence('nexus')).toBe('Nexus did not answer at any verified address.');
  });

  it('calls the computer this window runs on "This computer", which is not responding rather than offline', () => {
    installComputerNamer(() => ({ name: 'ryzen-shine', local: true }));
    expect(disconnectSentence('offline', '')).toBe('This computer is not responding.');
    expect(disconnectSentence('unreachable', '')).toBe('This computer is not responding.');
    expect(disconnectSentence('lost', '')).toBe('This computer disconnected before answering.');
    expect(disconnectSentence('starting', '')).toBe('This computer is still starting.');
  });

  it('reads as a sentence with no namer, an unknown computer, or a namer that fails', () => {
    installComputerNamer(null);
    expect(disconnectSentence('offline', 'nexus')).toBe('The computer is offline.');
    installComputerNamer(namer);
    expect(disconnectSentence('offline', 'unknown')).toBe('The computer is offline.');
    expect(noVerifiedRouteFor('  ')).toBe('The computer did not answer at any verified address.');
    const logged = vi.spyOn(console, 'error').mockImplementation(() => {});
    installComputerNamer(() => { throw new Error('registry torn down'); });
    expect(disconnectSentence('unreachable', 'nexus')).toBe('The computer is unreachable.');
    expect(logged).toHaveBeenCalledOnce();
  });
});

describe('DisconnectedError for a computer', () => {
  it('carries the computer and reads as its sentence through errString and userFacingError', () => {
    installComputerNamer(namer);
    const err = new DisconnectedError('transport unreachable', {
      backend: 'nexus',
      reason: 'unreachable',
      cause: new Error('Nexus did not answer at any verified address.'),
    });
    expect(err.backend).toBe('nexus');
    expect(err.reason).toBe('unreachable');
    expect(err.diagnostic).toBe('transport unreachable: Nexus did not answer at any verified address.');
    expect(errString(err)).toBe('Nexus is unreachable.');
    // The ": " in the diagnostic never reaches the trimmer, which would keep
    // only the cause.
    expect(userFacingError(err)).toBe('Nexus is unreachable.');
  });

  it('keeps a computer name that holds a colon whole', () => {
    installComputerNamer(namer);
    const err = new DisconnectedError('socket closed', { backend: 'colon', closeCode: 1006 });
    expect(err.reason).toBe('lost');
    expect(userFacingError(err)).toBe('Lab: GPU box disconnected before answering.');
    expect(errString(err)).toBe('Lab: GPU box disconnected before answering.');
  });

  it('lists the transport account under Details without repeating the cause it quotes', () => {
    installComputerNamer(namer);
    const route = new Error('Nexus did not answer at any verified address.');
    const err = new DisconnectedError('transport unreachable', { backend: 'nexus', reason: 'unreachable', cause: route });
    expect(errorLayers(errorReport(err))).toEqual([
      'Nexus is unreachable.',
      'transport unreachable: Nexus did not answer at any verified address.',
    ]);
    const closed = new DisconnectedError('socket closed', { backend: 'nexus', closeCode: 1012, closeReason: 'restarting', cause: new Error('socket error') });
    expect(errorLayers(errorReport(closed))).toEqual([
      'Nexus disconnected before answering.',
      'socket closed (code 1012, restarting)',
      'socket error',
    ]);
  });

  it('leaves an error built without a computer as its caller wrote it', () => {
    installComputerNamer(namer);
    const err = new DisconnectedError('Highlight computer is no longer attached');
    expect(err.backend).toBeUndefined();
    expect(err.reason).toBeUndefined();
    expect(err.message).toBe('Highlight computer is no longer attached');
    expect(err.diagnostic).toBe(err.message);
    expect(errorLayers(errorReport(err))).toEqual(['Highlight computer is no longer attached']);
  });
});
