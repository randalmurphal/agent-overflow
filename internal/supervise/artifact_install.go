package supervise

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"agent-overflow/internal/atomicfile"
)

// PreparedInstall holds a verified artifact copy staged beside the installed
// supervisor executable (or macOS .app bundle), ready to be published
// atomically once the service stops. Close removes an unpublished staged file
// or bundle and becomes a no-op after Publish succeeds.
type PreparedInstall struct {
	installPath string
	stagedPath  string
	bundle      bool
	files       DesktopFiles
	published   bool
}

// InstallPath is the executable or macOS .app bundle Publish will replace.
func (p *PreparedInstall) InstallPath() string { return p.installPath }

// PrepareInstall copies a verified artifact into the directory holding
// executable (or its enclosing .app bundle on macOS). Running this before the
// service is stopped proves the destination is writable and completes any
// cross-filesystem copy while the service stays up.
//
// On macOS, a release ZIP carries a signed .app bundle and requires executable
// (after resolving symlinks) to live inside a .app bundle. A bare executable
// cannot be replaced in place with a bundle.
func (a *Artifact) PrepareInstall(ctx context.Context, executable, goos string, files *DesktopFiles) (*PreparedInstall, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a == nil || a.dir == "" || a.Binary == "" {
		return nil, errors.New("supervise: artifact was already staged or closed")
	}
	if !filepath.IsAbs(executable) {
		return nil, fmt.Errorf("supervise: the executable path %q is not absolute", executable)
	}
	if a.bundle {
		return a.prepareBundleInstall(ctx, executable, goos, files)
	}
	return a.prepareBinaryInstall(ctx, executable)
}

// CheckInstallTarget verifies that executable can be replaced by a release
// artifact on goos before any network download begins: it validates the target
// shape (including that a macOS bundle release replaces a .app bundle) and
// proves the destination directory is writable.
func CheckInstallTarget(executable, goos string, bundle bool) error {
	if !filepath.IsAbs(executable) {
		return fmt.Errorf("supervise: the executable path %q is not absolute", executable)
	}
	var target string
	if bundle {
		var err error
		target, err = resolveBundleInstallPath(executable, goos)
		if err != nil {
			return err
		}
	} else {
		if err := checkBinaryInstallPath(executable); err != nil {
			return err
		}
		target = executable
	}
	parent := filepath.Dir(target)
	probe, err := os.CreateTemp(parent, ".agent-overflow-write-check.*")
	if err != nil {
		return fmt.Errorf("supervise: cannot replace %s (ensure %s is writable): %w", target, parent, err)
	}
	name := probe.Name()
	closeErr := probe.Close()
	removeErr := os.Remove(name)
	if closeErr != nil {
		return fmt.Errorf("supervise: write check in %s: %w", parent, closeErr)
	}
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return fmt.Errorf("supervise: remove write check %s: %w", name, removeErr)
	}
	return nil
}

