package provideraccountapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"
)

// loginFrameSink records the sign-in states a manager publishes.
type loginFrameSink struct {
	recordingAccountSink
	mu     sync.Mutex
	frames []LoginState
}

func (s *loginFrameSink) PublishLogin(state LoginState) {
	s.mu.Lock()
	s.frames = append(s.frames, state)
	s.mu.Unlock()
}

func (s *loginFrameSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

func (s *loginFrameSink) newest() LoginState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var newest LoginState
	for _, frame := range s.frames {
		if frame.Seq > newest.Seq {
			newest = frame
		}
	}
	return newest
}

// registerAwaitingCodeRun installs a Claude run waiting for a pasted code,
// as StartProviderLogin leaves one, without a provider process.
func registerAwaitingCodeRun(t *testing.T, manager *Manager, url string) *loginRun {
	t.Helper()
	run := &loginRun{
		provider:  string(provider.Claude),
		done:      make(chan struct{}),
		pastes:    make(chan loginPaste, 1),
		startedAt: time.Now(),
		deadline:  time.Now().Add(time.Minute),
		cancel:    func() {},
	}
	manager.registerLoginRun(run)
	manager.publishLoginFlow(run, loginFlow{
		method: LoginMethodRemote, phase: LoginPhaseAwaitingCode, authorizeURL: url,
	}, "")
	return run
}

// A rejected code replaces the link at once. The run's answer to the paste
// must be stored after "verifying", and so carry the higher Seq, however
// quickly it comes: otherwise the backend and every client end on
// "verifying" over the burned link, with no code box.
func TestARunsAnswerToAPastedCodeIsNewerThanVerifying(t *testing.T) {
	sink := &loginFrameSink{}
	manager := NewManager(Deps{Context: t.Context, Reaper: procutiltest.Reaper(), Accounts: sink})
	for range 200 {
		run := registerAwaitingCodeRun(t, manager, "https://example.test/first")
		seen := make(chan LoginPhase, 1)
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			<-run.pastes
			// What the run reads the moment it holds the code.
			seen <- manager.ProviderLoginState(string(provider.Claude)).Phase
			manager.publishLoginFlow(run, loginFlow{
				method: LoginMethodRemote, phase: LoginPhaseAwaitingCode, authorizeURL: "https://example.test/second",
			}, loginBurnedNotice)
		}()
		verifying, err := manager.SubmitProviderLoginCode(string(provider.Claude), "code#state")
		if err != nil {
			t.Fatal(err)
		}
		if phase := <-seen; phase != LoginPhaseVerifying {
			t.Fatalf("the run held the code while the stored phase was %q, want verifying", phase)
		}
		<-answered
		replaced := manager.ProviderLoginState(string(provider.Claude))
		if replaced.AuthorizeURL != "https://example.test/second" || replaced.Phase != LoginPhaseAwaitingCode {
			t.Fatalf("stored state = %+v, want the replacement link awaiting a code", replaced)
		}
		if verifying.Seq == 0 || verifying.Seq >= replaced.Seq {
			t.Fatalf("verifying Seq %d must precede the replacement's %d", verifying.Seq, replaced.Seq)
		}
		if newest := sink.newest(); newest.Seq != replaced.Seq || newest.AuthorizeURL != replaced.AuthorizeURL {
			t.Fatalf("newest published frame = %+v, want the stored state %+v", newest, replaced)
		}
		manager.settleLoginRun(run, LoginPhaseFailed, "")
	}
}

