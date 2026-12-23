//go:build !windows

package filepreview

import (
	"net/http/httptest"
	"path/filepath"
	"syscall"
	"testing"
)

func TestFIFOAssetIsRefusedWithoutWaitingForAWriter(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.html"), 0o600); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	files{dir}.ServeHTTP(rr, httptest.NewRequest("GET", "/pipe.html", nil))
	if rr.Code != 404 {
		t.Fatalf("status %d", rr.Code)
	}
}
