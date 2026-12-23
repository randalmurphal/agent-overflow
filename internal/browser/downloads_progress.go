package browser

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	"agent-overflow/internal/browser/quota"
)

// A download's progress applied to its row, and a finished download's publish.

func (m *Manager) downloadProgress(event downloadProgress) {
	if !event.State.valid() {
		log.Printf("browser: download %s reported with no state (%v); dropped", event.ID, event.State)
		return
	}
	m.parkMu.Lock()
	parked := m.parkProgressLocked(event)
	m.parkMu.Unlock()
	if !parked {
		m.applyDownloadProgress(event)
	}
}

// applyDownloadProgress applies a download's progress to its row.
func (m *Manager) applyDownloadProgress(event downloadProgress) {
	p, scope := m.pageForDownload(event.ID)
	if p == nil {
		return
	}
	m.applyToRow(p, scope, event)
}

// applyToRow applies a download's progress to its row in p, which its
// caller found listed in scope (a lookup, or a popup's listing) or, with
// scope nil, gone with the row waiting for its end. Either way the page may have left since, with the
// row waiting for this end (pageLeftLocked), so a row this settles stops
// waiting whichever the lookup found.
func (m *Manager) applyToRow(p *managedPage, scope *jarScope, event downloadProgress) {
	m.publishDownloads(m.applyHeldRow(p, scope, p.downloads.hold(), event))
}

// applyHeldRow is applyToRow for a caller that holds p's download log,
// which this releases, and publishes the note it answers once it holds no
// lock (publishDownloads).
func (m *Manager) applyHeldRow(p *managedPage, scope *jarScope, held *downloadLogHold, event downloadProgress) downloadNote {
	defer m.endDelivered(p, event.ID)
	entry := held.entry(event.ID)
	// A settled download takes no further report: AO stopped it (a quota,
	// its size, the user, its page closing) or the engine already ended it.
	// One being published has had its finish.
	if entry == nil || !entry.takesReports() {
		held.release()
		return downloadNote{}
	}
	if event.State == downloadCancelRefused {
		// The engine refused the cancel after taking it: the download runs
		// on, listed with the refusal, and the user may cancel again. A
		// refusal of a cancel CancelThreadDownload already withdrew finds
		// the row running, as it stays.
		if entry.phase == rowCancelRequested {
			if err := entry.advance(rowRunning); err != nil {
				log.Printf("browser: %v", err)
			}
		}
		entry.Error = event.Error
		note := m.noteDownloadLocked(p, entry)
		held.release()
		return note
	}
	if event.State != downloadInProgress {
		// A running row carries only a refused cancel's reason, which its
		// end replaces.
		entry.Error = ""
	}
	entry.Bytes = int64(event.Received)
	if event.Total > 0 {
		entry.TotalBytes = int64(event.Total)
	} else if event.State == downloadCompleted {
		// WKWebView may finish a small file before it reports a size.
		entry.TotalBytes = entry.Bytes
	}
	saving := m.engine.DownloadSaving()
	// Over the cap: running, it is canceled; finished, its file goes all
	// the same.
	if saving == downloadsAsArtifacts && entry.Bytes > maxDownloadBytes && !event.State.stopped() {
		settleOverCap(entry)
		discard := entry.discard()
		note := m.noteDownloadLocked(p, entry)
		held.release()
		m.stopOverCap(scope, event.ID, event.State.running(), discard)
		return note
	}
	if event.State == downloadCompleted && saving == downloadsStaged {
		return m.publishFinishedDownload(p, held, entry, event)
	}
	// keep is false for an end that keeps no file: what the engine wrote,
	// staged or an artifact, is a partial file, which goes.
	keep := true
	// end is the State the row settles as, none while it runs.
	end := ""
	switch event.State {
	case downloadCompleted:
		end = downloadStateCompleted
		if saving == downloadsSavedByEngine {
			// The engine saved it in the user's Downloads folder, where it
			// stays. Only the regular file the engine reported, as it is
			// now, is openable; anything else completes with the reason.
			if event.FilePath == "" && event.Error != "" {
				// Saved where the engine could not name or reach it.
				entry.Error = event.Error
				break
			}
			size := int64(event.Total)
			if size <= 0 {
				size = int64(event.Received)
			}
			path, file, err := engineSavedDownload(event.FilePath, size)
			entry.Path, entry.file = path, file
			if err != nil {
				entry.Error = err.Error()
			}
		} else if entry.source.kind == artifactDownloadFile && p.authority != nil {
			// The engine writes into its jar's directory the file the row
			// has owned since its admission (entry.source), and that file
			// alone moves to the page's workspace's. A report naming
			// another file is refused, and the row's own file goes.
			source := entry.source.path
			if event.FilePath != "" && filepath.Clean(event.FilePath) != source {
				log.Printf("browser: download %s reported finished in %s, not its file %s; refused", event.ID, event.FilePath, source)
				end, entry.Error = downloadStateFailed, "browser returned a download path other than the file it was given"
			} else if destination, file, moveErr := m.placeArtifact(source, p.authority.downloadDir, entry.SuggestedName); moveErr != nil {
				end, entry.Error = downloadStateFailed, moveErr.Error()
			} else {
				entry.Path, entry.file = destination, file
			}
		}
		if end == downloadStateCompleted {
			// The kept file holds its size on disk of the quotas from here,
			// whatever the engine reported receiving.
			kept := entry.Bytes
			if entry.file != nil {
				kept = entry.file.Size()
				entry.Bytes = kept
			}
			quota.Take(&entry.reservation).Settle(kept)
			entry.source = downloadFile{}
		} else {
			keep = false
		}
	case downloadCanceled:
		// The cancel the user asked for, which needs no reason.
		end = downloadStateCanceled
	case downloadPageGone:
		// The cancel its page's end made, which says why.
		end, entry.Error = downloadStateCanceled, event.Error
	case downloadFailed, downloadUntracked:
		// The engine's own end, or one it no longer follows, a cancel
		// pending or not: listed failed, with the engine's reason.
		end, entry.Error = downloadStateFailed, event.Error
		if entry.Error == "" {
			entry.Error = "the download stopped before it finished"
		}
	case downloadInProgress, downloadCancelRefused:
	}
	if end != "" {
		if err := entry.settle(end); err != nil {
			log.Printf("browser: %v", err)
		}
	}
	if event.State.stopped() {
		keep = false
	}
	var discard downloadDiscard
	if !keep {
		discard = entry.discard()
	}
	note := m.noteDownloadLocked(p, entry)
	held.release()
	if !keep {
		// The engine reported its end, so it writes the file no more.
		m.finishDiscard(discard)
	}
	return note
}

