package providertest

import (
	"os"
	"path/filepath"

	"agent-overflow/internal/provider"
)

// Home is the provider home a test's provider launch states. A launch
// inherits its home from the process environment, and the provider packages
// read no file through this value, which is never created on disk; a test
// that reads or writes a home's files builds its own with
// provider.CanonicalHome.
func Home() provider.Home {
	home, err := provider.CanonicalHome(filepath.Join(os.TempDir(), "agent-overflow-test-provider-home"))
	if err != nil {
		panic(err)
	}
	return home
}
