//go:build !windows

package uiwindow

import "github.com/wailsapp/wails/v3/pkg/application"

func configureAppearance(*application.WebviewWindowOptions)        {}
func trackAppearance(*application.WebviewWindow, application.RGBA) {}

// AppearanceMessage is used only by Wails' Windows message loop.
func AppearanceMessage(uintptr, uint32, uintptr, uintptr) (uintptr, bool) { return 0, false }

// SetBackgroundColour paints the webview ground.
func SetBackgroundColour(window application.Window, colour application.RGBA) error {
	window.SetBackgroundColour(colour)
	return nil
}