// settleOverCap settles entry canceled for passing maxDownloadBytes; its
// caller takes the row's discard and stops it (stopOverCap). The caller
// holds its log.
func settleOverCap(entry *DownloadInfo) {
	if err := entry.settle(downloadStateCanceled); err != nil {
		log.Printf("browser: %v", err)
	}
	entry.Error = fmt.Sprintf("download exceeds %d bytes", maxDownloadBytes)
}

// stopOverCap stops download id, whose row settled over the cap
// (settleOverCap): while it ran and scope is the jar it runs in, the
// engine is asked to cancel it, which retries a cancel an earlier stop
// sent; then discard, the row's file and reservation, finishes. Off the
// caller's locks, since a cancel may wait on the engine's UI thread.
func (m *Manager) stopOverCap(scope *jarScope, id downloadID, running bool, discard downloadDiscard) {
	cancel := running && scope != nil
	m.lifeWork.Go(func() {
		if cancel {
			if err := scope.profile.CancelDownload(id); err != nil && !errors.Is(err, errDownloadEnded) {
				log.Printf("browser: cancel download %s over its size cap: %v", id, err)
			}
		}
		m.finishDiscard(discard)
	})
}

// placeArtifact moves a finished artifact download from the file its engine
// wrote into dir under the first free variant of name, never replacing a
// file: the downloads of a workspace's jars finish on their own engine
// streams into one directory (placeNoReplaceIn). Both directories are
// opened through the held artifact root (openArtifactDir), so the file is
// kept where the artifact quota measures it. The file is taken as it is in
// its directory, held open; its private name is made there, in the
// artifact subtree the artifact prune removes with age. A file over
// maxDownloadBytes on disk is refused, whatever the engine reported.
func (m *Manager) placeArtifact(source, dir, name string) (path string, file os.FileInfo, err error) {
	held, err := m.openArtifactDir(filepath.Dir(source))
	if err != nil {
		return "", nil, fmt.Errorf("browser: the downloaded file's folder: %w", err)
	}
	defer closeArtifactDir(held, filepath.Dir(source))
	into, err := m.openArtifactDir(dir)
	if err != nil {
		return "", nil, fmt.Errorf("browser: the download directory: %w", err)
	}
	defer closeArtifactDir(into, dir)
	info, err := held.Lstat(filepath.Base(source))
	if err != nil {
		return "", nil, fmt.Errorf("browser: the downloaded file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("browser: the download's file %s is not a regular file", source)
	}
	if info.Size() > maxDownloadBytes {
		return "", nil, fmt.Errorf("download exceeds %d bytes", maxDownloadBytes)
	}
	path, file, err = placeNoReplaceIn(placeSource{path: source, info: info, dir: held}, placeDir{path: dir, root: into}, "the download directory", artifactNames(name))
	if err != nil {
		return "", nil, err
	}
	// A link leaves the engine's name for the file, which goes.
	if err := held.Remove(filepath.Base(source)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("browser: remove the download's engine file %s: %v", source, err)
	}
	return path, file, nil
}

// publishFinishedDownload settles a staged download the engine finished:
// its file moves from the staging directory into the Downloads folder
// beside it (publishDownload) and the row completes with the published
// path, or fails with the reason, the staged file released either way. The
// row stays running while the file moves, outside the page's lock: a page
// that leaves meanwhile (pageLeftLocked) and a cancel
// (CancelThreadDownload) leave it to this, its one settlement, and Close
// waits for it (waitPublishes). A finish received before p left reaches
// here from the row's end pending, and publishes all the same. The caller
// holds p's download log, which this releases, and publishes the note it
// answers (publishDownloads).
func (m *Manager) publishFinishedDownload(p *managedPage, held *downloadLogHold, entry *DownloadInfo, event downloadProgress) downloadNote {
	// The staged file the row has owned since its admission (entry.source)
	// is the one published.
	source := ""
	if entry.source.kind == stagedDownloadFile {
		source = m.stagedPath(entry.source.id)
	}
	failure := ""
	switch {
	case source == "":
		failure = "browser: the download has no staged file to save"
	case event.FilePath != "" && filepath.Clean(event.FilePath) != source:
		failure = "browser returned a download path other than the staged file it was given"
	}
	if failure != "" {
		if err := entry.settle(downloadStateFailed); err != nil {
			log.Printf("browser: %v", err)
		}
		entry.Error = failure
		discard := entry.discard()
		note := m.noteDownloadLocked(p, entry)
		held.release()
		m.finishDiscard(discard)
		return note
	}
	if err := entry.advance(rowPublishing); err != nil {
		// The caller checked it takes reports, which a publish begins from.
		log.Printf("browser: %v", err)
		held.release()
		return downloadNote{}
	}
	name := entry.SuggestedName
	m.beginPublish()
	held.release()

	path, file, err := publishDownload(source, name)
	m.releaseStagedDownload(event.ID)

	held = p.downloads.hold()
	entry, lookupErr := held.publishing(event.ID)
	if lookupErr != nil {
		held.release()
		m.endPublish()
		log.Printf("browser: %v; its publish answered %q, %v", lookupErr, path, err)
		return downloadNote{}
	}
	// Its staged file is released, published or not.
	entry.source = downloadFile{}
	end := downloadStateCompleted
	if err != nil {
		end, entry.Error = downloadStateFailed, err.Error()
	} else {
		entry.Path, entry.file = path, file
	}
	if settleErr := entry.settle(end); settleErr != nil {
		log.Printf("browser: %v", settleErr)
	}
	note := m.noteDownloadLocked(p, entry)
	held.release()
	m.endPublish()
	return note
}

// beginPublish and endPublish count the publishes in flight, which Close
// waits for (waitPublishes): a finished download is in the Downloads folder
// and its row settled before Close returns.
func (m *Manager) beginPublish() {
	m.publishMu.Lock()
	m.publishing++
	m.publishMu.Unlock()
}

func (m *Manager) endPublish() {
	m.publishMu.Lock()
	m.publishing--
	if m.publishing == 0 && m.publishIdle != nil {
		close(m.publishIdle)
		m.publishIdle = nil
	}
	m.publishMu.Unlock()
}

// waitPublishes returns once no publish is in flight.
func (m *Manager) waitPublishes() {
	m.publishMu.Lock()
	if m.publishing == 0 {
		m.publishMu.Unlock()
		return
	}
	if m.publishIdle == nil {
		m.publishIdle = make(chan struct{})
	}
	idle := m.publishIdle
	m.publishMu.Unlock()
	<-idle
}
