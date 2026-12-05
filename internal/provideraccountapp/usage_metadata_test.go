package provideraccountapp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
)

// accountPublishSink records the cards PublishAccount reported.
type accountPublishSink struct {
	recordingAccountSink
	published []provideraccounts.Account
}

func (s *accountPublishSink) PublishAccount(
	providerName string,
	account provideraccounts.Account,
	info provider.AccountInfo,
	generation uint64,
) {
	s.recordingAccountSink.PublishAccount(providerName, account, info, generation)
	s.published = append(s.published, account)
}

// codexUsageProbe is a mock `codex app-server` for the usage probe whose
// account/read answer is the JSON-RPC frame in the returned file, so a test
// can change what Codex reports between refreshes.
func codexUsageProbe(t *testing.T) (binary, accountFrame string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "account's files")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	accountFrame = filepath.Join(dir, "account-read.json")
	rateLimits := `{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"limitId":"codex","planType":"team",` +
		`"primary":{"usedPercent":10,"windowDurationMins":300,"resetsAt":4102444800}}}}`
	binary = mockexec.Write(t, filepath.Join(dir, "mock-codex"), "#!/bin/bash\n"+
		"read -r _ || true\nread -r _ || true\nread -r _ || true\nread -r _ || true\n"+
		"cat "+stringsx.ShellQuote(accountFrame)+"\n"+
		"printf '%s\\n' '"+rateLimits+"'\n")
	return binary, accountFrame
}

