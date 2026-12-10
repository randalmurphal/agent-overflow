package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/testutil/waitfor"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// fakeRestartHandoff stands in for the updater's half of a restart.
type fakeRestartHandoff struct {
	mu       sync.Mutex
	readyErr error
	// onReady runs inside RestartReady, as a download starting at that
	// moment would.
	onReady     func()
	restartErr  error
	restarts    int
	onAbandoned func()
	// onRestart runs inside RestartToUpdate, as the handoff begins.
	onRestart func()
}

func (f *fakeRestartHandoff) RestartReady() error {
	f.mu.Lock()
	hook, err := f.onReady, f.readyErr
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

func (f *fakeRestartHandoff) RestartToUpdate(onAbandoned func()) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onRestart != nil {
		f.onRestart()
	}
	f.restarts++
	f.onAbandoned = onAbandoned
	return f.restartErr
}

func (f *fakeRestartHandoff) restartCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restarts
}

type restartRig struct {
	t       *testing.T
	app     *App
	handoff *fakeRestartHandoff
	mu      sync.Mutex
	frames  []RestartUpdateStatus
}

// newRestartRig is an App whose lifetime context is never canceled, so only
// the restart's own cancellation can end its wait.
func newRestartRig(t *testing.T) *restartRig {
	t.Helper()
	rig := &restartRig{t: t, handoff: &fakeRestartHandoff{}}
	app := &App{version: "1.0.0", updater: appupdate.New("1.0.0", appupdate.Deps{})}
	app.restartUpdate.handoff = rig.handoff
	app.setTestEmitHook(func(name string, data any) {
		if eventchan.Channel(name) != eventchan.UpdaterRestart {
			return
		}
		status, ok := data.(RestartUpdateStatus)
		if !ok {
			t.Errorf("updater:restart carried %T, not RestartUpdateStatus", data)
			return
		}
		rig.mu.Lock()
		rig.frames = append(rig.frames, status)
		rig.mu.Unlock()
	})
	rig.app = app
	t.Cleanup(app.stopRestartUpdate)
	return rig
}

func (r *restartRig) snapshot() []RestartUpdateStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]RestartUpdateStatus(nil), r.frames...)
}

// await returns the frames once the last one has phase.
func (r *restartRig) await(phase string) []RestartUpdateStatus {
	r.t.Helper()
	var frames []RestartUpdateStatus
	defer func() {
		if r.t.Failed() {
			r.t.Logf("updater:restart frames: %+v", frames)
		}
	}()
	waitfor.Until(r.t, "updater:restart to reach "+phase, func() bool {
		frames = r.snapshot()
		return len(frames) > 0 && frames[len(frames)-1].Phase == phase
	})
	return frames
}

func phasesOf(frames []RestartUpdateStatus) []string {
	out := make([]string, 0, len(frames))
	for _, frame := range frames {
		out = append(out, frame.Phase)
	}
	return out
}

func equalPhases(frames []RestartUpdateStatus, want ...string) bool {
	got := phasesOf(frames)
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// holdWork takes a work admission lease, which the idle check reads as
// running work.
func (r *restartRig) holdWork() func() {
	r.t.Helper()
	release, err := r.app.workAdmission.begin(context.Background())
	if err != nil {
		r.t.Fatalf("begin work: %v", err)
	}
	return release
}

// admissionOpen reports whether workAdmission.begin would admit new work
// at once rather than wait or refuse. Only quiesce, before a handoff, closes
// the gate, so a read is not caught by a passing idle check.
func (r *restartRig) admissionOpen() bool {
	g := &r.app.workAdmission
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.resume == nil && !g.stopped
}

func TestRestartToUpdateHandsOffAtOnceWhenIdle(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	if n := rig.handoff.restartCount(); n != 1 {
		t.Fatalf("handoffs = %d, want 1 within the call", n)
	}
	if frames := rig.snapshot(); !equalPhases(frames, restartPhaseRestarting) {
		t.Fatalf("frames = %+v, want restarting", frames)
	}
	if rig.admissionOpen() {
		t.Fatal("a handed-off restart left work admission open")
	}
	if err := rig.app.CancelRestartToUpdate(); !errors.Is(err, ErrRestartUnderway) {
		t.Fatalf("cancel after the handoff = %v, want ErrRestartUnderway", err)
	}
	if err := rig.app.RestartToUpdate(); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("second RestartToUpdate = %v, want ErrUpdateBusy", err)
	}
}

