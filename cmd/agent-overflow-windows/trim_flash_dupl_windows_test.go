//go:build windows

package main

// Composed-pixel capture through DXGI desktop duplication. DWM hands over
// each composed desktop frame (AcquireNextFrame); the frame's
// AccumulatedFrames says how many presents were merged into it since the
// previous acquire, so a capture that falls behind is measured, not hidden.
// Only the window's client rectangle is copied to a staging texture and
// read back, every second pixel of every second row.

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	d3d11dll                = windows.NewLazySystemDLL("d3d11.dll")
	dxgidll                 = windows.NewLazySystemDLL("dxgi.dll")
	procD3D11CreateDevice   = d3d11dll.NewProc("D3D11CreateDevice")
	procCreateDXGIFactory1  = dxgidll.NewProc("CreateDXGIFactory1")
	iidIDXGIFactory1        = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	iidIDXGIOutput1         = windows.GUID{Data1: 0x00cddea8, Data2: 0x939b, Data3: 0x4b83, Data4: [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidID3D11Texture2D      = windows.GUID{Data1: 0x6f15aaf2, Data2: 0xd208, Data3: 0x4e89, Data4: [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
	errDuplWaitTimeout      = syscall.Errno(0x887A0027)
	errDuplAccessLost       = syscall.Errno(0x887A0026)
	dxgiFormatB8G8R8A8Unorm = uint32(87)
)

// COM vtable slots used below.
const (
	vtRelease                  = 2
	vtQueryInterface           = 0
	vtFactory1EnumAdapters1    = 12
	vtAdapterEnumOutputs       = 7
	vtOutput1DuplicateOutput   = 22
	vtDuplAcquireNextFrame     = 8
	vtDuplReleaseFrame         = 14
	vtDeviceCreateTexture2D    = 5
	vtContextMap               = 14
	vtContextUnmap             = 15
	vtContextCopySubresourceRg = 46
	vtContextFlush             = 111
)

func comCall(obj uintptr, slot int, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(unsafe.Pointer(obj))
	fn := *(*uintptr)(unsafe.Pointer(vtbl + uintptr(slot)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{obj}, args...)...)
	return r
}

func hrErr(op string, hr uintptr) error {
	if int32(hr) >= 0 {
		return nil
	}
	return fmt.Errorf("%s: %w", op, syscall.Errno(hr))
}

func comRelease(obj uintptr) {
	if obj != 0 {
		comCall(obj, vtRelease)
	}
}

type duplFrameInfo struct {
	LastPresentTime           int64
	LastMouseUpdateTime       int64
	AccumulatedFrames         uint32
	RectsCoalesced            int32
	ProtectedContentMaskedOut int32
	PointerX, PointerY        int32
	PointerVisible            int32
	TotalMetadataBufferSize   uint32
	PointerShapeBufferSize    uint32
}

type d3dBox struct{ Left, Top, Front, Right, Bottom, Back uint32 }

type d3dMapped struct {
	Data       uintptr
	RowPitch   uint32
	DepthPitch uint32
}

type texture2DDesc struct {
	Width, Height, MipLevels, ArraySize uint32
	Format                              uint32
	SampleCount, SampleQuality          uint32
	Usage, BindFlags, CPUAccessFlags    uint32
	MiscFlags                           uint32
}

type duplStats struct {
	Acquired       int     `json:"acquired"`
	Kept           int     `json:"kept"`
	MergedPresents int     `json:"framesWithMergedPresents"`
	MaxAccumulated uint32  `json:"maxAccumulatedFrames"`
	MaxProcessMs   float64 `json:"maxProcessMs"`
	MeanProcessMs  float64 `json:"meanProcessMs"`
	MeanIntervalMs float64 `json:"meanPresentIntervalMs"`
	AccessLost     int     `json:"accessLost"`
	Error          string  `json:"error,omitempty"`
}

type duplCapture struct {
	stop   chan struct{}
	done   chan struct{}
	frames []flashFrame
	stats  duplStats
}

// startDuplCapture duplicates output 0 of adapter 0 (the runner's only
// display) and keeps the frames of the rectangle (x, y, w, h) in desktop
// coordinates. It returns after duplication started, or with its error.
func startDuplCapture(x, y, w, h int) (*duplCapture, error) {
	c := &duplCapture{stop: make(chan struct{}), done: make(chan struct{})}
	started := make(chan error, 1)
	go func() {
		defer close(c.done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := c.run(x, y, w, h, started); err != nil {
			c.stats.Error = err.Error()
		}
	}()
	if err := <-started; err != nil {
		<-c.done
		return nil, err
	}
	return c, nil
}

func (c *duplCapture) finish() ([]flashFrame, duplStats) {
	close(c.stop)
	<-c.done
	return c.frames, c.stats
}

func (c *duplCapture) run(x, y, w, h int, started chan<- error) (err error) {
	signalled := false
	defer func() {
		if !signalled {
			started <- err
		}
	}()
	var factory, adapter, output, output1, device, context, dupl uintptr
	var staging [2]uintptr
	defer func() {
		for _, o := range []uintptr{staging[0], staging[1], dupl, context, device, output1, output, adapter, factory} {
			comRelease(o)
		}
	}()
	if hr, _, _ := procCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&factory))); int32(hr) < 0 {
		return hrErr("CreateDXGIFactory1", hr)
	}
	if err := hrErr("EnumAdapters1", comCall(factory, vtFactory1EnumAdapters1, 0, uintptr(unsafe.Pointer(&adapter)))); err != nil {
		return err
	}
	if err := hrErr("EnumOutputs", comCall(adapter, vtAdapterEnumOutputs, 0, uintptr(unsafe.Pointer(&output)))); err != nil {
		return err
	}
	if err := hrErr("QueryInterface(IDXGIOutput1)", comCall(output, vtQueryInterface, uintptr(unsafe.Pointer(&iidIDXGIOutput1)), uintptr(unsafe.Pointer(&output1)))); err != nil {
		return err
	}
	// D3D_DRIVER_TYPE_UNKNOWN with the explicit adapter, SDK version 7.
	var level uint32
	if hr, _, _ := procD3D11CreateDevice.Call(adapter, 0, 0, 0, 0, 0, 7,
		uintptr(unsafe.Pointer(&device)), uintptr(unsafe.Pointer(&level)), uintptr(unsafe.Pointer(&context))); int32(hr) < 0 {
		return hrErr("D3D11CreateDevice", hr)
	}
	if err := hrErr("DuplicateOutput", comCall(output1, vtOutput1DuplicateOutput, device, uintptr(unsafe.Pointer(&dupl)))); err != nil {
		return err
	}
	desc := texture2DDesc{Width: uint32(w), Height: uint32(h), MipLevels: 1, ArraySize: 1, Format: dxgiFormatB8G8R8A8Unorm,
		SampleCount: 1, Usage: 3 /* STAGING */, CPUAccessFlags: 0x20000 /* READ */}
	for i := range staging {
		if err := hrErr("CreateTexture2D", comCall(device, vtDeviceCreateTexture2D, uintptr(unsafe.Pointer(&desc)), 0, uintptr(unsafe.Pointer(&staging[i])))); err != nil {
			return err
		}
	}
	signalled = true
	started <- nil

	// Two staging textures in turn: frame N's copy is issued and the
	// desktop frame released at once, and frame N-1's copy, finished by
	// then, is read back, so one loop stays within a refresh interval.
	box := d3dBox{Left: uint32(x), Top: uint32(y), Front: 0, Right: uint32(x + w), Bottom: uint32(y + h), Back: 1}
	dw, dh := w/2, h/2
	var prev []byte
	var firstPresent, lastPresent int64
	presents := 0
	pending := -1 // staging index holding a copied, unread frame
	var pendingTs int64
	var processTotal float64
	readBack := func(idx int, ts int64) error {
		var mapped d3dMapped
		if err := hrErr("Map", comCall(context, vtContextMap, staging[idx], 0, 1 /* READ */, 0, uintptr(unsafe.Pointer(&mapped)))); err != nil {
			return err
		}
		rgb := make([]byte, dw*dh*3)
		j := 0
		for yy := 0; yy < dh; yy++ {
			row := unsafe.Slice((*byte)(unsafe.Pointer(mapped.Data+uintptr(2*yy)*uintptr(mapped.RowPitch))), w*4)
			for xx := 0; xx < dw; xx++ {
				i := 2 * xx * 4
				rgb[j], rgb[j+1], rgb[j+2] = row[i+2], row[i+1], row[i]
				j += 3
			}
		}
		comCall(context, vtContextUnmap, staging[idx], 0)
		if prev == nil || !bytes.Equal(prev, rgb) {
			c.frames = append(c.frames, flashFrame{TsUs: ts, W: dw, H: dh, RGB: rgb})
			c.stats.Kept++
			prev = rgb
		}
		return nil
	}
	for {
		select {
		case <-c.stop:
			if presents > 1 {
				c.stats.MeanIntervalMs = float64(lastPresent-firstPresent) / float64(qpcFreq) * 1000 / float64(presents-1)
			}
			if c.stats.Acquired > 0 {
				c.stats.MeanProcessMs = processTotal / float64(c.stats.Acquired)
			}
			if pending >= 0 {
				return readBack(pending, pendingTs)
			}
			return nil
		default:
		}
		var info duplFrameInfo
		var resource uintptr
		hr := comCall(dupl, vtDuplAcquireNextFrame, 50, uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&resource)))
		if syscall.Errno(hr) == errDuplWaitTimeout {
			continue
		}
		if syscall.Errno(hr) == errDuplAccessLost {
			// Mode change or secure desktop: the duplication must be
			// recreated, which this experiment reports instead.
			c.stats.AccessLost++
			return errors.New("desktop duplication access lost")
		}
		if err := hrErr("AcquireNextFrame", hr); err != nil {
			return err
		}
		if info.LastPresentTime == 0 { // pointer-only update
			comRelease(resource)
			comCall(dupl, vtDuplReleaseFrame)
			continue
		}
		t0 := nowUs()
		c.stats.Acquired++
		if info.AccumulatedFrames > 1 {
			c.stats.MergedPresents++
		}
		if info.AccumulatedFrames > c.stats.MaxAccumulated {
			c.stats.MaxAccumulated = info.AccumulatedFrames
		}
		if firstPresent == 0 {
			firstPresent = info.LastPresentTime
		}
		lastPresent = info.LastPresentTime
		presents++
		var tex uintptr
		if err := hrErr("QueryInterface(ID3D11Texture2D)", comCall(resource, vtQueryInterface, uintptr(unsafe.Pointer(&iidID3D11Texture2D)), uintptr(unsafe.Pointer(&tex)))); err != nil {
			comRelease(resource)
			comCall(dupl, vtDuplReleaseFrame)
			return err
		}
		cur := 0
		if pending == 0 {
			cur = 1
		}
		comCall(context, vtContextCopySubresourceRg, staging[cur], 0, 0, 0, 0, tex, 0, uintptr(unsafe.Pointer(&box)))
		comCall(context, vtContextFlush)
		comRelease(tex)
		comRelease(resource)
		comCall(dupl, vtDuplReleaseFrame)
		if pending >= 0 {
			if err := readBack(pending, pendingTs); err != nil {
				return err
			}
		}
		pending = cur
		pendingTs = info.LastPresentTime/qpcFreq*1_000_000 + (info.LastPresentTime%qpcFreq)*1_000_000/qpcFreq
		ms := float64(nowUs()-t0) / 1000
		processTotal += ms
		if ms > c.stats.MaxProcessMs {
			c.stats.MaxProcessMs = ms
		}
	}
}
