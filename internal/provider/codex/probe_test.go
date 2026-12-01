package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/mockexec"
)

// probeWorkDir is the absolute, project-free directory the probes run in.
// WorkDir is required and validated, so every ProbeConfig in this file
// carries one — see provider.ValidateProbeWorkDir. os.TempDir rather than
// a literal because filepath.IsAbs is OS-specific.
var probeWorkDir = os.TempDir()

// writeMockCodexAppServerScript writes a shell script to tmpDir that
// mimics `codex app-server` during a probe. The probe sends four
// NDJSON lines (initialize request, initialized notification,
// account/read, account/rateLimits/read); the script reads enough to let
// the probe proceed, emits a noisy id=1 init reply (which the probe must
// skip), emits a minimal id=3 account/read reply, then emits the id=2
// response carrying the supplied rate-limits payload.
//
// rateLimitsJSON is the inner `result` object — pass an empty string to
// omit the result field entirely (modeling the wire's absent-data
// case). When errMsg is non-empty, the id=2 frame carries an `error`
// member instead of `result`.
func writeMockCodexAppServerScript(t *testing.T, tmpDir, rateLimitsJSON, errMsg string) string {
	t.Helper()
	path := filepath.Join(tmpDir, "mock-codex")

	var idTwoFrame string
	switch {
	case errMsg != "":
		idTwoFrame = `{"jsonrpc":"2.0","id":2,"error":{"code":-32000,"message":"` + errMsg + `"}}`
	case rateLimitsJSON == "":
		idTwoFrame = `{"jsonrpc":"2.0","id":2,"result":{}}`
	default:
		idTwoFrame = `{"jsonrpc":"2.0","id":2,"result":` + rateLimitsJSON + `}`
	}

	script := "#!/bin/bash\n" +
		// Drain the four probe writes (initialize, initialized, account/read,
		// rateLimits/read) before exiting, so no write meets a closed pipe.
		`read -r _ || true` + "\n" +
		`read -r _ || true` + "\n" +
		`read -r _ || true` + "\n" +
		`read -r _ || true` + "\n" +
		// Init reply (id=1) — probe must skip this and keep reading.
		`printf '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"v2"}}\n'` + "\n" +
		// A bare notification — probe must skip (no id).
		`printf '{"jsonrpc":"2.0","method":"some/notification","params":{}}\n'` + "\n" +
		// Minimal account/read reply (id=3) so ProbeAccount has both answers.
		`printf '{"jsonrpc":"2.0","id":3,"result":{"account":null,"requiresOpenaiAuth":true}}\n'` + "\n" +
		// The matching id=2 response.
		`printf '%s\n' '` + idTwoFrame + `'` + "\n" +
		`exit 0` + "\n"

	mockexec.Write(t, path, script)
	return path
}

// ProbeAccount waits for a slow out-of-order account/read reply (such as
// Codex's remote workspace-routing discovery) past the old 150ms grace window
// instead of returning a blank-email AccountInfo.
func TestProbeAccountWaitsForSlowOutOfOrderAccountIdentity(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "mock-codex-out-of-order")
	script := "#!/bin/bash\n" +
		"read -r _ || true\nread -r _ || true\nread -r _ || true\nread -r _ || true\n" +
		`printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"planType":"pro"}}}'` + "\n" +
		"sleep 0.35\n" +
		`printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"account":{"type":"chatgpt","email":"person@example.com","planType":"pro"}}}'` + "\n"
	mockexec.Write(t, path, script)

	info, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,
		Binary:  path})
	if err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if info.Email != "person@example.com" {
		t.Fatalf("Email = %q, want person@example.com", info.Email)
	}
}

// The usage probe merges account/read into the rate-limit answer; the
// workspace name must survive that merge like email and plan do.
func TestProbeAccountCarriesWorkspaceName(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "mock-codex-workspace")
	script := "#!/bin/bash\n" +
		"read -r _ || true\nread -r _ || true\nread -r _ || true\nread -r _ || true\n" +
		`printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"account":{"type":"chatgpt","email":"person@example.com","planType":"team","workspaceName":"Acme Team"}}}'` + "\n" +
		`printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"planType":"team"}}}'` + "\n"
	mockexec.Write(t, path, script)

	info, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,
		Binary:  path})
	if err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if info.Email != "person@example.com" || info.OrgName != "Acme Team" || !info.OrgNameReported {
		t.Fatalf("info = %+v, want email person@example.com and reported OrgName Acme Team", info)
	}
}

