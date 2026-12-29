package push

import (
	"encoding/hex"
	"strings"
	"testing"

	"agent-overflow/internal/notify"
)

func testKey32() []byte {
	k, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	return k
}

func TestMessageForEncryptsRealTitleAndBindsGrantAAD(t *testing.T) {
	key := testKey32()
	send := notify.Send{
		ID:     "thread:t-42",
		Kind:   notify.KindTurnComplete,
		Title:  "Fix the parser",
		Body:   "Completed",
		Target: notify.Target{Kind: notify.TargetThread, ThreadID: "t-42", BackendID: "be-1"},
	}

	msg, err := MessageFor(send, "grant-1", "secret-1", key, "android", "be-1", "MacBook Pro", 7, 1_700_000_000_000)
	if err != nil {
		t.Fatalf("MessageFor: %v", err)
	}
	if msg.Priority != "high" || msg.TTLSeconds != DefaultTTLSeconds {
		t.Fatalf("priority/ttl = %q/%d, want high/%d", msg.Priority, msg.TTLSeconds, DefaultTTLSeconds)
	}
	// Ciphertext must not contain plaintext strings.
	for _, secret := range []string{"Fix the parser", "MacBook Pro", "thread:t-42", "be-1"} {
		if strings.Contains(msg.Payload, secret) {
			t.Fatalf("ciphertext leaked plaintext %q", secret)
		}
	}

	// Decrypting with matching grantID and key recovers full envelope.
	env, err := DecryptEnvelope("grant-1", key, msg.Payload)
	if err != nil {
		t.Fatalf("DecryptEnvelope: %v", err)
	}
	if env.Title != "Fix the parser" || env.Body != "Completed" || env.Computer != "MacBook Pro" ||
		env.ID != "thread:t-42" || env.Backend != "be-1" || env.Rev != 7 || env.Retract {
		t.Fatalf("decrypted envelope = %+v", env)
	}
	if env.ExpiresAt != 1_700_000_000_000+int64(DefaultTTLSeconds)*1000 {
		t.Fatalf("exp = %d", env.ExpiresAt)
	}

	// Cross-grant replay must fail GCM authentication (AAD mismatch).
	if _, err := DecryptEnvelope("grant-other", key, msg.Payload); err == nil {
		t.Fatal("DecryptEnvelope accepted wrong grantID AAD")
	}
	// Wrong key must fail.
	badKey := append([]byte(nil), key...)
	badKey[0] ^= 0xff
	if _, err := DecryptEnvelope("grant-1", badKey, msg.Payload); err == nil {
		t.Fatal("DecryptEnvelope accepted wrong key")
	}
}

func TestMessageForRetractionUsesNormalPriorityAndEqualTTL(t *testing.T) {
	key := testKey32()
	retract := notify.Send{ID: "thread:t-42", Kind: notify.KindTurnComplete, Retract: true}
	msg, err := MessageFor(retract, "grant-1", "secret-1", key, "android", "be-1", "MacBook Pro", 8, 1_700_000_000_000)
	if err != nil {
		t.Fatalf("MessageFor retract: %v", err)
	}
	if msg.Priority != "normal" || msg.TTLSeconds != DefaultTTLSeconds {
		t.Fatalf("retract priority/ttl = %q/%d, want normal/%d", msg.Priority, msg.TTLSeconds, DefaultTTLSeconds)
	}
	env, err := DecryptEnvelope("grant-1", key, msg.Payload)
	if err != nil {
		t.Fatalf("DecryptEnvelope: %v", err)
	}
	if !env.Retract || env.Title != "" || env.Body != "" || env.Target != "" || env.Rev != 8 {
		t.Fatalf("retract envelope = %+v", env)
	}
}

// TestCrossLanguageVector pins an exact Go-encrypted ciphertext vector that
// Android's PushCryptoTest.java decrypts identically on the JVM.
func TestCrossLanguageVector(t *testing.T) {
	key := testKey32()
	nonce, _ := hex.DecodeString("a1a2a3a4a5a6a7a8a9aaabac")
	env := Envelope{
		Version:   1,
		ID:        "thread:t-1",
		Backend:   "be-1",
		Computer:  "Workstation",
		Kind:      notify.KindApprovalNeeded,
		Rev:       42,
		ExpiresAt: 1_700_003_600_000,
		Title:     "Run tests",
		Body:      "Approval needed",
		Target:    `{"kind":"thread","threadId":"t-1"}`,
	}
	ct, err := encryptEnvelopeWithNonce("grant-vec-1", key, env, nonce)
	if err != nil {
		t.Fatalf("encryptEnvelopeWithNonce: %v", err)
	}
	got, err := DecryptEnvelope("grant-vec-1", key, ct)
	if err != nil {
		t.Fatalf("DecryptEnvelope: %v", err)
	}
	if got != env {
		t.Fatalf("roundtrip = %+v, want %+v", got, env)
	}
	// Pinned bit-for-bit against mobile/android/.../push/PushCryptoTest.java.
	const wantVector = "oaKjpKWmp6ipqqusXc3xTc5kEk3nGpBKdrakAQf2ThUDaGWlzr1VMQdzArh3ppzZgRRl3vBf1ZSwCiSEwFXwjVJJvYdF9TYAg0IQIp0HXWZsxFk-7f7pA5_ieNekd036Srwq-HnJ163GvWU8F70vAMIKGB2lxDsqLOfJQp1UOVdGCF7sC-0f4SmNoHNppPbwCwhhenxOPR9UQP_yNNeLYJIt2jDUGpDBYTAi3f8u6slI8WmTP9PVxDdowMwFsBP6nzmTvPb_FHQXir9jWZkfnQ9TX8pilqvhJTrJVEDlFRRo_U_eS7MlrzvQzkuHQddp9SjaRUh3lw8"
	if ct != wantVector {
		t.Fatalf("cross-language vector drifted:\ngot:  %s\nwant: %s", ct, wantVector)
	}
}
