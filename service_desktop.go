//go:build !nogui

package main

import (
	appservice "agent-overflow/internal/app"
	"agent-overflow/internal/boot"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// desktopConfig registers the App with Wails through the root App wrapper.
// Binding generation finds this NewService call and names the service
// main.App.
func desktopConfig() boot.DesktopConfig {
	return boot.DesktopConfig{Service: func(app *appservice.App) application.Service {
		return application.NewService(&App{App: app})
	}}
}
