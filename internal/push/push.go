// Package push builds end-to-end encrypted notification envelopes and sends
// them to the Agent Overflow push relay.
//
// The relay owns provider delivery credentials (FCM / APNs) and maps revocable
// per-host grants to phone installations. This package never handles Firebase
// or Apple credentials, and encrypts all notification content (thread title,
// body, computer name, backend ID, and route target) with a per-grant
// AES-256-GCM key before it leaves the host.
package push

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"agent-overflow/internal/notify"
)

const (
	// EncKeyBytes is the required length of a per-grant AES-256-GCM key.
	EncKeyBytes = 32
	// EnvelopeVersion is the current E2EE push envelope wire version.
	EnvelopeVersion = 1
	// DefaultTTLSeconds is the wire TTL for both alerts and retractions so
	// offline retractions do not expire before the alert they withdraw.
	DefaultTTLSeconds = 3600
	// MaxEncryptedPayloadBytes keeps the base64url ciphertext safely under the
	// 4096-byte FCM/APNs data payload ceiling after wrapper fields.
	MaxEncryptedPayloadBytes = 3200
)

// DefaultRelayURL is the hosted push relay URL compiled into official builds.
// Override at build time via -ldflags "-X agent-overflow/internal/push.DefaultRelayURL=..."
// or per host via AO_PUSH_RELAY_URL. Never accept a relay URL from a phone.
var DefaultRelayURL = "https://push.agentoverflow.dev"

// Sender delivers one prepared encrypted message for one grant.
type Sender interface {
	Send(ctx context.Context, message Message) error
}

// Relinquisher is an optional capability on Sender to tell the relay a host
// is permanently giving up its own grant (e.g. when the phone unregisters or
// is revoked on this computer).
type Relinquisher interface {
	RelinquishGrant(ctx context.Context, grantID, sendSecret string) error
}

// ErrGrantGone reports that the relay definitively rejected the grant (HTTP
// 410: revoked by the phone or expired). The caller drops the local grant row
// conditionally on (deviceID, grantID).
var ErrGrantGone = errors.New("push: grant was revoked or expired")

// ErrAddressSuspended reports that the phone's push address is temporarily
// unreachable at FCM/APNs (HTTP 409). The grant itself remains valid and
// resumes automatically once the phone re-confirms a new address at the relay.
var ErrAddressSuspended = errors.New("push: phone push address is suspended awaiting refresh")

// Envelope is the plaintext notification document encrypted inside Message.Payload.
type Envelope struct {
	Version   int         `json:"v"`
	ID        string      `json:"id"`
	Backend   string      `json:"backend"`
	Computer  string      `json:"computer,omitempty"`
	Kind      notify.Kind `json:"kind"`
	Rev       int64       `json:"rev"`
	ExpiresAt int64       `json:"exp"`
	Retract   bool        `json:"retract,omitempty"`
	Silent    bool        `json:"silent,omitempty"`
	Title     string      `json:"title,omitempty"`
	Body      string      `json:"body,omitempty"`
	Target    string      `json:"target,omitempty"`
}

// Message is one encrypted relay delivery for one grant.
// RelaySender sends only GrantID, SendSecret (Authorization header), Priority,
// TTLSeconds, and Payload. Envelope is kept in-memory for harness/tests and is
// never serialized to the relay.
type Message struct {
	GrantID    string
	SendSecret string
	Platform   string
	Tag        string
	Priority   string
	TTLSeconds int
	Payload    string
	Envelope   Envelope
}

// MessageFor validates, constructs, and encrypts one notification delivery for
// a single grant.
func MessageFor(
	send notify.Send,
	grantID, sendSecret string,
	encKey []byte,
	platform, backendID, computerName string,
	rev, nowMs int64,
) (Message, error) {
	if err := notify.ValidateSend(send); err != nil {
		return Message{}, err
	}
	if strings.TrimSpace(grantID) == "" {
		return Message{}, errors.New("push: grant id is required")
	}
	if strings.TrimSpace(sendSecret) == "" {
		return Message{}, errors.New("push: send secret is required")
	}
	if len(encKey) != EncKeyBytes {
		return Message{}, fmt.Errorf("push: encryption key must be %d bytes, got %d", EncKeyBytes, len(encKey))
	}
	if strings.TrimSpace(backendID) == "" {
		return Message{}, errors.New("push: backend id is required")
	}
	if rev <= 0 {
		return Message{}, errors.New("push: revision must be positive")
	}

	env := Envelope{
		Version:   EnvelopeVersion,
		ID:        send.ID,
		Backend:   backendID,
		Kind:      send.Kind,
		Rev:       rev,
		ExpiresAt: nowMs + int64(DefaultTTLSeconds)*1000,
		Retract:   send.Retract,
	}
	priority := "high"
	if send.Retract {
		priority = "normal"
	} else {
		target, err := notify.TargetJSON(send.Target)
		if err != nil {
			return Message{}, fmt.Errorf("push: encode notification target: %w", err)
		}
		env.Computer = computerName
		env.Silent = send.Silent
		env.Title = send.Title
		env.Body = send.Body
		env.Target = target
	}

	payload, finalEnv, err := encryptBoundedEnvelope(grantID, encKey, env)
	if err != nil {
		return Message{}, err
	}
	return Message{
		GrantID:    grantID,
		SendSecret: sendSecret,
		Platform:   platform,
		Tag:        send.ID,
		Priority:   priority,
		TTLSeconds: DefaultTTLSeconds,
		Payload:    payload,
		Envelope:   finalEnv,
	}, nil
}

