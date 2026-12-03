// app_claude_retention.go applies this backend's retention window to Claude
// Code's own transcript cleanup. The mechanism and the list of launches that
// carry the value are in internal/provider/claude/retention.go.
package app

import (
	"log"

	gitops "agent-overflow/internal/git"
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
// files a process started in workDir reads; an empty workDir is the user
// file alone. The returned error is a failure to locate the home Claude
// processes run under; a file that cannot be read is reported in the result.
func (a *App) claudeTranscriptRetention(retention settings.RetentionSettings, workDir string) (ClaudeTranscriptRetention, error) {
	// Every Claude process this backend starts runs under the provider home:
	// a custom environment cannot set HOME (provider's reserved table, internal/provider/envtable.go).
	home, err := a.providerHome()
	if err != nil {
		return ClaudeTranscriptRetention{}, err
	}
	state := ClaudeTranscriptRetention{SettingsPath: claude.UserSettingsPathForHome(home)}
	resolved, err := claude.ReadCleanupPeriod(home, workDir)
	if err != nil {
		state.Error = err.Error()
		return state, nil
	}
	state.ClaudeDays = resolved.Days
	state.Explicit = resolved.Explicit
	state.SessionDays = claude.CleanupPeriodOverride(retention.KeepDays(), resolved)
	return state, nil
}

// claudeRetention is the answer every Claude launch against the user's home
// gives the transcript sweep, for a process started now in workDir.
func (a *App) claudeRetention(workDir string) claude.Retention {
	return claude.UserHomeRetention(a.claudeCleanupPeriodDays(workDir))
}

// claudeCleanupPeriodDays is the `cleanupPeriodDays` a Claude process started
// now in workDir carries, or 0 for none.
//
// A failure sends none, because a value sent without knowing the period the
// process resolves itself could shorten it. It is logged when it starts or
// changes for that directory, and GetClaudeTranscriptRetention shows the
// user-level one on the storage settings page.
func (a *App) claudeCleanupPeriodDays(workDir string) int {
	state, err := a.claudeTranscriptRetention(a.currentSettings().Retention, workDir)
	problem := state.Error
	if err != nil {
		problem = err.Error()
	}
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
	return state.SessionDays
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
	return a.claudeTranscriptRetention(settings.RetentionSettings{Days: retentionDays}, "")
}