// Every stored state takes the next Seq, and a call answers with it.
func TestSignInStatesAreNumberedInTheOrderTheyAreStored(t *testing.T) {
	sink := &loginFrameSink{}
	manager := NewManager(Deps{Context: t.Context, Reaper: procutiltest.Reaper(), Accounts: sink})
	run := registerAwaitingCodeRun(t, manager, "https://example.test/first")
	awaiting := manager.ProviderLoginState(string(provider.Claude))
	verifying, err := manager.SubmitProviderLoginCode(string(provider.Claude), "code#state")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.SubmitProviderLoginCode(string(provider.Claude), "code#state"); !errors.Is(err, errLoginCodeBusy) {
		t.Fatalf("second paste err = %v, want busy", err)
	}
	manager.settleLoginRun(run, LoginPhaseFailed, "")
	failed := manager.ProviderLoginState(string(provider.Claude))
	idle := manager.CancelProviderLogin(string(provider.Claude))
	if awaiting.Seq >= verifying.Seq || verifying.Seq >= failed.Seq || failed.Seq >= idle.Seq {
		t.Fatalf("Seq order awaiting %d, verifying %d, failed %d, idle %d", awaiting.Seq, verifying.Seq, failed.Seq, idle.Seq)
	}
	if newest := sink.newest(); newest.Seq != idle.Seq || newest.Phase != LoginPhaseIdle {
		t.Fatalf("newest frame = %+v, want idle", newest)
	}
}

// A cancel that lands while StartProviderLogin is still opening its first
// flow must return. The run sits in the registry for the whole spawn, so a
// concurrent CancelProviderLogin — or the shutdown step that joins every
// login — grabs it and parks on run.done; when the open then fails (it will,
// its context was just cancelled), driveLogin never runs, and Start's own
// error path is the only thing left that can close the channel. This test
// held CancelProviderLogin forever before that close existed.
func TestCancelDuringLoginStartUnblocks(t *testing.T) {
	manager, store, _ := newTestManager(t)
	// A mock script with no scripted responses reads stdin and answers
	// nothing, so Authenticate blocks on its context — which keeps
	// StartProviderLogin inside openLoginFlow for as long as the test needs.
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), nil)
	manager.deps.ProviderBinary = func(string) string { return binary }
	// An active account makes beginLogin skip the canonical-home probe, which
	// would otherwise spawn the same silent script and stall before the part
	// under test.
	if _, err := store.UpsertAndActivate(provideraccounts.Account{
		ID: "seeded", Provider: string(provider.Claude), Email: "seeded@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	go func() {
		defer close(started)
		// The remote method never touches a browser opener; the call blocks
		// in Authenticate until the cancel below ends its context.
		_, _ = manager.StartProviderLogin(string(provider.Claude), LoginMethodRemote)
	}()

	// Wait until the run is registered, so the cancel is guaranteed to grab
	// this run rather than find nothing.
	waitLoginRegistered(t, manager, string(provider.Claude))

	cancelled := make(chan LoginState, 1)
	go func() {
		cancelled <- manager.CancelProviderLogin(string(provider.Claude))
	}()

	select {
	case state := <-cancelled:
		if state.Phase != LoginPhaseIdle {
			t.Fatalf("cancel left phase %q, want idle", state.Phase)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("CancelProviderLogin never returned: run.done was not closed on the start-error path")
	}

	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("StartProviderLogin never returned after its context was cancelled")
	}
}

// waitLoginRegistered waits until a run for providerName is in the registry.
func waitLoginRegistered(t *testing.T, manager *Manager, providerName string) {
	t.Helper()
	waitfor.Until(t, "the login run to be registered", func() bool {
		manager.loginMu.Lock()
		defer manager.loginMu.Unlock()
		return manager.logins[providerName] != nil
	})
}

// closed reports whether ch is closed, for a bounded waitfor on it.
func closed(ch <-chan struct{}) func() bool {
	return func() bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
}

