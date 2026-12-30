package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestFirestoreStorePreconditionConflictAndPartialChallengeUpdate(t *testing.T) {
	var (
		lastQuery string
		patchCode = http.StatusOK
		patchBody = `{}`
		getCount  int
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			getCount++
			_ = json.NewEncoder(w).Encode(fsDoc{
				UpdateTime: "2026-12-29T10:00:00Z",
				Fields: map[string]fsVal{
					"mgmtSecretHash": fsStr("hash"),
					"platform":       fsStr("android"),
					"address":        fsStr("fid-1"),
					"addressGen":     fsInt(3),
					"addressDead":    fsBool(false),
				},
			})
		case http.MethodPatch:
			lastQuery = r.URL.RawQuery
			w.WriteHeader(patchCode)
			_, _ = w.Write([]byte(patchBody))
		}
	}))
	defer ts.Close()

	fs := &FirestoreStore{
		projectID: "test-proj",
		database:  "(default)",
		baseURL:   ts.URL,
		tokens:    oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok", Expiry: time.Now().Add(time.Hour)}),
		client:    ts.Client(),
	}

	// BeginChallenge must send updateMask for ONLY pending + updatedAt and updateTime CAS.
	now := time.Now().UTC()
	if err := fs.BeginChallenge(context.Background(), "inst-1", PendingChallenge{
		RequestID: "r1", NonceHash: "nh", Platform: "android", Address: "fid-2", ExpiresAt: now.Add(time.Minute),
	}, now); err != nil {
		t.Fatalf("BeginChallenge: %v", err)
	}
	if !strings.Contains(lastQuery, "updateMask.fieldPaths=pending") ||
		!strings.Contains(lastQuery, "updateMask.fieldPaths=updatedAt") ||
		!strings.Contains(lastQuery, "currentDocument.updateTime=") {
		t.Fatalf("BeginChallenge query = %q, want partial updateMask + updateTime CAS", lastQuery)
	}

	// HTTP 400 FAILED_PRECONDITION must map to errConflict.
	patchCode = http.StatusBadRequest
	patchBody = `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"updateTime mismatch"}}`
	err := fs.BeginChallenge(context.Background(), "inst-1", PendingChallenge{
		RequestID: "r2", NonceHash: "nh", Platform: "android", Address: "fid-2", ExpiresAt: now.Add(time.Minute),
	}, now)
	if !errors.Is(err, errConflict) {
		t.Fatalf("HTTP 400 FAILED_PRECONDITION err = %v, want errConflict", err)
	}

	// MarkAddressDead re-reads on conflict instead of silently assuming rotation.
	getCount = 0
	if err := fs.MarkAddressDead(context.Background(), "inst-1", 3, now); err != nil {
		t.Fatalf("MarkAddressDead: %v", err)
	}
	if getCount != 2 {
		t.Fatalf("MarkAddressDead getCount = %d, want 2 (re-read after CAS conflict)", getCount)
	}
}

func TestClientIPUsesRightmostXForwardedForAndPerIPRunsBeforeGlobal(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/installations/challenge", nil)
	req.Header.Set("X-Forwarded-For", "1.1.1.1, 2.2.2.2, 198.51.100.99")
	if got := clientIP(req); got != "198.51.100.99" {
		t.Fatalf("clientIP = %q, want rightmost LB-appended IP 198.51.100.99", got)
	}

	store := NewMemoryStore()
	prov := &fakeProvider{}
	srv := NewServer(store, prov)
	srv.challengeIPLimit = newWindowLimiter(time.Minute, 1, 64)
	srv.challengeGlobalLimit = newWindowLimiter(time.Minute, 2, 4)
	h := srv.Handler()

	// IP A uses its 1 allowed challenge, then gets rate-limited 5 times; those
	// 5 rejected requests must NOT consume the global bucket!
	for i := range 6 {
		r := httptest.NewRequest(http.MethodPost, "/v1/installations/challenge",
			strings.NewReader(`{"platform":"android","address":"fid-a","requestId":"r"}`))
		r.RemoteAddr = "198.51.100.1:1111"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if i == 0 && rec.Code != http.StatusAccepted {
			t.Fatalf("first challenge from IP A = %d, want 202", rec.Code)
		}
		if i > 0 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("repeat challenge %d from IP A = %d, want 429", i, rec.Code)
		}
	}
	// IP B must still succeed because global budget still has 1 slot left!
	rB := httptest.NewRequest(http.MethodPost, "/v1/installations/challenge",
		strings.NewReader(`{"platform":"android","address":"fid-b","requestId":"r"}`))
	rB.RemoteAddr = "198.51.100.2:2222"
	recB := httptest.NewRecorder()
	h.ServeHTTP(recB, rB)
	if recB.Code != http.StatusAccepted {
		t.Fatalf("IP B challenge = %d, want 202 (global budget must not be burned by IP A)", recB.Code)
	}
}

