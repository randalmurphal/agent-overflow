package reviewdiffapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/appdirs"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/gitapp"
	"agent-overflow/internal/reviewimage"
	"agent-overflow/internal/transport"
)

// Deps are what the review diffs use from the application. Every func is
// read when it is called, never captured at construction: the data
// directory, the git core, the lifetime and the transport server are set
// during Start, after a bare caller may have built the Service.
type Deps struct {
	// Context is the application's lifetime; a files pin outlives the open
	// that started it and ends with it.
	Context func() context.Context
	// Git reads a Git LFS pointer's local object.
	Git func() *gitops.Core
	// DataDir is the app data directory, "" while it is not known. The
	// worktree snapshots live in its SnapshotDir.
	DataDir func() string
	// Workspace resolves a file read's workspace ref, its error prefixed
	// with action.
	Workspace func(action string, ws gitapp.WorkspaceRef) (string, error)
	// RequireScope refuses when the calling session does not hold scope;
	// detail names what asked for it.
	RequireScope func(ctx context.Context, scope transport.Scope, detail string) error
	// MintImageTicket mints the relative, single-use URL of an image
	// store entry.
	MintImageTicket func(contentID string) (string, error)
	// ShuttingDown reports that shutdown began; a call then fails with
	// ShutdownError.
	ShuttingDown func() bool
	// ShutdownError is the error a call refused at shutdown returns.
	ShutdownError error
}

// Hooks stand in for timing and observe reads in the tests of the
// Service's callers. SetHooks is called before the first open.
type Hooks struct {
	// PinTimeout overrides reviewDiffPinTimeout when positive.
	PinTimeout time.Duration
	// Pin runs at the start of each pin with the pin's context.
	Pin func(context.Context)
	// LFSRead runs before a Git LFS object's bytes are read.
	LFSRead func(context.Context)
	// Images replaces the image store when set before its first use.
	Images *reviewimage.Store
}

// Service owns the review diffs of one backend: the handles clients read
// past a first chunk, the files records git-backed opens pin, the worktree
// snapshot directory and the image store.
type Service struct {
	deps Deps

	diffs   handles
	records records

	// images holds the image bytes of review diff files, edit snapshots
	// and git blobs for the ticketed image route. Built on first use; an
	// atomic so the late close and idle trim never build it and
	// synchronize with an image handler still finishing.
	imageOnce sync.Once
	images    atomic.Pointer[reviewimage.Store]

	// pinTimeout overrides reviewDiffPinTimeout in tests.
	pinTimeout time.Duration
	// pinHook, set only by tests, runs at the start of each pin with the
	// pin's context.
	pinHook func(context.Context)
	// readHook, set only by tests, runs in a file read after its record is
	// found and before it waits for the pin.
	readHook func()
	// lfsReadHook, set only by tests, runs before a Git LFS object's bytes
	// are read.
	lfsReadHook func(context.Context)
}

// New returns a Service that holds nothing.
func New(deps Deps) *Service {
	s := &Service{deps: deps}
	s.records.closedErr = deps.ShutdownError
	return s
}

// SetHooks installs h, for the tests of the Service's callers.
func (s *Service) SetHooks(h Hooks) {
	s.pinTimeout = h.PinTimeout
	s.pinHook = h.Pin
	s.lfsReadHook = h.LFSRead
	if h.Images != nil {
		s.imageOnce.Do(func() { s.images.Store(h.Images) })
	}
}

// Holds counts what the Service holds: open diff handles and files
// records, and whether the image store was built.
type Holds struct {
	Diffs      int
	Records    int
	ImageStore bool
}

// Holds reports what the Service holds now.
func (s *Service) Holds() Holds {
	return Holds{Diffs: s.diffs.len(), Records: s.records.len(), ImageStore: s.images.Load() != nil}
}

// Images returns the image store, building it on first use. After
// shutdown began the store it returns is closed, so a late load holds
// nothing.
func (s *Service) Images() *reviewimage.Store {
	s.imageOnce.Do(func() {
		s.images.Store(reviewimage.New(reviewDiffImageBudget, reviewDiffImageTTL, reviewDiffImageMaxWait))
	})
	store := s.images.Load()
	if s.deps.ShuttingDown() {
		store.Close()
	}
	return store
}

// ReleaseIdleMemory trims the image store to its idle floor, when built.
func (s *Service) ReleaseIdleMemory() {
	if store := s.images.Load(); store != nil {
		store.ReleaseIdleMemory()
	}
}

// Reset forgets every held image and removes and stops every files
// record: the harness reset.
func (s *Service) Reset() {
	s.Images().Clear()
	stopRecords(s.records.removeAll()...)
	s.records.pins.Wait()
}

// ClosePins removes and stops every files record and refuses new ones:
// shutdown. A removed record's pin has started by the time its stop
// returns, and none is reserved afterwards, so the wait covers every pin.
func (s *Service) ClosePins() {
	stopRecords(s.records.close()...)
	s.records.pins.Wait()
}

// CloseImages closes the image store, when built: shutdown, once nothing
// serves an image.
func (s *Service) CloseImages() {
	if store := s.images.Load(); store != nil {
		store.Close()
	}
}

// SnapshotRoot returns the directory worktree diff snapshots are created
// in, creating it when needed. The commit dialog's snapshots use it too.
func (s *Service) SnapshotRoot() (string, error) {
	dir := s.deps.DataDir()
	if dir == "" {
		return "", errors.New("the app data directory is not set")
	}
	root := filepath.Join(dir, SnapshotDir)
	if err := appdirs.EnsurePrivateDir(root); err != nil {
		return "", fmt.Errorf("create review diff snapshot directory: %w", err)
	}
	return root, nil
}

// SweepSnapshots removes the snapshots an earlier process left when it
// exited without closing its diffs. Runs at boot, before any client can
// open one.
func (s *Service) SweepSnapshots() error {
	if err := os.RemoveAll(filepath.Join(s.deps.DataDir(), SnapshotDir)); err != nil {
		return fmt.Errorf("remove review diff snapshots from the last run: %w", err)
	}
	return nil
}

func (s *Service) pinWait() time.Duration {
	if s.pinTimeout > 0 {
		return s.pinTimeout
	}
	return reviewDiffPinTimeout
}