func writeAccountReadFrame(t *testing.T, path, frame string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(frame+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func chatgptAccountFrame(email, planType, workspaceField string) string {
	return `{"jsonrpc":"2.0","id":3,"result":{"account":{"type":"chatgpt","email":"` + email +
		`","planType":"` + planType + `"` + workspaceField + `},"requiresOpenaiAuth":true}}`
}

func newCodexUsageMetadataManager(t *testing.T, saved provideraccounts.Account) (
	*Manager,
	*provideraccounts.Store,
	*accountPublishSink,
	string,
) {
	t.Helper()
	manager, store, credentials := newTestManager(t)
	sink := &accountPublishSink{}
	manager.deps.Accounts = sink
	binary, accountFrame := codexUsageProbe(t)
	manager.deps.ProviderBinary = func(string) string { return binary }
	if _, err := store.Add(saved); err != nil {
		t.Fatal(err)
	}
	if err := credentials.WriteAccountCredential(
		saved.Provider,
		saved.ID,
		[]byte(`{"tokens":{"access_token":"inactive","refresh_token":"inactive-refresh"}}`),
	); err != nil {
		t.Fatal(err)
	}
	return manager, store, sink, accountFrame
}

// A usage refresh of a saved, inactive Codex account is the one place that
// account's account/read is seen until it is selected again, so the workspace
// name and plan it reports land on the saved card there. The listing is
// republished only when the stored row changed, and the card never travels on
// the selected account's event, which every client shows as the one in use.
func TestCodexUsageRefreshRecordsObservedWorkspaceName(t *testing.T) {
	codexName := string(provider.Codex)
	manager, store, sink, accountFrame := newCodexUsageMetadataManager(t, provideraccounts.Account{
		ID: "inactive", Provider: codexName, Email: "inactive@example.com",
		SubscriptionType: "team", APIProvider: "openai",
	})

	steps := []struct {
		name          string
		frame         string
		wantOrgName   string
		wantPlan      string
		wantPublished bool
	}{
		{"blank", chatgptAccountFrame("inactive@example.com", "team", ""), "", "team", false},
		{"named", chatgptAccountFrame("inactive@example.com", "team", `,"workspaceName":"Acme"`), "Acme", "team", true},
		{"same name again", chatgptAccountFrame("inactive@example.com", "team", `,"workspaceName":"Acme"`), "Acme", "team", false},
		{"renamed", chatgptAccountFrame("inactive@example.com", "team", `,"workspaceName":"Acme Renamed"`), "Acme Renamed", "team", true},
		{"absent", chatgptAccountFrame("inactive@example.com", "team", ""), "", "team", true},
		{"plan changed", chatgptAccountFrame("inactive@example.com", "enterprise", `,"workspaceName":null`), "", "enterprise", true},
	}
	for _, step := range steps {
		writeAccountReadFrame(t, accountFrame, step.frame)
		before := len(sink.listings)
		if err := manager.RefreshProviderAccountUsage(codexName, "inactive"); err != nil {
			t.Fatalf("%s: RefreshProviderAccountUsage: %v", step.name, err)
		}
		saved, ok := store.Get(codexName, "inactive", time.Now())
		if !ok {
			t.Fatalf("%s: account missing", step.name)
		}
		if saved.OrgName != step.wantOrgName || saved.SubscriptionType != step.wantPlan ||
			saved.Email != "inactive@example.com" || saved.APIProvider != "openai" {
			t.Fatalf("%s: saved = %+v, want OrgName %q plan %q", step.name, saved, step.wantOrgName, step.wantPlan)
		}
		if _, active := store.Active(codexName, time.Now()); active {
			t.Fatalf("%s: usage refresh selected the account", step.name)
		}
		wantListings := 0
		if step.wantPublished {
			wantListings = 1
		}
		if listings := len(sink.listings) - before; listings != wantListings {
			t.Fatalf("%s: listing changes = %d, want %d", step.name, listings, wantListings)
		}
		if len(sink.published) != 0 {
			t.Fatalf("%s: an inactive card went out as the selected account: %+v", step.name, sink.published)
		}
	}
}

// Only a successful chatgpt account/read that names the login says whether a
// workspace name exists. Explicit identity-less answers leave the saved name
// alone; failed or undecodable account/read replies fail the refresh without
// mutating saved metadata.
func TestCodexUsageRefreshKeepsWorkspaceNameWithoutAnAccountRead(t *testing.T) {
	codexName := string(provider.Codex)
	cases := []struct {
		name    string
		frame   string
		wantErr string
	}{
		{"failed account/read", `{"jsonrpc":"2.0","id":3,"error":{"code":-32603,"message":"boom"}}`, "boom"},
		{"api key account", `{"jsonrpc":"2.0","id":3,"result":{"account":{"type":"apiKey"},"requiresOpenaiAuth":true}}`, ""},
		{"null email", `{"jsonrpc":"2.0","id":3,"result":{"account":{"type":"chatgpt","email":null,"planType":"team"},"requiresOpenaiAuth":true}}`, ""},
		{"no account", `{"jsonrpc":"2.0","id":3,"result":{"account":null,"requiresOpenaiAuth":true}}`, ""},
		{"undecodable account/read", `{"jsonrpc":"2.0","id":3,"result":{"account":"not an object"}}`, "account/read response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager, store, sink, accountFrame := newCodexUsageMetadataManager(t, provideraccounts.Account{
				ID: "inactive", Provider: codexName, Email: "inactive@example.com",
				OrgName: "Acme", SubscriptionType: "team", APIProvider: "openai",
			})
			writeAccountReadFrame(t, accountFrame, tc.frame)
			err := manager.RefreshProviderAccountUsage(codexName, "inactive")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("RefreshProviderAccountUsage = %v, want substring %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("RefreshProviderAccountUsage: %v", err)
			}
			saved, _ := store.Get(codexName, "inactive", time.Now())
			if saved.OrgName != "Acme" || saved.Email != "inactive@example.com" {
				t.Fatalf("saved = %+v, want the Acme name kept", saved)
			}
			if len(sink.published) != 0 {
				t.Fatalf("published %+v without an identity observation", sink.published)
			}
		})
	}
}

