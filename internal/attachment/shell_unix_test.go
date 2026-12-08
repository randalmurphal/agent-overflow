//go:build !windows

package attachment

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Output that keeps arriving after the file is opened, which a stat taken
// first would call small, is never read past the inline limit.
func TestShellPromptOutputNeverReadsPastTheInlineLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "growing")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	const written = 1 << 20
	done := make(chan error, 1)
	go func() {
		writer, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			done <- err
			return
		}
		// The reader stops early; the write then fails with a broken pipe.
		_, _ = writer.Write(bytes.Repeat([]byte("x"), written))
		done <- writer.Close()
	}()
	out, err := ShellPromptOutput(path)
	if err == nil && len(out) > ShellInlineLimitBytes+1024 {
		t.Fatalf("read %d bytes of a growing output, past the %d-byte inline limit", len(out), ShellInlineLimitBytes)
	}
	if err := <-done; err != nil {
		t.Fatalf("writer: %v", err)
	}
}
