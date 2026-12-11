package deviceclient

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"agent-overflow/internal/atomicfile"
)

func (c *Client) rotate(ctx context.Context, observed Session) error {
	// Read first: another process may already have renewed or renamed this file.
	var held Session
	if err := c.sessionTransaction(ctx, func(_ string, latest *Session) error { held = *latest; return nil }); err != nil {
		return err
	}
	if held.RefreshSecret != observed.RefreshSecret {
		return nil
	}
	if held.RefreshSecret == "" {
		return ErrSessionEnded
	}
	// Persist the proposed successor before sending to /auth/token/recover so
	// another process or a retry after a lost reply completes the same renewal.
	ready := false
	if err := c.sessionTransaction(ctx, func(path string, latest *Session) error {
		if latest.RefreshSecret != held.RefreshSecret {
			return nil
		}
		if latest.PendingNextSecret == "" {
			secret := make([]byte, 32)
			if _, err := rand.Read(secret); err != nil {
				return err
			}
			latest.PendingNextSecret = base64.RawURLEncoding.EncodeToString(secret)
			if err := writeSession(path, *latest); err != nil {
				return err
			}
		}
		held = *latest
		ready = true
		return nil
	}); err != nil {
		return err
	}
	if !ready {
		return nil
	}
	body, err := json.Marshal(struct {
		RefreshSecret     string `json:"refreshSecret"`
		NextRefreshSecret string `json:"nextRefreshSecret,omitempty"`
	}{held.RefreshSecret, held.PendingNextSecret})
	if err != nil {
		return err
	}
	exchangeCtx, endExchange := c.rotationWait(ctx)
	if err := exchangeCtx.Err(); err != nil {
		endExchange()
		return err
	}
	issued, exchangeErr := c.exchange(exchangeCtx, c.http, authTokenRecoverPath, body, &held, "")
	endExchange()
	// Compare AFTER the network too. A suspended process's late grant/refusal
	// cannot roll back a newer generation, delete a re-pairing, or lose a rename.
	return c.sessionTransaction(ctx, func(path string, latest *Session) error {
		if !sameRenewal(*latest, held) {
			return nil
		}
		if exchangeErr != nil {
			var refusal *Refusal
			if !errors.As(exchangeErr, &refusal) {
				return exchangeErr
			}
			if refusal.Reason == reasonPendingConfirmation {
				return ErrAwaitingConfirmation
			}
			if !renewalRefusalEndsSession(refusal.Reason) {
				return exchangeErr
			}
			if err := atomicfile.Remove(path); err != nil {
				return err
			}
			c.retireLocked()
			c.session = Session{BackendID: latest.BackendID, Endpoint: latest.Endpoint}
			return fmt.Errorf("%w (%s)", ErrSessionEnded, refusal.Reason)
		}
		if issued.SessionID != held.SessionID || issued.RefreshSecret == "" || (held.PendingNextSecret != "" && issued.RefreshSecret != held.PendingNextSecret) {
			return errors.New("deviceclient: backend returned a different renewal; saved recovery state retained")
		}
		latest.Credential = issued.Credential
		latest.ExpiresAtMs = issued.ExpiresAtMs
		latest.RefreshSecret = issued.RefreshSecret
		latest.RefreshExpiresAtMs = issued.RefreshExpiresAtMs
		latest.PendingNextSecret = ""
		if len(issued.Scopes) > 0 {
			latest.Scopes = issued.Scopes
		}
		return writeSession(path, *latest)
	})
}

// rotationWait is what a rotation's network wait runs on. ctx is the
// rotation's own, which retirement ends (retireLocked). The owner's lifetime
// (WithLifetime) ends the wait immediately because PendingNextSecret was saved
// before sending, so the next rotation, in this process or the next, completes
// the same operation.
func (c *Client) rotationWait(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if c.lifetime == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(c.lifetime, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// Unknown future reasons are not evidence that this pairing ended. Keep the
// profile until a build that understands the verdict can act on it.
func renewalRefusalEndsSession(reason string) bool {
	switch reason {
	case "missing_proof", "malformed_proof", "key_mismatch", "invalid_signature",
		"unknown_session", "revoked_session", "expired_session", "unknown_credential",
		"revoked_device", "proof_not_bound", "proof_downgraded", "refresh_reused",
		"passkey_unavailable", "passkey_challenge_unknown", "passkey_refused":
		return true
	default:
		return false
	}
}