func checkBinaryInstallPath(executable string) error {
	if info, err := os.Lstat(executable); err == nil {
		if info.IsDir() {
			return fmt.Errorf("supervise: %s is a directory, not an executable", executable)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("supervise: stat %s: %w", executable, err)
	}
	return nil
}

func resolveBundleInstallPath(executable, goos string) (string, error) {
	if goos != "darwin" {
		return "", fmt.Errorf("supervise: app bundle artifacts require macOS, got %q", goos)
	}
	target := executable
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		target = resolved
	}
	installPath, err := DesktopInstallPath(target, goos)
	if err != nil {
		return "", err
	}
	if !isBundle(installPath) {
		return "", fmt.Errorf(
			"supervise: macOS releases ship as a signed .app bundle and cannot replace standalone executable %s; "+
				"install %s and run `agent-overflow service install` from it, or pass --binary",
			executable, appBundleName)
	}
	if info, err := os.Lstat(installPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("supervise: refusing to replace symlink %s with an app bundle", installPath)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("supervise: %s is not an app bundle directory", installPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("supervise: stat %s: %w", installPath, err)
	}
	return installPath, nil
}

func (a *Artifact) prepareBinaryInstall(ctx context.Context, executable string) (*PreparedInstall, error) {
	if err := checkBinaryInstallPath(executable); err != nil {
		return nil, err
	}

	parent := filepath.Dir(executable)
	tmp, err := os.CreateTemp(parent, "."+filepath.Base(executable)+".tmp.*")
	if err != nil {
		return nil, fmt.Errorf("supervise: cannot replace supervisor executable %s (ensure %s is writable): %w",
			executable, parent, err)
	}
	stagedPath := tmp.Name()
	cleanup := func(cause error) error {
		_ = tmp.Close()
		if rmErr := os.Remove(stagedPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return errors.Join(cause, fmt.Errorf("supervise: remove staged executable %s: %w", stagedPath, rmErr))
		}
		return cause
	}

	in, err := os.Open(a.Binary)
	if err != nil {
		return nil, cleanup(fmt.Errorf("supervise: open verified binary: %w", err))
	}
	_, copyErr := io.Copy(tmp, &artifactReader{ctx: ctx, Reader: in})
	closeInErr := in.Close()
	if copyErr != nil {
		return nil, cleanup(fmt.Errorf("supervise: copy supervisor executable: %w", errors.Join(copyErr, closeInErr)))
	}
	if closeInErr != nil {
		return nil, cleanup(fmt.Errorf("supervise: close verified binary: %w", closeInErr))
	}
	if err := tmp.Chmod(0o755); err != nil {
		return nil, cleanup(fmt.Errorf("supervise: chmod %s: %w", stagedPath, err))
	}
	if err := tmp.Sync(); err != nil {
		return nil, cleanup(fmt.Errorf("supervise: sync %s: %w", stagedPath, err))
	}
	if err := tmp.Close(); err != nil {
		if rmErr := os.Remove(stagedPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return nil, errors.Join(fmt.Errorf("supervise: close %s: %w", stagedPath, err),
				fmt.Errorf("supervise: remove staged executable %s: %w", stagedPath, rmErr))
		}
		return nil, fmt.Errorf("supervise: close %s: %w", stagedPath, err)
	}

	return &PreparedInstall{
		installPath: executable,
		stagedPath:  stagedPath,
		bundle:      false,
	}, nil
}

func (a *Artifact) prepareBundleInstall(ctx context.Context, executable, goos string, files *DesktopFiles) (*PreparedInstall, error) {
	installPath, err := resolveBundleInstallPath(executable, goos)
	if err != nil {
		return nil, err
	}

	parent := filepath.Dir(installPath)
	base := filepath.Base(installPath)
	stagedPath, err := os.MkdirTemp(parent, "."+base+".previous.*.app")
	if err != nil {
		return nil, fmt.Errorf("supervise: cannot stage replacement bundle beside %s (ensure %s is writable): %w",
			installPath, parent, err)
	}
	cleanup := func(cause error) error {
		if rmErr := os.RemoveAll(stagedPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return errors.Join(cause, fmt.Errorf("supervise: remove staged bundle %s: %w", stagedPath, rmErr))
		}
		return cause
	}

	if err := copyBundleContents(ctx, filepath.Join(a.dir, appBundleName), stagedPath); err != nil {
		return nil, cleanup(fmt.Errorf("supervise: stage bundle beside %s: %w", installPath, err))
	}
	if err := os.Chmod(stagedPath, 0o755); err != nil {
		return nil, cleanup(fmt.Errorf("supervise: chmod %s: %w", stagedPath, err))
	}
	if err := syncArtifactDirs(stagedPath); err != nil {
		return nil, cleanup(fmt.Errorf("supervise: sync staged bundle %s: %w", stagedPath, err))
	}

	df := NativeDesktopFiles()
	if files != nil {
		df = *files
	}
	return &PreparedInstall{
		installPath: installPath,
		stagedPath:  stagedPath,
		bundle:      true,
		files:       df,
	}, nil
}

// Publish atomically installs the staged supervisor binary or macOS .app
// bundle. On macOS it swaps bundles without mutating a running bundle in place,
// keeps any retired bundle still held open by a running process, and removes
// unused retired bundles (reporting non-fatal cleanup issues through warn).
func (p *PreparedInstall) Publish(ctx context.Context, warn func(string)) error {
	if p == nil || p.stagedPath == "" {
		return errors.New("supervise: prepared install is empty or closed")
	}
	if p.published {
		return errors.New("supervise: prepared install was already published")
	}
	parent := filepath.Dir(p.installPath)
	if !p.bundle {
		if err := os.Rename(p.stagedPath, p.installPath); err != nil {
			return fmt.Errorf("supervise: replace supervisor executable %s: %w", p.installPath, err)
		}
		p.published = true
		p.stagedPath = ""
		return atomicfile.SyncDir(parent)
	}

	if _, err := os.Lstat(p.installPath); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(p.stagedPath, p.installPath); err != nil {
			return fmt.Errorf("supervise: install bundle %s: %w", p.installPath, err)
		}
	} else if err != nil {
		return fmt.Errorf("supervise: stat %s: %w", p.installPath, err)
	} else {
		id, err := NewUpdateID()
		if err != nil {
			return fmt.Errorf("supervise: prepare bundle swap for %s: %w", p.installPath, err)
		}
		base := filepath.Base(p.installPath)
		previousPath := filepath.Join(parent, "."+base+".previous."+id+".app")
		if err := p.files.Replace(p.stagedPath, p.installPath, previousPath); err != nil {
			return fmt.Errorf("supervise: replace bundle %s: %w", p.installPath, err)
		}
	}
	p.published = true
	p.stagedPath = ""
	if err := atomicfile.SyncDir(parent); err != nil {
		return err
	}
	p.retireUnusedBundles(ctx, parent, warn)
	return nil
}

