package workspacefiles

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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

const maxSymlinkHops = 40

// OpenRegularInRoot opens rel within rootDir using a single os.OpenRoot handle
// so neither an intermediate directory symlink nor a leaf symlink can escape
// rootDir. Legitimate absolute symlinks whose target stays within rootDir are
// resolved through the same pinned *os.Root handle (via Root.Lstat and
// Root.Readlink) without reopening rootDir by pathname. Every file-type check
// runs on the O_NONBLOCK-opened descriptor.
func OpenRegularInRoot(rootDir, rel string) (*os.File, fs.FileInfo, error) {
	rootPrefixes := rootPrefixesForDir(rootDir)
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	return openRegularInPinnedRoot(root, rootPrefixes, rel)
}

func openRegularInPinnedRoot(root *os.Root, rootPrefixes []string, rel string) (*os.File, fs.FileInfo, error) {
	nativeRel := filepath.FromSlash(rel)
	file, err := root.OpenFile(nativeRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		resolvedFile, rerr := openContainedAbsoluteSymlink(root, rootPrefixes, nativeRel)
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

// rootPrefixesForDir returns the cleaned absolute and canonical spellings of
// rootDir captured alongside os.OpenRoot so in-workspace absolute symlinks can
// be rebased against the pinned root without touching host pathnames later.
func rootPrefixesForDir(rootDir string) []string {
	var prefixes []string
	if abs, err := filepath.Abs(rootDir); err == nil {
		abs = filepath.Clean(abs)
		prefixes = append(prefixes, abs)
		if canon, err := filepath.EvalSymlinks(abs); err == nil {
			canon = filepath.Clean(canon)
			if canon != abs {
				prefixes = append(prefixes, canon)
			}
		}
	}
	return prefixes
}

// openContainedAbsoluteSymlink resolves rel component-by-component inside the
// already-open *os.Root in POSIX order: every intermediate symlink is resolved
// BEFORE any following `..` is popped, non-existent or non-directory
// intermediate components fail immediately (never collapsed away by
// filepath.Clean), and every Lstat, Readlink, and the final OpenFile run on
// the single pinned *os.Root handle.
func openContainedAbsoluteSymlink(root *os.Root, rootPrefixes []string, nativeRel string) (*os.File, error) {
	if nativeRel == "" || filepath.IsAbs(nativeRel) {
		return nil, os.ErrInvalid
	}
	if strings.HasSuffix(nativeRel, string(os.PathSeparator)) {
		return nil, ErrNotRegularFile
	}
	pending := splitRawPath(nativeRel)
	var resolved []string
	hops := 0

	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(resolved) == 0 {
				return nil, os.ErrPermission
			}
			// Every component in `resolved` has already been verified as a real
			// non-symlink directory inside `root`, so popping one element is
			// exact POSIX `..` traversal.
			resolved = resolved[:len(resolved)-1]
			continue
		}

		candidate := filepath.Join(append(slices.Clone(resolved), comp)...)
		info, err := root.Lstat(candidate)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return nil, errors.New("too many levels of symbolic links")
			}
			target, err := root.Readlink(candidate)
			if err != nil {
				return nil, err
			}
			if target == "" {
				return nil, os.ErrInvalid
			}
			targetTrailingSep := strings.HasSuffix(target, string(os.PathSeparator))
			var targetParts []string
			if filepath.IsAbs(target) {
				rebased, ok := stripRawRootPrefix(rootPrefixes, target)
				if !ok {
					return nil, os.ErrPermission
				}
				resolved = nil
				targetParts = splitRawPath(rebased)
			} else {
				targetParts = splitRawPath(target)
			}
			// A symlink target ending with `/` requires its resolved target to
			// be a directory (POSIX ENOTDIR on a regular file). Pushing `.`
			// keeps len(pending) > 0 when evaluating the target leaf so a
			// regular file is rejected as non-directory even across chained
			// symlinks.
			if targetTrailingSep {
				targetParts = append(targetParts, ".")
			}
			pending = append(targetParts, pending...)
			continue
		}

		if len(pending) > 0 && !info.IsDir() {
			return nil, errors.New("not a directory")
		}
		resolved = append(resolved, comp)
	}

	finalRel := "."
	if len(resolved) > 0 {
		finalRel = filepath.Join(resolved...)
	}
	return root.OpenFile(finalRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func splitRawPath(p string) []string {
	if p == "" {
		return nil
	}
	raw := strings.Split(p, string(os.PathSeparator))
	out := make([]string, 0, len(raw))
	for _, part := range raw {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// stripRawRootPrefix strips a matching rootDir prefix from absTarget WITHOUT
// calling filepath.Clean on the remainder, preserving raw intermediate
// components (`alias/../notes`, `missing/../notes`, `../outside`) so the
// component walker resolves symlinks and `..` in POSIX order.
func stripRawRootPrefix(prefixes []string, absTarget string) (string, bool) {
	sep := string(os.PathSeparator)
	for _, prefix := range prefixes {
		if absTarget == prefix {
			return "", true
		}
		if strings.HasPrefix(absTarget, prefix+sep) {
			return absTarget[len(prefix)+len(sep):], true
		}
	}
	return "", false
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
