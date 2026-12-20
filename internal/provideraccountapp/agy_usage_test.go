package provideraccountapp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

// agyReadingRig is one manager with dev@example.com observed as the single
// Antigravity account, a mock agy for reconciliation and CLI usage probes, and
// an HTTP transport that fails on any outbound request.
type agyReadingRig struct {
	manager     *Manager
	credentials *provideraccounts.Credentials
	quota       *agyQuota
	devID       string
	published   *[]provider.RateLimitsSnapshot
}

func newAgyReadingRig(t *testing.T) agyReadingRig {
	t.Helper()
	return newAgyReadingRigAt(t, t.TempDir())
}

// newAgyReadingRigAt is newAgyReadingRig whose account store lives in dir.
func newAgyReadingRigAt(t *testing.T, dir string) agyReadingRig {
	t.Helper()
	manager, _, credentials := newTestManagerAt(t, dir)
	agyName := string(provider.Agy)
	binary := agyAccountProbe(t)
	manager.deps.ProviderBinary = func(string) string { return binary }
	quota := &agyQuota{}
	manager.deps.HTTPClient = quota.client
	limits := &limitsSink{}
	manager.deps.RateLimits = limits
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

func (r agyReadingRig) noSlotFile(t *testing.T, accountID string) {
	t.Helper()
	if _, err := r.credentials.ReadCredential(string(provider.Agy), accountID, false); !provideraccounts.IsCredentialMissing(err) {
		t.Fatalf("expected no saved agy slot for %s, got err=%v", accountID, err)
	}
}

func (r agyReadingRig) recorded(t *testing.T, login []byte) {
	t.Helper()
	if fingerprint, ok := r.manager.CredentialFingerprintForTest(string(provider.Agy)); !ok || fingerprint != sha256.Sum256(login) {
		t.Fatalf("the record is not on %s", login)
	}
}

// RefreshProviderAccountUsage reads Antigravity quotas through `agy -p /usage`
// on the canonical home without making any HTTP request from Go or creating
// any saved credential slot.
func TestRefreshProviderAccountUsageUsesOfficialCLISubprocessWithoutHTTP(t *testing.T) {
	rig := newAgyReadingRig(t)
	agyName := string(provider.Agy)
	devOld := agyCredential("dev-old", "dev@example.com")
	rig.quota.allRequests()

	if err := rig.manager.RefreshProviderAccountUsageContext(context.Background(), agyName, rig.devID); err != nil {
		t.Fatalf("RefreshProviderAccountUsageContext = %v", err)
	}
	if reqs := rig.quota.allRequests(); len(reqs) != 0 {
		t.Fatalf("unexpected HTTP requests during Agy usage refresh: %+v", reqs)
	}
	if len(*rig.published) != 1 || (*rig.published)[0].AccountID != rig.devID || len((*rig.published)[0].Limits) != 2 {
		t.Fatalf("published readings after refresh = %+v", *rig.published)
	}
	rig.recorded(t, devOld)
	rig.noSlotFile(t, rig.devID)
}

// The agy CLI refreshes its access token in the canonical home and keeps the
// refresh token. Reconciliation adopts the refreshed login into the in-memory
// record without writing a slot or advancing Generation, while a fresh login
// with a different refresh token or different email advances Generation.
func TestSameAccountAgyTokenRefreshDoesNotAdvanceGeneration(t *testing.T) {
	rig := newAgyReadingRig(t)
	agyName := string(provider.Agy)
	genBefore := rig.manager.store.Generation(agyName)
	refreshed := agyCredential("dev-new", "dev@example.com")
	rig.canonical(t, refreshed)

	if err := rig.manager.ReconcileBeforeSend(agyName); err != nil {
		t.Fatalf("ReconcileBeforeSend after CLI token refresh = %v, want nil", err)
	}
	rig.wantQuotaBearers(t)
	rig.noSlotFile(t, rig.devID)
	rig.recorded(t, refreshed)
	if genAfter := rig.manager.store.Generation(agyName); genAfter != genBefore {
		t.Fatalf("same-account agy token refresh advanced Generation %d -> %d", genBefore, genAfter)
	}

	// A fresh login with a DIFFERENT refresh token for the same email must
	// still advance Generation so auth-caching sessions pick up the new login.
	relogged := agyCredential("freshlogin-1", "dev@example.com")
	rig.canonical(t, relogged)
	if err := rig.manager.ReconcileBeforeSend(agyName); err != nil {
		t.Fatalf("ReconcileBeforeSend after new refresh token: %v", err)
	}
	genRelogged := rig.manager.store.Generation(agyName)
	if genRelogged <= genBefore {
		t.Fatalf("new refresh token did not advance Generation: got %d, want > %d", genRelogged, genBefore)
	}

	// Signing into a different Google account outside AO replaces the single
	// metadata row (never accumulating multiple accounts) and advances Generation.
	other := agyCredential("bob-1", "bob@example.com")
	rig.canonical(t, other)
	if err := rig.manager.ReconcileBeforeSend(agyName); err != nil {
		t.Fatalf("ReconcileBeforeSend after outside account change: %v", err)
	}
	listed := rig.manager.store.List(agyName, time.Now())
	if len(listed) != 1 || listed[0].Email != "bob@example.com" {
		t.Fatalf("stored agy accounts after outside change = %+v, want single bob account", listed)
	}
	if genOther := rig.manager.store.Generation(agyName); genOther <= genRelogged {
		t.Fatalf("outside account change did not advance Generation: got %d, want > %d", genOther, genRelogged)
	}
	rig.noSlotFile(t, listed[0].ID)
}

// Single-account Antigravity refuses every multi-account vault RPC, and
// AutoSwitchPool lists its one account as selected and out of the pool, so
// auto-continue can wait on it and auto-switch never acts.
func TestSingleAccountAgyRefusesMultiAccountVaultOperations(t *testing.T) {
	rig := newAgyReadingRig(t)
	agyName := string(provider.Agy)

	wantSingleAccount := func(t *testing.T, op string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s succeeded, want provider_single_account refusal", op)
		}
		if code, _, _ := errorsx.PublicDetails(err); code != "provider_single_account" {
			t.Fatalf("%s = %v (code %q), want provider_single_account", op, err, code)
		}
	}

	_, err := rig.manager.SwitchProviderAccount(agyName, rig.devID)
	wantSingleAccount(t, "SwitchProviderAccount", err)
	_, err = rig.manager.AutoSwitchProviderAccount(agyName, rig.devID, rig.devID)
	wantSingleAccount(t, "AutoSwitchProviderAccount", err)
	wantSingleAccount(t, "ReorderProviderAccounts", rig.manager.ReorderProviderAccounts(agyName, []string{rig.devID}))
	wantSingleAccount(t, "SetProviderAccountAutoSwitch", rig.manager.SetProviderAccountAutoSwitch(agyName, rig.devID, true))
	wantSingleAccount(t, "RemoveProviderAccount", rig.manager.RemoveProviderAccount(agyName, rig.devID))

	pool := rig.manager.AutoSwitchPool(agyName)
	if pool.SelectedID != rig.devID || len(pool.Accounts) != 1 || pool.Accounts[0].ID != rig.devID ||
		pool.Accounts[0].InPool || pool.Accounts[0].Label != "dev@example.com" {
		t.Fatalf("AutoSwitchPool(agy) = %+v, want %s selected and out of the pool", pool, rig.devID)
	}
}

