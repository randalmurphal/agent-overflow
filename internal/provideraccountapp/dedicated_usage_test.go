package provideraccountapp

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude/claudefake"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/usagebackoff"
)

// usageRecorder answers the usage endpoint as answer says and records the
// bearer of each usage request.
type usageRecorder struct {
	mu      sync.Mutex
	bearers []string
	answer  func(req *http.Request) (*http.Response, error)
}

func (u *usageRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if !claudefake.IsUsage(req) {
		return nil, errors.New("test: only the usage endpoint is answered")
	}
	u.mu.Lock()
	u.bearers = append(u.bearers, strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
	u.mu.Unlock()
	return u.answer(req)
}

func (u *usageRecorder) sent() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.bearers...)
}

func usageAnswer(status int, body string) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
}

// dedicatedUsageRig is a manager with a pooled Claude login in the canonical
// home and a slot, and a dedicated Claude account whose own login holds
// token. A CLI run would write the file ran names.
type dedicatedUsageRig struct {
	manager *Manager
	id      string
	token   string
	usage   *usageRecorder
	backoff *usagebackoff.Ledger
	ran     string
}

func newDedicatedUsageRig(t *testing.T, login func(token string) []byte) *dedicatedUsageRig {
	t.Helper()
	manager, store, credentials := newTestManager(t)
	if err := credentials.WriteNativeCredentialForTest("claude", claudeLoginAs("pool@example.com", "canonical", time.Now().Add(30*24*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := credentials.WriteAccountCredential("claude", "pooled", claudeLoginAs("pool@example.com", "slot", time.Now().Add(30*24*time.Hour))); err != nil {
		t.Fatal(err)
	}
	account, _ := addDedicatedAccount(t, store, credentials, "claude")
	rig := &dedicatedUsageRig{
		manager: manager,
		id:      account.ID,
		token:   claudefake.AccessToken("dedicated@example.com", testClaudeOrgID, "own"),
		usage:   &usageRecorder{},
		backoff: &usagebackoff.Ledger{},
		ran:     filepath.Join(t.TempDir(), "ran"),
	}
	if err := credentials.WriteDedicatedCredential("claude", account.ID, login(rig.token)); err != nil {
		t.Fatal(err)
	}
	answers := claudefake.NewUsage()
	if err := answers.Set("dedicated@example.com", []claudefake.UsageLimit{{Kind: "session", Group: "session", Percent: 42}}); err != nil {
		t.Fatal(err)
	}
	rig.usage.answer = func(req *http.Request) (*http.Response, error) {
		resp, ok, err := answers.Serve(req)
		if !ok && err == nil {
			err = errors.New("test: no usage answer for this bearer")
		}
		return resp, err
	}
	manager.deps.HTTPClient = func() *http.Client { return &http.Client{Transport: rig.usage} }
	manager.deps.Backoff = rig.backoff
	cli := mockexec.Write(t, filepath.Join(t.TempDir(), "claude"), "#!/bin/sh\n: > '"+rig.ran+"'\nexit 1\n")
	manager.deps.ProviderBinary = func(string) string { return cli }
	return rig
}

func (r *dedicatedUsageRig) read(t *testing.T) ([]provider.RateLimitsSnapshot, error) {
	t.Helper()
	var published []provider.RateLimitsSnapshot
	err := r.manager.ReadDedicatedUsage(t.Context(), "claude", r.id, func(snapshot provider.RateLimitsSnapshot) {
		published = append(published, snapshot)
	})
	return published, err
}

func (r *dedicatedUsageRig) assertNoCLI(t *testing.T) {
	t.Helper()
	if fileExists(t, r.ran) {
		t.Error("a dedicated usage read ran the CLI")
	}
}

func liveLogin(token string) []byte {
	return claudeCredential(token, time.Now().Add(8*time.Hour), time.Now().Add(30*24*time.Hour))
}

// A dedicated account's usage is read with the login in its own home, never
// the canonical credential or a slot, and published as that account's.
func TestADedicatedUsageReadUsesTheAccountsOwnLogin(t *testing.T) {
	rig := newDedicatedUsageRig(t, liveLogin)
	published, err := rig.read(t)
	if err != nil {
		t.Fatalf("ReadDedicatedUsage: %v", err)
	}
	if got := rig.usage.sent(); len(got) != 1 || got[0] != rig.token {
		t.Fatalf("usage requests carried %v, want only the dedicated login's token", got)
	}
	if len(published) != 1 || published[0].AccountID != rig.id || published[0].Provider != "claude" ||
		len(published[0].Limits) != 1 || published[0].Limits[0].UsedPercent != 42 {
		t.Fatalf("published %+v, want one reading of the dedicated account", published)
	}
	rig.assertNoCLI(t)
}

// An expired token or a 401 is reported stale on the dedicated account: no
// reading is published, nothing stands in for it, and no CLI runs.
func TestADedicatedUsageReadNeverRefreshes(t *testing.T) {
	for name, tc := range map[string]struct {
		login    func(token string) []byte
		answer   func(*http.Request) (*http.Response, error)
		requests int
	}{
		"an expired token": {func(token string) []byte {
			return claudeCredential(token, time.Now().Add(-time.Minute), time.Now().Add(30*24*time.Hour))
		}, nil, 0},
		"a 401": {liveLogin, usageAnswer(http.StatusUnauthorized, `{}`), 1},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newDedicatedUsageRig(t, tc.login)
			if tc.answer != nil {
				rig.usage.answer = tc.answer
			}
			published, err := rig.read(t)
			if !errors.Is(err, errClaudeUsageStale) || !strings.Contains(err.Error(), rig.id) {
				t.Fatalf("ReadDedicatedUsage = %v, want the dedicated account's reading stale", err)
			}
			if len(published) != 0 {
				t.Fatalf("published %+v, want nothing", published)
			}
			if got := len(rig.usage.sent()); got != tc.requests {
				t.Fatalf("usage requests = %d, want %d", got, tc.requests)
			}
			rig.assertNoCLI(t)
		})
	}
}

// A 429 holds the dedicated account's reads, keyed by its own id: the next
// read is refused without a request, and the pool's account is not held.
func TestADedicatedUsageHoldIsTheAccountsOwn(t *testing.T) {
	rig := newDedicatedUsageRig(t, liveLogin)
	rig.usage.answer = func(req *http.Request) (*http.Response, error) {
		resp, _ := usageAnswer(http.StatusTooManyRequests, `{}`)(req)
		resp.Header.Set("Retry-After", "600")
		return resp, nil
	}
	if _, err := rig.read(t); err == nil {
		t.Fatal("a throttled read succeeded")
	}
	if rig.backoff.Remaining("claude", rig.id) <= 0 {
		t.Fatal("the dedicated account is not held")
	}
	if rig.backoff.Remaining("claude", "pooled") > 0 || rig.backoff.Remaining("claude", "") > 0 {
		t.Fatal("the pool is held for the dedicated account's 429")
	}
	if _, err := rig.read(t); err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("read during the hold = %v, want it refused", err)
	}
	if got := len(rig.usage.sent()); got != 1 {
		t.Fatalf("usage requests = %d, want the one that was throttled", got)
	}
}

