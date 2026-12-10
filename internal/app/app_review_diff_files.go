package app

import (
	"context"
	"fmt"

	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/highlight"
	"agent-overflow/internal/reviewdiffapp"
)

// The files of a review diff. A git-backed diff's files are read at the two
// sides it was opened at, from what the open pinned
// (internal/reviewdiffapp); an edits diff's from the content its edits
// recorded.

// EditDiffImageRequest names one file of an edits diff: one edit
// (EditPayloadID), or else the last edit of Path in turn EditTurnIndex.
type EditDiffImageRequest struct {
	Path          string `json:"path"`
	EditPayloadID string `json:"editPayloadId,omitempty"`
	EditTurnIndex int    `json:"editTurnIndex"`
}

// The unavailable sentences of edits diff sides.
const (
	unavailableEditOld        = "An edit does not record the file before it."
	unavailableEditUnrecorded = "This edit's file content was not recorded."
	unavailableTurnNoEdit     = "This turn does not edit this file."
)

// GetReviewDiffFileSizes answers the byte size and existence of each side of
// the named files of an opened git-backed review diff, at most 100 per
// call, from what the open pinned under handle. A handle that is gone
// fails the call; each file that cannot be answered gets its own Error. A
// working-tree side answers the size the open's snapshot recorded.
//
//ao:scope files:read
func (a *App) GetReviewDiffFileSizes(ctx context.Context, ws WorkspaceRef, handle string, files []ReviewDiffFile) ([]ReviewDiffFileSizes, error) {
	return a.reviewDiffService().FileSizes(ctx, ws, handle, files)
}

// GetReviewDiffImage reads both sides of one file of an opened git-backed
// review diff for display, from what the open pinned under handle, and
// mints a single-use URL for each side that is an image within the cap. A
// side's size is known before anything is read: over the cap nothing is.
// A working-tree file that is no longer the blob the open recorded is the
// review_diff_files_changed refusal. Pixel sizes are the client's to
// measure.
//
//ao:scope files:read
func (a *App) GetReviewDiffImage(ctx context.Context, ws WorkspaceRef, handle string, file ReviewDiffFile) (ReviewDiffImage, error) {
	return a.reviewDiffService().Image(ctx, ws, handle, file)
}

// GetEditDiffImage reads one file of an edits diff for display from the
// content an edit recorded: the named edit's snapshot, or the snapshot of
// the turn's last edit of the path. An edit records no content before it,
// so the old side is always unavailable, and so is the new side of an edit
// that recorded none; nothing is read from disk, which may hold later
// content.
//
//ao:scope files:read
func (a *App) GetEditDiffImage(ctx context.Context, threadID string, req EditDiffImageRequest) (ReviewDiffImage, error) {
	const action = "read edit diff image"
	if a.shuttingDown.Load() {
		return ReviewDiffImage{}, ErrShuttingDown
	}
	if err := a.store.CheckForkReady(threadID); err != nil {
		return ReviewDiffImage{}, err
	}
	if _, err := a.store.GetThread(threadID); err != nil {
		return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, err)
	}
	if _, err := gitdiff.CleanPath(req.Path); err != nil {
		return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, err)
	}
	answer := ReviewDiffImage{
		Old:      ReviewDiffImageSide{Unavailable: unavailableEditOld},
		MaxBytes: reviewdiffapp.ImageMaxBytes,
	}
	payloadID := req.EditPayloadID
	if payloadID == "" {
		last, found, err := a.lastTurnEditOfPath(ctx, threadID, req.EditTurnIndex, req.Path)
		if err != nil {
			return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, err)
		}
		if !found {
			answer.New = ReviewDiffImageSide{Unavailable: unavailableTurnNoEdit}
			return answer, nil
		}
		payloadID = last
	}
	// Every read reads the edit's snapshot row; a held entry is that row's
	// content (Service.EditImage).
	blob, found, err := a.store.GetEditFileSnapshotBlob(threadID, payloadID, req.Path)
	if err != nil {
		return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, err)
	}
	if !found {
		answer.New = ReviewDiffImageSide{Unavailable: unavailableEditUnrecorded}
		return answer, nil
	}
	answer.New, err = a.reviewDiffService().EditImage(ctx, blob)
	if err != nil {
		return ReviewDiffImage{}, fmt.Errorf("%s: %w", action, err)
	}
	return answer, nil
}