func TestRestartToUpdateRefusesBeforeWaiting(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	rig.handoff.readyErr = ErrUpdateNotReady
	release := rig.holdWork()
	defer release()

	if err := rig.app.RestartToUpdate(); !errors.Is(err, ErrUpdateNotReady) {
		t.Fatalf("RestartToUpdate = %v, want ErrUpdateNotReady", err)
	}
	if frames := rig.snapshot(); len(frames) != 0 {
		t.Fatalf("a refused restart published %+v", frames)
	}
	release()
	if !rig.admissionOpen() {
		t.Fatal("a refused restart closed work admission")
	}
	if n := rig.handoff.restartCount(); n != 0 {
		t.Fatalf("handoffs = %d, want 0", n)
	}
}

func TestRestartToUpdateWaitsForRunningWork(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	release := rig.holdWork()

	if err := rig.app.RestartToUpdate(); err != nil {
		release()
		t.Fatalf("RestartToUpdate: %v", err)
	}
	frames := rig.await(restartPhaseWaiting)
	reason := frames[len(frames)-1].WaitingFor
	if reason == "" {
		release()
		t.Fatalf("the waiting frame names nothing: %+v", frames)
	}
	if n := rig.handoff.restartCount(); n != 0 {
		release()
		t.Fatalf("handoffs = %d while work runs, want 0", n)
	}
	// A page that reloads during the wait learns of it from the check.
	availability, err := rig.app.CheckForUpdate()
	if err != nil {
		release()
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if availability.RestartWaitingFor != reason {
		release()
		t.Fatalf("RestartWaitingFor = %q, want %q", availability.RestartWaitingFor, reason)
	}
	if err := rig.app.RestartToUpdate(); !errors.Is(err, ErrUpdateBusy) {
		release()
		t.Fatalf("second RestartToUpdate = %v, want ErrUpdateBusy", err)
	}

	release()
	frames = rig.await(restartPhaseRestarting)
	if !equalPhases(frames, restartPhaseWaiting, restartPhaseRestarting) {
		t.Fatalf("frames = %+v, want waiting then restarting", frames)
	}
	if n := rig.handoff.restartCount(); n != 1 {
		t.Fatalf("handoffs = %d, want 1", n)
	}
	if rig.admissionOpen() {
		t.Fatal("the handoff ran with work admission open")
	}
	availability, err = rig.app.CheckForUpdate()
	if err != nil {
		t.Fatalf("CheckForUpdate after the handoff: %v", err)
	}
	if availability.RestartWaitingFor != "" {
		t.Fatalf("RestartWaitingFor = %q after the handoff", availability.RestartWaitingFor)
	}
}

func TestCancelRestartToUpdateEndsTheWait(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	release := rig.holdWork()
	defer release()

	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	rig.await(restartPhaseWaiting)
	if err := rig.app.CancelRestartToUpdate(); err != nil {
		t.Fatalf("CancelRestartToUpdate: %v", err)
	}
	frames := rig.await(restartPhaseCanceled)
	if !equalPhases(frames, restartPhaseWaiting, restartPhaseCanceled) {
		t.Fatalf("frames = %+v, want waiting then canceled", frames)
	}
	release()
	if !rig.admissionOpen() {
		t.Fatal("a canceled restart left work admission closed")
	}
	// The canceled frame is the wait goroutine's last act and its path
	// never hands off, so the release above cannot start a handoff.
	if n := rig.handoff.restartCount(); n != 0 {
		t.Fatalf("a canceled restart handed off %d times", n)
	}
	if err := rig.app.CancelRestartToUpdate(); err != nil {
		t.Fatalf("cancel with nothing waiting = %v, want nil", err)
	}
	// The update is still ready, so the user can ask again.
	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate after a cancel: %v", err)
	}
	if n := rig.handoff.restartCount(); n != 1 {
		t.Fatalf("handoffs = %d, want 1", n)
	}
}

