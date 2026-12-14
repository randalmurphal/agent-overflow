package app

import (
	"fmt"
	"log"
	"os"

	"agent-overflow/internal/codexconfig"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
)

// NativeMemoryStatus is whether each provider's own memory is on in the
// user's configuration on this computer, before the app's settings turn it
// off for the sessions it starts (docs/specs/memory.md, "Settings"). The
// Memory settings page and an assistant's banner warn from it when Agent
// Overflow memory runs beside a provider's own.
type NativeMemoryStatus struct {
	Claude ProviderMemory `json:"claude"`
	Codex  ProviderMemory `json:"codex"`
}

// ProviderMemory is one provider's answer: whether its own memory is on, or
// why its configuration could not be read. Each provider is read on its
// own, so one unreadable configuration leaves the other's answer.
type ProviderMemory struct {
	On bool `json:"on"`
	// Error names the file and whether it could not be read or parsed, with
	// the line when the parser gives one. It never carries the parser's
	// text, which can quote any value in the file; that goes to the log.
	Error string `json:"error"`
}

func providerMemory(name string, on bool, err error) ProviderMemory {
	if err == nil {
		return ProviderMemory{On: on}
	}
	log.Printf("read whether %s's own memory is on: %v", name, err)
	_, message, ok := errorsx.PublicDetails(err)
	if !ok {
		message = fmt.Sprintf("%s's configuration could not be read.", name)
	}
	return ProviderMemory{Error: message}
}

// GetNativeMemoryStatus reads whether Claude's auto-memory and Codex's
// memories are on as the user configured them: Claude's from the variable
// its sessions get and the user's settings.json, on by default; Codex's
// from config.toml's `[features] memories`, off by default. A file that
// exists and cannot be read or parsed is that provider's error, naming it.
//
//ao:scope settings:read
//ao:route selected
func (a *App) GetNativeMemoryStatus() (NativeMemoryStatus, error) {
	home, err := a.canonicalHome()
	if err != nil {
		return NativeMemoryStatus{}, err
	}
	// The variable as a Claude session gets it: what the user's custom
	// environment sets, else what it inherits.
	env, set := a.providerCustomEnv(string(provider.Claude))[claude.AutoMemoryOffEnv]
	if !set {
		env, set = os.LookupEnv(claude.AutoMemoryOffEnv)
	}
	claudeOn, claudeErr := claudeAutoMemoryOn(home.Home(), env, set)
	codexOn, codexErr := codexMemoriesOn(home.Home())
	return NativeMemoryStatus{
		Claude: providerMemory("Claude", claudeOn, claudeErr),
		Codex:  providerMemory("Codex", codexOn, codexErr),
	}, nil
}

func claudeAutoMemoryOn(home provider.Home, env string, set bool) (bool, error) {
	config, err := claudeConfigStore(home)
	if err != nil {
		return false, err
	}
	return config.AutoMemoryOn(env, set)
}

func codexMemoriesOn(home provider.Home) (bool, error) {
	path, err := codexConfigTOMLPath(home)
	if err != nil {
		return false, err
	}
	return codexconfig.New(path).MemoriesOn()
}
