//go:build !(darwin && cgo && !ios && !server && !nogui)

package uiwindow

import (
	"errors"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// PresentInBackground needs AppKit, which this build does not link: any
// platform but macOS, or a macOS build without cgo or with the server,
// nogui or ios tag. Isolated windows show on screen on the GUI platforms
// this covers.
func PresentInBackground(*application.WebviewWindow) error {
	return errors.New("background window presentation is macOS-only")
}
