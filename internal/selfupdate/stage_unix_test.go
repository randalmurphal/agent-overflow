//go:build !windows

package selfupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStageCopyCleanupFailureJoinsTheError(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("directory write permissions do not bind root")
	}
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	src := filepath.Join(srcDir, "payload.fifo")
	if err := syscall.Mkfifo(src, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	wrong := sha256.Sum256([]byte("different bytes"))

	// A FIFO source makes the freeze deterministic: StageCopy's io.Copy blocks
	// until the writer closes, so once the temp file exists it is provably
	// parked mid-copy. The destination dir loses its write bit there, the
	// writer then closes, and the digest mismatch's deferred unlink fails with
	// EACCES. The write bit comes back in Cleanup so t.TempDir can remove the
	// tree.
	done := make(chan error, 1)
	go func() {
		_, err := StageCopy(src, dstDir, "agent-overflow-wsl-amd64.exe", wrong[:])
		done <- err
	}()

	w, err := os.OpenFile(src, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open fifo writer: %v", err)
	}
	if _, err := w.Write([]byte("staged bytes")); err != nil {
		t.Fatalf("write fifo: %v", err)
	}
	for {
		if entries := dirEntries(t, dstDir); len(entries) > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err := os.Chmod(dstDir, 0o555); err != nil {
		t.Fatalf("freeze staging dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dstDir, 0o755) })
	if err := w.Close(); err != nil {
		t.Fatalf("close fifo writer: %v", err)
	}

	err = <-done
	if err == nil {
		t.Fatal("StageCopy with a wrong digest = nil error")
	}
	if !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("primary digest failure missing from error: %v", err)
	}
	if !strings.Contains(err.Error(), "remove temp") {
		t.Fatalf("cleanup failure was dropped from the error: %v", err)
	}
	if entries := dirEntries(t, dstDir); len(entries) != 1 {
		t.Fatalf("expected exactly the stuck temp file in %s, got %v", dstDir, entries)
	}
}

func TestStageCopyContextMidCopyCancellationRemovesTempAndFinal(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	src := filepath.Join(srcDir, "payload.fifo")
	if err := syscall.Mkfifo(src, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	chunk := bytes.Repeat([]byte("A"), 32*1024)
	fullPayload := append(append([]byte(nil), chunk...), []byte("tail")...)
	sum := sha256.Sum256(fullPayload)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := StageCopyContext(ctx, src, dstDir, "agent-overflow-wsl-amd64.exe", sum[:])
		done <- err
	}()

	w, err := os.OpenFile(src, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open fifo writer: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	// Write the first 32 KiB chunk so the temp file is created and populated.
	if _, err := w.Write(chunk); err != nil {
		t.Fatalf("write first chunk: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries := dirEntries(t, dstDir)
		if len(entries) == 1 {
			if info, err := os.Stat(filepath.Join(dstDir, entries[0])); err == nil && info.Size() >= int64(len(chunk)) {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for first chunk to land in temp file")
		}
		time.Sleep(time.Millisecond)
	}

	// Cancel mid-copy and write a single wake-up byte while keeping the FIFO
	// open (no EOF). copyWithContext must observe ctx.Err() inside the copy
	// loop itself and exit immediately rather than blocking for EOF.
	cancel()
	_, _ = w.Write([]byte("x"))

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("StageCopyContext after mid-copy cancel = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StageCopyContext did not exit after cancellation while FIFO stayed open")
	}

	// Neither temp file nor final artifact may survive in dstDir.
	if entries := dirEntries(t, dstDir); len(entries) != 0 {
		t.Fatalf("staging dir after mid-copy cancel = %v, want empty", entries)
	}
}