// ShutdownProviderLogins cancels and joins a sign-in still opening its first
// flow, and refuses a later one before it registers, so that one prepares no
// temporary home.
func TestShutdownJoinsAStartingLoginAndRefusesLaterOnes(t *testing.T) {
	manager, store, credentials := newTestManager(t)
	// A mock script with no scripted responses holds Authenticate until its
	// context ends.
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), nil)
	manager.deps.ProviderBinary = func(string) string { return binary }
	// An active account makes beginLogin skip the canonical-home probe.
	if _, err := store.UpsertAndActivate(provideraccounts.Account{
		ID: "seeded", Provider: string(provider.Claude), Email: "seeded@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	go func() {
		defer close(started)
		_, _ = manager.StartProviderLogin(string(provider.Claude), LoginMethodRemote)
	}()
	waitLoginRegistered(t, manager, string(provider.Claude))
	manager.loginMu.Lock()
	run := manager.logins[string(provider.Claude)]
	manager.loginMu.Unlock()

	shutdown := make(chan struct{})
	go func() {
		defer close(shutdown)
		manager.ShutdownProviderLogins()
	}()
	await(t, "ShutdownProviderLogins to return", shutdown)
	// The run's teardown closes run.done before it leaves the group, so the
	// join proves the run ended; StartProviderLogin's own return to its
	// caller happens after that and is awaited apart.
	if !closed(run.done)() {
		t.Fatal("ShutdownProviderLogins returned before the starting sign-in ended")
	}
	if n := manager.work.Members(); n != 0 {
		t.Fatalf("%d sign-in members still run after ShutdownProviderLogins", n)
	}
	await(t, "the cancelled StartProviderLogin to return", started)

	// A start that were admitted would hold Authenticate open, so it runs
	// apart and the wait for it is bounded.
	var state LoginState
	var err error
	refused := make(chan struct{})
	go func() {
		defer close(refused)
		state, err = manager.StartProviderLogin(string(provider.Claude), LoginMethodRemote)
	}()
	await(t, "StartProviderLogin after shutdown to return", refused)
	if err == nil || err.Error() != manager.shutdownError().Error() {
		t.Fatalf("StartProviderLogin after shutdown = %+v, %v; want the shutdown error", state, err)
	}
	if state.Phase != LoginPhaseIdle {
		t.Fatalf("StartProviderLogin after shutdown left phase %q, want idle", state.Phase)
	}
	manager.loginMu.Lock()
	registered := len(manager.logins)
	manager.loginMu.Unlock()
	if registered != 0 {
		t.Fatalf("%d sign-ins registered after a refused start", registered)
	}
	results, err := credentials.SweepEphemeralCredentials(time.Now(), nil)
	if err != nil || len(results) != 0 {
		t.Fatalf("temporary homes left after shutdown = %+v, %v; want none", results, err)
	}
}