func TestFirestoreCreateGrantUsesSingleFieldIndexAndIgnoresExpiredRows(t *testing.T) {
	now := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	var (
		queryBody    string
		commitBody   string
		beganTx      bool
		readInstInTx bool
		committed    bool
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":beginTransaction"):
			beganTx = true
			_ = json.NewEncoder(w).Encode(map[string]string{"transaction": "tx-1"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/installations/"):
			readInstInTx = r.URL.Query().Get("transaction") == "tx-1"
			_ = json.NewEncoder(w).Encode(fsDoc{Fields: map[string]fsVal{"platform": fsStr("android")}})
		case strings.HasSuffix(r.URL.Path, ":runQuery"):
			var raw json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&raw)
			queryBody = string(raw)
			// One expired row + one live row; cap is 2 so create must succeed.
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"document": fsDoc{Fields: map[string]fsVal{"expiresAt": fsTime(now.Add(-time.Hour))}}},
				{"document": fsDoc{Fields: map[string]fsVal{"expiresAt": fsTime(now.Add(time.Hour))}}},
			})
		case strings.HasSuffix(r.URL.Path, ":commit"):
			var raw json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&raw)
			commitBody = string(raw)
			committed = true
			_ = json.NewEncoder(w).Encode(map[string]any{"writeResults": []any{}})
		}
	}))
	defer ts.Close()

	fs := &FirestoreStore{
		projectID: "test-proj",
		database:  "(default)",
		baseURL:   ts.URL,
		tokens:    oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok", Expiry: time.Now().Add(time.Hour)}),
		client:    ts.Client(),
	}
	err := fs.CreateGrant(context.Background(), Grant{
		ID:             "g-new",
		InstallationID: "inst-1",
		SendSecretHash: "hash",
		CreatedAt:      now,
		ExpiresAt:      now.Add(24 * time.Hour),
	}, 2)
	if err != nil {
		t.Fatalf("CreateGrant: %v", err)
	}
	if !beganTx || !readInstInTx || !committed {
		t.Fatalf("expected transactional create: beganTx=%v readInstInTx=%v committed=%v", beganTx, readInstInTx, committed)
	}
	if strings.Contains(queryBody, "compositeFilter") {
		t.Fatalf("CreateGrant query must use a single-field filter (no composite index): %s", queryBody)
	}
	if !strings.Contains(commitBody, "/grants/g-new") || !strings.Contains(commitBody, "/installations/inst-1") {
		t.Fatalf("CreateGrant commit must write grant and touch installation atomically: %s", commitBody)
	}
}

func TestFirestoreCreateGrantAtomicCapRetriesContention(t *testing.T) {
	now := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	// Simulate two concurrent creators at cap-1 (active=1, cap=2):
	// tx-1 reads 1 and commits; tx-2 also reads 1 before tx-1 commits, gets
	// ABORTED (409) on commit, retries in tx-3 where it reads 2 and receives
	// errTooManyGrants (rolling back tx-3).
	var (
		txSeq      int
		active     = 1
		rolledBack int
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":beginTransaction"):
			txSeq++
			_ = json.NewEncoder(w).Encode(map[string]string{"transaction": "tx-" + string(rune('0'+txSeq))})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/installations/"):
			_ = json.NewEncoder(w).Encode(fsDoc{Fields: map[string]fsVal{"platform": fsStr("android")}})
		case strings.HasSuffix(r.URL.Path, ":runQuery"):
			rows := make([]map[string]any, 0, active)
			for range active {
				rows = append(rows, map[string]any{
					"document": fsDoc{Fields: map[string]fsVal{"expiresAt": fsTime(now.Add(time.Hour))}},
				})
			}
			_ = json.NewEncoder(w).Encode(rows)
		case strings.HasSuffix(r.URL.Path, ":commit"):
			var body struct {
				Transaction string `json:"transaction"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Transaction == "tx-1" {
				// First attempt simulates concurrent winner committing first:
				// bump active to 2 and abort this commit so CreateGrant retries.
				active = 2
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":409,"status":"ABORTED","message":"contention"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"writeResults": []any{}})
		case strings.HasSuffix(r.URL.Path, ":rollback"):
			rolledBack++
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ts.Close()

	fs := &FirestoreStore{
		projectID: "test-proj",
		database:  "(default)",
		baseURL:   ts.URL,
		tokens:    oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok", Expiry: time.Now().Add(time.Hour)}),
		client:    ts.Client(),
	}
	err := fs.CreateGrant(context.Background(), Grant{
		ID:             "g-second",
		InstallationID: "inst-1",
		SendSecretHash: "hash",
		CreatedAt:      now,
		ExpiresAt:      now.Add(24 * time.Hour),
	}, 2)
	if !errors.Is(err, errTooManyGrants) {
		t.Fatalf("CreateGrant after contention = %v, want errTooManyGrants", err)
	}
	if txSeq != 2 || rolledBack != 1 {
		t.Fatalf("txSeq=%d rolledBack=%d, want 2 attempts and 1 rollback", txSeq, rolledBack)
	}
}
