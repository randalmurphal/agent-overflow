//go:build windows

package uiwindow

import (
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestHighContrastRepeatedCalls(t *testing.T) {
	first, err := highContrast()
	if err != nil {
		t.Fatalf("highContrast() call 1 failed: %v", err)
	}
	for i := 2; i <= 5; i++ {
		got, err := highContrast()
		if err != nil {
			t.Fatalf("highContrast() call %d failed: %v", i, err)
		}
		if got != first {
			t.Fatalf("highContrast() call %d = %v, want %v", i, got, first)
		}
	}
}

func TestApplyCaptionAndAppearanceMessageOnHiddenHWND(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	user32 := windows.NewLazySystemDLL("user32.dll")
	createWindowEx := user32.NewProc("CreateWindowExW")
	destroyWindow := user32.NewProc("DestroyWindow")

	className, err := windows.UTF16PtrFromString("STATIC")
	if err != nil {
		t.Fatal(err)
	}
	windowTitle, err := windows.UTF16PtrFromString("ao-caption-test")
	if err != nil {
		t.Fatal(err)
	}

	const wsOverlappedWindow = 0x00CF0000
	hwnd, _, callErr := createWindowEx.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(windowTitle)),
		wsOverlappedWindow,
		0, 0, 320, 200,
		0, 0, 0, 0,
	)
	if hwnd == 0 {
		t.Fatalf("CreateWindowExW failed: %v", callErr)
	}
	defer func() {
		delete(windowCaptions, hwnd)
		destroyWindow.Call(hwnd)
	}()

	for _, hex := range []string{"#00212b", "#fdf6e3", "#00212b"} {
		if err := applyCaption(hwnd, captionFor(BackgroundColour(hex))); err != nil {
			t.Fatalf("applyCaption(%s) failed: %v", hex, err)
		}
	}

	windowCaptions[hwnd] = captionFor(BackgroundColour("#fdf6e3"))
	if _, handled := AppearanceMessage(hwnd, 0x031a, 0, 0); handled {
		t.Fatal("WM_THEMECHANGED must not consume Wails message handling")
	}
	if _, handled := AppearanceMessage(hwnd, 0x001a, 0x0043, 0); handled {
		t.Fatal("WM_SETTINGCHANGE/SPI_SETHIGHCONTRAST must not consume Wails message handling")
	}
	if _, ok := windowCaptions[hwnd]; !ok {
		t.Fatal("window caption entry dropped before WM_NCDESTROY")
	}
	if _, handled := AppearanceMessage(hwnd, 0x0082, 0, 0); handled {
		t.Fatal("WM_NCDESTROY must not consume Wails message handling")
	}
	if _, ok := windowCaptions[hwnd]; ok {
		t.Fatal("window caption entry leaked after WM_NCDESTROY")
	}
}