// A failed, undecodable, missing, or timed-out account/read must fail
// ProbeAccount instead of returning a nil error with blank Email (which
// callers treat as an identity-less login such as an API key).
func TestProbeAccountFailsWhenAccountReadFailsOrMissing(t *testing.T) {
	t.Parallel()
	const rateLimitsFrame = `printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"limitId":"codex","planType":"team","primary":{"usedPercent":10,"windowDurationMins":300,"resetsAt":1778479200}}}}'` + "\n"
	cases := []struct {
		name    string
		body    string
		timeout time.Duration
		wantErr string
	}{
		{
			name: "account/read error before rateLimits",
			body: `printf '%s\n' '{"jsonrpc":"2.0","id":3,"error":{"code":-32603,"message":"workspace routing discovery failed"}}'` + "\n" +
				rateLimitsFrame,
			wantErr: "workspace routing discovery failed",
		},
		{
			name: "account/read error after rateLimits",
			body: rateLimitsFrame +
				`printf '%s\n' '{"jsonrpc":"2.0","id":3,"error":{"code":-32603,"message":"workspace routing discovery failed"}}'` + "\n",
			wantErr: "workspace routing discovery failed",
		},
		{
			name: "undecodable account/read",
			body: `printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"account":"not an object"}}'` + "\n" +
				rateLimitsFrame,
			wantErr: "account/read response",
		},
		{
			name:    "no account/read before EOF",
			body:    rateLimitsFrame,
			wantErr: "before emitting account/read response",
		},
		{
			name:    "account/read times out after rateLimits",
			body:    rateLimitsFrame + "sleep 5\n",
			timeout: 500 * time.Millisecond,
			wantErr: "no account/read answer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "mock-codex-bad-account")
			script := "#!/bin/bash\n" +
				"read -r _ || true\nread -r _ || true\nread -r _ || true\nread -r _ || true\n" +
				tc.body
			mockexec.Write(t, path, script)
			snapshotFired := false
			resetsFired := false
			_, err := ProbeAccount(context.Background(), ProbeConfig{
				Reaper:  procutiltest.Reaper(),
				WorkDir: probeWorkDir,
				Binary:  path,
				Timeout: tc.timeout,
				OnSnapshot: func(provider.RateLimitsSnapshot) {
					snapshotFired = true
				},
				OnResetCredits: func(*ResetCredits) {
					resetsFired = true
				},
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ProbeAccount err = %v, want substring %q", err, tc.wantErr)
			}
			if snapshotFired || resetsFired {
				t.Fatalf("callbacks fired on failed account/read: snapshot=%v resets=%v", snapshotFired, resetsFired)
			}
		})
	}
}

// Explicit identity-less account/read replies (API key, null account, or null
// email) remain valid answers with blank Email and OrgNameReported=false.
func TestProbeAccountIdentitylessAccountReadDoesNotReportWorkspaceName(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"api key":    `{"jsonrpc":"2.0","id":3,"result":{"account":{"type":"apiKey"},"requiresOpenaiAuth":true}}`,
		"null email": `{"jsonrpc":"2.0","id":3,"result":{"account":{"type":"chatgpt","email":null,"planType":"team"},"requiresOpenaiAuth":true}}`,
		"no account": `{"jsonrpc":"2.0","id":3,"result":{"account":null,"requiresOpenaiAuth":true}}`,
	}
	for name, accountFrame := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "mock-codex-identityless")
			script := "#!/bin/bash\n" +
				"read -r _ || true\nread -r _ || true\nread -r _ || true\nread -r _ || true\n" +
				`printf '%s\n' '` + accountFrame + `'` + "\n" +
				`printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"planType":"team"}}}'` + "\n"
			mockexec.Write(t, path, script)
			info, err := ProbeAccount(context.Background(), ProbeConfig{Reaper: procutiltest.Reaper(), WorkDir: probeWorkDir, Binary: path})
			if err != nil {
				t.Fatalf("ProbeAccount: %v", err)
			}
			if info.Email != "" || info.OrgNameReported || info.OrgName != "" || info.SubscriptionType != "team" {
				t.Fatalf("info = %+v, want blank email, plan team, and no reported workspace name", info)
			}
		})
	}
}

