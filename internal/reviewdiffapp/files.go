package reviewdiffapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"agent-overflow/internal/attachment"
	"agent-overflow/internal/errorsx"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/gitapp"
	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/reviewimage"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// The files of a git-backed review diff, read at the two sides the diff was
// opened at. Every Open*Diff keeps what it pinned on the server
// (records.go) and answers a FilesHandle; a file read names the handle and
// a path, so it reads exactly what the diff compared, however HEAD or the
// working tree moved since.

// ReviewDiffFile names one file of an opened diff.
type ReviewDiffFile struct {
	// Path is the file's path on the new side, or a deleted file's path.
	Path string `json:"path"`
	// OldPath is a renamed file's old path; empty when it is Path.
	OldPath string `json:"oldPath,omitempty"`
}

// ReviewDiffFileSide is one side of a review diff file.
type ReviewDiffFileSide struct {
	Exists bool  `json:"exists"`
	Size   int64 `json:"size"`
}

// ReviewDiffFileSizes answers one ReviewDiffFile. Error is set, and the
// sides zero, when this file could not be read; the other files of the
// same request are still answered.
type ReviewDiffFileSizes struct {
	Path    string             `json:"path"`
	OldPath string             `json:"oldPath,omitempty"`
	Old     ReviewDiffFileSide `json:"old"`
	New     ReviewDiffFileSide `json:"new"`
	Error   string             `json:"error,omitempty"`
	// Code is Error's refusal code (review_diff_file_refused), the one a
	// whole read of the file would fail with.
	Code string `json:"code,omitempty"`
}