// When `agy -p /usage` refreshes an access token (keeping the same refresh
// token), RefreshProviderAccountUsage updates the in-memory canonical record
// without writing a slot or advancing Generation.
func TestRefreshProviderAccountUsageAdoptsRefreshedAgyCredential(t *testing.T) {
	rig := newAgyReadingRig(t)
	agyName := string(provider.Agy)
	devRefreshed := agyCredential("dev-refreshed", "dev@example.com")

	genBefore := rig.manager.store.Generation(agyName)
	handshakeDir := t.TempDir()
	started := filepath.Join(handshakeDir, "started")
	proceed := filepath.Join(handshakeDir, "proceed")

	selectedBin := mockexec.Write(t, filepath.Join(t.TempDir(), "mock-agy-refresh-selected"), `#!/bin/bash
if [ "${1:-}" = "-p" ] && [ "${2:-}" = "/usage" ]; then
  : > '`+started+`'
  while [ ! -f '`+proceed+`' ]; do `+fmt.Sprintf("kill -0 %d 2>/dev/null || exit 1", os.Getpid())+`; sleep 0.01; done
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
	rig.canonical(t, devRefreshed)
	if err := os.WriteFile(proceed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("RefreshProviderAccountUsageContext = %v", err)
	}
	if len(*rig.published) != 1 || (*rig.published)[0].AccountID != rig.devID {
		t.Fatalf("published = %+v, want 1 snapshot for dev", *rig.published)
	}
	rig.recorded(t, devRefreshed)
	rig.noSlotFile(t, rig.devID)
	if genAfter := rig.manager.store.Generation(agyName); genAfter != genBefore {
		t.Fatalf("selected refresh advanced Generation %d -> %d", genBefore, genAfter)
	}
}

// When `agy -p /usage` asks to sign in, RefreshProviderAccountUsageContext maps
// ErrAuthRequired to a needs-login error, flags NeedsLogin in listings, and
// publishes no snapshot.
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
	accounts, err := rig.manager.ListProviderAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || !accounts[0].NeedsLogin {
		t.Fatalf("ListProviderAccounts after ErrAuthRequired = %+v, want NeedsLogin=true", accounts)
	}
}
