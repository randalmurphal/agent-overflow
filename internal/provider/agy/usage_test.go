package agy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/testutil/mockexec"
)

func TestParseCLIUsageJSONMatchesRealAgyFormat(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 29, 20, 48, 0, 0, time.UTC)
	raw := []byte(`{"conversation_id":"","status":"SUCCESS","response":"...","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit.","window":"weekly","remaining_fraction":0.9868435263633728,"reset_time":"2026-12-04T05:44:00Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","description":"You have used some of your 5-hour limit.","window":"5h","remaining_fraction":0.9825236201286316,"reset_time":"2026-11-30T07:08:48Z"},{"id":"disabled-bucket","window":"5h","remaining_fraction":0.1,"disabled":true}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`)

	snap, err := parseCLIUsageJSON(raw, now)
	if err != nil {
		t.Fatalf("parseCLIUsageJSON: %v", err)
	}
	if snap.Provider != "agy" || !snap.Complete || len(snap.Limits) != 4 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	// Shorter windows sort first (5h before weekly), preserving group order within a window.
	if snap.Limits[0].LimitID != "gemini-5h" || snap.Limits[0].LimitName != "Gemini · 5-hour" || snap.Limits[0].WindowMins != 300 || snap.Limits[0].UsedPercent != 1.7 || snap.Limits[0].ResetsAt != time.Date(2026, 11, 30, 7, 8, 48, 0, time.UTC).Unix() {
		t.Fatalf("limit 0 = %+v", snap.Limits[0])
	}
	if snap.Limits[1].LimitID != "3p-5h" || snap.Limits[1].LimitName != "Claude & GPT (shared) · 5-hour" || snap.Limits[1].WindowMins != 300 || snap.Limits[1].UsedPercent != 0 || snap.Limits[1].ResetsAt != 0 {
		t.Fatalf("limit 1 = %+v (want ResetsAt=0 for epoch-0 untouched window)", snap.Limits[1])
	}
	if snap.Limits[2].LimitID != "gemini-weekly" || snap.Limits[2].LimitName != "Gemini · Weekly" || snap.Limits[2].WindowMins != 10080 || snap.Limits[2].UsedPercent != 1.3 || snap.Limits[2].ResetsAt != time.Date(2026, 12, 4, 5, 44, 0, 0, time.UTC).Unix() {
		t.Fatalf("limit 2 = %+v", snap.Limits[2])
	}
	if snap.Limits[3].LimitID != "3p-weekly" || snap.Limits[3].LimitName != "Claude & GPT (shared) · Weekly" || snap.Limits[3].WindowMins != 10080 || snap.Limits[3].UsedPercent != 0 || snap.Limits[3].ResetsAt != 0 {
		t.Fatalf("limit 3 = %+v", snap.Limits[3])
	}
}

func TestProbeUsageRunsOfficialPrintCommandAndStagesIsolatedHome(t *testing.T) {
	t.Parallel()
	appDataDir := filepath.Join(t.TempDir(), "isolated-home")
	if err := os.MkdirAll(appDataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(appDataDir, "antigravity-oauth-token")
	if err := os.WriteFile(tokenFile, []byte(`{"id_token_email":"dev@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(t.TempDir(), "record.txt")
	bin := mockexec.Write(t, filepath.Join(t.TempDir(), "mock-agy"), `#!/bin/bash
{
  printf 'args=%s\n' "$*"
  printf 'HOME=%s\n' "$HOME"
  printf 'AGY_ACP_FORCE_FILE_STORAGE=%s\n' "${AGY_ACP_FORCE_FILE_STORAGE-<unset>}"
  printf 'TOKEN_EXISTS=%s\n' "$(test -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token" && echo yes || echo no)"
} > '`+record+`'
printf '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.6,"reset_time":"2026-11-30T07:00:00Z"}]}]}}}\n'
`)

	home, err := IsolatedHome(appDataDir)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := ProbeUsage(context.Background(), UsageProbeConfig{
		Binary:  bin,
		WorkDir: t.TempDir(),
		Home:    home.Source(),
		Reaper:  procutiltest.Reaper(),
	})
	if err != nil {
		t.Fatalf("ProbeUsage: %v", err)
	}
	if len(snap.Limits) != 1 || snap.Limits[0].LimitID != "gemini-5h" || snap.Limits[0].UsedPercent != 40 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	got := readLaunchRecord(t, record)
	if got["args"] != "-p /usage --output-format json" {
		t.Fatalf("args = %q, want '-p /usage --output-format json'", got["args"])
	}
	if got["AGY_ACP_FORCE_FILE_STORAGE"] != "1" {
		t.Fatalf("AGY_ACP_FORCE_FILE_STORAGE = %q, want 1", got["AGY_ACP_FORCE_FILE_STORAGE"])
	}
	if got["TOKEN_EXISTS"] != "yes" {
		t.Fatalf("staged HOME did not expose isolated credential file: %+v", got)
	}
	// The temporary HOME wrapper must be cleaned up before ProbeUsage returns.
	if _, statErr := os.Stat(got["HOME"]); !os.IsNotExist(statErr) {
		t.Fatalf("temporary HOME %q still exists after ProbeUsage: %v", got["HOME"], statErr)
	}
}

func TestProbeUsageAbortsImmediatelyOnAuthRequired(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		script string
	}{
		{
			name: "stderr",
			script: `#!/bin/bash
printf 'Authentication required. Please visit the URL to log in:\n' >&2
printf 'Waiting for authentication (timeout 60s)...\n' >&2
sleep 30
`,
		},
		{
			name: "stdout",
			script: `#!/bin/bash
printf 'Authentication required. Please visit the URL to log in:\n'
sleep 30
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bin := mockexec.Write(t, filepath.Join(t.TempDir(), "mock-agy-unauth"), tc.script)
			home, err := CanonicalHome("", false)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = ProbeUsage(context.Background(), UsageProbeConfig{
				Binary:  bin,
				WorkDir: t.TempDir(),
				Home:    home.Source(),
				Reaper:  procutiltest.Reaper(),
			})
			if !errors.Is(err, ErrAuthRequired) {
				t.Fatalf("err = %v, want ErrAuthRequired", err)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("ProbeUsage took %s to abort on Authentication required, want < 5s", elapsed)
			}
		})
	}
}

func TestParseCLIUsageJSONErrorAndLeadingDiagnostics(t *testing.T) {
	t.Parallel()
	raw := []byte("warning: noisy stderr-like line\n" +
		`{"status":"SUCCESS","command":{"name":"usage","data":{"buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.75}]}}}`)
	snap, err := parseCLIUsageJSON(raw, time.Now())
	if err != nil || len(snap.Limits) != 1 || snap.Limits[0].UsedPercent != 25 {
		t.Fatalf("parse with leading diagnostic = (%+v, %v)", snap, err)
	}

	_, err = parseCLIUsageJSON([]byte(`{"status":"ERROR","error":"quota backend unavailable"}`), time.Now())
	if err == nil || !strings.Contains(err.Error(), "quota backend unavailable") {
		t.Fatalf("error status err = %v, want error message", err)
	}
}