// A removed or changing account is refused before anything is read.
func TestADedicatedUsageReadNeedsTheAccount(t *testing.T) {
	t.Run("removed", func(t *testing.T) {
		rig := newDedicatedUsageRig(t, liveLogin)
		if err := rig.manager.store.MarkDedicatedRemoved("claude", rig.id, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := rig.read(t); !errors.Is(err, ErrDedicatedAccountRemoved) {
			t.Fatalf("read of a removed account = %v", err)
		}
		if got := rig.usage.sent(); len(got) != 0 {
			t.Fatalf("usage requests = %v, want none", got)
		}
	})
	t.Run("changing", func(t *testing.T) {
		rig := newDedicatedUsageRig(t, liveLogin)
		reason := errors.New("test: changing")
		end, err := rig.manager.beginDedicatedChange(t.Context(), "claude", rig.id, reason)
		if err != nil {
			t.Fatal(err)
		}
		defer end()
		if _, err := rig.read(t); !errors.Is(err, reason) {
			t.Fatalf("read of a changing account = %v", err)
		}
		if got := rig.usage.sent(); len(got) != 0 {
			t.Fatalf("usage requests = %v, want none", got)
		}
	})
	t.Run("not read for its provider", func(t *testing.T) {
		rig := newDedicatedUsageRig(t, liveLogin)
		// Even a login the Claude endpoint would take is not sent for a
		// provider whose dedicated usage is not read.
		account, _ := addDedicatedAccount(t, rig.manager.store, rig.manager.credentials, "codex")
		if err := rig.manager.credentials.WriteDedicatedCredential("codex", account.ID, liveLogin(rig.token)); err != nil {
			t.Fatal(err)
		}
		if err := rig.manager.ReadDedicatedUsage(t.Context(), "codex", account.ID, func(provider.RateLimitsSnapshot) {
			t.Error("published")
		}); err == nil {
			t.Fatal("a Codex dedicated usage read ran")
		}
		if got := rig.usage.sent(); len(got) != 0 {
			t.Fatalf("usage requests = %v, want none", got)
		}
	})
}

// IsDedicated names the dedicated account, removed or not, and no pooled
// one.
func TestIsDedicated(t *testing.T) {
	rig := newDedicatedUsageRig(t, liveLogin)
	if !rig.manager.IsDedicated("claude", rig.id) || rig.manager.IsDedicated("claude", "pooled") || rig.manager.IsDedicated("codex", rig.id) {
		t.Fatal("IsDedicated misnamed an account")
	}
	if err := rig.manager.store.MarkDedicatedRemoved("claude", rig.id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !rig.manager.IsDedicated("claude", rig.id) {
		t.Fatal("a removed dedicated account is no longer dedicated")
	}
}
