//go:build windows

package main

// Win32 helpers for the trim flash experiment: the QPC clock, window
// geometry, and webview process memory. Composed-pixel capture is in
// trim_flash_dupl_windows_test.go.

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32  = windows.NewLazySystemDLL("user32.dll")
	dwmapi  = windows.NewLazySystemDLL("dwmapi.dll")
	psapi   = windows.NewLazySystemDLL("psapi.dll")
	kernel3 = windows.NewLazySystemDLL("kernel32.dll")

	procGetClientRect          = user32.NewProc("GetClientRect")
	procClientToScreen         = user32.NewProc("ClientToScreen")
	procGetForegroundWindow    = user32.NewProc("GetForegroundWindow")
	procGetSystemMetrics       = user32.NewProc("GetSystemMetrics")
	procEmptyWorkingSet        = psapi.NewProc("EmptyWorkingSet")
	procGlobalMemoryStatusEx   = kernel3.NewProc("GlobalMemoryStatusEx")
	procQueryPerformanceCount  = kernel3.NewProc("QueryPerformanceCounter")
	procQueryPerformanceFreq   = kernel3.NewProc("QueryPerformanceFrequency")
	procGetProcessMemoryInfo   = psapi.NewProc("GetProcessMemoryInfo")
	procDwmIsCompositionEnable = dwmapi.NewProc("DwmIsCompositionEnabled")
)

var qpcFreq = func() int64 {
	var f int64
	procQueryPerformanceFreq.Call(uintptr(unsafe.Pointer(&f)))
	return f
}()

// nowUs is QueryPerformanceCounter in microseconds, the clock Chromium's
// TimeTicks (and so trace timestamps) use on Windows.
func nowUs() int64 {
	var c int64
	procQueryPerformanceCount.Call(uintptr(unsafe.Pointer(&c)))
	return c/qpcFreq*1_000_000 + (c%qpcFreq)*1_000_000/qpcFreq
}

type rect struct{ Left, Top, Right, Bottom int32 }
type point struct{ X, Y int32 }

func clientScreenRect(hwnd uintptr) (x, y, w, h int, err error) {
	var r rect
	if ok, _, e := procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&r))); ok == 0 {
		return 0, 0, 0, 0, fmt.Errorf("GetClientRect: %v", e)
	}
	p := point{}
	if ok, _, e := procClientToScreen.Call(hwnd, uintptr(unsafe.Pointer(&p))); ok == 0 {
		return 0, 0, 0, 0, fmt.Errorf("ClientToScreen: %v", e)
	}
	return int(p.X), int(p.Y), int(r.Right - r.Left), int(r.Bottom - r.Top), nil
}

func screenSize() (int, int) {
	w, _, _ := procGetSystemMetrics.Call(0)
	h, _, _ := procGetSystemMetrics.Call(1)
	return int(w), int(h)
}

func compositionEnabled() bool {
	var on int32
	procDwmIsCompositionEnable.Call(uintptr(unsafe.Pointer(&on)))
	return on != 0
}

func foregroundWindow() uintptr {
	h, _, _ := procGetForegroundWindow.Call()
	return h
}

// emptyWebviewWorkingSets pages out every msedgewebview2.exe process, the
// worst case of a trimmed working set that has to page back in.
func emptyWebviewWorkingSets() (trimmed int, err error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		if windows.UTF16ToString(pe.ExeFile[:]) != "msedgewebview2.exe" {
			continue
		}
		h, oerr := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_SET_QUOTA, false, pe.ProcessID)
		if oerr != nil {
			continue
		}
		if ok, _, _ := procEmptyWorkingSet.Call(uintptr(h)); ok != 0 {
			trimmed++
		}
		windows.CloseHandle(h)
	}
	return trimmed, nil
}

// webviewWorkingSetMB sums the working sets of msedgewebview2.exe processes.
func webviewWorkingSetMB() float64 {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return -1
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	var total uint64
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		if windows.UTF16ToString(pe.ExeFile[:]) != "msedgewebview2.exe" {
			continue
		}
		h, oerr := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ, false, pe.ProcessID)
		if oerr != nil {
			continue
		}
		var pmc struct {
			Cb                         uint32
			PageFaultCount             uint32
			PeakWorkingSetSize         uintptr
			WorkingSetSize             uintptr
			QuotaPeakPagedPoolUsage    uintptr
			QuotaPagedPoolUsage        uintptr
			QuotaPeakNonPagedPoolUsage uintptr
			QuotaNonPagedPoolUsage     uintptr
			PagefileUsage              uintptr
			PeakPagefileUsage          uintptr
		}
		pmc.Cb = uint32(unsafe.Sizeof(pmc))
		if ok, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.Cb)); ok != 0 {
			total += uint64(pmc.WorkingSetSize)
		}
		windows.CloseHandle(h)
	}
	return float64(total) / (1 << 20)
}

type memoryStatus struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys, AvailPhys uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func globalMemory() memoryStatus {
	m := memoryStatus{Length: uint32(unsafe.Sizeof(memoryStatus{}))}
	procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m)))
	return m
}