// Two sign-ins for one provider started at once leave one run: the start
// that registers second cancels the first, which ends as a cancelled
// sign-in does, so no run goes on where neither a cancel nor the shutdown
// finds it.
func TestTwoSignInsStartedAtOnceLeaveOneRun(t *testing.T) {
	sink := &loginFrameSink{}
	manager, store, _ := newTestManager(t)
	manager.deps.Accounts = sink
	// A mock script with no scripted responses holds Authenticate until its
	// context ends, so each start stays open until its run is cancelled.
	binary := testutil.WriteMockClaudeScript(t, t.TempDir(), nil)
	manager.deps.ProviderBinary = func(string) string { return binary }
	// An active account makes beginLogin skip the canonical-home probe.
	if _, err := store.UpsertAndActivate(provideraccounts.Account{
		ID: "seeded", Provider: string(provider.Claude), Email: "seeded@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	type start struct {
		state LoginState
		err   error
	}
	starts := make(chan start, 2)
	for range 2 {
		go func() {
			state, err := manager.StartProviderLogin(string(provider.Claude), LoginMethodRemote)
			starts <- start{state, err}
		}()
	}

	// Replacement can cancel the first run before it enters beginLogin.
	// The silent provider keeps the surviving start open either way.
	first := await(t, "the displaced start to return", starts)
	if first.err == nil {
		t.Fatalf("the displaced start = %+v, want the cancelled sign-in's error", first.state)
	}
	manager.loginMu.Lock()
	registered := len(manager.logins)
	manager.loginMu.Unlock()
	if registered != 1 {
		t.Fatalf("%d sign-ins registered, want the one that registered last", registered)
	}
	if n := manager.work.Members(); n != 1 {
		t.Fatalf("%d sign-ins still running after replacement, want one", n)
	}
	if state := manager.CancelProviderLogin(string(provider.Claude)); state.Phase != LoginPhaseIdle {
		t.Fatalf("cancelling the last sign-in left phase %q, want idle", state.Phase)
	}
	if last := await(t, "the remaining start to return once cancelled", starts); last.err == nil {
		t.Fatalf("the cancelled sign-in returned %+v without an error", last.state)
	}
	if n := manager.work.Members(); n != 0 {
		t.Fatalf("%d sign-ins still running after cancel, want none", n)
	}
}

// A sign-in that a racing start's run replaces while it waits at its commit
// point saves nothing: the replacement cancels it as it takes its place in
// the registry.
func TestASignInReplacedAtItsCommitPointSavesNothing(t *testing.T) {
	manager, _, credentials, sink := signInManager(t)
	claudeName := string(provider.Claude)
	fresh := claudeLoginAs("new@example.com", "signed-in", time.Now().Add(30*24*time.Hour))
	attempt := completedLogin(t, manager, credentials, fresh)

	reconcileMu := manager.reconcileMutex(claudeName)
	reconcileMu.Lock()
	unlock := sync.OnceFunc(reconcileMu.Unlock)
	defer unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adoption := startAdoption(ctx, t, manager, attempt, cancel)
	// Adoption removes the temporary home just before it takes the lock.
	waitfor.Until(t, "the sign-in to reach its commit point", func() bool {
		_, err := os.Stat(attempt.home.Path)
		return os.IsNotExist(err)
	})
	replacement := &loginRun{provider: claudeName, done: make(chan struct{}), cancel: func() {}}
	leave, displaced, ok := manager.registerLoginRun(replacement)
	if !ok || displaced != adoption.run {
		t.Fatalf("registering the replacement = %v, displaced the waiting sign-in %v; want both", ok, displaced == adoption.run)
	}
	defer leave()
	unlock()

	if err := adoption.wait(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("the replaced sign-in ended with %v, want it cancelled", err)
	}
	claudeSavedNothing(t, manager, sink, fresh)
}

// awaitingRun registers a Claude sign-in waiting for a code, as
// StartProviderLogin leaves one. The provider's sign-in CLI dies with its
// context, so the run's end is held here instead: end settles it and closes
// it.
func awaitingRun(t *testing.T, manager *Manager) (end func()) {
	t.Helper()
	run := &loginRun{
		provider:  string(provider.Claude),
		done:      make(chan struct{}),
		pastes:    make(chan loginPaste, 1),
		startedAt: time.Now(),
		deadline:  time.Now().Add(time.Minute),
		cancel:    func() {},
	}
	leave, _, _ := manager.registerLoginRun(run)
	manager.publishLoginFlow(run, loginFlow{
		method: LoginMethodRemote, phase: LoginPhaseAwaitingCode, authorizeURL: "https://example.test/first",
	}, "")
	return func() {
		manager.finishLoginRun(run, context.Canceled, loginTeardown{})
		close(run.done)
		leave()
	}
}

// cancelledRun is awaitingRun cancelled with CancelProviderLogin, returned
// once the cancel waits for it to end.
func cancelledRun(t *testing.T, manager *Manager) (cancelled <-chan LoginState, end func()) {
	t.Helper()
	end = awaitingRun(t, manager)
	result := make(chan LoginState, 1)
	go func() { result <- manager.CancelProviderLogin(string(provider.Claude)) }()
	synctest.Wait()
	return result, end
}

// startFailing starts a Claude sign-in whose binary does not exist.
func startFailing(manager *Manager) <-chan error {
	started := make(chan error, 1)
	go func() {
		_, err := manager.StartProviderLogin(string(provider.Claude), LoginMethodRemote)
		started <- err
	}()
	return started
}

func seededClaudeManager(t *testing.T) (*Manager, *loginFrameSink) {
	t.Helper()
	sink := &loginFrameSink{}
	manager, store, _ := newTestManager(t)
	manager.deps.Accounts = sink
	manager.deps.ProviderBinary = func(string) string { return filepath.Join(t.TempDir(), "missing-claude") }
	// An active account makes beginLogin skip the canonical-home probe.
	if _, err := store.UpsertAndActivate(provideraccounts.Account{
		ID: "seeded", Provider: string(provider.Claude), Email: "seeded@example.com",
	}); err != nil {
		t.Fatal(err)
	}
	return manager, sink
}

// A sign-in started while a cancel waits for the previous one to end waits
// for it before it does anything, and the cancelled sign-in takes no code.
func TestASignInStartedDuringACancelledOnesTeardownWaitsForIt(t *testing.T) {
	manager, sink := seededClaudeManager(t)
	synctest.Test(t, func(t *testing.T) {
		manager.deps.Context = t.Context
		cancelled, end := cancelledRun(t, manager)
		framesAtCancel := sink.count()

		if _, err := manager.SubmitProviderLoginCode(string(provider.Claude), "code#state"); !errors.Is(err, errNoLoginInProgress) {
			t.Fatalf("a code for the cancelled sign-in = %v, want %v", err, errNoLoginInProgress)
		}
		started := startFailing(manager)
		synctest.Wait()
		select {
		case err := <-started:
			t.Fatalf("the start returned %v while the cancelled sign-in was still ending", err)
		default:
		}
		sink.mu.Lock()
		frames := sink.frames[framesAtCancel:]
		sink.mu.Unlock()
		if len(frames) != 1 || frames[0].Phase != LoginPhaseStarting {
			t.Fatalf("frames while the cancelled sign-in was ending = %+v, want the new one starting", frames)
		}
		end()
		if err := <-started; err == nil {
			t.Fatal("the sign-in with no binary started")
		}
		<-cancelled
	})
}

// A sign-in that starts while a cancel waits for the previous one and then
// fails keeps its failure: the cancel publishes nothing of its own over it.
func TestALaterSignInsFailureSurvivesAnEarlierCancel(t *testing.T) {
	manager, sink := seededClaudeManager(t)
	synctest.Test(t, func(t *testing.T) {
		manager.deps.Context = t.Context
		cancelled, end := cancelledRun(t, manager)
		framesAtCancel := sink.count()
		started := startFailing(manager)
		synctest.Wait()
		end()
		if err := <-started; err == nil {
			t.Fatal("the sign-in with no binary started")
		}
		<-cancelled
		synctest.Wait()

		state := manager.ProviderLoginState(string(provider.Claude))
		if state.Phase != LoginPhaseFailed {
			t.Fatalf("state after both = %+v, want the later sign-in's failure", state)
		}
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for _, frame := range sink.frames[framesAtCancel:] {
			if frame.Phase == LoginPhaseIdle {
				t.Fatalf("frames after the cancel = %+v, want none idle", sink.frames[framesAtCancel:])
			}
		}
	})
}

// A sign-in that replaces another shows itself starting at once, takes no
// code until it shows its own link, and, cancelled while it waits for the
// one it replaced, ends without preparing anything.
func TestASignInWaitingForTheOneItReplacedShowsStartingAndTakesNoCode(t *testing.T) {
	manager, sink := seededClaudeManager(t)
	var lookups atomic.Int32
	missing := filepath.Join(t.TempDir(), "missing-claude")
	manager.deps.ProviderBinary = func(string) string {
		lookups.Add(1)
		return missing
	}
	claudeName := string(provider.Claude)
	synctest.Test(t, func(t *testing.T) {
		manager.deps.Context = t.Context
		end := awaitingRun(t, manager)
		started := startFailing(manager)
		synctest.Wait()

		if state := manager.ProviderLoginState(claudeName); state.Phase != LoginPhaseStarting || state.AuthorizeURL != "" {
			t.Fatalf("state once the replacement registered = %+v, want it starting with no link", state)
		}
		framesBefore := sink.count()
		if _, err := manager.SubmitProviderLoginCode(claudeName, "code#state"); !errors.Is(err, errNoLoginInProgress) {
			t.Fatalf("a code for the replaced link = %v, want %v", err, errNoLoginInProgress)
		}
		if count := sink.count(); count != framesBefore {
			t.Fatalf("the refused code published %d frames, want none", count-framesBefore)
		}

		cancelled := make(chan LoginState, 1)
		go func() { cancelled <- manager.CancelProviderLogin(claudeName) }()
		synctest.Wait()
		end()
		if err := <-started; !errors.Is(err, context.Canceled) {
			t.Fatalf("the start cancelled while it waited = %v, want it cancelled", err)
		}
		if state := <-cancelled; state.Phase != LoginPhaseIdle {
			t.Fatalf("state after the cancel = %+v, want idle", state)
		}
		if n := lookups.Load(); n != 0 {
			t.Fatalf("the cancelled start prepared its sign-in (%d binary lookups), want nothing prepared", n)
		}
	})
}