func TestProbeIdentityReadsAccountWithoutRateLimitRequest(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "mock-codex-identity")
	script := "#!/bin/bash\n" +
		"read -r _ || true\nread -r _ || true\nread -r _ || true\n" +
		`printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"v2"}}'` + "\n" +
		`printf '%s\n' '{"jsonrpc":"2.0","id":3,"result":{"account":{"type":"chatgpt","email":"identity@example.com","planType":"pro"},"requiresOpenaiAuth":true}}'` + "\n"
	mockexec.Write(t, path, script)

	info, err := ProbeIdentity(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,
		Binary:  path})
	if err != nil {
		t.Fatalf("ProbeIdentity: %v", err)
	}
	if info.Email != "identity@example.com" || info.SubscriptionType != "pro" {
		t.Fatalf("info = %+v", info)
	}
}

func TestTryParseIdentityResponseSurfacesRPCError(t *testing.T) {
	t.Parallel()
	_, matched, err := tryParseIdentityResponse(
		[]byte(`{"jsonrpc":"2.0","id":3,"error":{"code":-32601,"message":"not found"}}`),
	)
	if !matched || err == nil {
		t.Fatalf("matched=%v err=%v", matched, err)
	}
}

func TestProbeAccountExtractsPlanType(t *testing.T) {
	t.Parallel()
	// Every mock emits an id=1 init reply and a bare notification before the
	// id=2 answer, so each row also proves the matcher reads past them. A
	// missing planType or an empty result is still an authenticated account:
	// no error, an empty SubscriptionType, APIProvider "openai".
	for _, tc := range []struct{ name, rateLimits, want string }{
		{"plan type present", `{"rateLimits":{"limitId":"codex","planType":"pro","primary":{},"secondary":{}}}`, "pro"},
		{"plan type missing", `{"rateLimits":{"limitId":"codex"}}`, ""},
		{"empty result", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			binary := writeMockCodexAppServerScript(t, t.TempDir(), tc.rateLimits, "")
			info, err := ProbeAccount(context.Background(), ProbeConfig{
				Reaper:  procutiltest.Reaper(),
				WorkDir: probeWorkDir,
				Binary:  binary})
			if err != nil {
				t.Fatalf("ProbeAccount: %v", err)
			}
			if info.SubscriptionType != tc.want {
				t.Errorf("SubscriptionType: got %q, want %q", info.SubscriptionType, tc.want)
			}
			if info.APIProvider != "openai" {
				t.Errorf("APIProvider: got %q, want openai", info.APIProvider)
			}
		})
	}
}

func TestProbeAccountSurfacesError(t *testing.T) {
	t.Parallel()
	// A JSON-RPC error reply must propagate as a typed Go error rather
	// than silently mapping to a zero-value account.
	binary := writeMockCodexAppServerScript(t, t.TempDir(), "", "auth required")

	_, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,
		Binary:  binary})
	if err == nil {
		t.Fatal("expected error for JSON-RPC error reply")
	}
	if !strings.Contains(err.Error(), "auth required") {
		t.Errorf("expected error message to surface message field; got %v", err)
	}
}

func TestProbeAccountBuildsAppServerArgs(t *testing.T) {
	t.Parallel()
	args := buildProbeArgs()
	// Pin the exact args. The config override only selects Codex's native file
	// credential store; app-server still starts no thread and performs no
	// inference.
	want := []string{"-c", `cli_auth_credentials_store="file"`, "app-server"}
	if len(args) != len(want) {
		t.Fatalf("probe args: got %v, want exactly %v", args, want)
	}
	for i, a := range args {
		if a != want[i] {
			t.Errorf("probe args[%d]: got %q, want %q", i, a, want[i])
		}
	}
}

