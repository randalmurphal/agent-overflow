package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
)

// Every way a Codex app-server starts refuses a config that names no
// provider home, or a home with no Codex directory (a dedicated Claude
// home), before anything is spawned: the binary below does not exist, so a
// launch that went ahead would fail with a spawn error instead.
func TestCodexLaunchesRefuseAConfigWithNoCodexHome(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "must-not-spawn")
	ctx := t.Context()
	claudeHome, err := provider.DedicatedHome(provider.Claude, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		home provider.Home
		want error
	}{
		"no home":       {provider.Home{}, provider.ErrNoHome},
		"a Claude home": {claudeHome, provider.ErrNotInHome},
	} {
		_, err := Dial(ctx, ConnConfig{Home: tc.home, Binary: missing, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper()})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: Dial error = %v, want %v", name, err, tc.want)
		}
		_, err = NewSession(ctx, "thread-1", Config{Home: tc.home, Binary: missing, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper()}, func(provider.ProviderEvent) {})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: NewSession error = %v, want %v", name, err, tc.want)
		}
		_, err = ForkThread(ctx, ForkSpec{Home: tc.home, Binary: missing, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper(), SourceThreadID: "codex-thread"})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: ForkThread error = %v, want %v", name, err, tc.want)
		}
	}
}

// A shared app-server opens only sessions of the home it carries, and a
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
	claudeHome, err := provider.DedicatedHome(provider.Claude, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, home := range map[string]provider.Home{"another home": other, "no home": {}, "a Claude home": claudeHome} {
		var released atomic.Int32
		_, err := conn.OpenPooled(ctx, "ao-thread-"+name, Config{Home: home, WorkDir: t.TempDir()}, func(provider.ProviderEvent) {}, func() { released.Add(1) })
		if err == nil {
			t.Fatalf("OpenPooled with %s: opened, want a refusal", name)
		}
		if noHome := errors.Is(err, provider.ErrNoHome); noHome != home.IsZero() {
			t.Fatalf("OpenPooled with %s: error = %v; provider.ErrNoHome is for no home only", name, err)
		}
		if notInHome := errors.Is(err, provider.ErrNotInHome); notInHome != (home == claudeHome) {
			t.Fatalf("OpenPooled with %s: error = %v; provider.ErrNotInHome is for a home with no Codex directory only", name, err)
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

// The app-server inherits its home from the environment: ConnConfig.Home
// chooses where Agent Overflow reads and writes the connection's files, not
// the home the process runs under. In an ordinary boot the two are one
// directory; in a keep-home boot HOME stays elsewhere and the child follows
// HOME. A later change that launches the child on ConnConfig.Home changes
// this on purpose.
func TestAppServerChildInheritsHOME(t *testing.T) {
	filesDir := t.TempDir()
	filesHome, err := provider.CanonicalHome(filesDir)
	if err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(multiThreadFakeCodexScript, "import json, sys, os\n", `import json, sys, os
with open(os.environ["CAPTURE_FILE"], "w") as f:
    f.write(os.environ.get("HOME", "") + "|" + os.environ.get("CODEX_HOME", "unset") + "\n")
`, 1)
	for name, processHome := range map[string]string{
		"ordinary boot":  filesDir,
		"keep-home boot": t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", processHome)
			// The launch clears a config home this process has, so the child
			// never sees one Agent Overflow did not choose.
			t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "sentinel"))
			capture := filepath.Join(t.TempDir(), "child-home")
			conn, err := Dial(t.Context(), ConnConfig{
				Home:    filesHome,
				Binary:  writeFakeMultiplexCodex(t, script),
				WorkDir: t.TempDir(),
				Reaper:  procutiltest.Reaper(),
				Env:     provider.EnvInput{Custom: map[string]string{"CAPTURE_FILE": capture}},
			})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer func() { _ = conn.Close() }()
			// Dial returns after the initialize answer, which the child sends
			// only after it wrote the capture file.
			got, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			if want := processHome + "|unset\n"; string(got) != want {
				t.Fatalf("child HOME|CODEX_HOME = %q, want %q", got, want)
			}
		})
	}
}
