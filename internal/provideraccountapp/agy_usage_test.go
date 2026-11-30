package provideraccountapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/testutil/mockexec"
)

// agyAccountProbe is a mock `agy acp` and `agy -p /usage` binary. An
// Antigravity login's identity comes from the credential's own id_token_email
// without making outbound HTTP requests.
func agyAccountProbe(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mock-agy")
	mockexec.Write(t, path, "#!/bin/bash\n"+agyAccountProbeLoop)
	return path
}

// agyAccountProbeRecording is agyAccountProbe that first writes, to the file
// it returns, its argv and the variables through which agy chooses its login
// store and home ("<unset>" for an unset one).
func agyAccountProbeRecording(t *testing.T) (binary, record string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "launch.txt")
	binary = mockexec.Write(t, filepath.Join(dir, "mock-agy"), `#!/bin/bash
{
  printf 'args=%s\n' "$*"
  printf 'AGY_ACP_FORCE_FILE_STORAGE=%s\n' "${AGY_ACP_FORCE_FILE_STORAGE-<unset>}"
  printf 'GEMINI_HOME=%s\n' "${GEMINI_HOME-<unset>}"
  printf 'AGY_APP_DATA_DIR=%s\n' "${AGY_APP_DATA_DIR-<unset>}"
} > '`+record+`'
`+agyAccountProbeLoop)
	return binary, record
}

// agyAccountProbeLoop answers `agy acp`'s account probe and `agy -p /usage`.
const agyAccountProbeLoop = `if [ "${1:-}" = "-p" ] && [ "${2:-}" = "/usage" ]; then
  printf '{"conversation_id":"","status":"SUCCESS","response":"","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.8,"reset_time":"2026-11-30T07:00:00Z"},{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.9,"reset_time":"2026-12-04T05:00:00Z"}]}]}}}\n'
  exit 0
fi
while IFS= read -r line; do
  id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
  if [ -z "$id" ]; then continue; fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"antigravity-mock","version":"1.5.16"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"close":{}}}}}\n' "$id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"agy-probe"}}\n' "$id"
  else
    printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
  fi
done
`

// agyRequest is one request an Antigravity test answered: its URL and the
// access token it carried.
type agyRequest struct{ url, bearer string }

// agyQuota records every outbound HTTP request made during an Antigravity test
// and fails every one loudly: Antigravity must never send its OAuth token over
// HTTP from Go.
type agyQuota struct {
	mu  sync.Mutex
	log []agyRequest
}

func (q *agyQuota) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		q.mu.Lock()
		q.log = append(q.log, agyRequest{url: req.URL.String(), bearer: strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")})
		q.mu.Unlock()
		return nil, errors.New("unexpected Antigravity HTTP request: " + req.URL.String())
	})}
}

// allRequests returns and clears every recorded HTTP request since the last call.
func (q *agyQuota) allRequests() []agyRequest {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := slices.Clone(q.log)
	q.log = nil
	return out
}

// quotaBearers is the access token of every HTTP request since the last call.
func (q *agyQuota) quotaBearers() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var bearers []string
	for _, request := range q.log {
		bearers = append(bearers, request.bearer)
	}
	q.log = nil
	return bearers
}

// wantQuotaBearers fails unless every quota request since the last check
// carried one of want's tokens, in want's order, each at least once.
func (r agyReadingRig) wantQuotaBearers(t *testing.T, want ...string) {
	t.Helper()
	got := r.quota.quotaBearers()
	var distinct []string
	for _, bearer := range got {
		if len(distinct) == 0 || distinct[len(distinct)-1] != bearer {
			distinct = append(distinct, bearer)
		}
	}
	if !slices.Equal(distinct, want) {
		t.Fatalf("quota requests carried %v, want %v", got, want)
	}
}

// agyReadingRig is one manager with dev@example.com saved and selected on a
// recorded Antigravity login, a mock agy for reconciliation and CLI usage
// probes, and an HTTP transport that fails on any outbound request.
type agyReadingRig struct {
	manager     *Manager
	credentials *provideraccounts.Credentials
	quota       *agyQuota
	devID       string
	published   *[]provider.RateLimitsSnapshot
}

func newAgyReadingRig(t *testing.T, saved ...provideraccounts.Account) agyReadingRig {
	t.Helper()
	return newAgyReadingRigAt(t, t.TempDir(), saved...)
}

