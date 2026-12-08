package workspacefiles

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/workspacepath"
)

// workspaceDirMode is the mode for parent directories WriteRegularInRoot
// creates: ordinary checkout directories, not private state.
const workspaceDirMode = 0o755

// WriteRegularInRoot atomically replaces the workspace file rel beneath
// rootDir with data. Every path operation runs through one os.Root, so no
// symlink, intermediate or leaf, can create a directory or write a file
// outside rootDir. The bytes are staged in a temporary file beside the
// target, synced, renamed into place, and the directory is synced, so a
// crash leaves the old file or the new one, never a truncated one.
//
// A new file gets perm; an existing regular file keeps its mode. A leaf
// that exists and is not a regular file (a symlink, a directory, a FIFO) is
// refused with ErrNotRegularFile.
func WriteRegularInRoot(rootDir, rel string, data []byte, perm fs.FileMode) error {
	normalized, err := workspacepath.NormalizeRelative(rel)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return err
	}
	writeErr := writeRegularInPinnedRoot(root, normalized, data, perm)
	if err := root.Close(); err != nil && writeErr == nil {
		return fmt.Errorf("close workspace root: %w", err)
	}
	return writeErr
}

func writeRegularInPinnedRoot(root *os.Root, rel string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(rel)
	if dir != "." {
		if err := root.MkdirAll(dir, workspaceDirMode); err != nil {
			return fmt.Errorf("create parent directories: %w", err)
		}
	}

	mode := perm.Perm()
	info, err := root.Lstat(rel)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s: %w", rel, ErrNotRegularFile)
		}
		mode = info.Mode().Perm()
	case errors.Is(err, fs.ErrNotExist):
	default:
		return err
	}

	tmpRel, err := stageInRoot(root, rel, data, mode)
	if err != nil {
		return err
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		return errors.Join(fmt.Errorf("replace %s: %w", rel, err), removeStaged(root, tmpRel))
	}
	return atomicfile.SyncRootDir(root, dir)
}

// stageInRoot writes data to a new temporary file beside rel, with mode
// applied past the umask, synced and closed, and returns its name. The
// temporary file is removed on any failure.
func stageInRoot(root *os.Root, rel string, data []byte, mode fs.FileMode) (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("temporary name: %w", err)
	}
	// A fixed-length name, so a target name near the filesystem's limit
	// still has a temporary name that fits.
	tmpRel := filepath.Join(filepath.Dir(rel), ".ao-tmp-"+hex.EncodeToString(suffix[:]))
	file, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return "", fmt.Errorf("create temporary file: %w", err)
	}
	fail := func(op string, cause error) (string, error) {
		return "", errors.Join(fmt.Errorf("%s temporary file: %w", op, cause), file.Close(), removeStaged(root, tmpRel))
	}
	if err := file.Chmod(mode); err != nil {
		return fail("chmod", err)
	}
	if _, err := file.Write(data); err != nil {
		return fail("write", err)
	}
	if err := file.Sync(); err != nil {
		return fail("sync", err)
	}
	if err := file.Close(); err != nil {
		return "", errors.Join(fmt.Errorf("close temporary file: %w", err), removeStaged(root, tmpRel))
	}
	return tmpRel, nil
}

func removeStaged(root *os.Root, tmpRel string) error {
	if err := root.Remove(tmpRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove temporary file: %w", err)
	}
	return nil
}
