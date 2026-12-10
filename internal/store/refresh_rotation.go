package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
)

var (
	ErrRefreshReuse      = errors.New("store: refresh secret reused for a different renewal")
	ErrRefreshSuperseded = errors.New("store: refresh renewal already superseded")
	// ErrRefreshSuccessorTaken: the proposed successor already names a
	// secret. A client that persisted one successor and presents it beside
	// an UNSPENT predecessor is proposing a secret that exists, which no
	// retry of the same pair can ever fix — so it is a refusal, not the
	// temporary failure a constraint violation would otherwise read as.
	ErrRefreshSuccessorTaken = errors.New("store: proposed refresh successor already exists")
)

// RefreshRotation carries digests only. Recoverable means the client chose and
// persisted NextHash's secret before posting; legacy server-chosen successors
// cannot prove that a repeated predecessor is the same operation.
type RefreshRotation struct {
	SessionID, DeviceID            string
	OldHash, NextHash              []byte
	Now, AccessUntil, RefreshUntil int64
	Recoverable                    bool
	// NotReady, when set, is the caller's reason it cannot return the new
	// credential. The rotation still classifies the presentation, answering
	// reuse, superseded or an unknown or expired secret as it would, and
	// refuses with NotReady, writing nothing, where it would have committed.
	NotReady error
}

type RefreshRotationResult struct {
	Session  Session
	Secret   RefreshSecret
	Replayed bool
}

// RotateRefreshSecret commits the entire generation change durably. A crash,
// failed insert or revocation cannot leave a spent predecessor without its
// successor, nor let an acknowledgment rewind after a power loss.
func (s *Store) RotateRefreshSecret(ctx context.Context, in RefreshRotation) (_ RefreshRotationResult, err error) {
	var out RefreshRotationResult
	if in.SessionID == "" || in.DeviceID == "" || len(in.OldHash) != 32 || len(in.NextHash) != 32 ||
		in.Now <= 0 || in.AccessUntil <= in.Now || in.RefreshUntil <= in.Now ||
		subtle.ConstantTimeCompare(in.OldHash, in.NextHash) == 1 {
		return out, errors.New("store: invalid refresh rotation")
	}
	tx, release, err := s.beginDurableTx(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	defer rollbackTx(tx, "store: create refresh successor", &err)
	// The proof was checked by identity. Recheck its session/device inside
	// this same writer transaction so revocation cannot race the extension.
	session, err := scanSession(tx.QueryRowContext(ctx, sessionSelect+`
        WHERE s.id = ? AND s.device_id = ? AND s.revoked_at IS NULL
          AND s.activated_at IS NOT NULL
          AND d.revoked_at IS NULL`, in.SessionID, in.DeviceID))
	if err != nil {
		return out, err
	}
	// The predecessor must exist, spent or not. A recovery is proven by the
	// spent predecessor's RECORDED successor matching the proposed one;
	// without the predecessor there is no receipt, and accepting the
	// proposed successor on its own would let any copy of the live head
	// mint access without ever spending it, which is exactly what reuse
	// detection exists to catch. The pruner keeps a spent predecessor for
	// as long as its successor is unspent (DeleteRefreshSecretsExpiredBefore).
	old, err := scanRefreshSecret(tx.QueryRowContext(ctx, `SELECT `+refreshSecretColumns+` FROM refresh_secrets WHERE secret_hash = ?`, in.OldHash))
	if err != nil {
		return out, err
	}
	if old.SessionID != session.ID {
		return out, sql.ErrNoRows
	}
	if old.Spent() || old.ExpiresAt <= in.Now {
		if !in.Recoverable {
			if old.Spent() {
				return out, ErrRefreshReuse
			}
			return out, sql.ErrNoRows
		}
		if !old.Spent() {
			// Expired before it was ever spent: nothing to recover.
			return out, sql.ErrNoRows
		}
		if subtle.ConstantTimeCompare(old.NextSecretHash, in.NextHash) != 1 {
			return out, ErrRefreshReuse
		}
		next, err := scanRefreshSecret(tx.QueryRowContext(ctx, `SELECT `+refreshSecretColumns+` FROM refresh_secrets WHERE secret_hash = ?`, in.NextHash))
		if err != nil {
			return out, err
		}
		if next.SessionID != session.ID {
			return out, sql.ErrNoRows
		}
		if next.Spent() {
			return out, ErrRefreshSuperseded
		}
		if next.ExpiresAt <= in.Now {
			return out, sql.ErrNoRows
		}
		out.Secret, out.Replayed = next, true
	} else {
		var recorded []byte
		if in.Recoverable {
			recorded = in.NextHash
		}
		if _, err := tx.ExecContext(ctx, `UPDATE refresh_secrets SET consumed_at = ?, consumed_by = ?, next_secret_hash = ? WHERE id = ?`, in.Now, in.DeviceID, recorded, old.ID); err != nil {
			return out, err
		}
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM refresh_secrets WHERE secret_hash = ?`, in.NextHash).Scan(&taken); err != nil {
			return out, err
		}
		if taken > 0 {
			return out, ErrRefreshSuccessorTaken
		}
		if out.Secret, err = insertRefreshSecret(tx, session.ID, in.NextHash, in.Now, in.RefreshUntil); err != nil {
			return out, fmt.Errorf("store: create refresh successor: %w", err)
		}
	}
	if in.NotReady != nil {
		return RefreshRotationResult{}, in.NotReady
	}
	session.ExpiresAt = max(session.ExpiresAt, in.AccessUntil)
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET expires_at = ? WHERE id = ?`, session.ExpiresAt, session.ID); err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	out.Session = session
	return out, nil
}
