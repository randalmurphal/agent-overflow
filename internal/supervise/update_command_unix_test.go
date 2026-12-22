//go:build !windows

package supervise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/testutil/waitfor"
)

// commandRig is a data root plus a scripted trial, for the WSL-side update
// commands.
type commandRig struct {
	*trialRig
	dataDir string
	layout  Layout
	out     *lockedBuffer
}

type lockedBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	failOn string
	failed bool
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failed || (b.failOn != "" && bytes.Contains(p, []byte(b.failOn))) {
		b.failed = true
		return 0, syscall.EPIPE
	}
	return b.buf.Write(p)
}

func (b *lockedBuffer) events(t *testing.T) []UpdateEvent {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var events []UpdateEvent
	for _, line := range strings.Split(b.buf.String(), "\n") {
		event, ok, err := ParseUpdateEvent(line)
		if err != nil {
			t.Fatalf("ParseUpdateEvent(%q): %v", line, err)
		}
		if ok {
			events = append(events, event)
		}
	}
	return events
}

func (b *lockedBuffer) details(t *testing.T) string {
	var details []string
	for _, event := range b.events(t) {
		if event.Progress != nil {
			details = append(details, event.Progress.Detail)
		}
	}
	return strings.Join(details, "\n")
}

func newCommandRig(t *testing.T) *commandRig {
	t.Helper()
	tr := newTrialRig(t)
	dataDir := filepath.Dir(tr.db)
	return &commandRig{trialRig: tr, dataDir: dataDir, layout: appLayout(t, dataDir), out: &lockedBuffer{}}
}

// flockAcquire is the lock seam over a real flock on <dataDir>/backend.lock.
func flockAcquire(t *testing.T, dataDir string) func(context.Context, time.Duration) (*os.File, func(), error) {
	return func(ctx context.Context, wait time.Duration) (*os.File, func(), error) {
		file, err := os.OpenFile(filepath.Join(dataDir, "backend.lock"), os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, nil, err
		}
		// It waits as the production acquire does: a stopped trial's
		// descendant can hold the inherited descriptor for a moment after
		// the trial is reaped, between its fork and its exec.
		deadline := time.Now().Add(wait)
		for {
			err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				return file, func() { unlockAndClose(t, file) }, nil
			}
			if !time.Now().Before(deadline) {
				if err := file.Close(); err != nil {
					t.Errorf("close file: %v", err)
				}
				return nil, nil, err
			}
			select {
			case <-ctx.Done():
				if err := file.Close(); err != nil {
					t.Errorf("close file: %v", err)
				}
				return nil, nil, ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}

// holdDescriptorCopy starts a process that keeps a copy of file's descriptor
// until the test ends.
func holdDescriptorCopy(t *testing.T, file *os.File) {
	t.Helper()
	holder := exec.Command("sleep", "60")
	holder.ExtraFiles = []*os.File{file}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := holder.Process.Kill(); err != nil {
			t.Errorf("stop the descriptor holder: %v", err)
		}
		var exit *exec.ExitError
		if err := holder.Wait(); !errors.As(err, &exit) {
			t.Errorf("reap the descriptor holder: %v", err)
		}
	})
}

func (r *commandRig) command(id string) UpdateCommand {
	return UpdateCommand{
		DataDir: r.dataDir, UpdateID: id, Out: r.out,
		AcquireLock: flockAcquire(r.t, r.dataDir),
	}
}

func (r *commandRig) trialOptions(behavior string, attempt int) TrialRunOptions {
	cfg := r.config(r.script(helloProgress, behavior))
	return TrialRunOptions{
		Binary: cfg.Binary, Args: cfg.Args, Env: cfg.Env, TargetVersion: "2.0.0", Attempt: attempt,
		Rule: cfg.Rule, StopTimeout: cfg.StopTimeout,
	}
}

func (r *commandRig) database(t *testing.T) string {
	t.Helper()
	return readFile(t, r.db)
}

const (
	trialWritesAndPrepares = `printf 'migrated' > "$DB"
progress store.migrate "Applying migration 1 of 1"
printf '{"type":"prepared"}\n' >&4
serve_until_stopped`
	trialWritesAndCrashes = `printf 'half-migrated' > "$DB"
progress store.migrate "Applying migration 1 of 1"
exit 3`
)

