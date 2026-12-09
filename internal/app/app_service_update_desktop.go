package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/eventchan"
)

// The remote update surface of a desktop that applies its own updates: macOS,
// the Linux desktop and the Windows launcher's WSL backend
// (docs/specs/app-update.md, Remote request). It is a projection of the
// in-app update flow (appupdate.Service with the restart in
// app_update_restart.go), not a second flow: a request downloads through
// the same updater, claims the same restart, and waits for the same running
// work, so the local Updates page and every remote card see one update and
// neither can start another beside it. Its status is derived from that
// flow's state on every read and published on service:update-status when
// the flow's state changes.

// desktopServiceUpdates is the desktop's serviceUpdateDriver.
type desktopServiceUpdates struct{ a *App }

// The updater's lifecycle phases (appupdate.UpdaterStatus.Phase).
const (
	updaterPhaseDownloading = "downloading"
	updaterPhaseVerifying   = "verifying"
	updaterPhaseInstalling  = "installing"
	updaterPhaseError       = "error"
)

// restartSnapshot is the restart claim's state at one read.
type restartSnapshot struct {
	active, downloading, canceled, cancelable bool
	waiting                                   updateWait
	target                                    string
	last                                      RestartUpdateStatus
}

func (a *App) restartSnapshot() restartSnapshot {
	a.restartUpdate.mu.Lock()
	defer a.restartUpdate.mu.Unlock()
	r := &a.restartUpdate
	return restartSnapshot{
		active:      r.active,
		downloading: r.downloading,
		canceled:    r.canceled,
		cancelable:  r.active && r.cancel != nil,
		waiting:     r.waiting,
		target:      r.target,
		last:        r.lastStatus,
	}
}

// status projects the in-app flow onto the remote status. Supervised stays
// false, so a client that predates RemoteUpdatable renders no card for a
// desktop it could not drive. It reads only the updater's status lock, never
// the lock a release check holds across the network.
func (d desktopServiceUpdates) status() ServiceUpdateStatus {
	a := d.a
	updater := a.updater.Status()
	latest := a.updater.LatestVersion()
	r := a.restartSnapshot()

	status := ServiceUpdateStatus{
		RemoteUpdatable: true,
		Available:       true,
		CurrentVersion:  a.version,
		LatestVersion:   latest,
		Phase:           serviceUpdatePhaseIdle,
		TargetTag:       r.target,
		Cancelable:      r.cancelable,
	}
	if latest != "" {
		status.LatestTag = "v" + strings.TrimPrefix(latest, "v")
	}
	a.serviceUpdate.mu.Lock()
	if a.serviceUpdate.lastOutcome != nil {
		outcome := *a.serviceUpdate.lastOutcome
		status.LastOutcome = &outcome
	}
	a.serviceUpdate.mu.Unlock()

	switch {
	case r.last.Phase == restartPhaseRestarting:
		// The handoff: this process is about to be replaced. Every handoff
		// this process makes publishes it first (handOffRestartToUpdate).
		status.Phase = serviceUpdatePhaseRequested
		status.Cancelable = false
	case r.active && r.canceled:
		status.Phase = serviceUpdatePhaseCanceled
		status.Cancelable = false
	case r.active && r.waiting.reason != "":
		status.Phase = serviceUpdatePhaseWaiting
		status.WaitingFor, status.WaitingKind = r.waiting.reason, r.waiting.kind
	case updater.Phase == updaterPhaseDownloading:
		status.Phase = serviceUpdatePhaseDownloading
		status.Written, status.Total = updater.Written, updater.Total
	case updater.Phase == updaterPhaseVerifying:
		status.Phase = serviceUpdatePhaseVerifying
	case updater.Phase == updaterPhaseInstalling:
		status.Phase = serviceUpdatePhaseStaging
	case r.active && r.downloading && updater.Phase == updaterPhaseError:
		// The download failed; the flow ends with this error next.
		status.Phase = serviceUpdatePhaseError
		status.Error = updaterErrorText(updater)
		status.Cancelable = false
	case r.active && r.downloading:
		status.Phase = serviceUpdatePhaseResolving
	case r.active:
		// Downloaded, and about to ask whether work is running.
		status.Phase = serviceUpdatePhaseWaiting
	case r.last.Phase == restartPhaseCanceled:
		status.Phase = serviceUpdatePhaseCanceled
	case r.last.Phase == restartPhaseFailed:
		status.Phase = serviceUpdatePhaseError
		status.Error = r.last.Error
	case updater.Phase == updaterPhaseError:
		status.Phase = serviceUpdatePhaseError
		status.Error = updaterErrorText(updater)
	}
	return status
}

