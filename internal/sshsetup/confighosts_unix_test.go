//go:build unix

package sshsetup

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fifoConfig is a home whose configuration includes two FIFOs: one no
// writer holds, and one whose writer holds it open with data unread.
func fifoConfig(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	write(t, home, map[string]string{".ssh/config": "Include idle.fifo fed.fifo /dev/null\nHost after\n"})
	ssh := filepath.Join(home, ".ssh")
	mkfifo(t, filepath.Join(ssh, "idle.fifo"))
	fed := filepath.Join(ssh, "fed.fifo")
	mkfifo(t, fed)
	// Read-write so the open does not wait for a reader.
	writer, err := os.OpenFile(fed, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if _, err := writer.WriteString("Host from-fifo\n"); err != nil {
		t.Fatal(err)
	}
	return home
}

// A FIFO or device named by Include is never read.
func TestConfigHostsSkipsFIFOsAndDevices(t *testing.T) {
	t.Parallel()
	got, err := configHosts(t, fifoConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"after"}; !slices.Equal(got, want) {
		t.Fatalf("hosts = %#v, want %#v", got, want)
	}
}

// A FIFO put where a checked regular file was is still never read: the
// open does not wait for a writer, and the opened descriptor is checked.
func TestConfigHostsChecksTheOpenedFile(t *testing.T) {
	t.Parallel()
	home := fifoConfig(t)
	regular, err := os.Stat(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		t.Fatal(err)
	}
	swapped := func(path string) (fs.FileInfo, error) {
		if strings.HasSuffix(path, ".fifo") {
			return regular, nil
		}
		return os.Stat(path)
	}
	got, err := within(t, func() ([]string, error) { return readConfigHosts(t.Context(), home, swapped, filepath.Glob) })
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"after"}; !slices.Equal(got, want) {
		t.Fatalf("hosts = %#v, want %#v", got, want)
	}
}

func TestConfigHostsMainFIFOIsAnErrorNotAWait(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	mkfifo(t, filepath.Join(home, ".ssh", "config"))
	if hosts, err := configHosts(t, home); err == nil {
		t.Fatalf("a FIFO configuration answered %#v", hosts)
	}
}
