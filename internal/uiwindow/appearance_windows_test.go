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
		if ok, _, destroyErr := destroyWindow.Call(hwnd); ok == 0 {
			t.Errorf("DestroyWindow failed: %v", destroyErr)
		}
	}()

	for _, hex := range []string{"#00212b", "#fdf6e3", "#00212b"} {
		if err := applyCaption(hwnd, captionFor(BackgroundColour(hex))); err != nil {
			t.Fatalf("applyCaption(%s) failed: %v", hex, err)
		}
	}

	windowCaptions[hwnd] = captionFor(BackgroundColour("#fdf6e3"))
	for _, tc := range []struct {
		name   string
		msg    uint32
		wParam uintptr
	}{
		{"WM_THEMECHANGED", 0x031a, 0},
		{"WM_SETTINGCHANGE/SPI_SETHIGHCONTRAST", 0x001a, 0x0043},
	} {
		if windowsBuild >= 18985 {
			dark := uint32(1)
			if err := windows.DwmSetWindowAttribute(windows.HWND(hwnd), 20, unsafe.Pointer(&dark), uint32(unsafe.Sizeof(dark))); err != nil {
				t.Fatalf("%s: seed dark attribute 20: %v", tc.name, err)
			}
		}
		if _, handled := AppearanceMessage(hwnd, tc.msg, tc.wParam, 0); handled {
			t.Fatalf("%s must not consume Wails message handling", tc.name)
		}
		if windowsBuild >= 18985 {
			var got uint32 = 1
			if err := windows.DwmGetWindowAttribute(windows.HWND(hwnd), 20, unsafe.Pointer(&got), uint32(unsafe.Sizeof(got))); err != nil {
				t.Fatalf("%s: read attribute 20: %v", tc.name, err)
			}
			if got != 0 {
				t.Fatalf("%s: attribute 20 = %d, want 0 after light refresh", tc.name, got)
			}
		}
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
