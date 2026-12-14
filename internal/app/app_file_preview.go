package app

import (
	"context"
	"errors"

	"agent-overflow/internal/transport"
)

// MintFilePreviewURL opens an HTML file and its directory assets on a separate
// origin. The calling frontend explicitly targets the file's owning computer.
// The caller's authenticated session determines local versus remote access;
// neither a path nor a frontend argument can choose a cleartext network bind.
//
//ao:scope preview:open
//ao:route selected
func (a *App) MintFilePreviewURL(ctx context.Context, path, workspacePath string) (string, error) {
	if a.shuttingDown.Load() {
		return "", errors.New("this computer is not serving previews")
	}
	return a.previewApplication().MintFileURL(ctx, transport.PreviewDirect, path, workspacePath)
}