func TestSnapshotCommandBacksUpUnderTheLock(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	writeFile(t, r.db, "live")
	cmd := r.command("u1")
	acquire := cmd.AcquireLock
	// Another process holds a copy of the lock's descriptor, as a fork
	// anywhere in the process does until its exec. Releasing the lock must
	// not wait for that copy to close.
	cmd.AcquireLock = func(ctx context.Context, wait time.Duration) (*os.File, func(), error) {
		lock, release, err := acquire(ctx, wait)
		if err == nil {
			holdDescriptorCopy(t, lock)
		}
		return lock, release, err
	}
	result := cmd.Snapshot(context.Background(), nil)
	if result.Type != UpdateEventResult || result.Outcome != UpdateOutcomeOK {
		t.Fatalf("result = %+v", result)
	}
	snapshot, found, err := ReadSnapshot(r.layout)
	if err != nil || !found || snapshot.UpdateID != "u1" || len(snapshot.Live) != 3 {
		t.Fatalf("snapshot = %+v %v %v", snapshot, found, err)
	}
	// Reports coalesce behind a slow reader, so only the last is certain.
	if details := r.out.details(t); !strings.HasSuffix(details, "Backing up the database: 1 MB of 1 MB") {
		t.Fatalf("progress %q does not end with the copy", details)
	}
	if !lockable(t, filepath.Join(r.dataDir, "backend.lock")) {
		t.Fatal("the command kept the lock")
	}
}

