//go:build darwin && cgo && !ios && !server && !nogui

package uiwindow

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework WebKit

#include <stdint.h>

void aoTakeWindowSnapshot(void *windowPtr, uintptr_t handle);
*/
import "C"

import (
	"context"
	"errors"
	"runtime/cgo"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
)

type snapshotResult struct {
	snap WindowSnapshot
	err  error
}

//export aoWindowSnapshotDone
func aoWindowSnapshotDone(
	rawHandle C.uintptr_t,
	pngBytes unsafe.Pointer,
	pngLen C.int,
	width C.int,
	height C.int,
	errMsg *C.char,
) {
	handle := cgo.Handle(rawHandle)
	ch := handle.Value().(chan snapshotResult)
	handle.Delete()

	var res snapshotResult
	if errMsg != nil {
		res.err = errors.New(C.GoString(errMsg))
	} else if pngBytes == nil || pngLen <= 0 {
		res.err = errors.New("window snapshot returned empty PNG")
	} else {
		res.snap = WindowSnapshot{
			PNG:    C.GoBytes(pngBytes, pngLen),
			Width:  int(width),
			Height: int(height),
		}
	}
	ch <- res
}

// Snapshot captures the macOS shell WKWebView as a PNG image via
// -[WKWebView takeSnapshotWithConfiguration:].
func Snapshot(ctx context.Context, window *application.WebviewWindow) (WindowSnapshot, error) {
	if window == nil {
		return WindowSnapshot{}, errors.New("native window has not been created")
	}
	if err := ctx.Err(); err != nil {
		return WindowSnapshot{}, err
	}
	ch := make(chan snapshotResult, 1)
	handle := cgo.NewHandle(ch)
	application.InvokeAsync(func() {
		native := window.NativeWindow()
		if native == nil {
			handle.Delete()
			ch <- snapshotResult{err: errors.New("native window does not exist")}
			return
		}
		C.aoTakeWindowSnapshot(native, C.uintptr_t(handle))
	})

	select {
	case res := <-ch:
		return res.snap, res.err
	case <-ctx.Done():
		return WindowSnapshot{}, ctx.Err()
	}
}