func encryptBoundedEnvelope(grantID string, encKey []byte, env Envelope) (string, Envelope, error) {
	payload, err := EncryptEnvelope(grantID, encKey, env)
	if err != nil {
		return "", Envelope{}, err
	}
	if len(payload) <= MaxEncryptedPayloadBytes {
		return payload, env, nil
	}
	// Safely trim display text (body, then title, then computer) without ever
	// truncating id, backend, rev, exp, or target.
	for _, trim := range []func(*Envelope){
		func(e *Envelope) { e.Body = notify.SummaryLine(e.Body, 120) },
		func(e *Envelope) { e.Body = "" },
		func(e *Envelope) { e.Title = notify.SummaryLine(e.Title, 80) },
		func(e *Envelope) { e.Computer = notify.SummaryLine(e.Computer, 32) },
	} {
		trim(&env)
		payload, err = EncryptEnvelope(grantID, encKey, env)
		if err != nil {
			return "", Envelope{}, err
		}
		if len(payload) <= MaxEncryptedPayloadBytes {
			return payload, env, nil
		}
	}
	return "", Envelope{}, fmt.Errorf("push: encrypted payload (%d bytes) exceeds %d-byte limit", len(payload), MaxEncryptedPayloadBytes)
}

func envelopeAAD(grantID string) []byte {
	return []byte("ao-push-v1:" + grantID)
}

// EncryptEnvelope encrypts env with AES-256-GCM using a fresh 12-byte random
// nonce and grant-bound AAD, returning raw base64url(nonce || ciphertext || tag).
func EncryptEnvelope(grantID string, encKey []byte, env Envelope) (string, error) {
	return encryptEnvelopeWithNonce(grantID, encKey, env, nil)
}

func encryptEnvelopeWithNonce(grantID string, encKey []byte, env Envelope, fixedNonce []byte) (string, error) {
	if len(encKey) != EncKeyBytes {
		return "", fmt.Errorf("push: encryption key must be %d bytes", EncKeyBytes)
	}
	plain, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("push: marshal envelope: %w", err)
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return "", fmt.Errorf("push: aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("push: aes-gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if fixedNonce != nil {
		if len(fixedNonce) != len(nonce) {
			return "", fmt.Errorf("push: nonce must be %d bytes", len(nonce))
		}
		copy(nonce, fixedNonce)
	} else {
		if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
			return "", fmt.Errorf("push: generate nonce: %w", err)
		}
	}
	sealed := gcm.Seal(nonce, nonce, plain, envelopeAAD(grantID))
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// DecryptEnvelope authenticates and decrypts a base64url AES-256-GCM payload
// produced by EncryptEnvelope.
func DecryptEnvelope(grantID string, encKey []byte, payload string) (Envelope, error) {
	if len(encKey) != EncKeyBytes {
		return Envelope{}, fmt.Errorf("push: encryption key must be %d bytes", EncKeyBytes)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return Envelope{}, fmt.Errorf("push: decode payload: %w", err)
	}
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return Envelope{}, fmt.Errorf("push: aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return Envelope{}, fmt.Errorf("push: aes-gcm: %w", err)
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return Envelope{}, errors.New("push: payload truncated")
	}
	nonce := raw[:gcm.NonceSize()]
	ciphertext := raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ciphertext, envelopeAAD(grantID))
	if err != nil {
		return Envelope{}, fmt.Errorf("push: decrypt payload: %w", err)
	}
	var env Envelope
	if err := json.Unmarshal(plain, &env); err != nil {
		return Envelope{}, fmt.Errorf("push: decode envelope json: %w", err)
	}
	if env.Version != EnvelopeVersion {
		return Envelope{}, fmt.Errorf("push: unsupported envelope version %d", env.Version)
	}
	return env, nil
}
