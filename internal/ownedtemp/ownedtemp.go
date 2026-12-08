// Package ownedtemp makes temporary directories that outlive no process
// for long. A directory holds a lock file its process keeps locked until
// it releases the directory or exits, however it exits; Sweep removes the
// directories nobody owns any more. A process that is killed, panics at
// a test timeout or calls os.Exit before its cleanup leaves a directory
// the next Sweep of that prefix removes. A Shared directory's lock is also
// held by the processes it is passed to, so it outlives none of them, and
// on Linux a directory can also stay owned while a mount namespace has a
// process (KeepForMountNamespace). A directory that lost its lock file is
// removed once it has gone abandonedAge without a change.
//
// Standard library and filelock only, so test fixtures that must stay
// light can use it.
package ownedtemp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"agent-overflow/internal/filelock"
)

// lockName is the file in each directory its owner keeps locked.
const lockName = ".ownedtemp-lock"

// abandonedAge is how long a directory without a lock file goes unchanged
// before Sweep takes it as abandoned: its lock file went with a removal
// that failed partway, or a temp cleaner pruned it, as macOS does to files
// in $TMPDIR it has not seen accessed for three days. Make publishes the
// lock moments after it creates the directory, so a younger one may be
// between the two.
const abandonedAge = 24 * time.Hour

// removeEntry removes one entry of a directory being removed. A variable
// so a test can make a removal fail; nothing else assigns it.
var removeEntry = removeAll

// Make creates a directory in parent (os.TempDir() when empty) named
// prefix plus a random suffix, owned by this process. release removes it;
// until then, or until the process exits, Sweep leaves it alone.
func Make(parent, prefix string) (dir string, release func() error, err error) {
	dir, err = os.MkdirTemp(parent, prefix)
	if err != nil {
		return "", nil, err
	}
	lock, err := lockDir(dir)
	if err != nil {
		return "", nil, errors.Join(err, os.RemoveAll(dir))
	}
	return dir, func() error { return removeLocked(dir, lock) }, nil
}

// ErrInUse is wrapped by Shared.Release when another process still owns
// the directory: it holds the lock, or is in the mount namespace the
// directory records.
var ErrInUse = errors.New("another process still owns it")

// Shared is a directory Make would create that processes this one starts
// use too.
type Shared struct {
	Dir string
	// Lock is the open lock file. Pass it to every process that uses Dir
	// (exec.Cmd.ExtraFiles) and keep it open across their exec. A flock
	// belongs to the open file all those copies share, so Dir stays owned,
	// and no Sweep removes it, until the last of them has exited, this
	// process included.
	Lock *os.File
}

// MakeShared creates a directory like Make, for processes this one starts
// to use and hold the lock of.
func MakeShared(parent, prefix string) (*Shared, error) {
	dir, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		return nil, err
	}
	lock, err := lockDir(dir)
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	return &Shared{Dir: dir, Lock: lock}, nil
}

// Release closes this process's copy of the lock and removes Dir once no
// other process owns it. It never unlocks, which would release the lock
// for every process sharing it. When one still owns it, Dir stays for the
// Sweep after that process exits, and the error wraps ErrInUse.
func (s *Shared) Release() error {
	if err := s.Lock.Close(); err != nil {
		return fmt.Errorf("close the lock of %s: %w", s.Dir, err)
	}
	removed, err := removeIfOwnerGone(s.Dir)
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("leave %s for a later sweep: %w", s.Dir, ErrInUse)
	}
	return nil
}

// lockDir takes the lock that marks dir owned. The lock file appears under
// its final name only once locked, so a Sweep never takes it first.
func lockDir(dir string) (*os.File, error) {
	pending := filepath.Join(dir, lockName+".pending")
	file, err := filelock.Open(pending)
	if err != nil {
		return nil, fmt.Errorf("create the lock of %s: %w", dir, err)
	}
	locked, err := filelock.TryLock(file)
	if err == nil && !locked {
		err = errors.New("held by another process")
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("lock %s: %w", dir, err), file.Close())
	}
	if err := os.Rename(pending, filepath.Join(dir, lockName)); err != nil {
		return nil, errors.Join(fmt.Errorf("publish the lock of %s: %w", dir, err), filelock.Release(file))
	}
	return file, nil
}