// A refresh whose login turns out to be another saved account fails, but what
// it observed is that account's and is recorded there, and the listing says
// so.
func TestCodexUsageRefreshRecordsMetadataOnTheAccountItObserved(t *testing.T) {
	codexName := string(provider.Codex)
	manager, store, sink, accountFrame := newCodexUsageMetadataManager(t, provideraccounts.Account{
		ID: "refreshed", Provider: codexName, Email: "refreshed@example.com", SubscriptionType: "team",
	})
	if _, err := store.Add(provideraccounts.Account{
		ID: "other", Provider: codexName, Email: "other@example.com", SubscriptionType: "team",
	}); err != nil {
		t.Fatal(err)
	}
	writeAccountReadFrame(t, accountFrame,
		chatgptAccountFrame("other@example.com", "team", `,"workspaceName":"Other Co"`))

	err := manager.RefreshProviderAccountUsage(codexName, "refreshed")
	if err == nil || !strings.Contains(err.Error(), "is other@example.com (Other Co)'s") {
		t.Fatalf("RefreshProviderAccountUsage = %v, want the attribution failure", err)
	}
	if refreshed, _ := store.Get(codexName, "refreshed", time.Now()); refreshed.OrgName != "" {
		t.Fatalf("refreshed account took another login's name: %+v", refreshed)
	}
	other, _ := store.Get(codexName, "other", time.Now())
	if other.OrgName != "Other Co" {
		t.Fatalf("observed account = %+v, want OrgName Other Co", other)
	}
	if len(sink.listings) != 1 || len(sink.published) != 0 {
		t.Fatalf("listing changes = %v, cards published = %+v; want one listing change and no selected-account card",
			sink.listings, sink.published)
	}
}

