//go:build !(darwin && cgo && !ios && !server && !nogui)

package uiwindow

import (
	"errors"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// PresentInBackground is macOS-only. Other platforms show isolated windows
// on screen.
func PresentInBackground(*application.WebviewWindow) error {
	return errors.New("background window presentation is macOS-only")
}