func TestProbeAccountInvokesOnSnapshotCallback(t *testing.T) {
	t.Parallel()
	// The probe must hand the rate-limit snapshot back to the caller via
	// OnSnapshot so app_codex_probe.go can emit it onto provider:usage —
	// otherwise the 5h/7d rings stay empty until the user runs a turn.
	binary := writeMockCodexAppServerScript(t, t.TempDir(),
		`{"rateLimits":{"limitId":"codex","planType":"pro","primary":{"usedPercent":91,"windowDurationMins":300,"resetsAt":1775803864},"secondary":{"usedPercent":7,"windowDurationMins":10080,"resetsAt":1776372636}}}`,
		"")

	var got []provider.RateLimitsSnapshot
	info, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,

		Binary: binary,
		OnSnapshot: func(snap provider.RateLimitsSnapshot) {
			got = append(got, snap)
		},
	})
	if err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if info.SubscriptionType != "pro" {
		t.Errorf("SubscriptionType: got %q, want pro", info.SubscriptionType)
	}
	if len(got) != 1 {
		t.Fatalf("OnSnapshot fired %d times, want 1", len(got))
	}
	snap := got[0]
	if snap.Provider != string(provider.Codex) {
		t.Errorf("Provider: got %q, want %q", snap.Provider, provider.Codex)
	}
	if len(snap.Limits) != 2 {
		t.Fatalf("Limits len: got %d, want 2 (codex primary + secondary)", len(snap.Limits))
	}
	if snap.Limits[0].WindowMins != 300 || snap.Limits[0].UsedPercent != 91 {
		t.Errorf("Limits[0]: got %+v, want {WindowMins:300, UsedPercent:91}", snap.Limits[0])
	}
	if snap.Limits[1].WindowMins != 10080 || snap.Limits[1].UsedPercent != 7 {
		t.Errorf("Limits[1]: got %+v, want {WindowMins:10080, UsedPercent:7}", snap.Limits[1])
	}
}

// Realistic probe response wire shape: both `rateLimits` and
// `rateLimitsByLimitId` populated, with multiple buckets and distinct
// values across them. Mirrors the bug user's scenario (codex at 100%,
// spark at 46%); proves the probe retains every server-advertised bucket.
func TestProbeAccountInvokesOnSnapshotCallbackWithMultiBucket(t *testing.T) {
	t.Parallel()
	// Mock binary's printf is line-oriented — keep the fixture on one
	// line so the NDJSON frame doesn't span multiple ReadLine calls.
	binary := writeMockCodexAppServerScript(t, t.TempDir(),
		`{"rateLimits":{"limitId":"codex","planType":"pro","primary":{"usedPercent":1,"windowDurationMins":300,"resetsAt":1775803864},"secondary":{"usedPercent":2,"windowDurationMins":10080,"resetsAt":1776372636}},"rateLimitsByLimitId":{"codex":{"limitId":"codex","primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":1775803864},"secondary":{"usedPercent":91,"windowDurationMins":10080,"resetsAt":1776372636}},"spark":{"limitId":"spark","primary":{"usedPercent":46,"windowDurationMins":300,"resetsAt":1775809666},"secondary":{"usedPercent":22,"windowDurationMins":10080,"resetsAt":1776396466}}}}`,
		"")

	var got []provider.RateLimitsSnapshot
	if _, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,

		Binary: binary,
		OnSnapshot: func(snap provider.RateLimitsSnapshot) {
			got = append(got, snap)
		},
	}); err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("OnSnapshot fired %d times, want 1", len(got))
	}
	snap := got[0]
	if len(snap.Limits) != 4 {
		t.Fatalf("Limits len: got %d, want 4 (codex and spark buckets)", len(snap.Limits))
	}
	if snap.Limits[0].UsedPercent != 100 {
		t.Errorf("Limits[0].UsedPercent: got %v, want 100 (codex bucket from rateLimitsByLimitId, NOT spark's 46 nor top-level's 1)", snap.Limits[0].UsedPercent)
	}
	if snap.Limits[1].UsedPercent != 91 {
		t.Errorf("Limits[1].UsedPercent: got %v, want 91", snap.Limits[1].UsedPercent)
	}
	if snap.Limits[2].LimitID != "spark" || snap.Limits[2].UsedPercent != 46 {
		t.Errorf("Limits[2]: got %+v, want spark primary at 46", snap.Limits[2])
	}
	if snap.Limits[3].LimitID != "spark" || snap.Limits[3].UsedPercent != 22 {
		t.Errorf("Limits[3]: got %+v, want spark secondary at 22", snap.Limits[3])
	}
}