// A startup Codex account probe whose account/read fails (or ends before
// answering) must fail the probe without marking the canonical credential
// unresolved, so later sends and usage refreshes still reconcile cleanly.
func TestRunAccountProbeCodexAccountReadErrorDoesNotPoisonCanonicalLogin(t *testing.T) {
	codexName := string(provider.Codex)
	const credJSON = `{"auth_mode":"chatgpt","tokens":{"access_token":"tok","refresh_token":"ref","account_id":"ws-1"}}`
	const rateLimits = `{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"limitId":"codex","planType":"pro","primary":{"usedPercent":12,"windowDurationMins":300,"resetsAt":4102444800}}}}`

	cases := []struct {
		name      string
		badReply  string
		wantError string
	}{
		{
			name:      "account/read RPC error",
			badReply:  `{"jsonrpc":"2.0","id":3,"error":{"code":-32603,"message":"workspace routing discovery failed"}}`,
			wantError: "workspace routing discovery failed",
		},
		{
			name:      "no account/read before EOF",
			badReply:  "",
			wantError: "before emitting account/read response",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager, store, credentials := newTestManager(t)
			if _, err := store.UpsertAndActivate(provideraccounts.Account{
				ID: "selected", Provider: codexName, Email: "person@example.com",
				OrgID: "ws-1", SubscriptionType: "pro", APIProvider: "openai",
			}); err != nil {
				t.Fatal(err)
			}
			if err := credentials.WriteAccountCredential(codexName, "selected", []byte(credJSON)); err != nil {
				t.Fatal(err)
			}
			activePath, err := credentials.ActiveCredentialPath(codexName)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(activePath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(activePath, []byte(credJSON), 0o600); err != nil {
				t.Fatal(err)
			}

			dir := t.TempDir()
			accountFile := filepath.Join(dir, "account-read.json")
			if tc.badReply == "" {
				if err := os.WriteFile(accountFile, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				writeAccountReadFrame(t, accountFile, tc.badReply)
			}
			binary := mockexec.Write(t, filepath.Join(dir, "mock-codex"), "#!/bin/bash\n"+
				"while IFS= read -r line; do\n"+
				"  case \"$line\" in\n"+
				`    *'"method":"initialize"'*) printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"v2"}}' ;;`+"\n"+
				"    *'\"method\":\"account/read\"'*) [ -s "+stringsx.ShellQuote(accountFile)+" ] && cat "+stringsx.ShellQuote(accountFile)+" ;;\n"+
				"    *'\"method\":\"account/rateLimits/read\"'*) printf '%s\\n' '"+rateLimits+"'; exit 0 ;;\n"+
				"  esac\n"+
				"done\n")
			manager.deps.ProviderBinary = func(string) string { return binary }

			key, cfg := manager.CodexAccountProbe(binary, "selected")
			cache := provider.NewProbeCache(time.Minute)
			_, err = manager.RunAccountProbe(ProbeRequest{
				ProviderName: codexName,
				Cache:        cache,
				Key:          key,
				Probe: func(ctx context.Context) (provider.AccountInfo, error) {
					return codex.ProbeAccount(ctx, cfg)
				},
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("RunAccountProbe err = %v, want substring %q", err, tc.wantError)
			}
			if _, hit := cache.Get(key); hit {
				t.Fatal("failed account/read poisoned the probe cache")
			}

			// Once account/read recovers, sends and usage refreshes must
			// reconcile and succeed rather than hitting a cached unresolved error.
			writeAccountReadFrame(t, accountFile, chatgptAccountFrame("person@example.com", "pro", `,"workspaceName":"Personal"`))
			if err := manager.ReconcileBeforeSend(codexName); err != nil {
				t.Fatalf("ReconcileBeforeSend after transient account/read failure: %v", err)
			}
			if err := manager.RefreshProviderAccountUsage(codexName, "selected"); err != nil {
				t.Fatalf("RefreshProviderAccountUsage after transient account/read failure: %v", err)
			}
		})
	}
}

// A startup Codex probe whose account/read arrives >150ms after
// account/rateLimits/read (matching remote workspace-routing discovery) must
// wait for account/read and record the canonical login instead of marking it
// unresolved.
func TestRunAccountProbeCodexSlowAccountReadAdoptsCanonicalLogin(t *testing.T) {
	codexName := string(provider.Codex)
	const credJSON = `{"auth_mode":"chatgpt","tokens":{"access_token":"tok","refresh_token":"ref","account_id":"ws-1"}}`
	const rateLimits = `{"jsonrpc":"2.0","id":2,"result":{"rateLimits":{"limitId":"codex","planType":"pro","primary":{"usedPercent":12,"windowDurationMins":300,"resetsAt":4102444800}}}}`

	manager, store, credentials := newTestManager(t)
	if _, err := store.UpsertAndActivate(provideraccounts.Account{
		ID: "selected", Provider: codexName, Email: "person@example.com",
		OrgID: "ws-1", SubscriptionType: "pro", APIProvider: "openai",
	}); err != nil {
		t.Fatal(err)
	}
	if err := credentials.WriteAccountCredential(codexName, "selected", []byte(credJSON)); err != nil {
		t.Fatal(err)
	}
	activePath, err := credentials.ActiveCredentialPath(codexName)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(activePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activePath, []byte(credJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	binary := mockexec.Write(t, filepath.Join(dir, "mock-codex-slow-account"), "#!/bin/bash\n"+
		"read -r _ || true\nread -r _ || true\nread -r _ || true\nread -r _ || true\n"+
		"printf '%s\\n' '"+rateLimits+"'\n"+
		"sleep 0.35\n"+
		"printf '%s\\n' '"+chatgptAccountFrame("person@example.com", "pro", `,"workspaceName":"Personal"`)+"'\n")
	manager.deps.ProviderBinary = func(string) string { return binary }

	key, cfg := manager.CodexAccountProbe(binary, "selected")
	info, err := manager.RunAccountProbe(ProbeRequest{
		ProviderName: codexName,
		Key:          key,
		Probe: func(ctx context.Context) (provider.AccountInfo, error) {
			return codex.ProbeAccount(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("RunAccountProbe: %v", err)
	}
	if info.Email != "person@example.com" {
		t.Fatalf("Email = %q, want person@example.com", info.Email)
	}
	if err := manager.ReconcileBeforeSend(codexName); err != nil {
		t.Fatalf("ReconcileBeforeSend after slow startup probe: %v", err)
	}
}