func (p *PreparedInstall) retireUnusedBundles(ctx context.Context, parent string, warn func(string)) {
	prefix := "." + filepath.Base(p.installPath) + ".previous."
	entries, err := os.ReadDir(parent)
	if err != nil {
		if warn != nil {
			warn(fmt.Sprintf("could not list retired bundles in %s: %v", parent, err))
		}
		return
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		retired := filepath.Join(parent, entry.Name())
		info, err := os.Lstat(retired)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		inUse, err := p.files.InUse(ctx, retired)
		if err != nil {
			if warn != nil {
				warn(fmt.Sprintf("keeping retired bundle %s: could not check if in use: %v", retired, err))
			}
			continue
		}
		if inUse {
			continue
		}
		if err := os.RemoveAll(retired); err != nil && !errors.Is(err, os.ErrNotExist) && warn != nil {
			warn(fmt.Sprintf("could not remove retired bundle %s: %v", retired, err))
		}
	}
}

// Close deletes an unpublished staged file or bundle. Safe to call after
// Publish or multiple times.
func (p *PreparedInstall) Close() error {
	if p == nil || p.published || p.stagedPath == "" {
		return nil
	}
	path := p.stagedPath
	p.stagedPath = ""
	if err := os.RemoveAll(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("supervise: remove unpublished update %s: %w", path, err)
	}
	return nil
}

// copyBundleContents copies all entries inside src into an existing directory
// dst, preserving file modes, symlinks, and context cancellation.
func copyBundleContents(ctx context.Context, src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			return os.Mkdir(target, info.Mode().Perm()|0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			return copyRegularContext(ctx, path, target, info.Mode().Perm())
		}
		return fmt.Errorf("%s is neither a file, a directory nor a link", path)
	})
}

func copyRegularContext(ctx context.Context, src, dst string, perm fs.FileMode) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := in.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", src, cerr))
		}
	}()
	return writeArtifactFileWith(dst, perm, func(out *os.File) error {
		_, err := io.Copy(out, &artifactReader{ctx: ctx, Reader: in})
		return err
	})
}