// newAgyReadingRigAt is newAgyReadingRig whose account store lives in dir.
func newAgyReadingRigAt(t *testing.T, dir string, saved ...provideraccounts.Account) agyReadingRig {
	t.Helper()
	manager, store, credentials := newTestManagerAt(t, dir)
	agyName := string(provider.Agy)
	binary := agyAccountProbe(t)
	manager.deps.ProviderBinary = func(string) string { return binary }
	quota := &agyQuota{}
	manager.deps.HTTPClient = quota.client
	limits := &limitsSink{}
	manager.deps.RateLimits = limits
	for _, account := range saved {
		account.Provider = agyName
		if _, err := store.Add(account); err != nil {
			t.Fatal(err)
		}
		if err := credentials.WriteAccountCredential(agyName, account.ID, agyCredential(account.ID, account.Email)); err != nil {
			t.Fatal(err)
		}
	}
	dev := agyCredential("dev-old", "dev@example.com")
	if err := credentials.WriteNativeCredentialForTest(agyName, dev); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.RunAccountProbe(ProbeRequest{ProviderName: agyName, Context: context.Background(),
		Probe: func(context.Context) (provider.AccountInfo, error) {
			return provider.AccountInfo{Email: "dev@example.com"}, nil
		}}); err != nil {
		t.Fatalf("seed dev: %v", err)
	}
	selection := manager.Selection(agyName)
	if selection.AccountID == "" || selection.Account.Email != "dev@example.com" {
		t.Fatalf("selection = %+v, want dev", selection)
	}
	if recorded, ok := manager.CredentialFingerprintForTest(agyName); !ok || recorded != sha256.Sum256(dev) {
		t.Fatal("dev's canonical login is not recorded")
	}
	quota.quotaBearers()
	return agyReadingRig{manager: manager, credentials: credentials, quota: quota, devID: selection.AccountID, published: &limits.published}
}

// agyCredential is an Antigravity OAuth credential whose access token is
// token and whose refresh token stays the same for one account's logins.
func agyCredential(token, email string) []byte {
	refresh := strings.SplitN(token, "-", 2)[0]
	if email == "" {
		return []byte(`{"access_token":"ya29.` + token + `","refresh_token":"1//` + refresh + `"}`)
	}
	return []byte(`{"access_token":"ya29.` + token + `","refresh_token":"1//` + refresh + `","id_token_email":"` + email + `"}`)
}

func (r agyReadingRig) canonical(t *testing.T, login []byte) {
	t.Helper()
	if err := r.credentials.WriteNativeCredentialForTest(string(provider.Agy), login); err != nil {
		t.Fatal(err)
	}
}

