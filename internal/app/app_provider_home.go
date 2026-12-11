// app_provider_home.go holds THE seam every app-layer resolution of a
// provider home goes through.
//
// Why one seam: `~/.claude` and `~/.codex` are the developer's real,
// authenticated provider state. An isolated boot (--harness / --soak) and
// every test binary must be structurally unable to write to them, and the
// only way to make that true is to resolve the home in exactly one place
// that the isolation can override. Before this existed the override
// (App.credentialHomeOverride) was honoured by two call sites and eight
// others called os.UserHomeDir() directly — which, under
// AO_HARNESS_KEEP_HOME (documented as "read-only widening only"), meant
// the MCP config writer, the Claude memory-directory mkdir, the
// session-fork writer and the authenticated rate-limit probe all resolved
// against the developer's real home.
//
// AppLayerResolvesProviderHomesThroughOneSeam
// (internal/treecheck/provider_home_seam_test.go) is the enforcement: a bare
// os.UserHomeDir() in the trees that build provider paths fails the build's
// test run unless its file is on the allowlist there, and so does a call to
// canonicalHome from a file not listed as needing the main home.
package app

import (
	"fmt"
	"os"
	"path/filepath"

	"agent-overflow/internal/claudeconfig"
	"agent-overflow/internal/codexconfig"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude/sessionfork"
)

// canonicalHome is the user's own provider home, the directory every
// provider-owned path (`<home>/.claude`, `<home>/.claude.json`,
// `<home>/.codex`) of the main home is resolved beneath: the isolation
// override when one is pinned, else the OS home.
//
// It is the explicit choice for what must always mean the main home: global
// provider settings, the external session import scan, and the account
// manager. Work on a thread takes its home from threadAccount instead.
// AppLayerResolvesProviderHomesThroughOneSeam lists the files that may call
// it, with the reason for each.
//
// The override is set once before Start by newIsolatedProviderApp (to the
// harness-owned `<dataRoot>/home`) and by session-import fixtures. It is
// deliberately consulted for READS as well as writes: a keep-home run that
// could read the real trees but not write them would still hand every
// downstream writer a path INTO them (sessionfork writes beside the
// transcript it located), so "read-only widening" is not a property the
// backend can hold one call at a time.
func (a *App) canonicalHome() (provider.Home, error) {
	dir := a.credentialHomeOverride
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return provider.Home{}, fmt.Errorf("locate provider home directory: %w", err)
		}
		dir = home
	}
	return provider.CanonicalHome(dir)
}

// threadAccount is the account and provider home an admitted operation runs
// a thread's provider work on. It is resolved once, where the operation is
// admitted, and passed to everything below it; nothing below resolves a home
// for itself. Every thread uses the main account pool, so the account is
// implied and the home is the canonical one.
type threadAccount struct {
	Home provider.Home
}

// threadAccount resolves the account and provider home for work on the
// thread threadID.
func (a *App) threadAccount(threadID string) (threadAccount, error) {
	home, err := a.canonicalHome()
	if err != nil {
		return threadAccount{}, fmt.Errorf("resolve the provider home of thread %s: %w", threadID, err)
	}
	return threadAccount{Home: home}, nil
}

// claudeConfigJSONPath is `<home>/.claude.json`, the file Claude Code and
// Agent Overflow share for MCP server scopes.
func claudeConfigJSONPath(home provider.Home) string {
	return claudeconfig.PathForHome(home.Dir())
}

// claudeProjectsDir is `<home>/.claude/projects`, where Claude files session
// transcripts, and therefore where every fork this app writes lands.
func claudeProjectsDir(home provider.Home) string {
	return sessionfork.ProjectsDirForHome(home.Dir())
}

// codexHomeDir is `<home>/.codex`, the Codex home.
func codexHomeDir(home provider.Home) string {
	return filepath.Join(home.Dir(), ".codex")
}

// codexGeneratedImagesDir is `<home>/.codex/generated_images`, where Codex
// writes what its image-generation tool produced, and therefore the ONE
// directory a generated-image import is allowed to read from.
func codexGeneratedImagesDir(home provider.Home) string {
	return filepath.Join(codexHomeDir(home), "generated_images")
}

// codexConfigTOMLPath is `<home>/.codex/config.toml`.
func codexConfigTOMLPath(home provider.Home) string {
	return codexconfig.PathForHome(home.Dir())
}