// updaterErrorText is the updater's error in the words the local Updates
// page uses for it.
func updaterErrorText(status UpdaterStatus) string {
	if status.ErrorMessage == "" {
		return "Update failed."
	}
	stage := ""
	if status.ErrorStage != "" {
		stage = status.ErrorStage + " "
	}
	return "Update " + stage + "failed: " + status.ErrorMessage
}

// check runs the release check the local Updates page runs. The updater
// bounds it; a check a running flow answers from state leaves the offer as
// it was.
func (d desktopServiceUpdates) check(context.Context) error {
	availability, err := d.a.CheckForUpdate()
	if err != nil {
		return err
	}
	if availability.CheckError != "" {
		return fmt.Errorf("checking for a newer release: %s",
			strings.TrimPrefix(availability.CheckError, "check for update: "))
	}
	return nil
}

// releases is the local version picker's listing, notes included. The
// updater bounds it.
func (d desktopServiceUpdates) releases(context.Context) ([]ReleaseSummary, error) {
	return d.a.updater.ListReleases()
}

// request claims this host's update flow, downloads tag through the in-app
// updater and then restarts into it once nothing runs, as a local Download
// followed by Restart to update would. It refuses while a local download, a
// restart or another request holds the flow.
func (d desktopServiceUpdates) request(tag string) error {
	a := d.a
	claim, err := a.claimUpdateFlow(tag, true)
	if err != nil {
		return ErrServiceUpdateBusy
	}
	err = a.updater.DownloadUpdateThen(claim.ctx, tag, func(ready bool) {
		a.restartAfterDownload(claim.ctx, claim.cancel, claim.done, ready)
	})
	if err != nil {
		a.abandonUpdateClaim(claim)
		if errors.Is(err, appupdate.ErrUpdateBusy) {
			return ErrServiceUpdateBusy
		}
		return err
	}
	log.Printf("updater: a remote request is installing %s", tag)
	a.publishDesktopServiceUpdate()
	return nil
}

// cancel ends a request's download or a restart's wait for running work,
// as Cancel restart does on the local page. Refused once the handoff began.
func (d desktopServiceUpdates) cancel() error {
	return d.a.CancelRestartToUpdate()
}

// restartAfterDownload continues a remote request once its download ended:
// a canceled flow ends canceled, a download that did not become ready ends
// with the updater's error (already on updater:error), even when an earlier
// download is still ready, and a ready one restarts when idle. Runs on the
// download's goroutine.
func (a *App) restartAfterDownload(ctx context.Context, cancel context.CancelFunc, done chan struct{}, ready bool) {
	// One locked transition decides and, for a flow that ends here,
	// releases the claim: CancelRestartToUpdate sets canceled and cancels
	// ctx under this lock, so a cancel either lands before it and the flow
	// ends canceled, or after it and finds no flow to cancel.
	a.restartUpdate.mu.Lock()
	a.restartUpdate.downloading = false
	canceled, stopped := a.restartUpdate.canceled, ctx.Err() != nil
	ended := stopped || !ready
	if ended {
		a.endRestartUpdateLocked()
	}
	a.restartUpdate.mu.Unlock()
	if ended {
		close(done)
		cancel()
		switch {
		case canceled:
			a.emitRestartStatus(RestartUpdateStatus{Phase: restartPhaseCanceled})
		case stopped:
			// Shutdown ended the flow; nothing is left to tell.
		default:
			a.publishDesktopServiceUpdate()
			log.Printf("updater: the remote request's download did not finish; nothing restarts")
		}
		return
	}
	handoff := a.restartHandoff()
	if err := a.restartWhenIdle(ctx, cancel, handoff, done); err != nil && a.lastRestartStatus().Phase != restartPhaseFailed {
		// A handoff failure already reported itself; a quiescence failure
		// has no caller to return to.
		log.Printf("updater: restart to update: %v", err)
		a.emitRestartStatus(RestartUpdateStatus{Phase: restartPhaseFailed, Error: err.Error()})
	}
}

