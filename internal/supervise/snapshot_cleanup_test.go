package supervise

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/startupprogress"
)

// cleanupSteps is UpdateSteps over a record on disk, whose trial ends as
// outcome and whose cleanup steps fail while their error is set.
type cleanupSteps struct {
	t      *testing.T
	layout Layout
	// snapshot and trial are the results of those steps; zero succeeds.
	snapshot, trial, restore UpdateOutcome
	discard                  error
	save, remove             error
	calls                    []string
}

func newCleanupSteps(t *testing.T) *cleanupSteps {
	return &cleanupSteps{t: t, layout: testLayout(t)}
}

func outcomeOr(outcome, otherwise UpdateOutcome) (UpdateEvent, error) {
	if outcome == "" {
		outcome = otherwise
	}
	return UpdateEvent{Type: UpdateEventResult, Outcome: outcome, Reason: "scripted"}, nil
}

func (s *cleanupSteps) Save(state State) error {
	if s.save != nil {
		return s.save
	}
	return SaveState(s.layout, state)
}

func (s *cleanupSteps) RemoveRecord() error {
	s.calls = append(s.calls, "remove-record")
	if s.remove != nil {
		return s.remove
	}
	return os.Remove(s.layout.StatePath())
}

func (s *cleanupSteps) Snapshot(context.Context, func(startupprogress.Progress)) (UpdateEvent, error) {
	return outcomeOr(s.snapshot, UpdateOutcomeOK)
}

func (s *cleanupSteps) Trial(context.Context, string, int, func(startupprogress.Progress)) (UpdateEvent, error) {
	return outcomeOr(s.trial, UpdateOutcomePrepared)
}

func (s *cleanupSteps) Restore(context.Context, string, func(startupprogress.Progress)) (UpdateEvent, error) {
	return outcomeOr(s.restore, UpdateOutcomeOK)
}

func (s *cleanupSteps) Discard(_ context.Context, staged bool, _ func(startupprogress.Progress)) (UpdateEvent, error) {
	// A process that dies here leaves the record as it is now.
	if state, found := s.record(); !found || !state.Update.Settled() || !state.Update.SnapshotPending {
		s.t.Errorf("discarding while the record on disk is %+v (found %t), want it settled with its snapshot pending", state.Update, found)
	}
	call := "discard"
	if staged {
		call += " staged"
	}
	s.calls = append(s.calls, call)
	if s.discard != nil {
		return UpdateEvent{}, s.discard
	}
	return outcomeOr("", UpdateOutcomeOK)
}

func (s *cleanupSteps) RemoveStaged(context.Context) error { return nil }
func (s *cleanupSteps) Publish(context.Context) error {
	s.calls = append(s.calls, "publish")
	return nil
}

func (s *cleanupSteps) record() (State, bool) {
	s.t.Helper()
	state, found, err := LoadState(s.layout)
	if err != nil {
		s.t.Fatal(err)
	}
	return state, found
}

func (s *cleanupSteps) wantCalls(want ...string) {
	s.t.Helper()
	if !slices.Equal(s.calls, want) {
		s.t.Fatalf("calls = %q, want %q", s.calls, want)
	}
	s.calls = nil
}

func (s *cleanupSteps) run() UpdateRun {
	return UpdateRun{
		Steps: s, MemoryPath: filepath.Join(s.layout.Root(), "failed-trial.json"),
		LogName: "test log", Logf: s.t.Logf,
	}
}

