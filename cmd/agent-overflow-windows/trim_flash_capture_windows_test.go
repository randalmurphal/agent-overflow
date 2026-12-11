//go:build windows

package main

// Composed-pixel capture for the trim flash experiment. CDP screenshots are
// taken inside Chromium before the Windows compositor; this reads what DWM
// actually composed. Each iteration waits for the next DWM composition
// (DwmFlush), then copies the window's client rectangle from the screen DC,
// downscaled 2x with HALFTONE averaging, and keeps the frame only when it
// differs from the previous one.

import (
	"bytes"
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32  = windows.NewLazySystemDLL("user32.dll")
	gdi32   = windows.NewLazySystemDLL("gdi32.dll")
	dwmapi  = windows.NewLazySystemDLL("dwmapi.dll")
	psapi   = windows.NewLazySystemDLL("psapi.dll")
	kernel3 = windows.NewLazySystemDLL("kernel32.dll")

	procGetDC                  = user32.NewProc("GetDC")
	procReleaseDC              = user32.NewProc("ReleaseDC")
	procGetClientRect          = user32.NewProc("GetClientRect")
	procClientToScreen         = user32.NewProc("ClientToScreen")
	procGetForegroundWindow    = user32.NewProc("GetForegroundWindow")
	procGetSystemMetrics       = user32.NewProc("GetSystemMetrics")
	procCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection       = gdi32.NewProc("CreateDIBSection")
	procSelectObject           = gdi32.NewProc("SelectObject")
	procDeleteObject           = gdi32.NewProc("DeleteObject")
	procDeleteDC               = gdi32.NewProc("DeleteDC")
	procStretchBlt             = gdi32.NewProc("StretchBlt")
	procSetStretchBltMode      = gdi32.NewProc("SetStretchBltMode")
	procGdiFlush               = gdi32.NewProc("GdiFlush")
	procDwmFlush               = dwmapi.NewProc("DwmFlush")
	procEmptyWorkingSet        = psapi.NewProc("EmptyWorkingSet")
	procGlobalMemoryStatusEx   = kernel3.NewProc("GlobalMemoryStatusEx")
	procQueryPerformanceCount  = kernel3.NewProc("QueryPerformanceCounter")
	procQueryPerformanceFreq   = kernel3.NewProc("QueryPerformanceFrequency")
	procGetProcessMemoryInfo   = psapi.NewProc("GetProcessMemoryInfo")
	procDwmIsCompositionEnable = dwmapi.NewProc("DwmIsCompositionEnabled")
)

const (
	srcCopy  = 0x00CC0020
	halftone = 4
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

type osCaptureStats struct {
	Samples        int     `json:"samples"`
	Kept           int     `json:"kept"`
	MaxSampleMs    float64 `json:"maxSampleMs"`
	MeanIntervalMs float64 `json:"meanIntervalMs"`
	SlowSamples    int     `json:"samplesOver16ms"`
	Error          string  `json:"error,omitempty"`
}

type osCapture struct {
	stop   chan struct{}
	wg     sync.WaitGroup
	frames []flashFrame
	stats  osCaptureStats
}

// startOSCapture captures the screen rectangle (x, y, w, h) on its own
// locked OS thread until stop is called.
func startOSCapture(x, y, w, h int) *osCapture {
	c := &osCapture{stop: make(chan struct{})}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := c.run(x, y, w, h); err != nil {
			c.stats.Error = err.Error()
		}
	}()
	return c
}

func (c *osCapture) finish() ([]flashFrame, osCaptureStats) {
	close(c.stop)
	c.wg.Wait()
	return c.frames, c.stats
}

func (c *osCapture) run(x, y, w, h int) error {
	dw, dh := w/2, h/2
	screen, _, _ := procGetDC.Call(0)
	if screen == 0 {
		return fmt.Errorf("GetDC(NULL) failed")
	}
	defer procReleaseDC.Call(0, screen)
	mem, _, _ := procCreateCompatibleDC.Call(screen)
	if mem == 0 {
		return fmt.Errorf("CreateCompatibleDC failed")
	}
	defer procDeleteDC.Call(mem)
	// BITMAPINFOHEADER, top-down 32bpp.
	bmi := struct {
		Size                   uint32
		Width, Height          int32
		Planes, BitCount       uint16
		Compression, SizeImage uint32
		XPels, YPels           int32
		ClrUsed, ClrImportant  uint32
		Colors                 [4]byte
	}{Size: 40, Width: int32(dw), Height: -int32(dh), Planes: 1, BitCount: 32}
	var bits unsafe.Pointer
	bmp, _, _ := procCreateDIBSection.Call(mem, uintptr(unsafe.Pointer(&bmi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if bmp == 0 || bits == nil {
		return fmt.Errorf("CreateDIBSection failed")
	}
	defer procDeleteObject.Call(bmp)
	old, _, _ := procSelectObject.Call(mem, bmp)
	defer procSelectObject.Call(mem, old)
	procSetStretchBltMode.Call(mem, halftone)
	pix := unsafe.Slice((*byte)(bits), dw*dh*4)

	var prev []byte
	var last int64
	var intervals float64
	for {
		select {
		case <-c.stop:
			if c.stats.Samples > 1 {
				c.stats.MeanIntervalMs = intervals / float64(c.stats.Samples-1)
			}
			return nil
		default:
		}
		procDwmFlush.Call()
		t0 := nowUs()
		if ok, _, e := procStretchBlt.Call(mem, 0, 0, uintptr(dw), uintptr(dh), screen, uintptr(x), uintptr(y), uintptr(w), uintptr(h), srcCopy); ok == 0 {
			return fmt.Errorf("StretchBlt: %v", e)
		}
		procGdiFlush.Call()
		t1 := nowUs()
		c.stats.Samples++
		ms := float64(t1-t0) / 1000
		if ms > c.stats.MaxSampleMs {
			c.stats.MaxSampleMs = ms
		}
		if last != 0 {
			iv := float64(t0-last) / 1000
			intervals += iv
			if iv > 16.7 {
				c.stats.SlowSamples++
			}
		}
		last = t0
		if prev != nil && bytes.Equal(prev, pix) {
			continue
		}
		prev = append(prev[:0], pix...)
		f := flashFrame{TsUs: t0, W: dw, H: dh, RGB: make([]byte, dw*dh*3)}
		for i, j := 0, 0; i+3 < len(pix); i, j = i+4, j+3 {
			f.RGB[j], f.RGB[j+1], f.RGB[j+2] = pix[i+2], pix[i+1], pix[i] // BGRA -> RGB
		}
		c.frames = append(c.frames, f)
		c.stats.Kept++
	}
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