// lastTurnEditOfPaths resolves the turn's last edit payload for every path in
// want in a single reverse scan of the turn's edit payloads, stopping early
// once every requested path is resolved.
func (a *App) lastTurnEditOfPaths(ctx context.Context, threadID string, turnIndex int, want map[string]struct{}) (map[string]string, error) {
	resolved := make(map[string]string, len(want))
	if len(want) == 0 {
		return resolved, nil
	}
	payloadIDs, err := a.store.ListTurnEditDiffPayloads(threadID, turnIndex)
	if err != nil {
		return nil, err
	}
	remaining := len(want)
	for i := len(payloadIDs) - 1; i >= 0 && remaining > 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		matched, err := a.payloadEditedPaths(threadID, payloadIDs[i], want, resolved)
		if err != nil {
			return nil, err
		}
		remaining -= matched
	}
	return resolved, nil
}

// payloadEditedPaths scans one payload once, recording payloadID into resolved
// for each path in want not yet resolved, returning how many new paths matched.
func (a *App) payloadEditedPaths(threadID, payloadID string, want map[string]struct{}, resolved map[string]string) (int, error) {
	var paths highlight.PatchPaths
	var line []byte
	matched := 0
	record := func(closed string, ok bool) {
		if !ok {
			return
		}
		if _, needed := want[closed]; !needed {
			return
		}
		if _, already := resolved[closed]; already {
			return
		}
		resolved[closed] = payloadID
		matched++
	}
	for offset := 0; ; {
		data, total, _, err := a.store.GetPayloadChunk(threadID, payloadID, offset, editScanChunkBytes)
		if err != nil {
			return 0, fmt.Errorf("read edit payload %s: %w", payloadID, err)
		}
		for _, b := range data {
			if b == '\n' {
				closed, ok := paths.Line(string(line))
				line = line[:0]
				record(closed, ok)
				if len(resolved) >= len(want) {
					return matched, nil
				}
				continue
			}
			if len(line) < editScanLineBytes {
				line = append(line, b)
			}
		}
		offset += len(data)
		if len(data) == 0 || offset >= total {
			break
		}
	}
	if len(line) > 0 {
		closed, ok := paths.Line(string(line))
		record(closed, ok)
	}
	closed, ok := paths.End()
	record(closed, ok)
	return matched, nil
}

// lastTurnEditOfPath answers the turn's last edit that changes path: its
// payload, scanned from the end of the turn, each patch read in chunks.
func (a *App) lastTurnEditOfPath(ctx context.Context, threadID string, turnIndex int, path string) (string, bool, error) {
	payloadIDs, err := a.store.ListTurnEditDiffPayloads(threadID, turnIndex)
	if err != nil {
		return "", false, err
	}
	for i := len(payloadIDs) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		edits, err := a.payloadEditsPath(threadID, payloadIDs[i], path)
		if err != nil {
			return "", false, err
		}
		if edits {
			return payloadIDs[i], true, nil
		}
	}
	return "", false, nil
}

// Bounds of payloadEditsPath: the read size, and how much of one line is
// kept (a header line naming a path fits in it).
const (
	editScanChunkBytes = 256 << 10
	editScanLineBytes  = 16 << 10
)

// payloadEditsPath reports whether the patch in payload changes path,
// keyed as highlight.SplitPatchFiles keys its files.
func (a *App) payloadEditsPath(threadID, payloadID, path string) (bool, error) {
	var paths highlight.PatchPaths
	var line []byte
	feed := func() bool {
		closed, ok := paths.Line(string(line))
		line = line[:0]
		return ok && closed == path
	}
	for offset := 0; ; {
		data, total, _, err := a.store.GetPayloadChunk(threadID, payloadID, offset, editScanChunkBytes)
		if err != nil {
			return false, fmt.Errorf("read edit payload %s: %w", payloadID, err)
		}
		for _, b := range data {
			if b == '\n' {
				if feed() {
					return true, nil
				}
				continue
			}
			if len(line) < editScanLineBytes {
				line = append(line, b)
			}
		}
		offset += len(data)
		if len(data) == 0 || offset >= total {
			break
		}
	}
	if len(line) > 0 && feed() {
		return true, nil
	}
	closed, ok := paths.End()
	return ok && closed == path, nil
}
