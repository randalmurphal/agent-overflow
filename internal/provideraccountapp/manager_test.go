package provideraccountapp

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/providertest"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/settings"
)

func newTestManager(t *testing.T) (*Manager, *provideraccounts.Store, *provideraccounts.Credentials) {
	t.Helper()
	return newTestManagerAt(t, t.TempDir())
}

// newTestManagerAt is newTestManager whose account store lives in dir.
func newTestManagerAt(t *testing.T, dir string) (*Manager, *provideraccounts.Store, *provideraccounts.Credentials) {
	t.Helper()
	isolation := kerneltest.IsolateSpawns(t)
	store, err := provideraccounts.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := provideraccounts.NewCredentialsWithFileKeychain(t.TempDir(), CredentialPolicy())
	if err != nil {
		t.Fatal(err)
	}
	manager := NewManager(Deps{
		Context:         t.Context,
		Reaper:          procutiltest.Reaper(),
		ProviderBinary:  func(string) string { return isolation.PoisonedBinary },
		ClaudeRetention: func(string) claude.Retention { return claude.HomeRetention(providertest.Home(), 0) },
		// A test that makes a provider request answers it itself.
		HTTPClient: func() *http.Client { return &http.Client{Transport: refuseProviderRequests{}} },
	})
	if err := manager.Attach(store, credentials, ""); err != nil {
		t.Fatal(err)
	}
	return manager, store, credentials
}

// refuseProviderRequests fails every request it is given, so no test reaches
// a provider's real endpoint.
type refuseProviderRequests struct{}

func (refuseProviderRequests) RoundTrip(req *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("test: no provider request is answered here: %s %s", req.Method, req.URL)
}

func TestManagerSelectionProjectsOwnedStore(t *testing.T) {
	manager, store, _ := newTestManager(t)
	account, err := store.UpsertAndActivate(provideraccounts.Account{
		ID: "selected", Provider: string(provider.Claude), Email: "selected@example.com",
	})
	if err != nil {
		t.Fatal(err)
	}

	selection := manager.Selection(string(provider.Claude))
	if selection.AccountID != account.ID || selection.Account.Email != account.Email {
		t.Fatalf("Selection() = %+v, want selected account", selection)
	}
	if selection.Generation != store.Generation(string(provider.Claude)) {
		t.Fatalf("generation = %d, want %d", selection.Generation, store.Generation(string(provider.Claude)))
	}
}

func TestManagerSelectionLeaseOrdersActivationWrite(t *testing.T) {
	manager, _, _ := newTestManager(t)
	lease := manager.SelectionLease(string(provider.Codex))
	if manager.mu.TryLock() {
		manager.mu.Unlock()
		t.Fatal("activation write lock acquired while selection lease was held")
	}
	lease.Release()
	lease.Release()
	if !manager.mu.TryLock() {
		t.Fatal("activation write lock remained held after selection lease release")
	}
	manager.mu.Unlock()
}

// A sign-in spawn stacks three layers, and the order is the whole point: the
// user's configuration picks which backend the person authenticates against,
// the boot-mode layer is a contract settings must not be able to reconfigure,
// and the home pin outranks both because the credential must land somewhere
// the adoption epilogue can still decide about.
func TestLoginSpawnEnvStacksConfigurationUnderBootModeUnderThePin(t *testing.T) {
	manager := NewManager(Deps{
		Context: t.Context,
		Reaper:  procutiltest.Reaper(),
		CurrentSettings: func() settings.Settings {
			return settings.Settings{ClaudeCustomEnv: []settings.ProviderEnvVar{
				{Name: "ANTHROPIC_BASE_URL", Value: "https://backend.example.test"},
				{Name: "SHARED", Value: "configured"},
			}}
		},
		LoginSpawnEnv: func() map[string]string {
			return map[string]string{"AO_HARNESS_CONTROL": "127.0.0.1:1"}
		},
	})

	built := provider.BuildEnvironment(manager.providerLoginEnv(string(provider.Claude), map[provider.ReservedEnv]string{provider.ClaudeConfigDirEnv: "/pinned"}))
	env := make(map[string]string, len(built))
	for _, entry := range built {
		name, value, _ := strings.Cut(entry, "=")
		env[name] = value
	}
	for name, want := range map[string]string{
		"ANTHROPIC_BASE_URL": "https://backend.example.test",
		"AO_HARNESS_CONTROL": "127.0.0.1:1",
		"CLAUDE_CONFIG_DIR":  "/pinned",
		"SHARED":             "configured",
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
}

// With nothing to inject the sign-in environment is the probe's, so the one
// merge rule stays one rule rather than two that agree by coincidence.
func TestLoginSpawnEnvWithoutABootLayerIsTheProbeEnvironment(t *testing.T) {
	manager := NewManager(Deps{
		Context: t.Context,
		Reaper:  procutiltest.Reaper(),
		CurrentSettings: func() settings.Settings {
			return settings.Settings{CodexCustomEnv: []settings.ProviderEnvVar{
				{Name: "OPENAI_BASE_URL", Value: "https://backend.example.test"},
			}}
		},
	})

	pins := map[provider.ReservedEnv]string{provider.CodexHomeEnv: "/pinned"}
	got := manager.providerLoginEnv(string(provider.Codex), pins)
	want := manager.providerProbeEnv(string(provider.Codex), pins)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("providerLoginEnv = %+v, want the probe environment %+v", got, want)
	}
}
