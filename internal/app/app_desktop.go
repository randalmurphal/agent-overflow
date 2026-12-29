//go:build !nogui

// app_desktop.go owns the Wails-specific wiring around the App service.
// Everything in this file is compiled out when the binary is built with
// `-tags nogui` (the WSL backend payload, see cmd/agent-overflow-windows
// and build/windows/Taskfile.yml). Keeping the Wails import isolated
// here is what lets the WSL payload link without libwebkit2gtk-4.1 /
// libgtk-3 / their transitive .so closure.
package app

import (
	"context"
	"errors"

	"agent-overflow/internal/uiwindow"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// ServiceStartup is the Wails v3 entry point for the App service. The
// signature is dictated by Wails' interface assertion — Wails registers
// services by reflecting on this exact (ctx, application.ServiceOptions)
// shape, so even though the body never reads `options`, the parameter
// has to stay typed against the Wails package.
//
// All the real work happens in (*App).Start, which is platform-neutral
// and called directly by runHeadless in the WSL backend. ServiceStartup
// adds the desktop-only dependency wiring (the window background) and
// then runs Start on its own goroutine, so the window opens and shows the boot's progress while the App starts. The
// result reaches the SetStartDone hook; ServiceShutdown cancels a Start
// still running and waits for it.
func (a *App) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	_ = options // Wails-imposed; unused in the body.
	wailsApp := application.Get()
	// Every desktop window renders the same theme.
	a.setWindowBackground = func(red, green, blue uint8) error {
		colour := application.NewRGBA(red, green, blue, 255)
		var err error
		for _, window := range wailsApp.Window.GetAll() {
			err = errors.Join(err, uiwindow.SetBackgroundColour(window, colour))
		}
		return err
	}
	a.startAsync(ctx)
	return nil
}
