package claudetui

import (
	"errors"
	"path/filepath"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
)

// A terminal session refuses a config that names no provider home before
// anything is spawned: the binary below does not exist, so a launch that
// went ahead would fail with a spawn error instead.
func TestNewSessionRefusesAConfigWithNoHome(t *testing.T) {
	t.Parallel()
	_, err := NewSession(t.Context(), testThread, Config{
		Binary:    filepath.Join(t.TempDir(), "must-not-spawn"),
		WorkDir:   t.TempDir(),
		Reaper:    procutiltest.Reaper(),
		Retention: claude.UserHomeRetention(0),
	}, func(provider.ProviderEvent) {})
	if !errors.Is(err, provider.ErrNoHome) {
		t.Fatalf("NewSession error = %v, want provider.ErrNoHome", err)
	}
}
