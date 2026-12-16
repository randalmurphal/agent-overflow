// app_claude_retention.go applies this backend's retention window to Claude
// Code's own transcript cleanup. The mechanism and the list of launches that
// carry the value are in internal/provider/claude/retention.go.
package app

import (
	"log"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/settings"
)

func claudeRetentionLogKey(workDir string) string {
	if workDir == "" {
		return ""
	}
	return gitops.CanonicalPath(workDir)
}

// ClaudeTranscriptRetention reports how Claude Code's transcript cleanup on
// this backend relates to a retention window.
type ClaudeTranscriptRetention struct {
	// SettingsPath is the user-level Claude Code settings file of the home
	// Claude processes this backend starts run under.
	SettingsPath string `json:"settingsPath"`
	// ClaudeDays is the `cleanupPeriodDays` that file resolves to: its
	// value, or Claude Code's default when it sets none. Zero when Error
	// is set.
	ClaudeDays int `json:"claudeDays"`
	// Explicit reports whether the file sets the key.
	Explicit bool `json:"explicit"`
	// SessionDays is the `cleanupPeriodDays` a Claude process this backend
	// starts carries where no workspace settings file sets the key. Zero
	// means it carries none: the window is no longer than ClaudeDays, or
	// Error is set.
	SessionDays int `json:"sessionDays"`
	// Error says why the file's value is unknown.
	Error string `json:"error,omitempty"`
}

// claudeTranscriptRetention resolves retention against the Claude settings
// files a process started in workDir under home reads; an empty workDir is
// the user file alone. A file that cannot be read, or no home, is reported
// in the result. A custom environment cannot set HOME (provider's reserved
// table, internal/provider/envtable.go), so a process runs under the home it
// was given.
func claudeTranscriptRetention(home provider.Home, retention settings.RetentionSettings, workDir string) ClaudeTranscriptRetention {
	configDir, err := home.ClaudeConfigDir()
	if err != nil {
		return ClaudeTranscriptRetention{Error: err.Error()}
	}
	state := ClaudeTranscriptRetention{SettingsPath: claude.UserSettingsPath(configDir)}
	resolved, err := claude.ReadCleanupPeriod(configDir, workDir)
	if err != nil {
		state.Error = err.Error()
		return state
	}
	state.ClaudeDays = resolved.Days
	state.Explicit = resolved.Explicit
	state.SessionDays = claude.CleanupPeriodOverride(retention.KeepDays(), resolved)
	return state
}

// claudeCleanup is the answer a Claude session in home gives the transcript
// sweep, for a process started now in workDir. The session runs in its
// Config.Home (claude.Cleanup.In): a dedicated home's launch names its
// directory and withholds every other login, the canonical home's names
// nothing.
func (a *App) claudeCleanup(home provider.Home, workDir string) claude.Cleanup {
	return claude.CleanupDays(a.claudeCleanupPeriodDays(home, workDir))
}

// claudeRetentionUnder is the answer to the transcript sweep of launches
// that are not a session, in the main provider home of the user's home
// resolve returns at each launch. A launch whose home does not resolve is
// given no home, which its command line refuses (provider.ErrNoHome).
func (a *App) claudeRetentionUnder(resolve func() (provider.UserHome, error)) func(workDir string) claude.Retention {
	return func(workDir string) claude.Retention {
		home, err := resolve()
		if err != nil {
			a.noteClaudeRetentionProblem(workDir, err.Error())
			return claude.HomeRetention(provider.Home{}, 0)
		}
		main := home.Home()
		return claude.HomeRetention(main, a.claudeCleanupPeriodDays(main, workDir))
	}
}

// claudeCleanupPeriodDays is the `cleanupPeriodDays` a Claude process started
// now in workDir carries, or 0 for none.
//
// A failure sends none, because a value sent without knowing the period the
// process resolves itself could shorten it. It is logged when it starts or
// changes for that directory, and GetClaudeTranscriptRetention shows the
// user-level one on the storage settings page.
func (a *App) claudeCleanupPeriodDays(home provider.Home, workDir string) int {
	state := claudeTranscriptRetention(home, a.currentSettings().Retention, workDir)
	a.noteClaudeRetentionProblem(workDir, state.Error)
	return state.SessionDays
}

// noteClaudeRetentionProblem logs problem when it starts or changes for
// workDir; an empty problem clears the notice.
func (a *App) noteClaudeRetentionProblem(workDir, problem string) {
	key := claudeRetentionLogKey(workDir)
	a.claudeRetentionLogMu.Lock()
	changed := problem != a.claudeRetentionLogged[key]
	switch {
	case problem == "":
		delete(a.claudeRetentionLogged, key)
	case changed:
		if a.claudeRetentionLogged == nil {
			a.claudeRetentionLogged = make(map[string]string)
		}
		a.claudeRetentionLogged[key] = problem
	}
	a.claudeRetentionLogMu.Unlock()
	if changed && problem != "" {
		log.Printf("claude transcript retention: %s; Claude processes in %q start without a %s override",
			problem, workDir, claude.CleanupPeriodDaysSetting)
	}
}

// forgetClaudeRetentionLog drops cached retention-failure notices for deleted
// project or worktree paths so removed directories do not remain in memory.
func (a *App) forgetClaudeRetentionLog(paths ...string) {
	keys := make([]string, 0, len(paths))
	for _, path := range paths {
		if path != "" {
			keys = append(keys, claudeRetentionLogKey(path))
		}
	}
	if len(keys) == 0 {
		return
	}
	a.claudeRetentionLogMu.Lock()
	for _, key := range keys {
		delete(a.claudeRetentionLogged, key)
	}
	a.claudeRetentionLogMu.Unlock()
}

// GetClaudeTranscriptRetention reports how Claude Code's transcript cleanup
// on this backend relates to a retention window of retentionDays, in the
// units of settings.RetentionSettings.Days. The storage settings page passes
// the value it shows, so the answer does not wait for a save.
//
//ao:scope settings:read
//ao:route home
func (a *App) GetClaudeTranscriptRetention(retentionDays int) (ClaudeTranscriptRetention, error) {
	if err := settings.ValidateRetentionDays(retentionDays); err != nil {
		return ClaudeTranscriptRetention{}, err
	}
	home, err := a.canonicalHome()
	if err != nil {
		return ClaudeTranscriptRetention{}, err
	}
	return claudeTranscriptRetention(home.Home(), settings.RetentionSettings{Days: retentionDays}, ""), nil
}
