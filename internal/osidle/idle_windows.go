//go:build windows

package osidle

import (
	"syscall"
	"time"
	"unsafe"
)

var (
	user32               = syscall.NewLazyDLL("user32.dll")
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procGetLastInputInfo = user32.NewProc("GetLastInputInfo")
	procOpenInputDesktop = user32.NewProc("OpenInputDesktop")
	procCloseDesktop     = user32.NewProc("CloseDesktop")
	procGetTickCount     = kernel32.NewProc("GetTickCount")
)

type lastInputInfo struct {
	cbSize uint32
	dwTime uint32
}

const desktopReadObjects = 0x0001

func platformSupported() bool { return true }

func platformIdleDuration() (time.Duration, bool) {
	if err := procGetLastInputInfo.Find(); err != nil {
		return 0, false
	}
	if err := procGetTickCount.Find(); err != nil {
		return 0, false
	}
	lii := lastInputInfo{cbSize: uint32(unsafe.Sizeof(lastInputInfo{}))}
	r1, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&lii)))
	if r1 == 0 {
		return 0, false
	}
	tick, _, _ := procGetTickCount.Call()
	// Both GetTickCount and LASTINPUTINFO.dwTime are 32-bit ms counters;
	// unsigned subtraction handles the 49.7-day wraparound cleanly.
	elapsedMs := uint32(tick) - lii.dwTime
	return time.Duration(elapsedMs) * time.Millisecond, true
}

func platformScreenLocked() bool {
	if err := procOpenInputDesktop.Find(); err != nil {
		// Fail safe: unknown lock state => not active.
		return true
	}
	hdesk, _, _ := procOpenInputDesktop.Call(0, 0, desktopReadObjects)
	if hdesk == 0 {
		// When the workstation is locked or running in a non-interactive
		// session, OpenInputDesktop fails. Treat as locked/inactive (fail-safe:
		// never silently hold phone pushes).
		return true
	}
	_, _, _ = procCloseDesktop.Call(hdesk)
	return false
}
