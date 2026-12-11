package agy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"agent-overflow/internal/atomicfile"
)

// A read-only agy process gets a gate folder of its own, made when it is
// dialed and gone once it exits: the process's working directory, holding
// .agents/hooks.json (ReadOnlyGateHooks). agy registers the hooks of every
// folder that becomes a session root, so the folder registers the gate when
// the process opens its first session, which AO opens for that alone before
// it hands the process to a thread.

// readOnlyGatesFolder holds the gate folders under the app's config
// directory.
const readOnlyGatesFolder = "agy-read-only-gates"

// ReadOnlyGatesRoot is the folder under configDir that holds the gate
// folders.
func ReadOnlyGatesRoot(configDir string) string {
	return filepath.Join(configDir, readOnlyGatesFolder)
}

// CreateReadOnlyGate makes a new gate folder under root whose hooks.json
// runs exe's gate, and returns it. The hooks file is read-only on disk. A
// failure leaves no folder behind.
func CreateReadOnlyGate(root, exe string) (string, error) {
	return createReadOnlyGate(root, exe, atomicfile.Write)
}

// createReadOnlyGate is CreateReadOnlyGate writing hooks.json with write.
func createReadOnlyGate(root, exe string, write func(path string, data []byte) error) (string, error) {
	hooks, err := ReadOnlyGateHooks(exe)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create the read-only guard folder: %w", err)
	}
	dir, err := os.MkdirTemp(root, "gate-")
	if err != nil {
		return "", fmt.Errorf("create the read-only guard folder: %w", err)
	}
	if err := fillReadOnlyGate(dir, hooks, write); err != nil {
		return "", errors.Join(err, RemoveReadOnlyGate(dir))
	}
	return dir, nil
}

// fillReadOnlyGate writes the gate's hooks into the new folder dir.
func fillReadOnlyGate(dir string, hooks []byte, write func(path string, data []byte) error) error {
	agents := filepath.Join(dir, ".agents")
	if err := os.Mkdir(agents, 0o700); err != nil {
		return fmt.Errorf("create the read-only guard folder: %w", err)
	}
	file := filepath.Join(agents, "hooks.json")
	if err := write(file, hooks); err != nil {
		return fmt.Errorf("write the read-only guard's hooks: %w", err)
	}
	if err := os.Chmod(file, 0o444); err != nil {
		return fmt.Errorf("protect the read-only guard's hooks: %w", err)
	}
	return nil
}

// RemoveReadOnlyGate deletes a gate folder; one that is not there is gone.
func RemoveReadOnlyGate(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("delete the read-only guard folder %s: %w", dir, err)
	}
	return nil
}

// SweepReadOnlyGates deletes every gate folder under root. It runs at boot,
// before this run dials any agy process, so each one belongs to a process
// of an earlier run, which the orphan reaper has ended.
func SweepReadOnlyGates(root string) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the read-only guard folders: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		errs = append(errs, RemoveReadOnlyGate(filepath.Join(root, entry.Name())))
	}
	return errors.Join(errs...)
}
