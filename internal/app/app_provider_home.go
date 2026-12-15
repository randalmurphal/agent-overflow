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
// (internal/treecheck/provider_home_seam_test.go) is the enforcement: an
// os.UserHomeDir or home environment read in the trees that build provider
// paths, and a canonicalHome reference here, fails the test run unless its
// file and function are listed there with the reason.
package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"agent-overflow/internal/claudeconfig"
	"agent-overflow/internal/codexconfig"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/store"
)

// canonicalHome is the user's own home, the directory every provider's main
// home (`<home>/.claude`, `<home>/.claude.json`, `<home>/.codex`) is
// resolved beneath: the isolation override when one is pinned, else the OS
// home. Its Home() is the main provider home.
//
// It is the explicit choice for what must always mean the main home: global
// provider settings, the external session import scan, and the account
// manager. Work on a thread takes its home from threadHome instead.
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
//
// A relative home resolves against the working directory the first
// resolution found (homeBase), the directory a relative path named for the
// backend before; a provider child still inherits HOME unchanged.
func (a *App) canonicalHome() (provider.UserHome, error) {
	dir, err := a.userHome()
	if err != nil {
		return provider.UserHome{}, err
	}
	if !filepath.IsAbs(dir) {
		base, err := a.homeBase.dir()
		if err != nil {
			return provider.UserHome{}, fmt.Errorf("resolve relative provider home %q: %w", dir, err)
		}
		dir = filepath.Join(base, dir)
	}
	return provider.NewUserHome(dir)
}

// userHome is the user's home as the boot spells it: the isolation override
// when one is pinned, else the OS home, relative when that is. Agent
// Overflow's project-memory keys are derived from this spelling, so a
// relative home keeps the keys its notes were filed under; provider paths
// take canonicalHome.
func (a *App) userHome() (string, error) {
	if a.credentialHomeOverride != "" {
		return a.credentialHomeOverride, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate provider home directory: %w", err)
	}
	return home, nil
}

// homeBase reads the working directory once.
type homeBase struct {
	once sync.Once
	path string
	err  error
}

func (b *homeBase) dir() (string, error) {
	b.once.Do(func() { b.path, b.err = os.Getwd() })
	return b.path, b.err
}

// errNoThreadHome refuses a thread-home lookup for a provider whose threads
// have no home of their own.
var errNoThreadHome = errors.New("this provider's threads have no provider home of their own")

// providerHasThreadHome reports whether threads of providerName have a
// provider home of their own (provider.Capabilities.OwnThreadHomes).
// Antigravity is single-account and keeps its data in the main home, so its
// sessions and MCP configuration never take a thread's home.
func providerHasThreadHome(providerName string) bool {
	return provider.CapabilitiesForProvider(providerName).OwnThreadHomes
}

// threadHome is the provider home an admitted operation runs the provider
// work of thread in: threadHomeFor the account the thread runs on
// (threadAccountID). It is resolved once, where the operation is admitted,
// and passed to everything below it; nothing below resolves a home for
// itself. The store builds the reference, so its provider is the thread's.
func (a *App) threadHome(thread store.ThreadProviderRef) (provider.Home, error) {
	accountID, err := a.threadAccountID(thread)
	if err != nil {
		return provider.Home{}, err
	}
	return a.threadHomeFor(thread, accountID)
}

// threadHomeFor is the provider home thread runs in on accountID: that
// dedicated account's home (dedicatedThreadHome), or the canonical home for
// the pool (empty). A thread of a provider without thread homes is refused
// (errNoThreadHome), so it never yields a path.
func (a *App) threadHomeFor(thread store.ThreadProviderRef, accountID string) (provider.Home, error) {
	if !providerHasThreadHome(thread.Provider()) {
		return provider.Home{}, fmt.Errorf("resolve the provider home of thread %s: %w", thread.ID(), errNoThreadHome)
	}
	if accountID != "" {
		return a.dedicatedThreadHome(thread, accountID)
	}
	home, err := a.canonicalHome()
	if err != nil {
		return provider.Home{}, fmt.Errorf("resolve the provider home of thread %s: %w", thread.ID(), err)
	}
	return home.Home(), nil
}

// claudeConfigStore is the claudeconfig Store over home's Claude
// `.claude.json` and configuration directory, each where home's layout puts
// it.
func claudeConfigStore(home provider.Home) (*claudeconfig.Store, error) {
	file, err := home.ClaudeConfigJSON()
	if err != nil {
		return nil, err
	}
	dir, err := home.ClaudeConfigDir()
	if err != nil {
		return nil, err
	}
	return claudeconfig.New(file, dir)
}

// codexGeneratedImagesDir is `<CodexDir>/generated_images`, where Codex
// writes what its image-generation tool produced, and therefore the ONE
// directory a generated-image import is allowed to read from.
func codexGeneratedImagesDir(home provider.Home) (string, error) {
	dir, err := home.CodexDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "generated_images"), nil
}

// codexConfigTOMLPath is `<CodexDir>/config.toml`.
func codexConfigTOMLPath(home provider.Home) (string, error) {
	dir, err := home.CodexDir()
	if err != nil {
		return "", err
	}
	return codexconfig.PathIn(dir), nil
}

// agyAppDataDirIn is Antigravity's app data directory under the user's home.
// Antigravity is single-account and has only this canonical location.
func agyAppDataDirIn(home provider.UserHome) string {
	return filepath.Join(home.Dir(), ".gemini", agy.DefaultAppDataName)
}