func TestProbeAccountSkipsOnSnapshotCallbackForEmptyResponse(t *testing.T) {
	t.Parallel()
	// Authenticated but no rate-limit data (e.g. fresh account, backend
	// hasn't yet seen activity). AccountInfo still succeeds; OnSnapshot
	// must NOT fire — emitting an empty snapshot would clobber any
	// fresher value the rate-limit store already has from an active
	// session.
	binary := writeMockCodexAppServerScript(t, t.TempDir(),
		`{"rateLimits":{"limitId":"codex","planType":"pro"}}`,
		"")

	var fired bool
	if _, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,

		Binary: binary,
		OnSnapshot: func(provider.RateLimitsSnapshot) {
			fired = true
		},
	}); err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if fired {
		t.Fatal("OnSnapshot fired for a response with no rate-limit windows")
	}
}

func TestProbeAccountRetainsStandaloneDynamicBucket(t *testing.T) {
	t.Parallel()
	// Server-advertised buckets are dynamic. A renamed or newly introduced
	// model allowance must remain visible without an app release.
	binary := writeMockCodexAppServerScript(t, t.TempDir(),
		`{"rateLimits":{"limitId":"spark","primary":{"usedPercent":46,"windowDurationMins":300,"resetsAt":1775809666},"secondary":{"usedPercent":22,"windowDurationMins":10080,"resetsAt":1776396466}}}`,
		"")

	var got provider.RateLimitsSnapshot
	if _, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,

		Binary: binary,
		OnSnapshot: func(snapshot provider.RateLimitsSnapshot) {
			got = snapshot
		},
	}); err != nil {
		t.Fatalf("ProbeAccount: %v", err)
	}
	if len(got.Limits) != 2 {
		t.Fatalf("Limits len: got %d, want 2", len(got.Limits))
	}
	for _, limit := range got.Limits {
		if limit.LimitID != "spark" {
			t.Errorf("LimitID: got %q, want spark", limit.LimitID)
		}
	}
}

func TestProbeAccountReturnsErrorOnSpawnFailure(t *testing.T) {
	t.Parallel()
	info, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,
		Binary:  "/nonexistent/path/to/codex-12345"})
	if err == nil {
		t.Fatalf("expected spawn error, got info=%+v", info)
	}
	if !strings.Contains(err.Error(), "codex:") {
		t.Errorf("error should mention codex: got %v", err)
	}
}

func TestProbeAccountReturnsErrorWhenResponseMissing(t *testing.T) {
	// Simulate an app-server that exits before emitting the rateLimits
	// response. The probe must surface the EOF via a structured error
	// well below the configured Timeout.
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "silent")
	script := "#!/bin/bash\nread -r _ || true\nread -r _ || true\nread -r _ || true\nread -r _ || true\nexit 0\n"
	mockexec.Write(t, path, script)

	const probeTimeout = 3 * time.Second
	start := time.Now()
	_, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,

		Binary:  path,
		Timeout: probeTimeout,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error when app-server exits without response")
	}
	if !strings.Contains(err.Error(), "codex:") {
		t.Errorf("error should mention codex: got %v", err)
	}
	if elapsed >= probeTimeout {
		t.Errorf("probe hit timeout path (%v) instead of EOF path", elapsed)
	}
}

