import { describe, expect, it } from 'vitest';
import { TransportError, DisconnectedError } from './wsClient';
import {
  SESSION_REFUSAL,
  STEP_UP_BIOMETRIC_REFUSAL,
  STEP_UP_PASSKEY_REFUSAL,
  STEP_UP_REFUSAL,
  UNKNOWN_SCOPE_REFUSAL,
  grantBlockedTitle,
  isScopeRefusal,
  isStepUpRefusal,
  presentScope,
  scopeRefusalMessage,
  scopeRefusalPresentation,
  stepUpProofUsable,
} from './scopeRefusal';
import { HOME_BACKEND } from './backendKey';
import { __resetPasskeyOfferForTest, setPasskeysAvailableFromBootstrap } from './passkey';
import {
  __resetBiometricStepUpStateForTest,
  setBiometricStepUpState,
} from './biometricStepUpState';
import { allOfGrants, anyOfGrants } from './scopes';

function refusal(scope?: string): TransportError {
  return new TransportError('scope_required', 'not authorized', { scope });
}

describe('grantBlockedTitle', () => {
  // Each reason a control is off has its own true sentence: a refusal only
  // for a known grant, and neither an unanswered computer nor an unknown
  // owner is told it refused or that a connection would fix it.
  it('says why a control is off for each answer, and nothing when it may act', () => {
    expect(grantBlockedTitle('granted')).toBeUndefined();
    expect(grantBlockedTitle('refused')).toBe('Not granted to this device');
    expect(grantBlockedTitle('pending')).toBe('Unavailable until this computer connects');
    expect(grantBlockedTitle('unrouted')).toBe('Unavailable until the computer that holds this is known');
    expect(grantBlockedTitle('offline')).toBe('Unavailable while this computer is offline');
  });

  it('judges a control that needs every grant and one that needs any', () => {
    // A bulk action over threads on several computers.
    expect(allOfGrants(['granted', 'granted'])).toBe('granted');
    expect(allOfGrants(['granted', 'unrouted'])).toBe('unrouted');
    expect(allOfGrants(['unrouted', 'pending'])).toBe('pending');
    expect(allOfGrants(['pending', 'refused'])).toBe('refused');
    // A control that acts on whichever computer the person picks.
    expect(anyOfGrants(['refused', 'granted'])).toBe('granted');
    expect(anyOfGrants(['refused', 'unrouted'])).toBe('unrouted');
    expect(anyOfGrants(['unrouted', 'pending'])).toBe('pending');
    expect(anyOfGrants(['refused'])).toBe('refused');
    expect(anyOfGrants([])).toBe('refused');
  });
});

