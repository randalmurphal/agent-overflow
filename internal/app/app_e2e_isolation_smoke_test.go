//go:build providersmoke

package app

import "testing"

// isolateE2EProviderSpawns is a deliberate no-op under the providersmoke build
// tag. The smoke gate (providersmoke_test.go) exists to exercise production's
// DEFAULT binary resolution against the real, authenticated CLIs — poisoning
// the binary settings or detaching HOME would defeat the only assertion a mock
// cannot make. That build is manual-only (`make provider-smoke`), documented
// as spending real tokens, and never part of `make go-test` / `make verify`.
//
// Provider updates stay isolated even here: the smoke gate asserts sessions,
// and an update run would replace the developer's installed CLI.
func isolateE2EProviderSpawns(t *testing.T, app *App) {
	t.Helper()
	waitOutOtherParties(t, app)
	isolateProviderUpdates(app)
}

// detachTestProcessHome keeps the real home for the same reason.
func detachTestProcessHome() (remove func() error, err error) {
	return func() error { return nil }, nil
}

// guardProviderPath skips PATH poisoning so providersmoke can resolve the real
// installed claude, codex, and agy binaries.
func guardProviderPath(run func() int) int {
	return run()
}
