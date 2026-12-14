package app

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"time"

	appbrowser "agent-overflow/internal/browser"
	"agent-overflow/internal/entityid"
	"agent-overflow/internal/transport"
)

// GetBrowserPreview rehydrates the last explicit show request without
// sharing the companion's tabs, cookies or local paths.
//
//ao:scope preview:open
//ao:remote
func (a *App) GetBrowserPreview(ctx context.Context, threadID string) (appbrowser.PreviewOffer, error) {
	if a.browser.manager == nil {
		return appbrowser.PreviewOffer{}, errors.New("browser manager unavailable")
	}
	if !entityid.ValidThread(threadID) {
		return appbrowser.PreviewOffer{}, errors.New("invalid preview thread")
	}
	return a.browser.manager.Preview(appbrowser.ThreadID(threadID)), nil
}

// MintBrowserPreviewURL spends no authority from the agent. Each viewer
// needs its own grant, and only the owning computer resolves the address.
//
//ao:scope preview:open
//ao:remote
func (a *App) MintBrowserPreviewURL(ctx context.Context, threadID, offerID string) (string, error) {
	if a.browser.manager == nil {
		return "", errors.New("browser manager unavailable")
	}
	if !entityid.ValidThread(threadID) {
		return "", errors.New("invalid preview thread")
	}
	caller, err := a.browserCaller(ctx, threadID)
	if err != nil {
		return "", err
	}
	target, err := a.browser.manager.PreviewTarget(ctx, caller, offerID)
	if err != nil {
		return "", err
	}
	switch t := target.(type) {
	case appbrowser.FilePreview:
		return a.previewApplication().MintFileURL(ctx, transport.PreviewOffered, string(t), caller.Workspace)
	case appbrowser.ServerPreview:
		return a.previewApplication().MintURL(ctx, transport.PreviewOffered, threadID, t.Port, t.Path)
	case appbrowser.WebsitePreview:
		return t.Address, nil
	default:
		return "", errors.New("this page cannot be previewed")
	}
}

// An admitted browser call holds its thread until Retire drains it.
// Acquiring the thread lock here would block the deletion draining us.
func (a *App) shareBrowserScreenshot(id appbrowser.ThreadID, jpeg []byte) (string, error) {
	if a.attachments == nil {
		return "", errors.New("attachment storage unavailable")
	}
	// A copy changes both the attachment ID and its path. Its filename
	// travels unchanged, so immutable Markdown can identify it in either thread.
	name := "screenshot-" + entityid.New() + ".jpg"
	_, err := a.attachments.Upload(string(id), name, "image/jpeg", int64(len(jpeg)), bytes.NewReader(jpeg), time.Now().UnixMilli())
	if err != nil {
		return "", err
	}
	return ".ao-screenshots/" + name, nil
}

func (a *App) openViewerPreview(ctx context.Context, computer string, target *url.URL) (*url.URL, func(), error) {
	if a.backends == nil {
		return nil, nil, errors.New("reconnect to this computer to open the preview")
	}
	return a.backends.OpenViewerPreview(ctx, computer, target)
}
