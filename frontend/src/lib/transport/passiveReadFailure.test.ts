import { describe, expect, it } from 'vitest';
import { isPassiveConnectionFailure } from './passiveReadFailure';
import { DisconnectedError, TransportError } from './wsClient';
import { ReadDeadlineError } from '../utils/readBeforeDeadline';

const refusal = (reason?: string) => new TransportError('auth_failed', 'not authorized', { reason });

describe('isPassiveConnectionFailure', () => {
  it('takes a credential refusal on the code, not the reason', () => {
    expect(isPassiveConnectionFailure(refusal('expired_session'))).toBe(true);
    // A refusal whose reason this build cannot read is still a refusal.
    expect(isPassiveConnectionFailure(refusal('reason_from_a_later_phase'))).toBe(true);
    expect(isPassiveConnectionFailure(refusal(undefined))).toBe(true);
  });

  it('takes a lost connection and a missed read deadline', () => {
    expect(isPassiveConnectionFailure(new DisconnectedError('socket closed'))).toBe(true);
    expect(isPassiveConnectionFailure(new ReadDeadlineError())).toBe(true);
  });

  it('leaves every other failure visible', () => {
    expect(isPassiveConnectionFailure(new TransportError('method_error', 'not authorized'))).toBe(false);
    expect(isPassiveConnectionFailure(new Error('auth_failed'))).toBe(false);
    expect(isPassiveConnectionFailure('auth_failed')).toBe(false);
    expect(isPassiveConnectionFailure(undefined)).toBe(false);
  });
});
