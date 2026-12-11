package codex

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
)

// Every way a Codex app-server starts refuses a config that names no
// provider home, before anything is spawned: the binary below does not
// exist, so a launch that went ahead would fail with a spawn error instead.
func TestCodexLaunchesRefuseAConfigWithNoHome(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "must-not-spawn")
	ctx := t.Context()

	_, err := Dial(ctx, ConnConfig{Binary: missing, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper()})
	if !errors.Is(err, provider.ErrNoHome) {
		t.Errorf("Dial error = %v, want provider.ErrNoHome", err)
	}
	_, err = NewSession(ctx, "thread-1", Config{Binary: missing, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper()}, func(provider.ProviderEvent) {})
	if !errors.Is(err, provider.ErrNoHome) {
		t.Errorf("NewSession error = %v, want provider.ErrNoHome", err)
	}
	_, err = ForkThread(ctx, ForkSpec{Binary: missing, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper(), SourceThreadID: "codex-thread"})
	if !errors.Is(err, provider.ErrNoHome) {
		t.Errorf("ForkThread error = %v, want provider.ErrNoHome", err)
	}
}

// A shared app-server opens only sessions of the home it runs under, and a
// refused open hands the pooled connection back.
func TestConnRefusesASessionOfAnotherHome(t *testing.T) {
	t.Parallel()
	bin := writeFakeMultiplexCodex(t, multiThreadFakeCodexScript)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := Dial(ctx, ConnConfig{Home: providertest.Home(), Binary: bin, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper()})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	other, err := provider.CanonicalHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, home := range map[string]provider.Home{"another home": other, "no home": {}} {
		var released atomic.Int32
		_, err := conn.OpenPooled(ctx, "ao-thread-"+name, Config{Home: home, WorkDir: t.TempDir()}, func(provider.ProviderEvent) {}, func() { released.Add(1) })
		if err == nil {
			t.Fatalf("OpenPooled with %s: opened, want a refusal", name)
		}
		if got := released.Load(); got != 1 {
			t.Fatalf("OpenPooled with %s: released the connection %d times, want 1", name, got)
		}
	}
	sess, err := conn.OpenPooled(ctx, "ao-thread-same", Config{Home: providertest.Home(), WorkDir: t.TempDir()}, func(provider.ProviderEvent) {}, func() {})
	if err != nil {
		t.Fatalf("OpenPooled with the app-server's own home: %v", err)
	}
	_ = sess.Close()
}