func (r agyReadingRig) slot(t *testing.T, accountID string) string {
	t.Helper()
	got, err := r.credentials.ReadCredential(string(provider.Agy), accountID, false)
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// RefreshProviderAccountUsage reads Antigravity quotas through `agy -p /usage`
// without making any HTTP request from Go, and works for both the selected
// account (canonical home) and an inactive saved account (isolated temp home).
func TestRefreshProviderAccountUsageUsesOfficialCLISubprocessWithoutHTTP(t *testing.T) {
	rig := newAgyReadingRig(t, provideraccounts.Account{ID: "bob", Email: "bob@example.com"})
	agyName := string(provider.Agy)
	devOld := agyCredential("dev-old", "dev@example.com")
	rig.quota.allRequests()

	if err := rig.manager.RefreshProviderAccountUsageContext(context.Background(), agyName, rig.devID); err != nil {
		t.Fatalf("selected RefreshProviderAccountUsageContext = %v", err)
	}
	if reqs := rig.quota.allRequests(); len(reqs) != 0 {
		t.Fatalf("unexpected HTTP requests during selected Agy usage refresh: %+v", reqs)
	}
	if len(*rig.published) != 1 || (*rig.published)[0].AccountID != rig.devID || len((*rig.published)[0].Limits) != 2 {
		t.Fatalf("published readings after selected refresh = %+v", *rig.published)
	}
	rig.recorded(t, devOld)

	// Inactive account refresh runs against an isolated temporary HOME and
	// never touches the canonical credential or makes HTTP requests.
	if err := rig.manager.RefreshProviderAccountUsageContext(context.Background(), agyName, "bob"); err != nil {
		t.Fatalf("inactive RefreshProviderAccountUsageContext = %v", err)
	}
	if reqs := rig.quota.allRequests(); len(reqs) != 0 {
		t.Fatalf("unexpected HTTP requests during inactive Agy usage refresh: %+v", reqs)
	}
	if len(*rig.published) != 2 || (*rig.published)[1].AccountID != "bob" {
		t.Fatalf("published readings after inactive refresh = %+v", *rig.published)
	}
	rig.canonicalIs(t, devOld)
	rig.recorded(t, devOld)
}

// The agy CLI refreshes its access token in the canonical home and keeps the
// refresh token. Reconciliation adopts the refreshed login into the slot and
// record without advancing the provider generation (which would treat an hourly
// refresh as an account switch), while a fresh login with a different refresh
// token advances Generation.
func TestSameAccountAgyTokenRefreshDoesNotAdvanceGeneration(t *testing.T) {
	rig := newAgyReadingRig(t)
	genBefore := rig.manager.store.Generation(string(provider.Agy))
	refreshed := agyCredential("dev-new", "dev@example.com")
	rig.canonical(t, refreshed)

	if err := rig.manager.ReconcileBeforeSend(string(provider.Agy)); err != nil {
		t.Fatalf("ReconcileBeforeSend after CLI token refresh = %v, want nil", err)
	}
	rig.wantQuotaBearers(t)
	if got := rig.slot(t, rig.devID); got != string(refreshed) {
		t.Fatalf("dev's slot = %s, want the refreshed login", got)
	}
	if recorded, _ := rig.manager.CredentialFingerprintForTest(string(provider.Agy)); recorded != sha256.Sum256(refreshed) {
		t.Fatal("the record is not on the refreshed login")
	}
	if genAfter := rig.manager.store.Generation(string(provider.Agy)); genAfter != genBefore {
		t.Fatalf("same-account agy token refresh advanced Generation %d -> %d", genBefore, genAfter)
	}

	// A fresh login with a DIFFERENT refresh token for the same email must
	// still advance Generation so auth-caching sessions pick up the new login.
	relogged := agyCredential("freshlogin-1", "dev@example.com")
	rig.canonical(t, relogged)
	if err := rig.manager.ReconcileBeforeSend(string(provider.Agy)); err != nil {
		t.Fatalf("ReconcileBeforeSend after new refresh token: %v", err)
	}
	if genAfter := rig.manager.store.Generation(string(provider.Agy)); genAfter <= genBefore {
		t.Fatalf("new refresh token did not advance Generation: got %d, want > %d", genAfter, genBefore)
	}
}

// An Antigravity login from outside the app that names nobody leaves
// ReconcileBeforeSend with the unresolved sentence, without touching the slot.
func TestAgyReconcileUnderAnUnresolvedLoginAnswersWithItsSentence(t *testing.T) {
	rig := newAgyReadingRig(t)
	slotBefore := rig.slot(t, rig.devID)
	rig.canonical(t, agyCredential("nameless", ""))

	err := rig.manager.ReconcileBeforeSend(string(provider.Agy))
	code, message, _ := errorsx.PublicDetails(err)
	if code != "account_login_unresolved" || !strings.Contains(message, "The Antigravity login in use names no account") {
		t.Fatalf("ReconcileBeforeSend = %v (code %q), want the unresolved sentence", err, code)
	}
	rig.wantQuotaBearers(t)
	if got := rig.slot(t, rig.devID); got != slotBefore {
		t.Fatalf("dev's slot = %s, want it unchanged", got)
	}
}

func (r agyReadingRig) recorded(t *testing.T, login []byte) {
	t.Helper()
	if fingerprint, ok := r.manager.CredentialFingerprintForTest(string(provider.Agy)); !ok || fingerprint != sha256.Sum256(login) {
		t.Fatalf("the record is not on %s", login)
	}
}

func (r agyReadingRig) canonicalIs(t *testing.T, login []byte) {
	t.Helper()
	got, err := r.credentials.ReadCredential(string(provider.Agy), "", true)
	if err != nil || !bytes.Equal(got, login) {
		t.Fatalf("canonical = %s, %v; want %s", got, err, login)
	}
}

// foreignAgySlotRig selects dev beside carol, whose slot holds bob's login
// (an older build's result), and dave.
func foreignAgySlotRig(t *testing.T) (rig agyReadingRig, foreign []byte) {
	t.Helper()
	rig = newAgyReadingRig(t,
		provideraccounts.Account{ID: "carol", Email: "carol@example.com"},
		provideraccounts.Account{ID: "dave", Email: "dave@example.com"})
	foreign = agyCredential("bob-1", "bob@example.com")
	if err := rig.credentials.WriteAccountCredential(string(provider.Agy), "carol", foreign); err != nil {
		t.Fatal(err)
	}
	return rig, foreign
}

// A saved Antigravity slot whose credential carries another email than its
// account's is never activated: a switch to it is refused unwritten,
// auto-switch sees an account that needs a sign-in, and removal passes over it.
func TestAnAgySlotHoldingAnotherAccountsLoginIsNeverActivated(t *testing.T) {
	agyName := string(provider.Agy)
	devOld := agyCredential("dev-old", "dev@example.com")
	wantMismatch := func(t *testing.T, what string, err error) {
		t.Helper()
		code, message, _ := errorsx.PublicDetails(err)
		if code != "account_login_mismatch" || message != "The login saved for carol@example.com is another account's. Sign in to carol@example.com again." {
			t.Fatalf("%s = %v (code %q), want the mismatch sentence", what, err, code)
		}
	}
	untouched := func(t *testing.T, rig agyReadingRig, foreign []byte) {
		t.Helper()
		if selection := rig.manager.Selection(agyName); selection.AccountID != rig.devID {
			t.Fatalf("selection = %+v, want dev kept", selection)
		}
		rig.canonicalIs(t, devOld)
		rig.recorded(t, devOld)
		if got := rig.slot(t, "carol"); got != string(foreign) {
			t.Fatalf("carol's slot = %s, want it as it was", got)
		}
		rig.wantQuotaBearers(t)
	}
	t.Run("switch", func(t *testing.T) {
		rig, foreign := foreignAgySlotRig(t)
		_, err := rig.manager.SwitchProviderAccount(agyName, "carol")
		wantMismatch(t, "switch", err)
		untouched(t, rig, foreign)
	})
	t.Run("auto-switch", func(t *testing.T) {
		rig, foreign := foreignAgySlotRig(t)
		_, err := rig.manager.AutoSwitchProviderAccount(agyName, "carol")
		if !IsNeedsLogin(err) {
			t.Fatalf("auto-switch = %v, want an account that needs a sign-in", err)
		}
		untouched(t, rig, foreign)
	})
	t.Run("removal", func(t *testing.T) {
		rig, foreign := foreignAgySlotRig(t)
		if err := rig.manager.RemoveProviderAccount(agyName, rig.devID); err != nil {
			t.Fatalf("remove dev: %v", err)
		}
		if selection := rig.manager.Selection(agyName); selection.AccountID != "dave" {
			t.Fatalf("selection = %+v, want dave, the next usable card", selection)
		}
		rig.canonicalIs(t, agyCredential("dave", "dave@example.com"))
		if got := rig.slot(t, "carol"); got != string(foreign) {
			t.Fatalf("carol's slot = %s, want it as it was", got)
		}
	})
}

// When `agy -p /usage` refreshes an access token (keeping the same refresh
// token), both selected (canonical home) and inactive (isolated home) probes
// save the refreshed credential into the account's slot without advancing
// Generation or touching the other account's credential.
func TestRefreshProviderAccountUsageAdoptsRefreshedAgyCredential(t *testing.T) {
	rig := newAgyReadingRig(t, provideraccounts.Account{ID: "bob", Email: "bob@example.com"})
	agyName := string(provider.Agy)
	devRefreshed := agyCredential("dev-refreshed", "dev@example.com")
	bobRefreshed := agyCredential("bob-refreshed", "bob@example.com")

	genBefore := rig.manager.store.Generation(agyName)
	handshakeDir := t.TempDir()
	started := filepath.Join(handshakeDir, "started")
	proceed := filepath.Join(handshakeDir, "proceed")

	selectedBin := mockexec.Write(t, filepath.Join(t.TempDir(), "mock-agy-refresh-selected"), `#!/bin/bash
if [ "${1:-}" = "-p" ] && [ "${2:-}" = "/usage" ]; then
  : > '`+started+`'
  while [ ! -f '`+proceed+`' ]; do sleep 0.01; done
  printf '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.75}]}]}}}\n'
  exit 0
fi
`+agyAccountProbeLoop)
	rig.manager.deps.ProviderBinary = func(string) string { return selectedBin }

	done := make(chan error, 1)
	go func() {
		done <- rig.manager.RefreshProviderAccountUsageContext(context.Background(), agyName, rig.devID)
	}()
	waitMarkerFile(t, started)
	// Simulate the CLI refreshing its canonical credential (in Keychain on
	// macOS or credential file on Linux) while `agy -p /usage` is running.
	rig.canonical(t, devRefreshed)
	if err := os.WriteFile(proceed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("selected RefreshProviderAccountUsageContext = %v", err)
	}
	if len(*rig.published) != 1 || (*rig.published)[0].AccountID != rig.devID {
		t.Fatalf("published = %+v, want 1 snapshot for dev", *rig.published)
	}
	if got := rig.slot(t, rig.devID); got != string(devRefreshed) {
		t.Fatalf("dev slot = %s, want refreshed credential", got)
	}
	rig.recorded(t, devRefreshed)
	if genAfter := rig.manager.store.Generation(agyName); genAfter != genBefore {
		t.Fatalf("selected refresh advanced Generation %d -> %d", genBefore, genAfter)
	}

	inactiveBin := mockexec.Write(t, filepath.Join(t.TempDir(), "mock-agy-refresh-inactive"), `#!/bin/bash
if [ "${1:-}" = "-p" ] && [ "${2:-}" = "/usage" ]; then
  printf '%s' '`+string(bobRefreshed)+`' > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
  printf '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.5}]}]}}}\n'
  exit 0
fi
`+agyAccountProbeLoop)
	rig.manager.deps.ProviderBinary = func(string) string { return inactiveBin }

	if err := rig.manager.RefreshProviderAccountUsageContext(context.Background(), agyName, "bob"); err != nil {
		t.Fatalf("inactive RefreshProviderAccountUsageContext = %v", err)
	}
	if len(*rig.published) != 2 || (*rig.published)[1].AccountID != "bob" {
		t.Fatalf("published = %+v, want 2 snapshots ending with bob", *rig.published)
	}
	if got := rig.slot(t, "bob"); got != string(bobRefreshed) {
		t.Fatalf("bob slot = %s, want refreshed credential", got)
	}
	rig.canonicalIs(t, devRefreshed)
	rig.recorded(t, devRefreshed)
}

// When `agy -p /usage` asks to sign in, RefreshProviderAccountUsageContext maps
// ErrAuthRequired to a needs-login error and publishes no snapshot.
func TestRefreshProviderAccountUsageMapsAgyAuthRequiredToNeedsLogin(t *testing.T) {
	rig := newAgyReadingRig(t)
	agyName := string(provider.Agy)
	unauthBin := mockexec.Write(t, filepath.Join(t.TempDir(), "mock-agy-unauth"), `#!/bin/bash
if [ "${1:-}" = "-p" ] && [ "${2:-}" = "/usage" ]; then
  printf 'Authentication required. Please visit the URL to log in:\n' >&2
  sleep 30
  exit 1
fi
`+agyAccountProbeLoop)
	rig.manager.deps.ProviderBinary = func(string) string { return unauthBin }

	err := rig.manager.RefreshProviderAccountUsageContext(context.Background(), agyName, rig.devID)
	if !IsNeedsLogin(err) {
		t.Fatalf("RefreshProviderAccountUsageContext = %v, want IsNeedsLogin", err)
	}
	if len(*rig.published) != 0 {
		t.Fatalf("published snapshots = %+v, want none on auth required", *rig.published)
	}
}

// A foreign saved slot or an unresolved outside login is refused on
// RefreshProviderAccountUsageContext before `agy -p /usage` is ever started.
func TestRefreshProviderAccountUsageRefusesForeignSlotAndUnresolvedAgyWithoutProbing(t *testing.T) {
	agyName := string(provider.Agy)
	noUsageBin := func(t *testing.T) string {
		t.Helper()
		return mockexec.Write(t, filepath.Join(t.TempDir(), "mock-agy-no-usage"), `#!/bin/bash
if [ "${1:-}" = "-p" ] && [ "${2:-}" = "/usage" ]; then
  printf 'unexpected usage probe\n' >&2
  exit 99
fi
`+agyAccountProbeLoop)
	}

	t.Run("foreign slot", func(t *testing.T) {
		rig, _ := foreignAgySlotRig(t)
		rig.manager.deps.ProviderBinary = func(string) string { return noUsageBin(t) }
		err := rig.manager.RefreshProviderAccountUsageContext(context.Background(), agyName, "carol")
		code, _, _ := errorsx.PublicDetails(err)
		if code != "account_login_mismatch" {
			t.Fatalf("RefreshProviderAccountUsageContext(foreign) = %v (code %q), want account_login_mismatch", err, code)
		}
		if len(*rig.published) != 0 {
			t.Fatalf("published = %+v, want none", *rig.published)
		}
	})

	t.Run("unresolved outside login", func(t *testing.T) {
		rig := newAgyReadingRig(t)
		rig.manager.deps.ProviderBinary = func(string) string { return noUsageBin(t) }
		rig.canonical(t, agyCredential("nameless", ""))
		err := rig.manager.RefreshProviderAccountUsageContext(context.Background(), agyName, rig.devID)
		code, _, _ := errorsx.PublicDetails(err)
		if code != "account_login_unresolved" {
			t.Fatalf("RefreshProviderAccountUsageContext(unresolved) = %v (code %q), want account_login_unresolved", err, code)
		}
		if len(*rig.published) != 0 {
			t.Fatalf("published = %+v, want none", *rig.published)
		}
	})
}