func TestProbeAccountRespectsConfigTimeout(t *testing.T) {
	// Simulate an app-server that hangs after reading our requests.
	// Without the configured Timeout the probe would block app startup
	// indefinitely if codex misbehaves.
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "slow")
	script := "#!/bin/bash\n" +
		"read -r _ || true\nread -r _ || true\nread -r _ || true\nread -r _ || true\n" +
		"sleep 5\n"
	mockexec.Write(t, path, script)

	start := time.Now()
	_, err := ProbeAccount(context.Background(), ProbeConfig{
		Reaper:  procutiltest.Reaper(),
		WorkDir: probeWorkDir,

		Binary:  path,
		Timeout: 150 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	// Tight bound: the configured timeout was 150ms, so anything above
	// ~1s indicates we hit the default-timeout path instead of the
	// configured one — meaning a regression where Timeout is ignored
	// would slip past an 8s assertion.
	if elapsed > time.Second {
		t.Errorf("probe took too long: %v (Timeout=150ms)", elapsed)
	}
}

// --- extractAccountInfoFromRateLimits unit tests ---

func TestExtractAccountInfoFromRateLimitsPopulatesPlanType(t *testing.T) {
	t.Parallel()
	payload, _ := json.Marshal(map[string]any{
		"rateLimits": map[string]any{
			"limitId":  "codex",
			"planType": "pro",
			"primary":  map[string]any{},
		},
		"rateLimitsByLimitId": map[string]any{
			"codex":           map[string]any{"planType": "pro"},
			"codex_bengalfox": map[string]any{"planType": "spark"},
		},
	})

	info := extractAccountInfoFromRateLimits(payload)
	if info.SubscriptionType != "pro" {
		t.Errorf("SubscriptionType: got %q, want pro (must read top-level rateLimits, NOT codex_bengalfox)", info.SubscriptionType)
	}
	if info.APIProvider != "openai" {
		t.Errorf("APIProvider: got %q, want openai", info.APIProvider)
	}
}

func TestExtractAccountInfoFromRateLimitsTreatsEmptyAsZero(t *testing.T) {
	t.Parallel()
	got := extractAccountInfoFromRateLimits(nil)
	if got.SubscriptionType != "" {
		t.Errorf("nil payload SubscriptionType: got %q, want empty", got.SubscriptionType)
	}
	if got.APIProvider != "openai" {
		t.Errorf("nil payload APIProvider: got %q, want openai", got.APIProvider)
	}

	got = extractAccountInfoFromRateLimits([]byte(`{}`))
	if got.SubscriptionType != "" {
		t.Errorf("empty object SubscriptionType: got %q, want empty", got.SubscriptionType)
	}

	got = extractAccountInfoFromRateLimits([]byte(`not-json`))
	if got.SubscriptionType != "" {
		t.Errorf("non-JSON SubscriptionType: got %q, want empty", got.SubscriptionType)
	}
	if got.APIProvider != "openai" {
		t.Errorf("non-JSON APIProvider: got %q, want openai", got.APIProvider)
	}
}

// TestProbeRequiresWorkDir mirrors the Claude contract across both codex
// probe entry points: a working binary is still refused without an explicit
// absolute directory, so no caller can fall back to the inherited cwd.
func TestProbeRequiresWorkDir(t *testing.T) {
	t.Parallel()
	binary := writeMockCodexAppServerScript(t, t.TempDir(),
		`{"rateLimits":{"limitId":"codex","planType":"pro","primary":{},"secondary":{}}}`, "")

	probes := map[string]func(ProbeConfig) (provider.AccountInfo, error){
		"ProbeAccount": func(cfg ProbeConfig) (provider.AccountInfo, error) {
			return ProbeAccount(context.Background(), cfg)
		},
		"ProbeIdentity": func(cfg ProbeConfig) (provider.AccountInfo, error) {
			return ProbeIdentity(context.Background(), cfg)
		},
	}
	for name, probe := range probes {
		for _, workDir := range []string{"", "relative/dir"} {
			info, err := probe(ProbeConfig{Reaper: procutiltest.Reaper(), Binary: binary, WorkDir: workDir})
			if err == nil {
				t.Fatalf("%s WorkDir %q: expected refusal, got %+v", name, workDir, info)
			}
			if !strings.Contains(err.Error(), "WorkDir") {
				t.Errorf("%s WorkDir %q: error %q should name the missing field", name, workDir, err)
			}
			if info != (provider.AccountInfo{}) {
				t.Errorf("%s WorkDir %q: refused probe returned %+v, want zero", name, workDir, info)
			}
		}
	}
}
