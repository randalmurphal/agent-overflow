package workspacefiles

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Sentinels a caller matches with errors.Is to name a refusal to a person;
// the os errors (fs.ErrNotExist, fs.ErrPermission) pass through unwrapped.
var (
	ErrNotRegularFile = errors.New("not a regular file")
	ErrTooLarge       = errors.New("file is too large")
)

// OpenRegular opens a workspace file that a coding agent may be mutating
// concurrently. Every check runs on the open descriptor: O_NONBLOCK keeps the
// open itself from hanging on a FIFO, and the fstat classifies what was
// actually opened, where a stat before the open could pass a path that is
// swapped before the read. The caller closes the file.
func OpenRegular(path string) (*os.File, fs.FileInfo, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, nil, closeAfter(file, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, closeAfter(file, ErrNotRegularFile)
	}
	return file, info, nil
}

// ReadOpened reads a file OpenRegular returned, capped at maxBytes. The cap
// is checked against the fstat size first and then enforced on the read, so
// a file that grows after the fstat still cannot allocate past it. maxBytes
// <= 0 means unbounded.
func ReadOpened(file *os.File, info fs.FileInfo, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return io.ReadAll(file)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%w: exceeds %d bytes", ErrTooLarge, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: exceeds %d bytes", ErrTooLarge, maxBytes)
	}
	return data, nil
}

// ReadRegular is OpenRegular and ReadOpened in one call.
func ReadRegular(path string, maxBytes int64) ([]byte, error) {
	file, info, err := OpenRegular(path)
	if err != nil {
		return nil, err
	}
	data, err := ReadOpened(file, info, maxBytes)
	if err != nil {
		return nil, closeAfter(file, err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close %s: %w", path, err)
	}
	return data, nil
}

// OpenRegularInRoot opens rel within rootDir using os.OpenRoot so neither an
// intermediate directory symlink nor a leaf symlink can escape rootDir.
// Legitimate absolute symlinks whose canonical target resolves inside the
// canonical rootDir are still admitted via a root-confined open on the
// resolved root-relative path. Every file-type check runs on the
// O_NONBLOCK-opened descriptor.
func OpenRegularInRoot(rootDir, rel string) (*os.File, fs.FileInfo, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	nativeRel := filepath.FromSlash(rel)
	file, err := root.OpenFile(nativeRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		resolvedFile, rerr := openContainedAbsoluteSymlink(rootDir, nativeRel)
		if rerr != nil {
			return nil, nil, err
		}
		file = resolvedFile
	}
	info, err := file.Stat()
	if err != nil {
		return nil, nil, closeAfter(file, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, closeAfter(file, ErrNotRegularFile)
	}
	return file, info, nil
}

// openContainedAbsoluteSymlink handles the case where rel traverses an
// absolute symlink whose target resolves inside rootDir (which Go's os.Root
// refuses by default). It verifies lexical containment first, resolves the
// canonical target, verifies containment inside the canonical rootDir, and
// performs the final open through os.OpenRoot(canonRoot).
func openContainedAbsoluteSymlink(rootDir, nativeRel string) (*os.File, error) {
	if nativeRel == "" || filepath.IsAbs(nativeRel) {
		return nil, os.ErrInvalid
	}
	canonRoot, err := filepath.EvalSymlinks(rootDir)
	if err != nil {
		return nil, err
	}
	joined := filepath.Join(canonRoot, nativeRel)
	lexRel, err := filepath.Rel(canonRoot, joined)
	if err != nil || lexRel == ".." || strings.HasPrefix(lexRel, ".."+string(os.PathSeparator)) || filepath.IsAbs(lexRel) {
		return nil, os.ErrPermission
	}
	canonTarget, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return nil, err
	}
	resolvedRel, err := filepath.Rel(canonRoot, canonTarget)
	if err != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(os.PathSeparator)) || filepath.IsAbs(resolvedRel) {
		return nil, os.ErrPermission
	}
	canonRootHandle, err := os.OpenRoot(canonRoot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = canonRootHandle.Close() }()
	return canonRootHandle.OpenFile(resolvedRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// ReadRegularInRoot is OpenRegularInRoot and ReadOpened in one call.
func ReadRegularInRoot(rootDir, rel string, maxBytes int64) ([]byte, error) {
	file, info, err := OpenRegularInRoot(rootDir, rel)
	if err != nil {
		return nil, err
	}
	data, err := ReadOpened(file, info, maxBytes)
	if err != nil {
		return nil, closeAfter(file, err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close %s: %w", rel, err)
	}
	return data, nil
}

// closeAfter releases a descriptor on a path that already failed, reporting
// a close failure beside the original error rather than dropping it.
func closeAfter(file *os.File, cause error) error {
	if err := file.Close(); err != nil {
		return errors.Join(cause, fmt.Errorf("close: %w", err))
	}
	return cause
}
