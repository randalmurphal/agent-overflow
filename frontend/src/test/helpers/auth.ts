import { vi } from 'vitest';

export interface WebAuthnStubOptions {
  create?: (options?: CredentialCreationOptions) => Promise<Credential | null>;
  get?: (options?: CredentialRequestOptions) => Promise<Credential | null>;
}

/**
 * Installs minimal WebAuthn globals (`window.PublicKeyCredential` and
 * `navigator.credentials`) and returns a cleanup callback that restores the
 * previous descriptors.
 */
export function stubWebAuthn(options: WebAuthnStubOptions = {}): () => void {
  const prevPKC = Object.getOwnPropertyDescriptor(window, 'PublicKeyCredential');
  const prevCreds = Object.getOwnPropertyDescriptor(navigator, 'credentials');
  Object.defineProperty(window, 'PublicKeyCredential', {
    configurable: true,
    value: function FakePublicKeyCredential() {},
  });
  Object.defineProperty(navigator, 'credentials', {
    configurable: true,
    value: {
      create: options.create ?? vi.fn(async () => null),
      get: options.get ?? vi.fn(async () => null),
    },
  });
  return () => {
    if (prevPKC) Object.defineProperty(window, 'PublicKeyCredential', prevPKC);
    else Reflect.deleteProperty(window, 'PublicKeyCredential');
    if (prevCreds) Object.defineProperty(navigator, 'credentials', prevCreds);
    else Reflect.deleteProperty(navigator, 'credentials');
  };
}

/** Build a JSON `Response` with explicit `Content-Type: application/json`. */
export function jsonResponse(
  body: unknown,
  status = 200,
  headers: Record<string, string> = {},
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...headers },
  });
}

/** Build a `/auth/pair` or `/auth/passkey/finish` token grant response. */
export function makeTokenGrantResponse(overrides: Record<string, unknown> = {}): Response {
  return jsonResponse({
    sessionId: 'sess-1',
    credential: 'cred-1',
    refreshSecret: 'ref-1',
    expiresAtMs: Date.now() + 900_000,
    ...overrides,
  });
}

/** Build a realistic WebAuthn `credentials.get` assertion object for `answerChallenge`. */
export function mockAssertionCredential(id = 'cred-id'): Credential {
  return {
    id,
    rawId: new Uint8Array([1, 2, 3, 4]).buffer,
    type: 'public-key',
    authenticatorAttachment: 'platform',
    getClientExtensionResults: () => ({}),
    response: {
      clientDataJSON: new Uint8Array([10, 11]).buffer,
      authenticatorData: new Uint8Array([12, 13]).buffer,
      signature: new Uint8Array([14, 15]).buffer,
      userHandle: new Uint8Array([16, 17]).buffer,
    },
  } as unknown as Credential;
}

/** Build a realistic WebAuthn `credentials.create` attestation object for `answerChallenge`. */
export function mockAttestationCredential(id = 'new-cred-id'): Credential {
  return {
    id,
    rawId: new Uint8Array([5, 6, 7, 8]).buffer,
    type: 'public-key',
    authenticatorAttachment: 'platform',
    getClientExtensionResults: () => ({}),
    response: {
      clientDataJSON: new Uint8Array([20, 21]).buffer,
      attestationObject: new Uint8Array([22, 23]).buffer,
      getTransports: () => ['internal'],
    },
  } as unknown as Credential;
}