// emitUpdaterEvent is the updater's emit: the updater:* event, then the
// desktop's remote status it changed.
func (a *App) emitUpdaterEvent(evt eventchan.Event) {
	a.emit(evt)
	a.publishDesktopServiceUpdate()
}

// publishDesktopServiceUpdate publishes the desktop's status on
// service:update-status when it changed, download progress at most every
// serviceUpdateProgressInterval. A supervised or unconfigured host
// publishes nothing here. Callers hold no restart, updater or
// serviceUpdate lock; the updater may call it holding its emit lock, which
// orders before every lock status reads.
func (a *App) publishDesktopServiceUpdate() {
	driver, ok := a.serviceUpdateDriver().(desktopServiceUpdates)
	if !ok {
		return
	}
	a.serviceUpdate.publish.Lock()
	defer a.serviceUpdate.publish.Unlock()
	status := driver.status()
	now := time.Now()
	if !desktopFrameDue(a.serviceUpdate.desktopFrame, a.serviceUpdate.desktopFrameAt, status, now) {
		return
	}
	a.serviceUpdate.desktopFrame = &status
	a.serviceUpdate.desktopFrameAt = now
	a.emit(serviceUpdateStatusChannel.With(status))
}

// desktopFrameDue reports whether next is published after last, published
// at lastAt: a first frame or a change is, except a change of download
// progress alone within serviceUpdateProgressInterval of the last frame.
func desktopFrameDue(last *ServiceUpdateStatus, lastAt time.Time, next ServiceUpdateStatus, now time.Time) bool {
	if last == nil {
		return true
	}
	if sameServiceUpdateFrame(*last, next) {
		return false
	}
	progress := *last
	progress.Written, progress.Total = next.Written, next.Total
	return !sameServiceUpdateFrame(progress, next) || now.Sub(lastAt) >= serviceUpdateProgressInterval
}

// sameServiceUpdateFrame compares two statuses by value, outcome included.
func sameServiceUpdateFrame(x, y ServiceUpdateStatus) bool {
	xo, yo := x.LastOutcome, y.LastOutcome
	x.LastOutcome, y.LastOutcome = nil, nil
	if x != y || (xo == nil) != (yo == nil) {
		return false
	}
	return xo == nil || *xo == *yo
}

// RecordBootUpdateOutcome records the verdict on the update this desktop
// boot follows, read from the update's durable record (the desktop's
// supervise record, or what the Windows launcher's record passed this WSL
// backend), which hands a settled update to one launch only. Status reads
// carry it from now; NotifyBootUpdateOutcome announces it once Start has
// run. Its Version is this build's, the one that booted. An outcome without
// a verdict records nothing; one whose record names no id gets one, so
// clients can tell it from the next.
//
// Call before the transport serves, after InitUpdater or InitWSLUpdater.
func RecordBootUpdateOutcome(a *App, outcome ServiceUpdateOutcome) {
	if outcome.Outcome == "" {
		return
	}
	outcome.Version = a.version
	if outcome.UpdateID == "" {
		outcome.UpdateID = newBootUpdateID()
	}
	recorded, announced := outcome, outcome
	a.serviceUpdate.mu.Lock()
	a.serviceUpdate.lastOutcome = &recorded
	a.serviceUpdate.bootOutcome = &announced
	a.serviceUpdate.mu.Unlock()
}

// newBootUpdateID names an outcome whose record carries no id.
func newBootUpdateID() string {
	return "boot-" + rand.Text()
}