func TestRestartToUpdateHandoffFailureReopensAdmission(t *testing.T) {
	t.Parallel()
	boom := errors.New("the swap helper could not start")
	t.Run("idle", func(t *testing.T) {
		rig := newRestartRig(t)
		rig.handoff.restartErr = boom
		if err := rig.app.RestartToUpdate(); !errors.Is(err, boom) {
			t.Fatalf("RestartToUpdate = %v, want the handoff error", err)
		}
		frames := rig.snapshot()
		if !equalPhases(frames, restartPhaseRestarting, restartPhaseFailed) || frames[1].Error != boom.Error() {
			t.Fatalf("frames = %+v, want restarting then failed with the error", frames)
		}
		if !rig.admissionOpen() {
			t.Fatal("a failed handoff left work admission closed")
		}
		rig.handoff.restartErr = nil
		if err := rig.app.RestartToUpdate(); err != nil {
			t.Fatalf("retry after a failed handoff: %v", err)
		}
	})
	t.Run("after waiting", func(t *testing.T) {
		rig := newRestartRig(t)
		rig.handoff.restartErr = boom
		release := rig.holdWork()
		if err := rig.app.RestartToUpdate(); err != nil {
			release()
			t.Fatalf("RestartToUpdate: %v", err)
		}
		rig.await(restartPhaseWaiting)
		release()
		frames := rig.await(restartPhaseFailed)
		if frames[len(frames)-1].Error != boom.Error() {
			t.Fatalf("failed frame = %+v, want the handoff error", frames[len(frames)-1])
		}
		if !rig.admissionOpen() {
			t.Fatal("a failed handoff left work admission closed")
		}
	})
}

func TestRestartToUpdateAbandonedHandoffReopensAdmission(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	rig.handoff.mu.Lock()
	onAbandoned := rig.handoff.onAbandoned
	rig.handoff.mu.Unlock()
	if onAbandoned == nil {
		t.Fatal("the handoff was given no abandonment callback")
	}
	if rig.admissionOpen() {
		t.Fatal("work admission is open during the handoff")
	}

	onAbandoned()
	frames := rig.snapshot()
	if !equalPhases(frames, restartPhaseRestarting, restartPhaseIdle) {
		t.Fatalf("frames = %+v, want restarting then idle", frames)
	}
	if !rig.admissionOpen() {
		t.Fatal("an abandoned handoff left work admission closed")
	}
	onAbandoned()
	if frames := rig.snapshot(); len(frames) != 2 {
		t.Fatalf("a repeated callback published again: %+v", frames)
	}
	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate after an abandoned handoff: %v", err)
	}
}

func TestShutdownJoinsAWaitingRestart(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rig := newRestartRig(t)
		release := rig.holdWork()
		defer release()
		if err := rig.app.RestartToUpdate(); err != nil {
			t.Fatalf("RestartToUpdate: %v", err)
		}
		synctest.Wait()
		if frames := rig.snapshot(); !equalPhases(frames, restartPhaseWaiting) {
			t.Fatalf("frames = %+v, want the restart waiting", frames)
		}
		rig.app.restartUpdate.mu.Lock()
		done := rig.app.restartUpdate.waitDone
		rig.app.restartUpdate.mu.Unlock()

		if err := rig.app.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		select {
		case <-done:
		default:
			t.Fatal("Shutdown returned while the restart was still waiting")
		}
		release()
		// Every goroutine of the bubble has ended or blocks, so the wait
		// goroutine has finished whatever it does after its wait.
		synctest.Wait()
		if n := rig.handoff.restartCount(); n != 0 {
			t.Fatalf("a restart ended by shutdown handed off %d times", n)
		}
		for _, frame := range rig.snapshot() {
			if frame.Phase == restartPhaseCanceled || frame.Phase == restartPhaseFailed {
				t.Fatalf("shutdown published %+v", frame)
			}
		}
	})
}

