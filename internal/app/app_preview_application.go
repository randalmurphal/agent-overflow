package app

import (
	"agent-overflow/internal/devscan"
	"agent-overflow/internal/previewapp"
	"agent-overflow/internal/settings"
)

// previewApplication returns the dev-server discovery and preview service,
// built on first use. ConfigureIsolation builds it before Start installs the
// settings service, transport server and life context, so every dependency
// is read when it is used rather than captured here.
func (a *App) previewApplication() *previewapp.Service {
	a.previewOnce.Do(func() {
		a.preview = previewapp.New(a.previewDeps())
	})
	return a.preview
}

// previewDeps are the App capabilities the preview service reads.
func (a *App) previewDeps() previewapp.Deps {
	return previewapp.Deps{
		Context:  a.lifeCtx,
		Settings: func() *settings.Service { return a.settings },
		Server:   a.transportServer.Load,
		Sources:  a.previewSources,
		Owners:   a.devServerOwners,
		Wanted:   a.devServerScanWanted,
		Publish: func(list devscan.DevServerList) {
			a.emit(devServerListChannel.With(list))
		},
	}
}
