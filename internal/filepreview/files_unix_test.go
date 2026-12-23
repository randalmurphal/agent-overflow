//go:build !windows

package filepreview

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestFIFOAssetIsRefusedWithoutWaitingForAWriter(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.html"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Errorf("close root: %v", err)
		}
	}()
	rr := httptest.NewRecorder()
	files{root: root, dir: "."}.ServeHTTP(rr, httptest.NewRequest("GET", "/pipe.html", nil))
	if rr.Code != 404 {
		t.Fatalf("status %d", rr.Code)
	}
}