// TestRestartToUpdateAnnouncesEachWaitingReasonOnce: the wait loop starts
// from the reason RestartToUpdate already published, so its first check of
// the same running work adds no second frame.
func TestRestartToUpdateAnnouncesEachWaitingReasonOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rig := newRestartRig(t)
		release := rig.holdWork()
		if err := rig.app.RestartToUpdate(); err != nil {
			release()
			t.Fatalf("RestartToUpdate: %v", err)
		}
		// The wait goroutine has made its first check and sleeps to the next.
		synctest.Wait()
		release()
		// Advances the bubble's fake clock to the wait's next 1 s poll; a
		// release wakes nothing, so no barrier stands in for the poll.
		time.Sleep(time.Second)
		synctest.Wait()
		if frames := rig.snapshot(); !equalPhases(frames, restartPhaseWaiting, restartPhaseRestarting) {
			t.Fatalf("frames = %+v, want one waiting frame then restarting", frames)
		}
	})
}

func TestGetUpdaterStatusMirrorsEmittedPhasesAndRestartState(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)

	rig.app.updater.ForwardFrameworkEvent(updater.EventDownloadProgress, updater.Progress{Written: 512, Total: 2048})
	st, err := rig.app.GetUpdaterStatus()
	if err != nil {
		t.Fatalf("GetUpdaterStatus(progress): %v", err)
	}
	if st.Phase != "downloading" || st.Written != 512 || st.Total != 2048 {
		t.Fatalf("progress status = %+v, want downloading 512/2048", st)
	}

	rig.app.updater.ForwardFrameworkEvent(updater.EventUpdateReady, &updater.Release{Version: "1.1.0"})
	st, err = rig.app.GetUpdaterStatus()
	if err != nil {
		t.Fatalf("GetUpdaterStatus(ready): %v", err)
	}
	if st.Phase != "ready" {
		t.Fatalf("ready status = %+v, want phase=ready", st)
	}

	release := rig.holdWork()
	if err := rig.app.RestartToUpdate(); err != nil {
		release()
		t.Fatalf("RestartToUpdate: %v", err)
	}
	rig.await(restartPhaseWaiting)
	st, err = rig.app.GetUpdaterStatus()
	if err != nil {
		release()
		t.Fatalf("GetUpdaterStatus(waiting): %v", err)
	}
	if st.Phase != "ready" || st.RestartPhase != restartPhaseWaiting || st.WaitingFor == "" {
		release()
		t.Fatalf("waiting status = %+v, want phase=ready restartPhase=waiting non-empty waitingFor", st)
	}

	if err := rig.app.CancelRestartToUpdate(); err != nil {
		release()
		t.Fatalf("CancelRestartToUpdate: %v", err)
	}
	rig.await(restartPhaseCanceled)
	release()
	st, err = rig.app.GetUpdaterStatus()
	if err != nil {
		t.Fatalf("GetUpdaterStatus(canceled): %v", err)
	}
	if st.RestartPhase != restartPhaseCanceled {
		t.Fatalf("canceled status = %+v, want restartPhase=canceled", st)
	}

	rig.app.updater.ForwardFrameworkEvent(updater.EventError, updater.ErrorInfo{
		Stage:   updater.StageVerify,
		Message: "checksum mismatch",
	})
	st, err = rig.app.GetUpdaterStatus()
	if err != nil {
		t.Fatalf("GetUpdaterStatus(error): %v", err)
	}
	if st.Phase != "error" || st.ErrorStage != string(updater.StageVerify) || st.ErrorMessage != "checksum mismatch" {
		t.Fatalf("error status = %+v, want error verify/checksum mismatch", st)
	}
}

