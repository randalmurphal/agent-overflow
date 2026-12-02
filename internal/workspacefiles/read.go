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

// openContainedAbsoluteSymlink resolves rel inside the already-open *os.Root
// when an intermediate or leaf component is an absolute symlink pointing back
// inside root. Every Lstat, Readlink, and the final OpenFile run on the pinned
// root handle; no host pathname is opened or stat'd.
func openContainedAbsoluteSymlink(root *os.Root, rootPrefixes []string, nativeRel string) (*os.File, error) {
	cur, ok := cleanContainedRel(nativeRel)
	if !ok {
		return nil, os.ErrInvalid
	}
	for hops := 0; hops < maxSymlinkHops; hops++ {
		if file, err := root.OpenFile(cur, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			return file, nil
		}
		next, followed, err := resolveFirstSymlinkInRoot(root, rootPrefixes, cur)
		if err != nil {
			return nil, err
		}
		if !followed {
			return nil, os.ErrPermission
		}
		cur = next
	}
	return nil, errors.New("too many levels of symbolic links")
}

func resolveFirstSymlinkInRoot(root *os.Root, rootPrefixes []string, cur string) (string, bool, error) {
	if cur == "." {
		return "", false, nil
	}
	sep := string(os.PathSeparator)
	parts := strings.Split(cur, sep)
	for i := range parts {
		prefix := filepath.Join(parts[:i+1]...)
		info, err := root.Lstat(prefix)
		if err != nil {
			return "", false, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := root.Readlink(prefix)
		if err != nil {
			return "", false, err
		}
		rest := parts[i+1:]
		var combined string
		if filepath.IsAbs(target) {
			rebased, ok := stripAnyRootPrefix(rootPrefixes, target)
			if !ok {
				return "", false, os.ErrPermission
			}
			combined = filepath.Join(append([]string{rebased}, rest...)...)
		} else {
			parent := ""
			if i > 0 {
				parent = filepath.Join(parts[:i]...)
			}
			combined = filepath.Join(append([]string{parent, target}, rest...)...)
		}
		next, ok := cleanContainedRel(combined)
		if !ok {
			return "", false, os.ErrPermission
		}
		return next, true, nil
	}
	return "", false, nil
}

func cleanContainedRel(rel string) (string, bool) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", false
	}
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || filepath.IsAbs(clean) {
		return "", false
	}
	return clean, true
}

func stripAnyRootPrefix(prefixes []string, absTarget string) (string, bool) {
	cleanTarget := filepath.Clean(absTarget)
	for _, prefix := range prefixes {
		rel, err := filepath.Rel(prefix, cleanTarget)
		if err != nil {
			continue
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
			continue
		}
		return rel, true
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
