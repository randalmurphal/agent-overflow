package provideraccountapp

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/testutil/waitfor"
)

// recordingGateway records each selection change the manager reports.
type recordingGateway struct {
	moves []selectionChange
}

type selectionChange struct {
	provider, from, to string
}

func (g *recordingGateway) ApplySelection(providerName, previousAccountID string, selection Selection) {
	g.moves = append(g.moves, selectionChange{providerName, previousAccountID, selection.AccountID})
}

// selectionRig has "current" selected and "other" saved, with the canonical
// fingerprint remembered, and a recording gateway.
func selectionRig(t *testing.T) (*Manager, *recordingGateway, *recordingAccountSink) {
	t.Helper()
	manager, store, credentials, sink := signInManager(t)
	soon := time.Now().Add(20 * 24 * time.Hour)
	seedClaudeAccounts(t, manager, store, credentials,
		claudeLoginAs("current@example.com", "current", soon),
		"other", claudeLoginAs("other@example.com", "other", soon))
	gateway := &recordingGateway{}
	manager.deps.Sessions = gateway
	return manager, gateway, sink
}

func wantMoves(t *testing.T, gateway *recordingGateway, want ...selectionChange) {
	t.Helper()
	if !slices.Equal(gateway.moves, want) {
		t.Fatalf("selection changes = %+v, want %+v", gateway.moves, want)
	}
}

func wantChangedFor(t *testing.T, sink *recordingAccountSink, providerName string) {
	t.Helper()
	if len(sink.changed) == 0 {
		t.Fatal("no listing nudge")
	}
	for _, got := range sink.changed {
		if got != providerName {
			t.Fatalf("listing nudges = %v, want only %s", sink.changed, providerName)
		}
	}
}

