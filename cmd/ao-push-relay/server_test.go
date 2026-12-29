package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type recordedVerify struct {
	platform  string
	address   string
	requestID string
	nonce     string
}

type fakeProvider struct {
	mu         sync.Mutex
	verifies   []recordedVerify
	deliveries []DeliveryRequest
	sendErr    error
	verifyErr  error
}

func (f *fakeProvider) SendVerification(_ context.Context, platform, address, requestID, nonce string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.verifyErr != nil {
		return f.verifyErr
	}
	f.verifies = append(f.verifies, recordedVerify{platform, address, requestID, nonce})
	return nil
}

func (f *fakeProvider) SendPayload(_ context.Context, req DeliveryRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deliveries = append(f.deliveries, req)
	return f.sendErr
}

func doJSON(t *testing.T, handler http.Handler, method, path, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.RemoteAddr = "198.51.100.1:12345"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestRelayFullLifecycleEnrollmentSendRotateRevoke(t *testing.T) {
	store := NewMemoryStore()
	prov := &fakeProvider{}
	srv := NewServer(store, prov)
	h := srv.Handler()

	// 1. Phone initiates enrollment challenge.
	rec := doJSON(t, h, http.MethodPost, "/v1/installations/challenge", "", map[string]any{
		"platform": "android", "address": "fid-1", "requestId": "req-1",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("challenge status = %d body=%s", rec.Code, rec.Body.String())
	}
	var ch challengeResp
	if err := json.Unmarshal(rec.Body.Bytes(), &ch); err != nil {
		t.Fatal(err)
	}
	if ch.InstallationID == "" || ch.MgmtSecret == "" {
		t.Fatalf("missing installationId or mgmtSecret: %+v", ch)
	}
	if len(prov.verifies) != 1 || prov.verifies[0].address != "fid-1" || prov.verifies[0].requestID != "req-1" {
		t.Fatalf("verifies = %+v", prov.verifies)
	}
	// Nonce must never be returned in the HTTP response.
	if strings.Contains(rec.Body.String(), prov.verifies[0].nonce) {
		t.Fatal("challenge HTTP response leaked verification nonce")
	}

	// Cannot create a grant before confirming the challenge.
	rec = doJSON(t, h, http.MethodPost, "/v1/grants", ch.MgmtSecret, map[string]any{"installationId": ch.InstallationID})
	if rec.Code != http.StatusConflict {
		t.Fatalf("unconfirmed create grant status = %d, want 409", rec.Code)
	}

	// Wrong nonce is rejected.
	rec = doJSON(t, h, http.MethodPost, "/v1/installations/confirm", ch.MgmtSecret, map[string]any{
		"installationId": ch.InstallationID, "requestId": "req-1", "nonce": "wrong",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("wrong nonce confirm status = %d, want 409", rec.Code)
	}

	// 2. Confirm with received silent push nonce.
	rec = doJSON(t, h, http.MethodPost, "/v1/installations/confirm", ch.MgmtSecret, map[string]any{
		"installationId": ch.InstallationID, "requestId": "req-1", "nonce": prov.verifies[0].nonce,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm status = %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Phone creates a per-host grant.
	rec = doJSON(t, h, http.MethodPost, "/v1/grants", ch.MgmtSecret, map[string]any{"installationId": ch.InstallationID})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create grant status = %d body=%s", rec.Code, rec.Body.String())
	}
	var gr createGrantResp
	if err := json.Unmarshal(rec.Body.Bytes(), &gr); err != nil {
		t.Fatal(err)
	}

	// 4. Host sends opaque ciphertext using sendSecret.
	rec = doJSON(t, h, http.MethodPost, "/v1/send", gr.SendSecret, map[string]any{
		"grantId": gr.GrantID, "priority": "high", "ttlSeconds": 3600, "payload": "ciphertext-1",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("send status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(prov.deliveries) != 1 || prov.deliveries[0].Address != "fid-1" || prov.deliveries[0].Payload != "ciphertext-1" {
		t.Fatalf("deliveries = %+v", prov.deliveries)
	}

	// 5. Phone rotates address without disturbing existing address until confirmed.
	rec = doJSON(t, h, http.MethodPost, "/v1/installations/challenge", ch.MgmtSecret, map[string]any{
		"installationId": ch.InstallationID, "platform": "android", "address": "fid-2", "requestId": "req-2",
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("rotate challenge status = %d", rec.Code)
	}
	// Before confirm, sends still go to fid-1.
	rec = doJSON(t, h, http.MethodPost, "/v1/send", gr.SendSecret, map[string]any{
		"grantId": gr.GrantID, "priority": "normal", "ttlSeconds": 3600, "payload": "ciphertext-2",
	})
	if rec.Code != http.StatusOK || prov.deliveries[1].Address != "fid-1" {
		t.Fatalf("pre-confirm send = %d addr=%q", rec.Code, prov.deliveries[1].Address)
	}
	// Confirm rotation -> existing host grant automatically reaches fid-2!
	rec = doJSON(t, h, http.MethodPost, "/v1/installations/confirm", ch.MgmtSecret, map[string]any{
		"installationId": ch.InstallationID, "requestId": "req-2", "nonce": prov.verifies[1].nonce,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate confirm status = %d", rec.Code)
	}
	rec = doJSON(t, h, http.MethodPost, "/v1/send", gr.SendSecret, map[string]any{
		"grantId": gr.GrantID, "priority": "high", "ttlSeconds": 3600, "payload": "ciphertext-3",
	})
	if rec.Code != http.StatusOK || prov.deliveries[2].Address != "fid-2" {
		t.Fatalf("post-confirm send = %d addr=%q", rec.Code, prov.deliveries[2].Address)
	}

	// 6. Phone revokes the grant unilaterally; host immediately receives 410 grant_gone.
	rec = doJSON(t, h, http.MethodDelete, "/v1/grants/"+gr.GrantID, ch.MgmtSecret, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete grant status = %d", rec.Code)
	}
	rec = doJSON(t, h, http.MethodPost, "/v1/send", gr.SendSecret, map[string]any{
		"grantId": gr.GrantID, "priority": "high", "ttlSeconds": 3600, "payload": "ciphertext-4",
	})
	if rec.Code != http.StatusGone {
		t.Fatalf("post-revoke send status = %d, want 410", rec.Code)
	}
}

func TestRelayAddressGoneSuspendsWithoutDeletingGrantAndRecoversOnReconfirm(t *testing.T) {
	store := NewMemoryStore()
	prov := &fakeProvider{}
	srv := NewServer(store, prov)
	h := srv.Handler()

	// Enroll + confirm + grant.
	rec := doJSON(t, h, http.MethodPost, "/v1/installations/challenge", "", map[string]any{
		"platform": "android", "address": "fid-dead", "requestId": "r1",
	})
	var ch challengeResp
	_ = json.Unmarshal(rec.Body.Bytes(), &ch)
	_ = doJSON(t, h, http.MethodPost, "/v1/installations/confirm", ch.MgmtSecret, map[string]any{
		"installationId": ch.InstallationID, "requestId": "r1", "nonce": prov.verifies[0].nonce,
	})
	rec = doJSON(t, h, http.MethodPost, "/v1/grants", ch.MgmtSecret, map[string]any{"installationId": ch.InstallationID})
	var gr createGrantResp
	_ = json.Unmarshal(rec.Body.Bytes(), &gr)

	// Provider returns UNREGISTERED -> 409 address_suspended (NOT 410 grant_gone).
	prov.sendErr = ErrAddressGone
	rec = doJSON(t, h, http.MethodPost, "/v1/send", gr.SendSecret, map[string]any{
		"grantId": gr.GrantID, "priority": "high", "ttlSeconds": 3600, "payload": "ct",
	})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "address_suspended") {
		t.Fatalf("UNREGISTERED response = %d %s, want 409 address_suspended", rec.Code, rec.Body.String())
	}

	// Subsequent sends short-circuit without calling provider while dead.
	before := len(prov.deliveries)
	rec = doJSON(t, h, http.MethodPost, "/v1/send", gr.SendSecret, map[string]any{
		"grantId": gr.GrantID, "priority": "high", "ttlSeconds": 3600, "payload": "ct",
	})
	if rec.Code != http.StatusConflict || len(prov.deliveries) != before {
		t.Fatalf("dead address called provider again: code=%d count=%d", rec.Code, len(prov.deliveries))
	}

	// Phone re-confirms new address -> same grant resumes working.
	prov.sendErr = nil
	_ = doJSON(t, h, http.MethodPost, "/v1/installations/challenge", ch.MgmtSecret, map[string]any{
		"installationId": ch.InstallationID, "platform": "android", "address": "fid-alive", "requestId": "r2",
	})
	_ = doJSON(t, h, http.MethodPost, "/v1/installations/confirm", ch.MgmtSecret, map[string]any{
		"installationId": ch.InstallationID, "requestId": "r2", "nonce": prov.verifies[1].nonce,
	})
	rec = doJSON(t, h, http.MethodPost, "/v1/send", gr.SendSecret, map[string]any{
		"grantId": gr.GrantID, "priority": "high", "ttlSeconds": 3600, "payload": "ct-back",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("recovered send status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestFCMProviderSendsFIDAndDetectsTypedUnregisteredOnly(t *testing.T) {
	var gotBody string
	var status int
	var respBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		gotBody = buf.String()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	defer ts.Close()

	p := &FCMProvider{
		endpoint: ts.URL,
		tokens:   oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "adc-tok", Expiry: time.Now().Add(time.Hour)}),
		client:   ts.Client(),
		useFID:   true,
	}

	status = http.StatusOK
	respBody = `{"name":"projects/p/messages/1"}`
	if err := p.SendPayload(context.Background(), DeliveryRequest{
		Platform: "android", Address: "fid-abc", GrantID: "g-1", Priority: "high", TTLSeconds: 3600, Payload: "enc",
	}); err != nil {
		t.Fatalf("SendPayload: %v", err)
	}
	want := `{"message":{"fid":"fid-abc","data":{"ct":"enc","gid":"g-1","v":"1"},"android":{"priority":"high","ttl":"3600s"}}}`
	if strings.TrimSpace(gotBody) != want {
		t.Fatalf("FCM body = %s, want %s", gotBody, want)
	}

	// Bare 404 is NOT ErrAddressGone.
	status = http.StatusNotFound
	respBody = ""
	if err := p.SendPayload(context.Background(), DeliveryRequest{
		Platform: "android", Address: "fid-abc", GrantID: "g-1", Priority: "high", TTLSeconds: 3600, Payload: "enc",
	}); err == nil || err == ErrAddressGone {
		t.Fatalf("bare 404 err = %v, want non-ErrAddressGone", err)
	}

	// Typed FCM UNREGISTERED IS ErrAddressGone.
	status = http.StatusNotFound
	respBody = `{"error":{"code":404,"status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"UNREGISTERED"}]}}`
	if err := p.SendPayload(context.Background(), DeliveryRequest{
		Platform: "android", Address: "fid-abc", GrantID: "g-1", Priority: "high", TTLSeconds: 3600, Payload: "enc",
	}); err != ErrAddressGone {
		t.Fatalf("UNREGISTERED err = %v, want ErrAddressGone", err)
	}
}