// TestSnapshotCommandReportsTheSchemaItBacksUp: the snapshot reads the
// database's migration version under the lock, before it copies, and
// reports it whether the copy finished or was refused. A version it cannot
// read is logged and reported as none.
func TestSnapshotCommandReportsTheSchemaItBacksUp(t *testing.T) {
	t.Parallel()
	schemaUnderTheLock := func(r *commandRig, version int, err error) func() (int, error) {
		return func() (int, error) {
			if lockable(t, filepath.Join(r.dataDir, "backend.lock")) {
				t.Error("the schema version was read without the lock")
			}
			if present, _ := SnapshotPresent(r.layout); present {
				t.Error("the schema version was read after the copy")
			}
			return version, err
		}
	}
	t.Run("backed up", func(t *testing.T) {
		r := newCommandRig(t)
		writeFile(t, r.db, "live")
		cmd := r.command("u1")
		cmd.SchemaVersion = schemaUnderTheLock(r, 118, nil)
		if result := cmd.Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK || result.Schema != 118 {
			t.Fatalf("result = %+v, want ok with schema 118", result)
		}
	})
	t.Run("refused for space", func(t *testing.T) {
		r := newCommandRig(t)
		writeFile(t, r.db, "live")
		cmd := r.command("u1")
		cmd.ReadSpace = freeSpace(1)
		cmd.SchemaVersion = schemaUnderTheLock(r, 118, nil)
		if result := cmd.Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeRefused || result.Schema != 118 {
			t.Fatalf("result = %+v, want refused with schema 118", result)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		r := newCommandRig(t)
		writeFile(t, r.db, "live")
		var logged []string
		cmd := r.command("u1")
		cmd.SchemaVersion = schemaUnderTheLock(r, 0, errors.New("file is not a database"))
		cmd.Log = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
		if result := cmd.Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK || result.Schema != 0 {
			t.Fatalf("result = %+v, want ok without a schema", result)
		}
		if joined := strings.Join(logged, "\n"); !strings.Contains(joined, "read the database's schema version: file is not a database") {
			t.Fatalf("log = %q", joined)
		}
	})
}

func TestSnapshotCommandRefusesWithoutChangingAnything(t *testing.T) {
	t.Parallel()
	t.Run("lock held", func(t *testing.T) {
		r := newCommandRig(t)
		writeFile(t, r.db, "live")
		cmd := r.command("u1")
		cmd.AcquireLock = func(context.Context, time.Duration) (*os.File, func(), error) {
			return nil, nil, errors.New("another Agent Overflow backend already holds backend.lock")
		}
		result := cmd.Snapshot(context.Background(), nil)
		if result.Outcome != UpdateOutcomeRefused || !strings.Contains(result.Reason, "still in use") {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("no space", func(t *testing.T) {
		r := newCommandRig(t)
		writeFile(t, r.db, "live")
		cmd := r.command("u1")
		cmd.ReadSpace = freeSpace(1)
		result := cmd.Snapshot(context.Background(), nil)
		if result.Outcome != UpdateOutcomeRefused || !strings.Contains(result.Reason, "Free at least") {
			t.Fatalf("result = %+v", result)
		}
		if present, _ := SnapshotPresent(r.layout); present {
			t.Fatal("a refused snapshot left a manifest")
		}
	})
	t.Run("host drive short", func(t *testing.T) {
		r := newCommandRig(t)
		writeFile(t, r.db, "live")
		host := HostDisk{Free: 1}
		result := r.command("u1").Snapshot(context.Background(), &host)
		if result.Outcome != UpdateOutcomeRefused || !strings.Contains(result.Reason, hostDiskDescription) {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("host drive full under a disk with unused blocks", func(t *testing.T) {
		r := newCommandRig(t)
		writeFile(t, r.db, "live")
		host := HostDisk{Free: 1, Allocated: 2 << 30}
		cmd := r.command("u1")
		cmd.ReadSpace = diskSpace(SnapshotSpaceNeeded(4), 1<<30)
		if result := cmd.Snapshot(context.Background(), &host); result.Outcome != UpdateOutcomeOK {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("serve update pending", func(t *testing.T) {
		r := newCommandRig(t)
		writeFile(t, r.db, "live")
		serve, err := NewLayout(r.dataDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := SaveState(serve, pendingState(t, "serve-u")); err != nil {
			t.Fatal(err)
		}
		result := r.command("u1").Snapshot(context.Background(), nil)
		if result.Outcome != UpdateOutcomeRefused || !strings.Contains(result.Reason, "serve-u") {
			t.Fatalf("result = %+v", result)
		}
	})
}

// The space command runs while the version being replaced still holds the
// data root, so it must answer without the lock and change nothing.
func TestSpaceCommandAnswersWithoutTheLock(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	cmd := r.command("u1")
	cmd.AcquireLock = func(context.Context, time.Duration) (*os.File, func(), error) {
		t.Fatal("the space command took the lock")
		return nil, nil, nil
	}
	if result := cmd.Space(nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("no database = %+v, want the snapshot step to refuse it", result)
	}
	writeFile(t, r.db, strings.Repeat("x", 4000))
	cmd.ReadSpace = freeSpace(SnapshotSpaceNeeded(4000) - 1)
	result := cmd.Space(nil)
	if result.Outcome != UpdateOutcomeRefused || !strings.Contains(result.Reason, "Free at least 1 MB") {
		t.Fatalf("short disk = %+v", result)
	}
	cmd.ReadSpace = freeSpace(SnapshotSpaceNeeded(4000))
	host := HostDisk{Free: 1}
	if result := cmd.Space(&host); result.Outcome != UpdateOutcomeRefused || !strings.Contains(result.Reason, hostDiskDescription) {
		t.Fatalf("short host drive = %+v", result)
	}
	host.Allocated = 1 << 30
	cmd.ReadSpace = diskSpace(SnapshotSpaceNeeded(4000), 0)
	if result := cmd.Space(&host); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("full host drive under a disk with unused blocks = %+v", result)
	}
	cmd.ReadSpace = freeSpace(SnapshotSpaceNeeded(4000))
	if result := cmd.Space(nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("enough room = %+v", result)
	}
	if present, _ := SnapshotPresent(r.layout); present {
		t.Fatal("the space command wrote a snapshot")
	}
}

func TestTrialRunCommandPreparesAndKeepsTheTrialsDatabase(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	writeFile(t, r.db, "live")
	if result := r.command("u1").Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("snapshot = %+v", result)
	}
	result := r.command("u1").TrialRun(context.Background(), r.trialOptions(trialWritesAndPrepares, 1))
	if result.Outcome != UpdateOutcomePrepared {
		t.Fatalf("result = %+v", result)
	}
	if got := r.database(t); got != "migrated" {
		t.Fatalf("database = %q, want the trial's", got)
	}
	if present, _ := SnapshotPresent(r.layout); !present {
		t.Fatal("the snapshot was dropped before the caller committed")
	}
	if details := r.out.details(t); !strings.HasSuffix(details, "Stopping the trial") {
		t.Fatalf("progress %q does not end with the stop", details)
	}
	if !strings.Contains(r.read("log"), "stopped") {
		t.Fatal("the trial was not stopped")
	}
}

func TestTrialRunCommandRestoresTheSnapshotWhenTheTrialFails(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	writeFile(t, r.db, "live")
	if result := r.command("u1").Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("snapshot = %+v", result)
	}
	result := r.command("u1").TrialRun(context.Background(), r.trialOptions(trialWritesAndCrashes, 1))
	// The result names the trial's last step, which the restore's report
	// may have replaced before the trial's was delivered.
	if result.Outcome != UpdateOutcomeRolledBack || !strings.Contains(result.Reason, "exit status 3") ||
		result.Step != "Applying migration 1 of 1" {
		t.Fatalf("result = %+v", result)
	}
	if got := r.database(t); got != "live" {
		t.Fatalf("database = %q, want the snapshot restored", got)
	}
	if !absent(t, r.layout.MarkerPath()) {
		t.Fatal("the restore left its marker")
	}
	if !strings.Contains(r.out.details(t), "Restoring the database") {
		t.Fatal("the restore reported no progress")
	}
	// The restore's reports say what the command did after the failure,
	// so a remembered failure does not name them as where it stopped.
	for _, event := range r.out.events(t) {
		if p := event.Progress; p != nil && strings.HasPrefix(p.Detail, "Restoring the database") && !RecoveryPhase(p.Phase) {
			t.Fatalf("the restore reports phase %q, which RecoveryPhase does not know", p.Phase)
		}
	}
}

func TestTrialRunCommandStopsOnADatabaseChangedSinceTheSnapshot(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	writeFile(t, r.db, "live")
	if result := r.command("u1").Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("snapshot = %+v", result)
	}
	// A backend started by hand between the two commands wrote to it.
	writeFile(t, r.db, "written in the gap")
	for _, attempt := range []int{1, 2} {
		result := r.command("u1").TrialRun(context.Background(), r.trialOptions(trialWritesAndPrepares, attempt))
		if result.Outcome != UpdateOutcomeChanged || !strings.Contains(result.Reason, "changed after it was backed up") {
			t.Fatalf("attempt %d = %+v", attempt, result)
		}
	}
	if got := r.database(t); got != "written in the gap" {
		t.Fatalf("database = %q, want the gap's work kept", got)
	}
	if r.read("activate") != "" {
		t.Fatal("a trial ran on a database the snapshot does not match")
	}
}

// interruptAttempt runs attempt 1 until its output closes mid-migration,
// the way a launcher that dies takes its WSL command's pipe with it. The
// trial leaves "half-migrated".
func interruptAttempt(t *testing.T, r *commandRig) {
	t.Helper()
	r.out.failOn = "store.migrate"
	opts := r.trialOptions(`printf 'half-migrated' > "$DB"
progress store.migrate "Applying migration 1 of 9"
serve_until_stopped`, 1)
	if result := r.command("u1").TrialRun(context.Background(), opts); result.Outcome != UpdateOutcomeFailed {
		t.Fatalf("interrupted attempt = %+v", result)
	}
	r.out = &lockedBuffer{}
}

func activations(r *commandRig) int {
	return strings.Count(r.read("activate"), "\n")
}

// Every attempt compares the live database with what the update last left
// it: a retry after an interrupted trial runs on that trial's database, and
// anything else that wrote since is another backend's work.
func TestTrialRunCommandChecksEachRetryAgainstWhatTheLastAttemptLeft(t *testing.T) {
	t.Parallel()
	snapshotted := func(t *testing.T) *commandRig {
		r := newCommandRig(t)
		writeFile(t, r.db, "live")
		if result := r.command("u1").Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK {
			t.Fatalf("snapshot = %+v", result)
		}
		return r
	}
	t.Run("unchanged since an interrupted attempt", func(t *testing.T) {
		r := snapshotted(t)
		interruptAttempt(t, r)
		result := r.command("u1").TrialRun(context.Background(), r.trialOptions(trialWritesAndPrepares, 2))
		if result.Outcome != UpdateOutcomePrepared {
			t.Fatalf("retry = %+v", result)
		}
	})
	t.Run("written since an interrupted attempt", func(t *testing.T) {
		r := snapshotted(t)
		interruptAttempt(t, r)
		before := activations(r)
		writeFile(t, r.db, "another backend's work")
		result := r.command("u1").TrialRun(context.Background(), r.trialOptions(trialWritesAndPrepares, 2))
		if result.Outcome != UpdateOutcomeChanged || !strings.Contains(result.Reason, "interrupted trial left it") {
			t.Fatalf("retry = %+v", result)
		}
		if got := r.database(t); got != "another backend's work" {
			t.Fatalf("database = %q, want the other backend's work kept", got)
		}
		if activations(r) != before {
			t.Fatal("a trial ran on a database another backend changed")
		}
		if present, _ := SnapshotPresent(r.layout); !present {
			t.Fatal("the snapshot is gone")
		}
	})
	// A launcher that died before it recorded the commit retries a trial
	// that prepared; a rolled-back trial is retried the same way.
	for _, tc := range []struct {
		name, first  string
		firstOutcome UpdateOutcome
		write        string
	}{
		{"written since a prepared attempt", trialWritesAndPrepares, UpdateOutcomePrepared, "written after the trial prepared"},
		{"written since a rolled-back attempt", trialWritesAndCrashes, UpdateOutcomeRolledBack, "written after the restore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := snapshotted(t)
			if result := r.command("u1").TrialRun(context.Background(), r.trialOptions(tc.first, 1)); result.Outcome != tc.firstOutcome {
				t.Fatalf("attempt 1 = %+v", result)
			}
			r.out = &lockedBuffer{}
			writeFile(t, r.db, tc.write)
			result := r.command("u1").TrialRun(context.Background(), r.trialOptions(trialWritesAndPrepares, 2))
			if result.Outcome != UpdateOutcomeChanged {
				t.Fatalf("retry = %+v", result)
			}
		})
	}
	// The command died with its trial: nothing recorded the end, and the
	// trial's own writes cannot be told from anyone else's. The retry
	// restores the snapshot, which ends the dead attempt, and runs on it.
	t.Run("after an attempt that never recorded its end", func(t *testing.T) {
		r := snapshotted(t)
		interruptAttempt(t, r)
		if err := RecordAttempt(r.layout, r.dataDir, 1, false); err != nil {
			t.Fatal(err)
		}
		writeFile(t, r.db, "the dead trial's last write")
		var logged []string
		cmd := r.command("u1")
		cmd.Log = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
		result := cmd.TrialRun(context.Background(), r.trialOptions(trialRecordsItsStart+trialWritesAndPrepares, 2))
		if result.Outcome != UpdateOutcomePrepared {
			t.Fatalf("retry = %+v", result)
		}
		if got := r.read("seen"); got != "live\n" {
			t.Fatalf("the retry's trial started on %q, want the snapshot", got)
		}
		if !strings.Contains(strings.Join(logged, "\n"), "restoring the database backup before attempt 2") {
			t.Fatalf("log %q does not say the retry restored", logged)
		}
		// The output carries the latest report, and the trial's start can
		// replace the restore's before it is written when the restore is
		// quick, as it is on a RAM temp directory. The restore's report is
		// checked where nothing follows it
		// (TestTrialRunCommandRestoresTheSnapshotWhenTheTrialFails).
		snapshot, _, err := ReadSnapshot(r.layout)
		if err != nil || snapshot.Left == nil || snapshot.Left.Attempt != 2 || !snapshot.Left.Ended {
			t.Fatalf("manifest = %+v, %v; want attempt 2 ended", snapshot.Left, err)
		}
	})
	// A trial that failed and whose restore did not finish leaves the
	// restore marked. The next command finishes it, which ends the
	// attempt, so the retry is checked against the restored database.
	t.Run("after a restore that did not finish", func(t *testing.T) {
		for _, foreign := range []bool{false, true} {
			r := snapshotted(t)
			failRestore(t, r, func() {
				result := r.command("u1").TrialRun(context.Background(), r.trialOptions(trialWritesAndCrashes, 1))
				if result.Outcome != UpdateOutcomeFailed || !strings.Contains(result.Reason, "could not be restored") {
					t.Fatalf("attempt 1 = %+v", result)
				}
			})
			if absent(t, r.layout.MarkerPath()) {
				t.Fatal("the failed restore left no marker")
			}
			if foreign {
				// Another backend finishes the marked restore and writes.
				if err := PrepareDataRoot(r.dataDir, PrepareOptions{}); err != nil {
					t.Fatal(err)
				}
				writeFile(t, r.db, "another backend's work")
			}
			r.out = &lockedBuffer{}
			result := r.command("u1").TrialRun(context.Background(), r.trialOptions(trialRecordsItsStart+trialWritesAndPrepares, 2))
			if foreign {
				if result.Outcome != UpdateOutcomeChanged {
					t.Fatalf("retry after another backend's write = %+v", result)
				}
				continue
			}
			if result.Outcome != UpdateOutcomePrepared {
				t.Fatalf("retry = %+v", result)
			}
			if got := r.read("seen"); got != "live\n" {
				t.Fatalf("the retry's trial started on %q, want the restored snapshot", got)
			}
		}
	})
}

// trialRecordsItsStart prepends a note of the database the trial found.
const trialRecordsItsStart = `cat "$DB" >> "$OBS/seen"
printf '\n' >> "$OBS/seen"
`

// failRestore runs fn while the data directory refuses the restore's
// removal of the live files, the way a full or failing disk would.
func failRestore(t *testing.T, r *commandRig, fn func()) {
	t.Helper()
	if err := os.Chmod(r.dataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chmod(r.dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}()
	fn()
}

func TestTrialRunCommandRequiresThisUpdatesSnapshot(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	writeFile(t, r.db, "live")
	result := r.command("u1").TrialRun(context.Background(), r.trialOptions(trialWritesAndPrepares, 1))
	if result.Outcome != UpdateOutcomeNoSnapshot {
		t.Fatalf("no snapshot = %+v", result)
	}
	if result := r.command("other").Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("snapshot = %+v", result)
	}
	result = r.command("u1").TrialRun(context.Background(), r.trialOptions(trialWritesAndPrepares, 1))
	if result.Outcome != UpdateOutcomeNoSnapshot || !strings.Contains(result.Reason, `"other"`) {
		t.Fatalf("another update's snapshot = %+v", result)
	}
	if got := r.database(t); got != "live" {
		t.Fatalf("database = %q", got)
	}
}

// A supervisor that went away takes the command's output with it. The trial
// stops and nothing is restored: the update's recovery belongs to whoever
// resumes it, and a restore racing that recovery could undo a commit.
func TestTrialRunCommandStopsWithoutRestoringWhenItsOutputCloses(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	writeFile(t, r.db, "live")
	if result := r.command("u1").Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("snapshot = %+v", result)
	}
	r.out.failOn = "store.migrate"
	opts := r.trialOptions(`printf 'half-migrated' > "$DB"
progress store.migrate "Applying migration 1 of 9"
note ready
serve_until_stopped`, 1)
	result := r.command("u1").TrialRun(context.Background(), opts)
	if result.Outcome != UpdateOutcomeFailed || !strings.Contains(result.Reason, "interrupted") {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(r.read("log"), "stopped") {
		t.Fatal("the trial was left running")
	}
	if got := r.database(t); got != "half-migrated" {
		t.Fatalf("database = %q, want it left for recovery", got)
	}
	if present, _ := SnapshotPresent(r.layout); !present {
		t.Fatal("the snapshot recovery needs is gone")
	}
}

func TestRestoreCommandPutsTheSnapshotBackOrFinishesAMarkedOne(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	writeFile(t, r.db, "live")
	if result := r.command("u1").Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("snapshot = %+v", result)
	}
	writeFile(t, r.db, "trial")
	if result := r.command("u1").Restore(context.Background(), "the launcher stopped the trial"); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("restore = %+v", result)
	}
	if got := r.database(t); got != "live" {
		t.Fatalf("database = %q", got)
	}

	// Interrupted mid-restore: the marker is down and the database is gone.
	writeFile(t, r.layout.MarkerPath(), `{"updateId":"u1","dataDir":`+quote(r.dataDir)+`,"reason":"x","writtenAtMs":1}`)
	if err := os.Remove(r.db); err != nil {
		t.Fatal(err)
	}
	if result := r.command("u1").Restore(context.Background(), "again"); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("resumed restore = %+v", result)
	}
	if got := r.database(t); got != "live" || !absent(t, r.layout.MarkerPath()) {
		t.Fatalf("database = %q after the resumed restore", got)
	}
}

func TestDiscardCommandKeepsASnapshotARestoreStillNeeds(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	writeFile(t, r.db, "live")
	if result := r.command("u1").Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("snapshot = %+v", result)
	}
	writeFile(t, r.layout.MarkerPath(), `{"updateId":"u1","dataDir":`+quote(r.dataDir)+`,"reason":"x","writtenAtMs":1}`)
	if result := r.command("u1").Discard(context.Background()); result.Outcome != UpdateOutcomeRefused {
		t.Fatalf("discard under a marker = %+v", result)
	}
	if present, _ := SnapshotPresent(r.layout); !present {
		t.Fatal("the snapshot a restore needs was discarded")
	}
	if err := os.Remove(r.layout.MarkerPath()); err != nil {
		t.Fatal(err)
	}
	if result := r.command("u1").Discard(context.Background()); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("discard = %+v", result)
	}
	if !absent(t, r.layout.SnapshotDir()) {
		t.Fatal("the snapshot survived its discard")
	}
}

// The discard is serialized with every other user of the database by the
// backend lock: it does not wait for it, and without it touches nothing.
func TestDiscardCommandLeavesTheSnapshotWhileABackendHoldsTheLock(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	writeFile(t, r.db, "live")
	if result := r.command("u1").Snapshot(context.Background(), nil); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("snapshot = %+v", result)
	}
	_, release, err := flockAcquire(t, r.dataDir)(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	command := r.command("u1")
	acquire, waits := command.AcquireLock, []time.Duration{}
	command.AcquireLock = func(ctx context.Context, wait time.Duration) (*os.File, func(), error) {
		waits = append(waits, wait)
		return acquire(ctx, wait)
	}
	if result := command.Discard(context.Background()); result.Outcome != UpdateOutcomeRefused || !strings.Contains(result.Reason, "in use") {
		t.Fatalf("discard under a held lock = %+v", result)
	}
	if present, err := SnapshotPresent(r.layout); !present || err != nil {
		t.Fatalf("snapshot present = %t, %v", present, err)
	}
	release()
	if result := command.Discard(context.Background()); result.Outcome != UpdateOutcomeOK || !absent(t, r.layout.SnapshotDir()) {
		t.Fatalf("discard = %+v", result)
	}
	if len(waits) != 2 || waits[0] != 0 || waits[1] != 0 {
		t.Fatalf("waited %v for the lock, want no wait", waits)
	}
	// Released again: the next command gets it at once.
	_, release, err = flockAcquire(t, r.dataDir)(context.Background(), 0)
	if err != nil {
		t.Fatalf("the discard kept the lock: %v", err)
	}
	release()
}

// The discard reports its step before it takes the lock, so the launcher sees
// that it runs.
func TestDiscardCommandReportsItsStepBeforeItsResult(t *testing.T) {
	t.Parallel()
	r := newCommandRig(t)
	command := r.command("u1")
	acquire := command.AcquireLock
	command.AcquireLock = func(ctx context.Context, wait time.Duration) (*os.File, func(), error) {
		waitfor.Within(t, 20*time.Second, "the discard's step to be reported", func() bool {
			return strings.Contains(r.out.details(t), "Removing the database backup")
		})
		return acquire(ctx, wait)
	}
	if result := command.Discard(context.Background()); result.Outcome != UpdateOutcomeOK {
		t.Fatalf("discard = %+v", result)
	}
	if events := r.out.events(t); events[0].Progress == nil || events[0].Progress.Phase != "update.discard" {
		t.Fatalf("events = %+v", events)
	}
}