// ReviewDiffImageSide is one side of a review diff image.
type ReviewDiffImageSide struct {
	Exists bool  `json:"exists"`
	Size   int64 `json:"size"`
	// URL is the relative, single-use, ticketed URL of the bytes
	// (internal/transport/localimageroutes.go); empty when the side does
	// not exist, is over the cap, is not an image or is unavailable.
	URL      string `json:"url,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	// OverCap is set when the side is larger than MaxBytes: none of it is
	// read.
	OverCap bool `json:"overCap,omitempty"`
	// NotImage is set when the bytes are not an image a browser displays.
	NotImage bool `json:"notImage,omitempty"`
	// Unavailable is a sentence saying why this side's image cannot be
	// shown at all; nothing else but Exists and Size is then set.
	Unavailable string `json:"unavailable,omitempty"`
}

// ReviewDiffImage answers GetReviewDiffImage and GetEditDiffImage.
type ReviewDiffImage struct {
	Old ReviewDiffImageSide `json:"old"`
	New ReviewDiffImageSide `json:"new"`
	// MaxBytes is the per-side cap the answer was made under.
	MaxBytes int64 `json:"maxBytes"`
}

// The unavailable sentences of git-backed sides.
const (
	unavailableLFS    = "Stored with Git LFS; the image is not in the repository."
	unavailableFilter = "This file passes through a git filter, so its image is not shown."
)

// ImageMaxBytes caps one side's bytes: the cap a markdown image read for
// display has.
const ImageMaxBytes = attachment.DisplayImageMaxBytes

// The review diff image store's bounds: every byte it owns (held, loading
// or being sent) fits in two images at the cap, both sides of one file; an
// entry is servable for ten minutes; a load waits at most thirty seconds
// for room.
const (
	reviewDiffImageBudget  = 2 * ImageMaxBytes
	reviewDiffImageTTL     = 10 * time.Minute
	reviewDiffImageMaxWait = 30 * time.Second
)

// reviewDiffPinTimeout bounds pinning an open's sides; past it the open
// answers SidesError.
const reviewDiffPinTimeout = 5 * time.Second

// maxReviewDiffFiles bounds one FileSizes call: each file names at most
// two paths.
const maxReviewDiffFiles = gitdiff.MaxEntryPaths / 2

// FileSizes answers the byte size and existence of each side of the named
// files of an opened git-backed review diff, at most 100 per call, from
// what the open pinned under handle. A handle that is gone fails the call;
// each file that cannot be answered gets its own Error. A working-tree side
// answers the size the open's snapshot recorded.
func (s *Service) FileSizes(ctx context.Context, ws gitapp.WorkspaceRef, handle string, files []ReviewDiffFile) ([]ReviewDiffFileSizes, error) {
	const action = "read review diff file sizes"
	if len(files) > maxReviewDiffFiles {
		return nil, fmt.Errorf("%s: %d files exceeds %d", action, len(files), maxReviewDiffFiles)
	}
	record, sides, err := s.record(ctx, action, ws, handle)
	if err != nil {
		return nil, err
	}
	answers := make([]ReviewDiffFileSizes, len(files))
	resolved, err := resolveFiles(ctx, record, sides, files)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	for i, file := range files {
		answers[i] = ReviewDiffFileSizes{Path: file.Path, OldPath: file.OldPath}
		if resolved[i].err != nil {
			code, message, ok := errorsx.PublicDetails(resolved[i].err)
			if !ok {
				message = resolved[i].err.Error()
			}
			answers[i].Error, answers[i].Code = message, code
			continue
		}
		answers[i].Old = ReviewDiffFileSide{Exists: resolved[i].old.Exists, Size: resolved[i].old.Size}
		answers[i].New = ReviewDiffFileSide{Exists: resolved[i].new.Exists, Size: resolved[i].new.Size}
	}
	return answers, nil
}

// Image reads both sides of one file of an opened git-backed review diff
// for display, from what the open pinned under handle, and mints a
// single-use URL for each side that is an image within the cap. A side's
// size is known before anything is read: over the cap nothing is. A
// working-tree file that is no longer the blob the open recorded is the
// review_diff_files_changed refusal.
func (s *Service) Image(ctx context.Context, ws gitapp.WorkspaceRef, handle string, file ReviewDiffFile) (ReviewDiffImage, error) {
	const action = "read review diff image"
	record, sides, err := s.record(ctx, action, ws, handle)
	if err != nil {
		return ReviewDiffImage{}, err
	}
	resolved, err := resolveFiles(ctx, record, sides, []ReviewDiffFile{file})
	if err != nil {
		return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, err)
	}
	if resolved[0].err != nil {
		return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, resolved[0].err)
	}
	old, current := resolved[0].old, resolved[0].new
	answer := ReviewDiffImage{MaxBytes: ImageMaxBytes}
	if old.Exists {
		answer.Old, err = s.blobSide(ctx, sides.Workspace(), old, func(buf []byte) error {
			return sides.ReadBlob(ctx, old.OID, buf)
		})
		if err != nil {
			return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, err)
		}
	}
	if current.Exists {
		if record.blobs != nil {
			// The snapshot recorded the bytes on disk, unfiltered. Git
			// LFS leaves on disk the image or its pointer, each of which
			// the side's classification answers; another filter's bytes
			// on disk are its own.
			filter, err := sides.Filter(ctx, file.Path)
			if err != nil {
				return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, err)
			}
			if filter != "" && filter != "lfs" {
				answer.New = ReviewDiffImageSide{Exists: true, Size: current.Size, Unavailable: unavailableFilter}
				return answer, nil
			}
		}
		answer.New, err = s.blobSide(ctx, sides.Workspace(), current, func(buf []byte) error {
			if record.blobs != nil {
				return sides.ReadWorktreeFile(file.Path, current.OID, buf)
			}
			return sides.ReadBlob(ctx, current.OID, buf)
		})
		if errors.Is(err, gitdiff.ErrChangedSinceRead) {
			err = filesChanged(err)
		}
		if err != nil {
			return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, err)
		}
	}
	return answer, nil
}

// EditImage answers the new side of an edits diff file from blob, the
// compressed snapshot row an edit recorded. The cache key is the SHA-256
// of blob, so a held entry is that row's content and a hit skips only the
// decompression. The capture limit is reserved before decompressing,
// straight into a buffer of the recorded size, and the reservation shrunk
// to it.
func (s *Service) EditImage(ctx context.Context, blob []byte) (ReviewDiffImageSide, error) {
	sum := sha256.Sum256(blob)
	size := int64(0)
	held, err := s.Images().LoadWithin(ctx, "edit\x00"+hex.EncodeToString(sum[:]), store.MaxEditFileSnapshotBytes,
		func(take func(int64) ([]byte, error)) (string, error) {
			var buf []byte
			n, err := store.DecompressEditFileSnapshot(blob, func(n int64) ([]byte, error) {
				var takeErr error
				buf, takeErr = take(n)
				return buf, takeErr
			})
			size = n
			if err != nil {
				return "", err
			}
			return gitops.DisplayImageMIME(buf)
		})
	if err == nil {
		size = held.Size
	}
	return s.mintSide(held, size, err)
}

// record looks up what the open behind handle pinned: the caller's
// connection must own it, it must have been opened in the workspace ws
// resolves to, and the caller must still hold the scope the open required.
// A pending record is waited for, within ctx; a record whose pin failed is
// the unreadable refusal.
func (s *Service) record(ctx context.Context, action string, ws gitapp.WorkspaceRef, handle string) (*filesRecord, *gitdiff.Sides, error) {
	if s.deps.ShuttingDown() {
		return nil, nil, s.deps.ShutdownError
	}
	workspace, err := s.deps.Workspace(action, ws)
	if err != nil {
		return nil, nil, err
	}
	record, err := s.records.get(handle, workspace, transport.ConnStateFromContext(ctx))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", action, err)
	}
	if err := s.deps.RequireScope(ctx, record.scope, "reading a review diff's files"); err != nil {
		return nil, nil, err
	}
	if hook := s.readHook; hook != nil {
		hook()
	}
	select {
	case <-record.done:
	case <-ctx.Done():
		return nil, nil, fmt.Errorf("%s: %w", action, ctx.Err())
	}
	if !s.records.holds(record) {
		return nil, nil, fmt.Errorf("%s: %w", action, errFilesGone)
	}
	if record.failure != "" {
		return nil, nil, fmt.Errorf("%s: %w", action, filesUnreadable(record.failure))
	}
	return record, gitdiff.OpenedSides(workspace, record.pin), nil
}

// resolvedFile is one file's two sides, or why it cannot be read.
type resolvedFile struct {
	old, new gitdiff.Entry
	err      error
}

// resolveFiles answers each file's old side (at OldPath, or Path) and new
// side (at Path) from the record: committed sides from their trees, a
// working-tree side from the blobs the open recorded. Each side that
// exists is a regular file the diff changes: the other side holds another
// blob or mode at that path, or nothing. A file that fails gets its own
// review_diff_file_refused error; only a failed tree read fails the call.
func resolveFiles(ctx context.Context, record *filesRecord, sides *gitdiff.Sides, files []ReviewDiffFile) ([]resolvedFile, error) {
	resolved := make([]resolvedFile, len(files))
	var paths []string
	for i, file := range files {
		if _, err := gitdiff.CleanPath(file.Path); err != nil {
			resolved[i].err = fileRefused(strings.TrimPrefix(err.Error(), "gitdiff: "))
			continue
		}
		if file.OldPath != "" {
			if _, err := gitdiff.CleanPath(file.OldPath); err != nil {
				resolved[i].err = fileRefused(strings.TrimPrefix(err.Error(), "gitdiff: "))
				continue
			}
		}
		paths = append(paths, file.Path)
		if file.OldPath != "" && file.OldPath != file.Path {
			paths = append(paths, file.OldPath)
		}
	}
	oldEntries, err := sides.OldEntries(ctx, paths)
	if err != nil {
		return nil, err
	}
	newEntries := map[string]gitdiff.Entry{}
	if record.blobs == nil {
		if newEntries, err = sides.NewEntries(ctx, paths); err != nil {
			return nil, err
		}
	}
	newAt := func(path string) gitdiff.Entry {
		if record.blobs == nil {
			return newEntries[path]
		}
		blob, ok := record.blobs[path]
		switch {
		case !ok:
			// The working tree holds this path as the old side does.
			return oldEntries[path]
		case blob.Mode == "000000":
			return gitdiff.Entry{}
		}
		return gitdiff.Entry{Exists: true, Mode: blob.Mode, OID: blob.Blob, Size: blob.Size}
	}
	changed := func(a, b gitdiff.Entry) bool {
		return a.Exists != b.Exists || a.Mode != b.Mode || a.OID != b.OID
	}
	for i, file := range files {
		if resolved[i].err != nil {
			continue
		}
		oldPath := file.OldPath
		if oldPath == "" {
			oldPath = file.Path
		}
		current, newAtOld := newAt(file.Path), newAt(oldPath)
		old := oldEntries[oldPath]
		if !old.Exists && !current.Exists {
			resolved[i].err = fileRefused(file.Path + " is not a file this diff changes")
			continue
		}
		for _, side := range []struct {
			entry, other gitdiff.Entry
			path         string
		}{{old, newAtOld, oldPath}, {current, oldEntries[file.Path], file.Path}} {
			if !side.entry.Exists {
				continue
			}
			if !side.entry.IsFile() {
				resolved[i].err = fileRefused(side.path + " is not a file")
				break
			}
			if !changed(side.entry, side.other) {
				resolved[i].err = fileRefused(side.path + " is not a file this diff changes")
				break
			}
		}
		resolved[i].old, resolved[i].new = old, current
	}
	return resolved, nil
}

// blobSide answers one side of a git-backed file of workspace for display:
// over the cap nothing is read; else its bytes, keyed by the blob the
// record names, through the image store. A side whose bytes are a Git LFS
// pointer, a tree's blob or a working-tree file alike, is never held under
// that key: it answers as its local object (lfsSide).
func (s *Service) blobSide(ctx context.Context, workspace string, entry gitdiff.Entry, read func([]byte) error) (ReviewDiffImageSide, error) {
	if entry.Size > ImageMaxBytes {
		return ReviewDiffImageSide{Exists: true, Size: entry.Size, OverCap: true}, nil
	}
	if entry.Size == 0 {
		return ReviewDiffImageSide{Exists: true, NotImage: true}, nil
	}
	var pointer []byte
	held, err := s.Images().Load(ctx, "blob\x00"+entry.OID, entry.Size, func(buf []byte) (string, error) {
		if err := read(buf); err != nil {
			return "", err
		}
		mime, err := gitops.DisplayImageMIME(buf)
		if errors.Is(err, gitops.ErrLFSPointer) {
			pointer = bytes.Clone(buf)
		}
		return mime, err
	})
	if !errors.Is(err, gitops.ErrLFSPointer) {
		return s.mintSide(held, entry.Size, err)
	}
	if pointer == nil {
		// Another read of the same blob filled the shared load; a pointer
		// is under gitdiff.MaxLFSPointerBytes, so it is read again here.
		pointer = make([]byte, entry.Size)
		if err := read(pointer); err != nil {
			return ReviewDiffImageSide{}, err
		}
	}
	return s.lfsSide(ctx, workspace, entry.Size, pointer)
}

// lfsSide answers a side of size bytes, text, that is a Git LFS pointer, as
// its object in workspace's local LFS store is on this read
// (gitops.Core.LFSPointerImage: one lstat, presence never cached): the
// verified object's bytes under the key prose images hold them by
// ("lfs\x00<sha256>", GetGitBlobImage), so the two share one copy, with
// the object's size. An object not present, not an image, over the cap or
// failing verification is unavailableLFS, and nothing is held.
func (s *Service) lfsSide(ctx context.Context, workspace string, size int64, text []byte) (ReviewDiffImageSide, error) {
	notShown := ReviewDiffImageSide{Exists: true, Size: size, Unavailable: unavailableLFS}
	core := s.deps.Git()
	image, err := core.LFSPointerImage(ctx, workspace, text)
	if err != nil {
		return ReviewDiffImageSide{}, err
	}
	if !image.Displayable() {
		return notShown, nil
	}
	held, err := s.Images().Load(ctx, "lfs\x00"+image.LFSObject(), image.Size, func(buf []byte) (string, error) {
		if hook := s.lfsReadHook; hook != nil {
			hook(ctx)
		}
		if err := core.ReadImage(ctx, workspace, image, buf); err != nil {
			return "", err
		}
		return gitops.DisplayImageMIME(buf)
	})
	switch {
	case errors.Is(err, gitops.ErrLFSObjectMismatch), errors.Is(err, gitops.ErrNoLocalBlob),
		errors.Is(err, gitops.ErrNotDisplayImage), errors.Is(err, gitops.ErrLFSPointer):
		return notShown, nil
	}
	return s.mintSide(held, image.Size, err)
}

// mintSide answers a load's outcome: a URL for held bytes, the size and a
// reason for bytes that are not shown, or the load's error.
func (s *Service) mintSide(held reviewimage.Entry, size int64, err error) (ReviewDiffImageSide, error) {
	switch {
	case errors.Is(err, gitops.ErrNotDisplayImage):
		return ReviewDiffImageSide{Exists: true, Size: size, NotImage: true}, nil
	case errors.Is(err, gitops.ErrLFSPointer):
		return ReviewDiffImageSide{Exists: true, Size: size, Unavailable: unavailableLFS}, nil
	case err != nil:
		return ReviewDiffImageSide{}, err
	}
	url, err := s.deps.MintImageTicket(held.ID)
	if err != nil {
		return ReviewDiffImageSide{}, err
	}
	// held may be an earlier read of the same blob, which the record binds
	// to this path: its bytes and size are the blob's.
	return ReviewDiffImageSide{Exists: true, Size: held.Size, URL: url, MimeType: held.MimeType}, nil
}

// startPin settles record from sides in the background, under ctx (the
// pin's own bound, cancelled when the record is removed). It holds the
// sides' snapshot until it exits (release), and closes record.done last.
func (s *Service) startPin(ctx context.Context, record *filesRecord, sides *gitdiff.Sides, release func() error) {
	s.records.pins.Go(func() {
		defer close(record.done)
		defer record.cancel()
		defer func() { logCloseError(release()) }()
		if hook := s.pinHook; hook != nil {
			hook(ctx)
		}
		blobs, truncated, err := sides.WorktreeBlobs(ctx, maxPinnedWorktreeBlobs)
		failure := ""
		switch {
		case ctx.Err() != nil:
			failure = fmt.Sprintf("listing them took longer than %s", s.pinWait())
		case err != nil:
			log.Printf("review diff: pin worktree blobs: %v", err)
			failure = "git could not list them"
		}
		// Records this one pushed out are stopped after it settled; none is
		// this pin, so joining them cannot wait on itself.
		stopRecords(s.records.settle(record, sides.Pin(), blobs, truncated, failure)...)
	})
}