// RestartToUpdate claims the flow before it asks whether a release is
// ready, so a download starting while it asks is refused, and a download
// that already started refuses the claim: no download replaces the release
// a claimed restart installs. A refused restart leaves the claim, the
// restart status and the target as it found them.
func TestNoDownloadSlipsPastARestartClaim(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	var startErr error
	rig.handoff.onReady = func() { startErr = rig.app.beginDownloadStart() }
	release := rig.holdWork()
	defer release()
	if err := rig.app.RestartToUpdate(); err != nil {
		t.Fatalf("RestartToUpdate: %v", err)
	}
	if !errors.Is(startErr, ErrUpdateBusy) {
		t.Fatalf("a download starting while the restart asked for its release = %v, want ErrUpdateBusy", startErr)
	}
	rig.await(restartPhaseWaiting)
	if err := rig.app.DownloadUpdate("v1.1.0"); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("DownloadUpdate while the restart waits = %v, want ErrUpdateBusy", err)
	}
	if err := rig.app.CancelRestartToUpdate(); err != nil {
		t.Fatalf("CancelRestartToUpdate: %v", err)
	}
	rig.await(restartPhaseCanceled)

	// A download that is starting refuses the claim.
	rig.handoff.onReady = nil
	if err := rig.app.beginDownloadStart(); err != nil {
		t.Fatalf("beginDownloadStart: %v", err)
	}
	if err := rig.app.RestartToUpdate(); !errors.Is(err, ErrUpdateBusy) {
		t.Fatalf("RestartToUpdate while a download starts = %v, want ErrUpdateBusy", err)
	}
	rig.app.endDownloadStart()

	// A restart refused for want of a release puts back what it found.
	rig.handoff.readyErr = ErrUpdateNotReady
	rig.app.restartUpdate.mu.Lock()
	rig.app.restartUpdate.target = "v1.1.0"
	rig.app.restartUpdate.mu.Unlock()
	if err := rig.app.RestartToUpdate(); !errors.Is(err, ErrUpdateNotReady) {
		t.Fatalf("RestartToUpdate without a release = %v, want ErrUpdateNotReady", err)
	}
	if rig.app.updateFlowActive() {
		t.Fatal("a refused restart kept the claim")
	}
	r := rig.app.restartSnapshot()
	if r.target != "v1.1.0" || r.last.Phase != restartPhaseCanceled {
		t.Fatalf("a refused restart left target %q and status %+v, want them as they were", r.target, r.last)
	}
}

// A cancel and the end of a request's download decide in one locked
// transition: a cancel that wins the lock ends the flow canceled even when
// the download failed, and one that comes after finds no flow and changes
// nothing.
func TestACancelRacingTheDownloadsEndEndsCanceled(t *testing.T) {
	t.Parallel()
	rig := newRestartRig(t)
	claim, err := rig.app.claimUpdateFlow("v1.1.0", true)
	if err != nil {
		t.Fatalf("claimUpdateFlow: %v", err)
	}
	// The download ends while the cancel holds the lock.
	rig.app.restartUpdate.mu.Lock()
	ended := make(chan struct{})
	go func() {
		rig.app.restartAfterDownload(claim.ctx, claim.cancel, claim.done, false)
		close(ended)
	}()
	rig.app.restartUpdate.canceled = true
	rig.app.restartUpdate.cancel()
	rig.app.restartUpdate.mu.Unlock()
	<-ended
	if frames := rig.snapshot(); !equalPhases(frames, restartPhaseCanceled) {
		t.Fatalf("frames = %v, want one canceled", phasesOf(frames))
	}
	if rig.app.updateFlowActive() {
		t.Fatal("the canceled flow kept the claim")
	}

	// The download ends first: the flow is over before the cancel arrives.
	claim, err = rig.app.claimUpdateFlow("v1.1.0", true)
	if err != nil {
		t.Fatalf("claimUpdateFlow: %v", err)
	}
	rig.app.restartAfterDownload(claim.ctx, claim.cancel, claim.done, false)
	if err := rig.app.CancelRestartToUpdate(); err != nil {
		t.Fatalf("CancelRestartToUpdate after the flow ended = %v", err)
	}
	if frames := rig.snapshot(); !equalPhases(frames, restartPhaseCanceled) {
		t.Fatalf("a cancel after the flow ended published %v", phasesOf(frames))
	}
}
