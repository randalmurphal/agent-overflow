package app

import (
	"context"
	"errors"
	"io"

	"agent-overflow/internal/downloads"
)

// DesktopDownloads uses the same destination for local files and bytes
// brought over from another computer.
func DesktopDownloads(a *App) downloads.Destination {
	return downloads.Destination{ConfigDir: a.configDir, Isolated: a.downloadsIsolated}
}

func (a *App) downloadsDir() (string, error) { return DesktopDownloads(a).Directory() }

func (a *App) saveDownloadFrom(name, mimeType string, write func(io.Writer) error) (string, error) {
	return DesktopDownloads(a).Save(name, mimeType, write)
}

// saveDownload writes data under name into downloadsDir without replacing
// an existing file, and returns the path it wrote. mimeType is the type
// the bytes were classified as; it supplies the extension a name without
// one needs to open in the right program.
func (a *App) saveDownload(name, mimeType string, data []byte) (string, error) {
	return a.saveDownloadFrom(name, mimeType, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// MintDesktopDownloadTicket lets the host stream a file it already fetched
// from another computer to this desktop's Downloads folder.
//
//ao:scope host
//ao:route home
//ao:remote
func (a *App) MintDesktopDownloadTicket(ctx context.Context, filename, mimeType string, size int64) (string, error) {
	server := a.transportServer.Load()
	if server == nil {
		return "", errors.New("download: transport is not serving")
	}
	return server.MintDesktopDownloadTicket(filename, mimeType, size)
}
