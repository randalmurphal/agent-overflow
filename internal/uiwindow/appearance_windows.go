//go:build windows

package uiwindow

import (
	"errors"
	"fmt"
	"log"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"golang.org/x/sys/windows"
)

var (
	windowsBuild         = windows.RtlGetVersion().BuildNumber
	systemParametersInfo = windows.NewLazySystemDLL("user32.dll").NewProc("SystemParametersInfoW")
	// Owned by the UI thread, from creation through WM_NCDESTROY.
	windowCaptions = make(map[uintptr]caption)
)

func configureAppearance(opts *application.WebviewWindowOptions) {
	seedCaption(opts, windowsBuild)
}

// Wails skips its creation theme in high contrast. Keep the desired colors
// so switching contrast themes can reset or restore them without a page RPC.
func trackAppearance(window *application.WebviewWindow, colour application.RGBA) {
	initialize := func() {
		application.InvokeSync(func() {
			hwnd := uintptr(window.NativeWindow())
			if _, exists := windowCaptions[hwnd]; hwnd != 0 && !exists {
				windowCaptions[hwnd] = captionFor(colour)
				refreshCaption(hwnd)
			}
		})
	}
	if window.NativeWindow() == nil {
		// Independent clients construct before app.Run. ApplicationStarted
		// can race the deferred HWND creation, so wait for this window.
		window.OnWindowEvent(events.Windows.WindowShow, func(*application.WindowEvent) { initialize() })
		return
	}
	initialize()
}

// AppearanceMessage observes Windows accessibility changes without replacing
// Wails' handling of any window message.
func AppearanceMessage(hwnd uintptr, msg uint32, wParam, _ uintptr) (uintptr, bool) {
	const (
		wmThemeChanged     = 0x031a
		wmSettingChange    = 0x001a
		spiSetHighContrast = 0x0043
		wmNCDestroy        = 0x0082
	)
	switch {
	case msg == wmThemeChanged || (msg == wmSettingChange && wParam == spiSetHighContrast):
		refreshCaption(hwnd)
	case msg == wmNCDestroy:
		delete(windowCaptions, hwnd)
	}
	return 0, false
}

func refreshCaption(hwnd uintptr) {
	if c, ok := windowCaptions[hwnd]; ok {
		if err := applyCaption(hwnd, c); err != nil {
			log.Printf("window: refresh caption: %v", err)
		}
	}
}

// SetBackgroundColour updates the webview and its native frame in one UI turn.
func SetBackgroundColour(window application.Window, colour application.RGBA) error {
	return application.InvokeSyncWithError(func() error {
		hwnd := uintptr(window.NativeWindow())
		if hwnd == 0 {
			return errors.New("window: native handle unavailable")
		}
		window.SetBackgroundColour(colour)
		c := captionFor(colour)
		windowCaptions[hwnd] = c
		return applyCaption(hwnd, c)
	})
}

func applyCaption(hwnd uintptr, c caption) error {
	contrast, err := highContrast()
	return errors.Join(err, c.apply(windowsBuild, contrast, func(attr, value uint32) error {
		return windows.DwmSetWindowAttribute(windows.HWND(hwnd), attr, unsafe.Pointer(&value), uint32(unsafe.Sizeof(value)))
	}))
}

func highContrast() (bool, error) {
	const spiGetHighContrast = 0x0042
	const hcfHighContrastOn = 1
	var info struct {
		size, flags uint32
		scheme      windows.Handle
	}
	info.size = uint32(unsafe.Sizeof(info))
	ok, _, err := systemParametersInfo.Call(spiGetHighContrast, uintptr(info.size), uintptr(unsafe.Pointer(&info)), 0)
	if ok == 0 {
		// Prefer OS colors when accessibility settings cannot be read.
		return true, fmt.Errorf("SPI_GETHIGHCONTRAST: %w", err)
	}
	if info.scheme != 0 {
		if _, err := windows.LocalFree(info.scheme); err != nil {
			return true, fmt.Errorf("free high contrast scheme: %w", err)
		}
	}
	return info.flags&hcfHighContrastOn != 0, nil
}
