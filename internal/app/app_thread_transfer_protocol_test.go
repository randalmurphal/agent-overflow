package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtransfer"
	"agent-overflow/internal/transport"
)

func TestBeginThreadTransferRefusesProtocolMismatchedPeerBeforeWritingRow(t *testing.T) {
	remotetest.Require(t)
	a := transferTestBackend(t)

	peerID := entityid.New()
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(transport.Health{
				Version:         "v0.2.0",
				BackendID:       peerID,
				ProtocolVersion: transport.ProtocolVersion + 1,
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(peerSrv.Close)

	dir := t.TempDir()
	if _, err := deviceclient.EnrollDeviceKey(dir); err != nil {
		t.Fatalf("EnrollDeviceKey: %v", err)
	}
	legacy := false
	if err := deviceclient.SaveSession(dir, deviceclient.Session{
		RefreshRecovery:    &legacy,
		BackendID:          peerID,
		BackendName:        "Newer Peer",
		Endpoint:           peerSrv.URL,
		SessionID:          "sess-1",
		Credential:         "cred-1",
		ExpiresAtMs:        time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret:      "ref-1",
		RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	manager, err := newTestBackends(t, dir, "Home", "darwin")
	if err != nil {
		t.Fatalf("newTestBackends: %v", err)
	}
	SetAttachedBackends(a, manager)

	projPath := t.TempDir()
	proj, err := a.store.CreateProject(store.Project{ID: entityid.New(), Name: "proj", Path: projPath})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	thread := store.Thread{
		ID:            entityid.New(),
		ProjectID:     proj.ID,
		Title:         "Transfer check",
		Provider:      "claude",
		RuntimeMode:   string(provider.RuntimeApprovalRequired),
		WorkspacePath: projPath,
		CreatedAt:     1,
		UpdatedAt:     1,
	}
	if err := a.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	opID := entityid.New()

	_, err = a.BeginThreadTransfer(context.Background(), thread.ID, opID, peerID, "copy", false)
	if err == nil {
		t.Fatal("expected BeginThreadTransfer to refuse protocol-mismatched peer")
	}
	code, _, isPublic := errorsx.PublicDetails(err)
	if !isPublic || code != "protocol_mismatch" {
		t.Fatalf("expected public protocol_mismatch error, got code=%q public=%v err=%v", code, isPublic, err)
	}
	if _, getErr := a.store.GetThreadTransfer(opID); getErr != store.ErrNotFound {
		t.Fatalf("expected no transfer row written on protocol mismatch, got err=%v", getErr)
	}
}

func TestDurableOutgoingTransferRefusesProtocolMismatchedPeerBeforeDial(t *testing.T) {
	remotetest.Require(t)
	a := transferTestBackend(t)

	peerID := entityid.New()
	var transferHits atomic.Int32
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(transport.Health{
				Version:         "v0.2.0",
				BackendID:       peerID,
				ProtocolVersion: transport.ProtocolVersion + 1,
			})
			return
		}
		transferHits.Add(1)
		t.Errorf("unexpected HTTP request to mismatched transfer peer: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(peerSrv.Close)

	dir := t.TempDir()
	if _, err := deviceclient.EnrollDeviceKey(dir); err != nil {
		t.Fatalf("EnrollDeviceKey: %v", err)
	}
	legacy := false
	if err := deviceclient.SaveSession(dir, deviceclient.Session{
		RefreshRecovery:    &legacy,
		BackendID:          peerID,
		BackendName:        "Newer Peer",
		Endpoint:           peerSrv.URL,
		SessionID:          "sess-1",
		Credential:         "cred-1",
		ExpiresAtMs:        time.Now().Add(time.Hour).UnixMilli(),
		RefreshSecret:      "ref-1",
		RefreshExpiresAtMs: time.Now().Add(24 * time.Hour).UnixMilli(),
	}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	manager, err := newTestBackends(t, dir, "Home", "darwin")
	if err != nil {
		t.Fatalf("newTestBackends: %v", err)
	}
	SetAttachedBackends(a, manager)

	projPath := t.TempDir()
	proj, err := a.store.CreateProject(store.Project{ID: entityid.New(), Name: "proj", Path: projPath})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	thread := store.Thread{
		ID:            entityid.New(),
		ProjectID:     proj.ID,
		Title:         "Resumed transfer",
		Provider:      "claude",
		RuntimeMode:   string(provider.RuntimeApprovalRequired),
		WorkspacePath: projPath,
		CreatedAt:     1,
		UpdatedAt:     1,
	}
	if err := a.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	opID := entityid.New()
	secret, hash, err := newTransferSecret()
	if err != nil {
		t.Fatalf("newTransferSecret: %v", err)
	}
	private, err := json.Marshal(threadtransfer.SourceData{ActivationSecret: secret, Details: []byte(`{}`)})
	if err != nil {
		t.Fatalf("marshal SourceData: %v", err)
	}
	if _, err := a.store.CreateThreadTransfer(store.ThreadTransfer{
		ID:             opID,
		ThreadID:       thread.ID,
		PeerBackendID:  peerID,
		Kind:           "copy",
		Direction:      "outgoing",
		ActivationHash: hash,
		PrivateState:   private,
	}); err != nil {
		t.Fatalf("CreateThreadTransfer: %v", err)
	}
	if _, err := a.store.BindThreadTransferPeer(opID, []byte(`{"version":1,"endpoint":"`+peerSrv.URL+`","operationId":"`+opID+`","grant":"g"}`)); err != nil {
		t.Fatalf("BindThreadTransferPeer: %v", err)
	}

	// RetryThreadTransfer wakes the durable job scheduler (same path as boot resume).
	if err := a.RetryThreadTransfer(opID); err != nil {
		t.Fatalf("RetryThreadTransfer: %v", err)
	}
	var row store.ThreadTransfer
	waitfor.Until(t, "durable outgoing transfer records protocol mismatch error", func() bool {
		var getErr error
		row, getErr = a.store.GetThreadTransfer(opID)
		if getErr != nil {
			t.Fatalf("GetThreadTransfer: %v", getErr)
		}
		return row.Error != ""
	})
	if !strings.Contains(strings.ToLower(row.Error), "update") {
		t.Fatalf("expected protocol mismatch guidance in Error, got %q", row.Error)
	}
	if transferHits.Load() != 0 {
		t.Fatalf("expected zero transfer HTTP requests to mismatched peer, got %d", transferHits.Load())
	}
}