describe('scopeRefusal', () => {
  it('names the capability the backend named', () => {
    const presentation = scopeRefusalPresentation(refusal('threads:autonomy'));
    expect(presentation?.title).toContain('workflows');
    expect(presentation?.hint).toContain('Devices');
  });

  // A tab stays loaded across a backend update, so a newer backend can
  // refuse with a name this bundle has no word for. Saying so vaguely beats
  // a surface that silently does not work. The lookup is a plain object, so
  // `constructor` and `toString` would type as capability names under an
  // `in` check and hand back a function where a sentence belongs.
  it.each([
    ['an unknown capability name', 'quantum:entangle'],
    ['a refusal that names no capability', undefined],
    ['an empty capability name', ''],
    ['the prototype property constructor', 'constructor'],
    ['the prototype property toString', 'toString'],
  ])('degrades %s to the generic sentence', (_name, scope) => {
    expect(scopeRefusalPresentation(refusal(scope))).toEqual(UNKNOWN_SCOPE_REFUSAL);
  });

  it('answers `host` with the presence remedy, not a grant or step-up remedy', () => {
    // Nobody can be granted `host`, and ScopeHost strictly requires host
    // presence (never satisfiable by passkey or biometric step-up).
    __resetPasskeyOfferForTest();
    __resetBiometricStepUpStateForTest();
    const prevPKC = Object.getOwnPropertyDescriptor(window, 'PublicKeyCredential');
    const prevCreds = Object.getOwnPropertyDescriptor(navigator, 'credentials');
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function FakePKC() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { get: () => Promise.resolve(null), create: () => Promise.resolve(null) },
    });
    try {
      expect(presentScope('host')).toEqual(STEP_UP_REFUSAL);
      expect(stepUpProofUsable(HOME_BACKEND)).toBe(false);

      setPasskeysAvailableFromBootstrap(true, HOME_BACKEND);
      expect(stepUpProofUsable(HOME_BACKEND)).toBe(true);
      expect(presentScope('host')).toEqual(STEP_UP_REFUSAL);
      expect(scopeRefusalPresentation(refusal('host'))).toEqual(STEP_UP_REFUSAL);

      setPasskeysAvailableFromBootstrap(false, HOME_BACKEND);
      setBiometricStepUpState(HOME_BACKEND, {
        hardwareAvailable: true,
        enrolledOnBackend: true,
        localKeyPresent: true,
        invalidated: false,
        synced: true,
      });
      expect(stepUpProofUsable(HOME_BACKEND)).toBe(true);
      expect(presentScope('host')).toEqual(STEP_UP_REFUSAL);
      expect(scopeRefusalPresentation(refusal('host'))).toEqual(STEP_UP_REFUSAL);
    } finally {
      if (prevPKC) Object.defineProperty(window, 'PublicKeyCredential', prevPKC);
      else Reflect.deleteProperty(window, 'PublicKeyCredential');
      if (prevCreds) Object.defineProperty(navigator, 'credentials', prevCreds);
      else Reflect.deleteProperty(navigator, 'credentials');
      __resetPasskeyOfferForTest();
      __resetBiometricStepUpStateForTest();
    }
  });

  it('answers the `session` floor with the pairing remedy, not a grant one', () => {
    // Unreachable for a session caller — the floor admits on session
    // presence alone — so the sentence is for the only way it could
    // arrive: a backend that did not accept this device's session.
    expect(presentScope('session')).toEqual(SESSION_REFUSAL);
    expect(SESSION_REFUSAL.hint).not.toBe(STEP_UP_REFUSAL.hint);
  });

  it('treats a step-up refusal as its own kind', () => {
    const err = new TransportError('step_up_required', 'not authorized');
    expect(isStepUpRefusal(err)).toBe(true);
    expect(isScopeRefusal(err)).toBe(false);
    expect(scopeRefusalPresentation(err)).toEqual(STEP_UP_REFUSAL);
  });

  it('uses TransportError.backend to choose the step-up remedy for attached computers', () => {
    __resetPasskeyOfferForTest();
    const prevPKC = Object.getOwnPropertyDescriptor(window, 'PublicKeyCredential');
    const prevCreds = Object.getOwnPropertyDescriptor(navigator, 'credentials');
    Object.defineProperty(window, 'PublicKeyCredential', { configurable: true, value: function FakePKC() {} });
    Object.defineProperty(navigator, 'credentials', {
      configurable: true,
      value: { get: () => Promise.resolve(null), create: () => Promise.resolve(null) },
    });
    try {
      setPasskeysAvailableFromBootstrap(true, HOME_BACKEND);
      setPasskeysAvailableFromBootstrap(false, 'remote-b');

      const remoteErr = new TransportError('step_up_required', 'not authorized', { backend: 'remote-b' });
      const homeErr = new TransportError('step_up_required', 'not authorized', { backend: HOME_BACKEND });

      expect(scopeRefusalPresentation(remoteErr)).toEqual(STEP_UP_REFUSAL);
      expect(scopeRefusalPresentation(homeErr)).toEqual(STEP_UP_PASSKEY_REFUSAL);
      expect(scopeRefusalMessage(remoteErr)).toBe(`${STEP_UP_REFUSAL.title} ${STEP_UP_REFUSAL.hint}`);

      setPasskeysAvailableFromBootstrap(false, HOME_BACKEND);
      setPasskeysAvailableFromBootstrap(true, 'remote-b');
      expect(scopeRefusalPresentation(remoteErr)).toEqual(STEP_UP_PASSKEY_REFUSAL);
      expect(scopeRefusalPresentation(homeErr)).toEqual(STEP_UP_REFUSAL);

      // Hardware biometric step-up is shown when usable on that backend and passkeys are absent.
      setBiometricStepUpState(HOME_BACKEND, {
        hardwareAvailable: true,
        enrolledOnBackend: true,
        localKeyPresent: true,
        invalidated: false,
        synced: true,
      });
      expect(scopeRefusalPresentation(homeErr)).toEqual(STEP_UP_BIOMETRIC_REFUSAL);
      expect(scopeRefusalPresentation(remoteErr)).toEqual(STEP_UP_PASSKEY_REFUSAL);
    } finally {
      if (prevPKC) Object.defineProperty(window, 'PublicKeyCredential', prevPKC);
      else Reflect.deleteProperty(window, 'PublicKeyCredential');
      if (prevCreds) Object.defineProperty(navigator, 'credentials', prevCreds);
      else Reflect.deleteProperty(navigator, 'credentials');
      __resetPasskeyOfferForTest();
      __resetBiometricStepUpStateForTest();
    }
  });

  it('answers null for anything that is not an authorization refusal', () => {
    // The null is what keeps an ordinary method failure from being
    // reported to somebody as a permissions problem.
    expect(scopeRefusalPresentation(new TransportError('method_error', 'boom'))).toBeNull();
    expect(scopeRefusalPresentation(new TransportError('auth_failed', 'nope', { reason: 'expired_session' }))).toBeNull();
    expect(scopeRefusalPresentation(new DisconnectedError('socket closed'))).toBeNull();
    expect(scopeRefusalPresentation(new Error('plain'))).toBeNull();
    expect(scopeRefusalPresentation(undefined)).toBeNull();
    expect(scopeRefusalMessage(new Error('plain'))).toBeNull();
  });

  it('folds a refusal into one line for a toast', () => {
    const line = scopeRefusalMessage(refusal('git:operate'));
    expect(line).toContain('git actions');
    expect(line).toContain('Devices');
  });
});
