//go:build !noremote

package push

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRelaySenderStatusMappingAndRelinquish(t *testing.T) {
	var (
		gotPath string
		gotAuth string
		gotReq  relaySendRequest
		status  = http.StatusOK
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		gotAuth = r.Header.Get("X-AO-Authorization")
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&gotReq)
		}
		w.WriteHeader(status)
	}))
	defer ts.Close()

	sender, err := NewRelaySender(ts.URL)
	if err != nil {
		t.Fatalf("NewRelaySender: %v", err)
	}
	msg := Message{
		GrantID: "g-1", SendSecret: "sec-1", Priority: "high", TTLSeconds: 3600, Payload: "ct-1",
	}

	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send 200: %v", err)
	}
	if gotPath != "POST /v1/send" || gotAuth != "Bearer sec-1" || gotReq.GrantID != "g-1" || gotReq.Payload != "ct-1" {
		t.Fatalf("request = %s auth=%s body=%+v", gotPath, gotAuth, gotReq)
	}

	status = http.StatusGone
	if err := sender.Send(context.Background(), msg); !errors.Is(err, ErrGrantGone) {
		t.Fatalf("Send 410 = %v, want ErrGrantGone", err)
	}

	status = http.StatusConflict
	if err := sender.Send(context.Background(), msg); !errors.Is(err, ErrAddressSuspended) {
		t.Fatalf("Send 409 = %v, want ErrAddressSuspended", err)
	}

	status = http.StatusServiceUnavailable
	if err := sender.Send(context.Background(), msg); err == nil || errors.Is(err, ErrGrantGone) || errors.Is(err, ErrAddressSuspended) {
		t.Fatalf("Send 503 = %v, want transient error", err)
	}

	status = http.StatusNoContent
	if err := sender.RelinquishGrant(context.Background(), "g-1", "sec-1"); err != nil {
		t.Fatalf("RelinquishGrant: %v", err)
	}
	if gotPath != "DELETE /v1/grants/g-1" || gotAuth != "Bearer sec-1" {
		t.Fatalf("relinquish = %s auth=%s", gotPath, gotAuth)
	}
}
