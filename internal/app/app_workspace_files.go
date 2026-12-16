package app

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"unicode/utf8"

	"agent-overflow/internal/workspacefiles"
)

// WorkspaceFileSearchResult is the RPC shape for workspace-file search hits.
type WorkspaceFileSearchResult struct {
	Files     []workspacefiles.WorkspaceFile `json:"files"`
	Truncated bool                           `json:"truncated"`
	Root      string                         `json:"root"`
}

// SearchWorkspaceFiles returns workspace files matching the query, scoped to
// the referenced checkout. Workspace-keyed because the answer is a property
// of the directory: the composer's @-mention picker asks it from a draft
// placeholder that has no thread row yet.
//
//ao:scope files:read
func (a *App) SearchWorkspaceFiles(ws WorkspaceRef, query string, limit int) (WorkspaceFileSearchResult, error) {
	if a.workspaceFiles == nil {
		return WorkspaceFileSearchResult{}, fmt.Errorf("workspace file searcher not initialized")
	}
	_, workspace, err := a.gitApplication().ResolveWorkspace(ws)
	if err != nil {
		return WorkspaceFileSearchResult{}, fmt.Errorf("search workspace files: %w", err)
	}

	files, truncated, err := a.workspaceFiles.Search(workspace, query, limit)
	if err != nil {
		return WorkspaceFileSearchResult{}, err
	}
	if files == nil {
		files = []workspacefiles.WorkspaceFile{}
	}
	return WorkspaceFileSearchResult{
		Files:     files,
		Truncated: truncated,
		Root:      workspace,
	}, nil
}

// ReadWorkspaceText reads the current checkout, including unchanged files.
// ResolveWorkspace authenticates the root independently of the link. The
// reader keeps the open descriptor inside that root, including symlinks.
//
//ao:scope files:read
func (a *App) ReadWorkspaceText(ctx context.Context, ws WorkspaceRef, path string) (string, error) {
	_, root, err := a.gitApplication().ResolveWorkspace(ws)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(path) {
		// A linked checkout or a system alias such as /tmp on macOS may
		// use a different spelling from the resolved workspace. Strip only
		// the verified prefix. Always open relative to the resolved root.
		base := root
		if filepath.IsAbs(ws.WorkspacePath) {
			if rel, relErr := filepath.Rel(ws.WorkspacePath, path); relErr == nil && filepath.IsLocal(rel) {
				base = ws.WorkspacePath
			}
		}
		path, err = filepath.Rel(base, path)
		if err != nil {
			return "", err
		}
	}
	if !filepath.IsLocal(path) {
		return "", fmt.Errorf("file is outside this workspace")
	}
	data, err := workspacefiles.ReadRegularInRoot(root, path, 2<<20)
	if err != nil {
		return "", fmt.Errorf("read workspace file: %w", err)
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("this file is not UTF-8 text")
	}
	return string(data), nil
}