// Auto-switch charges a refusal to the account a running turn sent on, so
// every route that moves the selection says where it moved from.
func TestEverySelectionChangeReportsTheAccountItLeft(t *testing.T) {
	claudeName := string(provider.Claude)
	externalLogin := func(t *testing.T, manager *Manager) {
		t.Helper()
		if err := manager.credentials.WriteNativeCredentialForTest(
			claudeName,
			claudeLoginAs("other@example.com", "external", time.Now().Add(30*24*time.Hour)),
		); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("switch", func(t *testing.T) {
		manager, gateway, sink := selectionRig(t)
		if _, err := manager.SwitchProviderAccount(claudeName, "other"); err != nil {
			t.Fatal(err)
		}
		wantMoves(t, gateway, selectionChange{claudeName, "current", "other"})
		wantChangedFor(t, sink, claudeName)
	})

	t.Run("removing the selected account", func(t *testing.T) {
		manager, gateway, sink := selectionRig(t)
		if err := manager.RemoveProviderAccount(claudeName, "current"); err != nil {
			t.Fatal(err)
		}
		if err := manager.RemoveProviderAccount(claudeName, "other"); err != nil {
			t.Fatal(err)
		}
		wantMoves(t, gateway,
			selectionChange{claudeName, "current", "other"},
			selectionChange{claudeName, "other", ""},
		)
		wantChangedFor(t, sink, claudeName)
	})

	t.Run("an outside login", func(t *testing.T) {
		manager, gateway, sink := selectionRig(t)
		externalLogin(t, manager)
		if err := manager.ReconcileExternalProviderAccount(claudeName); err != nil {
			t.Fatal(err)
		}
		wantMoves(t, gateway, selectionChange{claudeName, "current", "other"})
		wantChangedFor(t, sink, claudeName)
	})

	t.Run("a switch that first finds an outside login", func(t *testing.T) {
		manager, gateway, _ := selectionRig(t)
		externalLogin(t, manager)
		if _, err := manager.SwitchProviderAccount(claudeName, "current"); err != nil {
			t.Fatal(err)
		}
		wantMoves(t, gateway,
			selectionChange{claudeName, "current", "other"},
			selectionChange{claudeName, "other", "current"},
		)
	})

	t.Run("a probe that finds an outside login", func(t *testing.T) {
		manager, gateway, sink := selectionRig(t)
		externalLogin(t, manager)
		if _, err := manager.RunAccountProbe(ProbeRequest{
			ProviderName: claudeName,
			Probe:        manager.canonicalProviderAccountProbe(claudeName, manager.providerBinaryPath(claudeName)),
		}); err != nil {
			t.Fatal(err)
		}
		wantMoves(t, gateway, selectionChange{claudeName, "current", "other"})
		wantChangedFor(t, sink, claudeName)
	})

	t.Run("a probe of the selected login", func(t *testing.T) {
		manager, gateway, _ := selectionRig(t)
		if err := manager.credentials.WriteNativeCredentialForTest(
			claudeName,
			claudeLoginAs("current@example.com", "rotated", time.Now().Add(30*24*time.Hour)),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.RunAccountProbe(ProbeRequest{
			ProviderName: claudeName,
			Probe:        manager.canonicalProviderAccountProbe(claudeName, manager.providerBinaryPath(claudeName)),
		}); err != nil {
			t.Fatal(err)
		}
		wantMoves(t, gateway)
	})
}

// The listing nudge names the provider whose set moved, so auto-switch
// forgets only that provider's sign-in results.
func TestTheListingNudgeNamesItsProvider(t *testing.T) {
	manager, _, _ := newTestManager(t)
	sink := &recordingAccountSink{}
	manager.deps.Accounts = sink
	codexName := string(provider.Codex)
	if _, err := manager.store.UpsertAndActivate(AccountFromInfo("codex-a", codexName, provider.AccountInfo{Email: "a@example.com"})); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetProviderAccountAutoSwitch(codexName, "codex-a", true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sink.changed, []string{codexName}) {
		t.Fatalf("listing nudges = %v, want [%s]", sink.changed, codexName)
	}
}

func TestRemovingActiveWithOnlyMissingLoginsSignsOut(t *testing.T) {
	m, gateway, _ := selectionRig(t)
	if err := m.credentials.RemoveAccount("claude", "other"); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveProviderAccount("claude", "current"); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.store.Active("claude", time.Now()); ok {
		t.Fatal("missing login selected")
	}
	if _, err := m.credentials.ReadCredential("claude", "", true); !provideraccounts.IsCredentialMissing(err) {
		t.Fatalf("canonical login after removal: %v", err)
	}
	if _, ok := m.store.Get("claude", "other", time.Now()); !ok {
		t.Fatal("lost remaining account")
	}
	wantMoves(t, gateway, selectionChange{"claude", "current", ""})
}

func TestFailedSelectionLeavesALaterLoginAlone(t *testing.T) {
	m, _, _ := selectionRig(t)
	before := readCredential(t, m.credentials, "other")
	outside := claudeLoginAs("outside@example.com", "external", time.Now().Add(20*24*time.Hour))
	refused := errors.New("refuse metadata change")
	m.store.GuardSelection(func(_, _, _ string) error {
		if err := m.credentials.WriteNativeCredentialForTest("claude", outside); err != nil {
			t.Fatal(err)
		}
		return refused
	})
	if _, err := m.SwitchProviderAccount("claude", "other"); !errors.Is(err, refused) {
		t.Fatalf("switch = %v", err)
	}
	if !bytes.Equal(readCredential(t, m.credentials, ""), outside) || !bytes.Equal(readCredential(t, m.credentials, "other"), before) {
		t.Fatal("rollback moved an outside login into the selected slot")
	}
}

func TestFailedRemovalDoesNotUndoANewerSlotWrite(t *testing.T) {
	m, _, _ := selectionRig(t)
	replacement := claudeLoginAs("current@example.com", "newer", time.Now().Add(25*24*time.Hour))
	refused := errors.New("refuse metadata change")
	m.store.GuardSelection(func(_, _, _ string) error {
		if err := m.credentials.WriteAccountCredential("claude", "current", replacement); err != nil {
			t.Fatal(err)
		}
		return refused
	})
	if err := m.RemoveProviderAccount("claude", "current"); !errors.Is(err, refused) {
		t.Fatalf("removal = %v", err)
	}
	if !bytes.Equal(readCredential(t, m.credentials, "current"), replacement) {
		t.Fatal("rollback rewound the slot")
	}
}

// Hold the CLI refresh lock until the switch has saved its verified
// outgoing credential, then complete the native write.
func TestSwitchReconcilesALoginThatChangesDuringActivation(t *testing.T) {
	for _, tc := range []struct {
		name, owner string
		automatic   bool
	}{{"current", "current", false}, {"other", "other", false}, {"outside login during auto-switch", "other", true}} {
		t.Run(tc.name, func(t *testing.T) {
			owner := tc.owner
			m, _, _ := selectionRig(t)
			want := readCredential(t, m.credentials, "")
			next := claudeLoginAs(owner+"@example.com", "new", time.Now().Add(25*24*time.Hour))
			if owner == "current" {
				want = next
			}
			if err := m.credentials.RemoveAccount("claude", "current"); err != nil {
				t.Fatal(err)
			}
			active, err := m.credentials.ActiveCredentialPath("claude")
			if err != nil {
				t.Fatal(err)
			}
			lock := filepath.Join(filepath.Dir(active), ".oauth_refresh.lock")
			if err := os.Mkdir(lock, 0700); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				if tc.automatic {
					_, err := m.AutoSwitchProviderAccount("claude", "current", "other")
					done <- err
					return
				}
				_, err := m.SwitchProviderAccount("claude", "other")
				done <- err
			}()
			waitfor.Within(t, 5*time.Second, "switch to save the outgoing login", func() bool {
				_, err := m.credentials.ReadCredential("claude", "current", false)
				return err == nil
			})
			if err := os.WriteFile(active, next, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if tc.automatic {
				if !errors.Is(err, ErrSelectionMoved) || activeID(t, m.store) != "other" || !bytes.Equal(readCredential(t, m.credentials, ""), next) {
					t.Fatalf("outside selection was not preserved on retry: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.SwitchProviderAccount("claude", "current"); err != nil {
				t.Fatal(err)
			}
			if err := m.ReconcileBeforeSend("claude"); err != nil {
				t.Fatal(err)
			}
			if activeID(t, m.store) != "current" || !bytes.Equal(readCredential(t, m.credentials, ""), want) {
				t.Fatal("switch back installed the wrong login")
			}
		})
	}
}

func TestAutoSwitchRechecksBothPoolMemberships(t *testing.T) {
	for _, id := range []string{"current", "other"} {
		t.Run(id, func(t *testing.T) {
			m, moves, _ := selectionRig(t)
			if err := m.SetProviderAccountAutoSwitch("claude", id, false); err != nil {
				t.Fatal(err)
			}
			if _, err := m.AutoSwitchProviderAccount("claude", "current", "other"); !errors.Is(err, ErrSelectionMoved) {
				t.Fatalf("switch with %s excluded: %v", id, err)
			}
			wantMoves(t, moves)
		})
	}
}