// Sweep removes the directories in parent (os.TempDir() when empty) named
// prefix plus anything whose owner is gone: their lock file is there,
// nobody holds it, and no process is in the mount namespace a directory
// records (KeepForMountNamespace). A directory without the lock file stays
// until it has gone abandonedAge without a change: Make may not have locked
// it yet. A prefix is therefore one only this package's directories use.
// It returns what it could not inspect or remove.
func Sweep(parent, prefix string) error {
	if parent == "" {
		parent = os.TempDir()
	}
	matches, err := filepath.Glob(filepath.Join(parent, prefix+"*"))
	if err != nil {
		return err
	}
	var errs []error
	for _, dir := range matches {
		if _, err := removeIfOwnerGone(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Held removes the directories Sweep would and counts the rest that a
// process owns, so a directory can stand for a claim that lasts as long as
// its owners. One without the lock file is not counted. Callers that
// count and then claim serialize both under a lock of their own, or two
// can count the same total. An error means the count is uncertain.
func Held(parent, prefix string) (int, error) {
	matches, err := filepath.Glob(filepath.Join(parent, prefix+"*"))
	if err != nil {
		return 0, err
	}
	held := 0
	var errs []error
	for _, dir := range matches {
		removed, err := removeIfOwnerGone(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if removed {
			continue
		}
		owned, err := heldDir(dir)
		if err != nil {
			errs = append(errs, fmt.Errorf("inspect %s: %w", dir, err))
		} else if owned {
			held++
		}
	}
	return held, errors.Join(errs...)
}

// heldDir reports whether dir is a directory itself, not a symbolic link,
// with a lock file.
func heldDir(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.IsDir() {
		return false, err
	}
	_, err = os.Lstat(filepath.Join(dir, lockName))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// removeIfOwnerGone removes dir when nobody owns it and reports whether it
// did: its lock file is there and nobody holds it, or it has none and is
// abandoned.
func removeIfOwnerGone(dir string) (bool, error) {
	lock, gone, err := takeIfOwnerGone(dir)
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", dir, err)
	}
	if !gone {
		return false, nil
	}
	if lock != nil {
		if err := removeLocked(dir, lock); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := removeAll(dir); err != nil {
		return false, fmt.Errorf("remove %s: %w", dir, err)
	}
	return true, nil
}

// takeIfOwnerGone reports whether dir's owner is gone. When dir has a lock
// file, the lock is returned held, for removeLocked. Only a directory
// itself is looked into: a symbolic link or a file is nobody's to remove.
func takeIfOwnerGone(dir string) (lock *os.File, gone bool, err error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || !info.IsDir() {
		return nil, false, err
	}
	file, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		gone, err := abandoned(dir, info)
		return nil, gone, err
	}
	if err != nil {
		return nil, false, err
	}
	locked, err := filelock.TryLock(file)
	if err != nil || !locked {
		return nil, false, errors.Join(err, file.Close())
	}
	inUse, err := mountNamespaceInUse(dir)
	if err != nil || inUse {
		return nil, false, errors.Join(err, filelock.Release(file))
	}
	return file, true, nil
}

// abandoned reports whether dir, a directory without a lock file, has gone
// abandonedAge without a change and no process holds it through the mount
// namespace it records.
func abandoned(dir string, info fs.FileInfo) (bool, error) {
	if time.Since(info.ModTime()) < abandonedAge {
		return false, nil
	}
	inUse, err := mountNamespaceInUse(dir)
	return err == nil && !inUse, err
}

// removeLocked removes dir, whose lock this process holds. Everything but
// the lock file goes while the lock is held, so a removal that fails
// leaves the directory with its lock file for the next Sweep rather than
// one Sweep has to wait abandonedAge for. The lock file goes last:
// Windows cannot remove an open file.
func removeLocked(dir string, lock *os.File) error {
	removeErr := removeAllBut(dir, lockName)
	releaseErr := filelock.Release(lock)
	if removeErr == nil {
		removeErr = removeAll(dir)
	}
	if removeErr != nil {
		removeErr = fmt.Errorf("remove %s: %w", dir, removeErr)
	}
	return errors.Join(removeErr, releaseErr)
}

// removeAllBut removes every entry of dir except keep.
func removeAllBut(dir, keep string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if entry.Name() != keep {
			errs = append(errs, removeEntry(filepath.Join(dir, entry.Name())))
		}
	}
	return errors.Join(errs...)
}

// removeAll is os.RemoveAll for a tree that read-only directories may
// protect, as they protect the go command's module cache: when a removal
// is refused, it makes every directory in the tree writable and tries once
// more. Windows clears a read-only file's attribute itself.
func removeAll(path string) error {
	err := os.RemoveAll(path)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	if err := makeDirsWritable(path); err != nil {
		return fmt.Errorf("make %s writable: %w", path, err)
	}
	return os.RemoveAll(path)
}

// makeDirsWritable gives the owner full access to every directory in the
// tree at root, without following symbolic links. Each directory is
// chmodded before it is read, so one that could not be read can be.
func makeDirsWritable(root string) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if entry == nil || !entry.IsDir() {
			return err
		}
		if chmodErr := os.Chmod(path, 0o700); chmodErr != nil {
			return chmodErr
		}
		return err
	})
}
