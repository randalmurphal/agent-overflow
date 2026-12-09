package sshsetup

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A FIFO named by Include is refused before it is opened: a writer waiting
// for a reader is never released.
func TestConfigHostsNeverOpensAFIFO(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, home, map[string]string{".ssh/config": "Include waiting.fifo\nHost after\n"})
	fifo := filepath.Join(home, ".ssh", "waiting.fifo")
	mkfifo(t, fifo)
	tid := make(chan int, 1)
	released := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		tid <- syscall.Gettid()
		fd, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
		if err == nil {
			err = syscall.Close(fd)
		}
		released <- err
	}()
	t.Cleanup(func() {
		// Releases the writer when nothing did.
		reader, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			_ = reader.Close()
		}
		select {
		case <-released:
		case <-time.After(10 * time.Second):
			t.Error("the FIFO writer was not released")
		}
	})
	// Wait until the writer is parked in its open, waiting for a reader.
	wchan := fmt.Sprintf("/proc/self/task/%d/wchan", <-tid)
	for deadline := time.Now().Add(10 * time.Second); ; {
		state, err := os.ReadFile(wchan)
		if err == nil && strings.TrimSpace(string(state)) == "wait_for_partner" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the FIFO writer did not wait for a reader: %q, %v", state, err)
		}
		runtime.Gosched()
	}
	got, err := configHosts(t, home)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"after"}; !slices.Equal(got, want) {
		t.Fatalf("hosts = %#v, want %#v", got, want)
	}
	// A reader's open would have released the writer at once.
	select {
	case err := <-released:
		t.Fatalf("reading the configuration opened the FIFO (writer released: %v)", err)
	case <-time.After(time.Second):
	}
}
