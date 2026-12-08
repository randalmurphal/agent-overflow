package app

import (
	"fmt"

	"agent-overflow/internal/workspacefiles"
	"agent-overflow/internal/workspacepath"
)

// WriteWorkspaceFile writes content to a path relative to the referenced
// checkout and returns the normalized relative path. Workspace-keyed because
// the subject is the directory, not a thread: the thread is only how the
// caller found it. The ref goes through ResolveWorkspace, so an arbitrary
// caller-supplied directory cannot be written to: only the project root or
// one of its registered worktrees. The write itself stays inside that
// checkout through symlinks and replaces the file atomically.
//
//ao:scope git:operate
func (a *App) WriteWorkspaceFile(ws WorkspaceRef, relativePath, content string) (string, error) {
	_, workspace, err := a.gitApplication().ResolveWorkspace(ws)
	if err != nil {
		return "", fmt.Errorf("write workspace file: %w", err)
	}

	normalizedPath, err := workspacepath.NormalizeRelative(relativePath)
	if err != nil {
		return "", err
	}

	// 0o600: workspace files written via this binding originate from
	// thread content (drafts, tool output snippets the UI persists for
	// editing). They can carry secrets or partial provider responses
	// the user wouldn't want world-readable on a shared host.
	if err := workspacefiles.WriteRegularInRoot(workspace, normalizedPath, []byte(content), 0o600); err != nil {
		return "", fmt.Errorf("write workspace file: %w", err)
	}
	return normalizedPath, nil
}
