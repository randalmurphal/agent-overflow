package store

import (
	"testing"
	"time"
)

func TestDeviceStepUpKeyLifecycleAndRevocationClearsKey(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	owner, err := st.EnsureOwnerUser("Owner")
	if err != nil {
		t.Fatalf("EnsureOwnerUser: %v", err)
	}
	now := time.Now().UnixMilli()
	phone, err := st.CreateDevice(owner.ID, "Pixel 9", "phone", "android")
	if err != nil {
		t.Fatalf("CreateDevice: %v", err)
	}
	other, err := st.CreateDevice(owner.ID, "Pixel 8", "phone", "android")
	if err != nil {
		t.Fatalf("CreateDevice(other): %v", err)
	}
	key := seedSigningKey(t, st)
	phoneSess := Session{
		ID:           "sess-phone",
		UserID:       owner.ID,
		DeviceID:     phone.ID,
		BindingClass: "device-bound",
		Scopes:       []string{"threads:read"},
		SigningKeyID: key.ID,
		CreatedAt:    now,
		ExpiresAt:    now + int64(time.Hour/time.Millisecond),
		ActivatedAt:  now,
	}
	if err := seedLiveSession(st, phoneSess); err != nil {
		t.Fatalf("seedLiveSession(phone): %v", err)
	}
	otherSess := phoneSess
	otherSess.ID = "sess-other"
	otherSess.DeviceID = other.ID
	if err := seedLiveSession(st, otherSess); err != nil {
		t.Fatalf("seedLiveSession(other): %v", err)
	}

	const jwk = `{"crv":"P-256","kty":"EC","x":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","y":"BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"}`
	const thumb = "stepup-thumb-1"

	// 1. Live session enrolls step-up key.
	ok, err := st.SetDeviceStepUpKeyForLiveSession(phone.ID, phoneSess.ID, jwk, thumb, "strongbox", now)
	if err != nil || !ok {
		t.Fatalf("SetDeviceStepUpKeyForLiveSession = %v, %v; want true, nil", ok, err)
	}
	loaded, err := st.GetDevice(phone.ID)
	if err != nil {
		t.Fatalf("GetDevice: %v", err)
	}
	if loaded.StepUpPublicKey != jwk || loaded.StepUpKeyThumbprint != thumb || loaded.StepUpKeyLevel != "strongbox" || loaded.StepUpEnrolledAt != now {
		t.Fatalf("loaded device step-up metadata = %+v", loaded)
	}

	// 2. Duplicate thumbprint on another device is rejected by unique index.
	if _, err := st.SetDeviceStepUpKeyForLiveSession(other.ID, otherSess.ID, jwk, thumb, "tee", now); err == nil {
		t.Fatal("duplicate step-up key thumbprint on second device succeeded")
	}

	// 3. Invalid key level is rejected by CHECK constraint.
	if _, err := st.SetDeviceStepUpKeyForLiveSession(other.ID, otherSess.ID, jwk, "stepup-thumb-2", "software", now); err == nil {
		t.Fatal("invalid step_up_key_level 'software' succeeded")
	}

	// 4. Revoking the device clears all step-up columns; restoring never revives them.
	if _, err := st.RevokeDevice(phone.ID, now+1); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	afterRevoke, err := st.GetDevice(phone.ID)
	if err != nil {
		t.Fatalf("GetDevice(after revoke): %v", err)
	}
	if afterRevoke.StepUpPublicKey != "" || afterRevoke.StepUpKeyThumbprint != "" || afterRevoke.StepUpKeyLevel != "" || afterRevoke.StepUpEnrolledAt != 0 {
		t.Fatalf("RevokeDevice left step-up key metadata: %+v", afterRevoke)
	}
	restored, err := st.RestoreDevice(phone.ID)
	if err != nil || !restored {
		t.Fatalf("RestoreDevice = %v, %v; want true, nil", restored, err)
	}
	afterRestore, err := st.GetDevice(phone.ID)
	if err != nil {
		t.Fatalf("GetDevice(after restore): %v", err)
	}
	if afterRestore.StepUpPublicKey != "" || afterRestore.StepUpKeyThumbprint != "" || afterRestore.StepUpKeyLevel != "" || afterRestore.StepUpEnrolledAt != 0 {
		t.Fatalf("RestoreDevice revived step-up key metadata: %+v", afterRestore)
	}

	// 5. Revoked session cannot enroll a step-up key even after device restore.
	ok, err = st.SetDeviceStepUpKeyForLiveSession(phone.ID, phoneSess.ID, jwk, "stepup-thumb-3", "tee", now+2)
	if err != nil || ok {
		t.Fatalf("SetDeviceStepUpKeyForLiveSession with revoked session = %v, %v; want false, nil", ok, err)
	}

	// 6. ClearDeviceStepUpKey clears an active key and is idempotent.
	ok, err = st.SetDeviceStepUpKeyForLiveSession(other.ID, otherSess.ID, jwk, thumb, "tee", now+3)
	if err != nil || !ok {
		t.Fatalf("SetDeviceStepUpKeyForLiveSession(other after revoke freed thumb) = %v, %v", ok, err)
	}
	cleared, err := st.ClearDeviceStepUpKey(other.ID)
	if err != nil || !cleared {
		t.Fatalf("ClearDeviceStepUpKey = %v, %v; want true, nil", cleared, err)
	}
	clearedAgain, err := st.ClearDeviceStepUpKey(other.ID)
	if err != nil || clearedAgain {
		t.Fatalf("second ClearDeviceStepUpKey = %v, %v; want false, nil", clearedAgain, err)
	}

	// 7. Non-phone device classes and matching ordinary key_thumbprint are rejected by SQL.
	browser, err := st.CreateDevice(owner.ID, "Chrome", "browser", "mac")
	if err != nil {
		t.Fatalf("CreateDevice(browser): %v", err)
	}
	browserSess := phoneSess
	browserSess.ID = "sess-browser"
	browserSess.DeviceID = browser.ID
	if err := seedLiveSession(st, browserSess); err != nil {
		t.Fatalf("seedLiveSession(browser): %v", err)
	}
	if ok, err := st.SetDeviceStepUpKeyForLiveSession(browser.ID, browserSess.ID, jwk, "stepup-thumb-browser", "tee", now+4); err != nil || ok {
		t.Fatalf("SetDeviceStepUpKeyForLiveSession(browser) = %v, %v; want false, nil", ok, err)
	}
	if _, err := st.db.Exec(`UPDATE devices SET key_thumbprint = ? WHERE id = ?`, "same-thumb", other.ID); err != nil {
		t.Fatalf("seed key_thumbprint: %v", err)
	}
	if ok, err := st.SetDeviceStepUpKeyForLiveSession(other.ID, otherSess.ID, jwk, "same-thumb", "tee", now+5); err != nil || ok {
		t.Fatalf("SetDeviceStepUpKeyForLiveSession(same key_thumbprint) = %v, %v; want false, nil", ok, err)
	}
}
