//go:build !darwin

package uiwindow

import "github.com/wailsapp/wails/v3/pkg/application"

func configureStartupChrome(*application.WebviewWindowOptions) {}
func trackMacChrome(*application.WebviewWindow)                {}