// begin saves a pending update, or migration, of 1.0.0.
func (s *cleanupSteps) begin(migration bool) State {
	s.t.Helper()
	state, err := Adopt("1.0.0")
	if err == nil && migration {
		state, err = state.BeginMigration("u1", time.UnixMilli(1))
	} else if err == nil {
		state, err = state.Begin("u1", "2.0.0", time.UnixMilli(1))
	}
	if err == nil {
		err = SaveState(s.layout, state)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	return state
}

var errDiscard = errors.New("wsl.exe exited")

// settlements are the ways an update or migration settles.
var settlements = []struct {
	state  UpdateState
	script func(*cleanupSteps)
}{
	{UpdateCommitted, func(*cleanupSteps) {}},
	{UpdateRolledBack, func(s *cleanupSteps) { s.trial = UpdateOutcomeRolledBack }},
	{UpdateFailed, func(s *cleanupSteps) { s.snapshot = UpdateOutcomeRefused }},
}

// A migration's record outlives it until its snapshot is confirmed gone, and
// what the launch does does not wait for that.
func TestAMigrationKeepsItsRecordUntilItsSnapshotIsGone(t *testing.T) {
	for _, tc := range settlements {
		t.Run(string(tc.state), func(t *testing.T) {
			s := newCleanupSteps(t)
			tc.script(s)
			s.discard = errDiscard
			end, err := s.run().Apply(t.Context(), s.begin(true))
			if err != nil || end.State != tc.state {
				t.Fatalf("Apply = %+v, %v", end, err)
			}
			if page := s.run().FinishMigration("u1", end, err); page.Launch != (tc.state == UpdateCommitted) {
				t.Fatalf("the launch after the migration = %+v", page)
			}
			s.wantCalls("discard")

			recoverIt := func(kept bool, calls ...string) {
				t.Helper()
				state, found := s.record()
				if !found || state.Update.State != tc.state {
					t.Fatalf("record = %+v, %t", state.Update, found)
				}
				if resume, err := s.run().RecoverMigration(t.Context(), state); resume || err != nil {
					t.Fatalf("RecoverMigration = %t, %v", resume, err)
				}
				s.wantCalls(calls...)
				if _, found := s.record(); found != kept {
					t.Fatalf("record kept = %t, want %t", found, kept)
				}
			}
			recoverIt(true, "discard")
			// The snapshot goes but the record cannot be removed.
			s.discard, s.remove = nil, errors.New("access denied")
			recoverIt(true, "discard", "remove-record")
			s.remove = nil
			recoverIt(false, "discard", "remove-record")
		})
	}
}

func TestAMigrationInterruptedBeforeItsTrialKeepsItsRecordToo(t *testing.T) {
	s := newCleanupSteps(t)
	s.discard = errDiscard
	if resume, err := s.run().RecoverMigration(t.Context(), s.begin(true)); resume || err != nil {
		t.Fatalf("RecoverMigration = %t, %v", resume, err)
	}
	state, found := s.record()
	if !found || state.Update.State != UpdateFailed {
		t.Fatalf("record = %+v, %t; want it settled and kept", state.Update, found)
	}
	s.discard = nil
	if resume, err := s.run().RecoverMigration(t.Context(), state); resume || err != nil {
		t.Fatalf("RecoverMigration = %t, %v", resume, err)
	}
	s.wantCalls("discard", "discard", "remove-record")
	if _, found := s.record(); found {
		t.Fatal("the record outlived its snapshot")
	}
}

// A restore that failed leaves the update pending with its only backup.
func TestAnUnrestoredUpdateKeepsItsSnapshot(t *testing.T) {
	for _, migration := range []bool{false, true} {
		s := newCleanupSteps(t)
		s.trial, s.restore = UpdateOutcomeFailed, UpdateOutcomeFailed
		end, err := s.run().Apply(t.Context(), s.begin(migration))
		if err != nil || end.Settled() {
			t.Fatalf("Apply = %+v, %v", end, err)
		}
		state, _ := s.record()
		if got := s.run().CleanUp(t.Context(), state); got.Update.State != UpdatePending {
			t.Fatalf("CleanUp settled the update: %+v", got.Update)
		}
		s.wantCalls()
	}
}

// An update's record remembers a snapshot that could not be discarded, also
// once its outcome is reported, until a later launch confirms it is gone.
func TestAnUpdateRetriesItsSnapshotsDiscardUntilItIsGone(t *testing.T) {
	for _, tc := range settlements {
		t.Run(string(tc.state), func(t *testing.T) {
			s := newCleanupSteps(t)
			tc.script(s)
			s.discard = errDiscard
			if end, err := s.run().Apply(t.Context(), s.begin(false)); err != nil || end.State != tc.state {
				t.Fatalf("Apply = %+v, %v", end, err)
			}
			if tc.state == UpdateCommitted {
				s.wantCalls("discard staged", "publish")
			} else {
				s.wantCalls("discard")
			}

			// launch is one launch's cleanup from the record on disk.
			launch := func(pending bool, calls ...string) State {
				t.Helper()
				before, _ := s.record()
				state := s.run().CleanUp(t.Context(), before)
				s.wantCalls(calls...)
				s.save = nil
				after, _ := s.record()
				if after.Update.SnapshotPending != pending || *state.Update != *after.Update {
					t.Fatalf("returned %+v over the record %+v, want both pending=%t", state.Update, after.Update, pending)
				}
				after.Update.SnapshotPending = before.Update.SnapshotPending
				if *after.Update != *before.Update {
					t.Fatalf("the cleanup changed the record from %+v to %+v", before.Update, after.Update)
				}
				return state
			}
			// The launch that reports the outcome still cannot discard.
			reported, err := s.run().MarkReported(launch(true, "discard"))
			if err != nil || !reported.Update.Reported || !reported.Update.SnapshotPending {
				t.Fatalf("MarkReported = %+v, %v", reported.Update, err)
			}
			launch(true, "discard")
			// The snapshot goes but the record cannot say so.
			s.discard, s.save = nil, errors.New("disk full")
			launch(true, "discard")
			launch(false, "discard")
			launch(false)
		})
	}
}

// A commit that is repeated, because its publish was interrupted, discards
// once.
func TestARepeatedCommitDoesNotDiscardAgain(t *testing.T) {
	s := newCleanupSteps(t)
	if _, err := s.run().Apply(t.Context(), s.begin(false)); err != nil {
		t.Fatal(err)
	}
	state, _ := s.record()
	if _, err := s.run().Apply(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	s.wantCalls("discard staged", "publish", "publish")
}

func TestAPendingRecordCannotOweASnapshotDiscard(t *testing.T) {
	s := newCleanupSteps(t)
	state := s.begin(false)
	settled, err := state.SettleWithSnapshot(UpdateFailed, "r", time.UnixMilli(2))
	if err != nil || !settled.Update.SnapshotPending || state.Update.SnapshotPending {
		t.Fatalf("SettleWithSnapshot = %+v, %v over %+v", settled.Update, err, state.Update)
	}
	if done := settled.SnapshotDiscarded(); done.Update.SnapshotPending || !settled.Update.SnapshotPending {
		t.Fatalf("SnapshotDiscarded = %+v over %+v", done.Update, settled.Update)
	}
	state.Update.SnapshotPending = true
	if err := state.Validate(); err == nil {
		t.Fatal("a pending record with a snapshot to discard is valid")
	}
}

// Only the snapshot the update took, or a copy nobody finished, is removed.
func TestDiscardSnapshotRemovesOnlyWhatTheUpdateOwns(t *testing.T) {
	for _, tc := range []struct {
		name string
		left func(t *testing.T, layout Layout, dataDir string)
		err  bool
		gone bool
		is   error
	}{
		{name: "no layout", left: func(*testing.T, Layout, string) {}, gone: true},
		{name: "its own", left: takeFor("u1"), gone: true},
		{name: "a later update's", left: takeFor("u2")},
		{name: "a copy without a manifest", left: func(t *testing.T, layout Layout, _ string) {
			writeFile(t, filepath.Join(layout.SnapshotDir(), DatabaseFiles()[0]), "half")
		}, gone: true},
		{name: "an unreadable manifest", left: func(t *testing.T, layout Layout, _ string) {
			writeFile(t, filepath.Join(layout.SnapshotDir(), snapshotManifest), "{")
		}, err: true},
		{name: "one a restore needs", left: func(t *testing.T, layout Layout, dataDir string) {
			takeFor("u1")(t, layout, dataDir)
			writeFile(t, layout.MarkerPath(), `{"updateId":"u1","dataDir":`+quote(dataDir)+`,"reason":"x","writtenAtMs":1}`)
		}, err: true, is: errRestoreUnfinished},
		{name: "one an unreadable marker may need", left: func(t *testing.T, layout Layout, dataDir string) {
			takeFor("u1")(t, layout, dataDir)
			writeFile(t, layout.MarkerPath(), "{")
		}, err: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			layout, err := NewAppUpdateLayout(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			writeDatabase(t, dataDir, "live")
			tc.left(t, layout, dataDir)
			err = DiscardSnapshot(layout, "u1")
			if (err != nil) != tc.err || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Fatalf("DiscardSnapshot = %v", err)
			}
			if got := absent(t, layout.SnapshotDir()); got != tc.gone {
				t.Fatalf("snapshot gone = %t, want %t", got, tc.gone)
			}
		})
	}
}

func takeFor(id string) func(*testing.T, Layout, string) {
	return func(t *testing.T, layout Layout, dataDir string) {
		t.Helper()
		if _, err := TakeSnapshot(layout, dataDir, time.Unix(0, 0), SnapshotOptions{UpdateID: id}); err != nil {
			t.Fatal(err)
		}
	}
}
