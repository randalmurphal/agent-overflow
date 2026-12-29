# internal/push

End-to-end encrypted push envelope builder and relay client (`RelaySender`).
The hosted relay (`cmd/ao-push-relay`) owns FCM/APNs credentials; this package
holds no provider secrets and encrypts every notification with a per-grant
AES-256-GCM key before leaving the host.

- Encrypt every payload (including retractions) with AES-256-GCM and AAD
  `"ao-push-v1:" + grantId` so ciphertext cannot be replayed across grants and
  neither the relay nor Google/Apple sees thread titles, bodies, backend IDs,
  or routes.
- Enforce `MaxEncryptedPayloadBytes` (3200 bytes) by trimming display text
  without truncating `id`, `backend`, `rev`, `exp`, or `target`.
- Distinguish `ErrGrantGone` (HTTP 410, delete local grant conditionally) from
  `ErrAddressSuspended` (HTTP 409, keep grant while phone refreshes address)
  and transient errors.
- Resolve the relay URL only from `DefaultRelayURL` or host env
  `AO_PUSH_RELAY_URL`; never accept a relay URL from a remote device.

Tests use in-process `httptest.Server` or harness recorders and never contact
external services.
