//go:build !darwin || !cgo || ios || server || nogui

package uiwindow

import (
	"context"
	"errors"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// Snapshot is implemented only for the native macOS desktop shell.
func Snapshot(context.Context, *application.WebviewWindow) (WindowSnapshot, error) {
	return WindowSnapshot{}, errors.New("native window snapshots are supported only on macOS desktop builds")
}
