package codexthread

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil/providerpath"
	"agent-overflow/internal/testutil/waitfor"
)

const costTestProjectID = "codexthread-cost-test"

type costTestHarness struct {
	*Service
	sessions map[string]LiveSession
}

func TestMain(m *testing.M) { os.Exit(providerpath.Guard(func() int { return storetest.Run(m) })) }

func newCostTestHarness(t *testing.T) *costTestHarness {
	t.Helper()
	st := storetest.Clone(t)
	now := time.Now().UnixMilli()
	if _, err := st.CreateProject(store.Project{
		ID: costTestProjectID, Path: "/tmp/codexthread", Name: "Codex Thread Test",
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	h := &costTestHarness{sessions: make(map[string]LiveSession)}
	h.Service = New(Deps{
		Context: func() context.Context { return context.Background() },
		Store:   st,
		Session: func(threadID string) (LiveSession, bool) {
			session, ok := h.sessions[threadID]
			return session, ok
		},
	})
	return h
}

func newCostTestHarnessWithPath(t *testing.T) (*costTestHarness, string) {
	t.Helper()
	path := storetest.ClonePath(t)
	st, err := store.New(path)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now().UnixMilli()
	if _, err := st.CreateProject(store.Project{
		ID: costTestProjectID, Path: "/tmp/codexthread", Name: "Codex Thread Test",
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	h := &costTestHarness{sessions: make(map[string]LiveSession)}
	h.Service = New(Deps{
		Context: func() context.Context { return context.Background() },
		Store:   st,
		Session: func(threadID string) (LiveSession, bool) {
			session, ok := h.sessions[threadID]
			return session, ok
		},
	})
	return h, path
}

func testCostThread(id string) store.Thread {
	now := time.Now().UnixMilli()
	return store.Thread{
		ID: id, ProjectID: costTestProjectID, Title: "Test Thread",
		Provider: string(provider.Codex), WorkspacePath: "/tmp/codexthread",
		Model: "gpt-5.4", Mode: "chat", CreatedAt: now, UpdatedAt: now,
	}
}

// These test-only names preserve the domain language in the original
// concurrency regression suite while production uses the shorter service
// implementation names.
func (a *Service) claimCodexThreadCostRead(threadID, sessionToken string) (uint64, bool) {
	return a.claimThreadCostRead(threadID, sessionToken)
}

func (a *Service) nextCodexThreadCostRead(threadID string) (string, uint64, bool) {
	return a.nextThreadCostRead(context.Background(), threadID)
}

func (a *Service) codexThreadCostReadIsCurrent(threadID string, epoch uint64) bool {
	return a.threadCostReadIsCurrent(threadID, epoch)
}

func (a *Service) persistCodexThreadCostIfCurrent(threadID string, epoch uint64, cost store.ProviderThreadCost) (bool, error) {
	return a.persistThreadCostIfCurrent(threadID, epoch, cost)
}

func (a *Service) forgetCodexThreadCost(threadID string) {
	a.ForgetThreadCost(threadID)
}

func (a *Service) readCodexThreadCost(threadID, sessionToken string, epoch uint64) error {
	_, err := a.readThreadCost(a.lifeCtx(), threadID, sessionToken, epoch)
	return err
}

func (a *Service) overlayProviderThreadCost(query store.UsageQuery, buckets []store.UsageBucket) []store.UsageBucket {
	return a.OverlayProviderThreadCost(query, buckets)
}

// codexCostThread is testThread already pointing at a Codex thread. Every
// stored provider figure names the provider thread it was read from, and
// GetProviderThreadCost only answers while that still matches the thread's own
// SessionRef (migration v68), so a thread with no ref can hold no readable row.
func codexCostThread(id, sessionRef string) store.Thread {
	thread := testCostThread(id)
	thread.SessionRef = sessionRef
	return thread
}

// B5/B14: the per-thread read slot. Two turns settling around one in-flight
// read must not each fire their own request, and must not be DROPPED either:
// the request already out may have been sent — and the backend may have
// computed its total — before the later turn completed, so its answer can
// predate the very turn that triggered the second call. Dropping it would
// leave the stored figure describing a state before the last settled turn,
// permanently, until some future turn happened to settle while the slot was
// free.
func TestCodexThreadCostReadIsSingleFlightWithARerun(t *testing.T) {
	app := newCostTestHarness(t)
	const id = "thread-cost-claim"

	if _, ok := app.claimCodexThreadCostRead(id, "tok-1"); !ok {
		t.Fatal("the first claim was refused")
	}
	// Two settles land during the in-flight read.
	if _, ok := app.claimCodexThreadCostRead(id, "tok-2"); ok {
		t.Fatal("a second read was admitted while one was in flight")
	}
	if _, ok := app.claimCodexThreadCostRead(id, "tok-3"); ok {
		t.Fatal("a third read was admitted while one was in flight")
	}

	// B24(b): the rerun runs against the LATEST settle's session, not the
	// first claimant's. A rerun sent at a replaced session fails its own
	// liveness check and silently does nothing, so the newest turn would
	// never reach the backend.
	token, _, again := app.nextCodexThreadCostRead(id)
	if !again {
		t.Fatal("settles during the read armed no re-read — the stored figure would predate them")
	}
	if token != "tok-3" {
		t.Fatalf("re-read token = %q, want the latest settle's tok-3", token)
	}

	// A settle during the RE-read arms exactly one more pass; without one
	// the slot is released in the same critical section.
	if _, ok := app.claimCodexThreadCostRead(id, "tok-4"); ok {
		t.Fatal("a read was admitted while the re-read held the slot")
	}
	token, _, again = app.nextCodexThreadCostRead(id)
	if !again || token != "tok-4" {
		t.Fatalf("second re-read = (%q, %v), want (tok-4, true)", token, again)
	}

	if _, _, again := app.nextCodexThreadCostRead(id); again {
		t.Fatal("a clean slot asked for another pass — the re-read would loop")
	}
	if _, ok := app.claimCodexThreadCostRead(id, "tok-5"); !ok {
		t.Fatal("the slot was not released")
	}
	if _, _, again := app.nextCodexThreadCostRead(id); again {
		t.Fatal("a fresh slot started dirty")
	}

	// Released means gone, not zero-valued: a per-thread map that only ever
	// grew would be a leak on a long-lived app.
	app.costMu.Lock()
	_, present := app.costInflight[id]
	app.costMu.Unlock()
	if present {
		t.Fatal("the released slot left an entry behind")
	}
}

// B24(a), the lost wakeup. Ending a pass must check dirty and release the
// slot in ONE critical section. Split apart — read the flag, unlock, delete
// in a second section — a settle landing in between marks a slot that is
// about to be deleted, and its claimant has already been told "someone else
// will re-read for you": the stored figure then stays behind the last
// settled turn until some future turn happens to settle while the slot is
// free.
//
// The invariant is a strict pairing between the two sides of that race.
// Exactly one of them must come away owning the next read:
//
//   - the claim was REFUSED → it marked the slot dirty, so the owner's pass
//     must have been told to run again;
//   - the claim SUCCEEDED → it found a released slot and is the new owner,
//     so the previous owner must have been told to stop.
//
// Both true would mean two readers; both false is the lost wakeup — a
// settle that was promised a re-read nobody is going to perform.
func TestCodexThreadCostReleaseCannotLoseASettle(t *testing.T) {
	app := newCostTestHarness(t)
	const id = "thread-cost-lost-wakeup"

	for round := range 2000 {
		if _, ok := app.claimCodexThreadCostRead(id, "tok-owner"); !ok {
			t.Fatalf("round %d: the owner could not claim a free slot", round)
		}
		var (
			wg          sync.WaitGroup
			claimed     bool
			anotherPass bool
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, claimed = app.claimCodexThreadCostRead(id, "tok-settle")
		}()
		go func() {
			defer wg.Done()
			_, _, anotherPass = app.nextCodexThreadCostRead(id)
		}()
		wg.Wait()

		if claimed == anotherPass {
			if claimed {
				t.Fatalf("round %d: a settle claimed the slot while the owner kept reading it", round)
			}
			t.Fatalf("round %d: a settle was refused (promised a re-read) and the owner released anyway — the wakeup is lost and the stored figure stays behind that turn", round)
		}
		// Drain whoever holds the slot so the next round starts clean.
		for {
			if _, _, again := app.nextCodexThreadCostRead(id); !again {
				break
			}
		}
	}
}

// B24(c): a rollback that repoints the thread's SessionRef must invalidate a
// read that is ALREADY out. Its answer is the old provider thread's total,
// and writing it back would restore exactly the row forgetCodexThreadCost
// just deleted.
func TestForgetCodexThreadCostFencesAnInFlightRead(t *testing.T) {
	app := newCostTestHarness(t)
	const id = "thread-cost-fence"

	epoch, ok := app.claimCodexThreadCostRead(id, "tok-1")
	if !ok {
		t.Fatal("the claim was refused")
	}
	if !app.codexThreadCostReadIsCurrent(id, epoch) {
		t.Fatal("a freshly claimed read was already fenced")
	}

	app.forgetCodexThreadCost(id)

	if app.codexThreadCostReadIsCurrent(id, epoch) {
		t.Fatal("a read started before the rollback survived it — its answer would re-persist the deleted row")
	}
	// The NEXT pass is not fenced: it starts after the rollback and reads
	// the thread as it is now.
	app.costMu.Lock()
	app.costInflight[id].dirty = true
	app.costMu.Unlock()
	_, nextEpoch, again := app.nextCodexThreadCostRead(id)
	if !again {
		t.Fatal("the dirty slot refused another pass")
	}
	if !app.codexThreadCostReadIsCurrent(id, nextEpoch) {
		t.Fatal("a read started after the rollback was fenced by it")
	}
}

// The session-token guard. A session replaced between the settle and the read
// is a different process, possibly on a different login, and its estimate
// would be attributed to this thread wrongly — so a read whose token no
// longer matches persists nothing at all.
func TestCodexThreadCostReadRefusesAReplacedSession(t *testing.T) {
	app := newCostTestHarness(t)
	const id = "thread-cost-token"
	thread := testCostThread(id)
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	// A live session under a DIFFERENT token than the settled turn's, and with
	// no codex handle — either alone must stop the read before any wire work is
	// attempted.
	app.sessions[id] = LiveSession{Token: "token-new"}

	if err := app.readCodexThreadCost(id, "token-old", 0); !errors.Is(err, errCostSessionGone) {
		t.Fatalf("a read against a replaced session = %v, want errCostSessionGone", err)
	}

	if _, found, err := app.store.GetProviderThreadCost(id); err != nil {
		t.Fatalf("GetProviderThreadCost() error = %v", err)
	} else if found {
		t.Fatal("a read against a replaced session persisted a figure")
	}
}

// forgetCodexThreadCost is what keeps a repointed thread from showing another
// provider thread's total: the row is keyed by the AO thread but DESCRIBES
// the provider thread it was read from.
func TestForgetCodexThreadCostDropsTheStoredFigure(t *testing.T) {
	app := newCostTestHarness(t)
	const id = "thread-cost-forget"
	if err := app.store.CreateThread(codexCostThread(id, "codex-thread-forget")); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	if err := app.store.PutProviderThreadCost(store.ProviderThreadCost{
		ThreadID:      id,
		SessionRef:    "codex-thread-forget",
		Provider:      string(provider.Codex),
		CostSource:    store.ProviderThreadCostSourceEstimate,
		CostUSDMicros: 1_234_000,
		UpdatedAt:     time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("PutProviderThreadCost() error = %v", err)
	}

	app.forgetCodexThreadCost(id)

	if _, found, err := app.store.GetProviderThreadCost(id); err != nil {
		t.Fatalf("GetProviderThreadCost() error = %v", err)
	} else if found {
		t.Fatal("the stored figure survived the rollback that repointed the thread")
	}
	// Idempotent: a rollback on a thread that never had a figure is not an
	// error, and neither is a second one.
	app.forgetCodexThreadCost(id)
	app.forgetCodexThreadCost("thread-that-never-existed")
}

// A RESUMED provider thread has spend the backend knows about and no AO
// ledger rows at all — QueryUsage returns nothing for it. Reporting "no
// usage" beside a provider figure already on disk would hide the better
// answer, so the lifetime bucket is synthesized: zero tokens and zero turns
// (the truth about the ledger) with the provider's dollars.
func TestProviderThreadCostSynthesizesTheBucketForAResumedThread(t *testing.T) {
	app := newCostTestHarness(t)
	const id = "thread-cost-resumed"
	if err := app.store.CreateThread(codexCostThread(id, "codex-thread-resumed")); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	if err := app.store.PutProviderThreadCost(store.ProviderThreadCost{
		ThreadID:      id,
		SessionRef:    "codex-thread-resumed",
		Provider:      string(provider.Codex),
		CostSource:    store.ProviderThreadCostSourceEstimate,
		CostUSDMicros: 2_500_000,
		UpdatedAt:     time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("PutProviderThreadCost() error = %v", err)
	}

	buckets := app.overlayProviderThreadCost(store.UsageQuery{ThreadID: id}, nil)
	if len(buckets) != 1 {
		t.Fatalf("buckets = %d, want one synthesized lifetime bucket", len(buckets))
	}
	if got, want := buckets[0].CostUSD, 2.5; got != want {
		t.Fatalf("CostUSD = %v, want %v", got, want)
	}
	if buckets[0].CostSource != store.ProviderThreadCostSourceEstimate {
		t.Fatalf("CostSource = %q, want the provider's own label", buckets[0].CostSource)
	}
	if buckets[0].InputTokens != 0 || buckets[0].OutputTokens != 0 || buckets[0].TurnCount != 0 {
		t.Fatalf("synthesized bucket = %+v, want zero ledger tokens and turns", buckets[0])
	}
	if buckets[0].UnpricedRows != 0 {
		t.Fatalf("UnpricedRows = %d — a lower-bound marker over a complete figure", buckets[0].UnpricedRows)
	}
}

// The synthesis is scoped exactly like the replacement: a query the provider
// figure cannot answer keeps the rate-table arithmetic, and an EMPTY result
// for such a query stays empty rather than growing a bucket out of nowhere.
func TestProviderThreadCostSynthesizesNothingForOtherQueryShapes(t *testing.T) {
	app := newCostTestHarness(t)
	const id = "thread-cost-shapes"
	if err := app.store.CreateThread(codexCostThread(id, "codex-thread-shapes")); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	if err := app.store.PutProviderThreadCost(store.ProviderThreadCost{
		ThreadID:      id,
		SessionRef:    "codex-thread-shapes",
		Provider:      string(provider.Codex),
		CostSource:    store.ProviderThreadCostSourceEstimate,
		CostUSDMicros: 2_500_000,
		UpdatedAt:     time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("PutProviderThreadCost() error = %v", err)
	}

	for name, query := range map[string]store.UsageQuery{
		"grouped":        {ThreadID: id, GroupBy: "day"},
		"model-filter":   {ThreadID: id, Model: "gpt-5.4"},
		"time-bounded":   {ThreadID: id, FromMillis: 1},
		"other-thread":   {ThreadID: "thread-without-a-figure"},
		"cross-thread":   {},
		"wrong-provider": {ThreadID: id, Provider: string(provider.Claude)},
		"project-filter": {ThreadID: id, ProjectID: costTestProjectID},
	} {
		if got := app.overlayProviderThreadCost(query, nil); len(got) != 0 {
			t.Errorf("%s: buckets = %+v, want none synthesized", name, got)
		}
	}
}

// B24(d), the resurrected row. The epoch fence and the WRITE must be one
// critical section. Split apart — check, return, write — a rollback landing in
// between bumps the fence and deletes the row after the check has already
// passed, and the write then restores exactly the figure the rollback removed:
// a cumulative total describing a Codex thread this AO thread no longer points
// at, with nothing guaranteed to correct it (a rollback to turn zero may never
// produce another turn).
//
// The invariant is on the OUTCOME rather than on the ordering, because both
// orderings are legal: whichever of the two runs first, a thread whose
// SessionRef was just repointed must not still carry a provider figure.
func TestRollbackDuringAThreadCostWriteCannotResurrectTheRow(t *testing.T) {
	app := newCostTestHarness(t)
	const id = "thread-cost-write-vs-rollback"
	if err := app.store.CreateThread(codexCostThread(id, "codex-thread-race")); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}

	for round := range 200 {
		epoch, ok := app.claimCodexThreadCostRead(id, "tok")
		if !ok {
			t.Fatalf("round %d: the claim was refused", round)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			app.forgetCodexThreadCost(id)
		}()
		go func() {
			defer wg.Done()
			if _, err := app.persistCodexThreadCostIfCurrent(id, epoch, store.ProviderThreadCost{
				ThreadID:      id,
				SessionRef:    "codex-thread-race",
				Provider:      string(provider.Codex),
				CostSource:    store.ProviderThreadCostSourceEstimate,
				CostUSDMicros: 137_500,
				UpdatedAt:     time.Now().UnixMilli(),
			}); err != nil {
				t.Errorf("round %d: persist: %v", round, err)
			}
		}()
		wg.Wait()

		if _, found, err := app.store.GetProviderThreadCost(id); err != nil {
			t.Fatalf("round %d: GetProviderThreadCost() error = %v", round, err)
		} else if found {
			t.Fatalf("round %d: a read that started before the rollback wrote its answer back — the row describes a Codex thread this thread no longer is", round)
		}
		// Release the slot so the next round starts from a free one.
		for {
			if _, _, again := app.nextCodexThreadCostRead(id); !again {
				break
			}
		}
	}
}

// L1: a rollback whose DELETE fails must not leave the old provider thread's
// total on screen, and that must not depend on this process staying alive.
//
// The row records WHICH provider thread it was read from (migration v68) and
// every read compares that against the thread's current SessionRef, so the
// rollback's repoint is what invalidates it — the delete is housekeeping. A
// row the delete could not remove is therefore unreadable by construction: the
// usage surfaces fall back to the rate table exactly as if it were gone, on
// this App and on any later one.
//
// The previous design hid the row behind an in-memory "forget failed" mark.
// That mark died with the process, so a restart served the old Codex thread's
// lifetime total against a thread that no longer points at it — and a rollback
// to turn zero may never produce another turn to overwrite it, so nothing was
// guaranteed to correct it. The restart leg below is the half that failed.
func TestFailedThreadCostDeleteIsHarmlessAcrossARestart(t *testing.T) {
	app, dbPath := newCostTestHarnessWithPath(t)
	const id = "thread-cost-forget-fails"
	thread := codexCostThread(id, "codex-thread-before")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread() error = %v", err)
	}
	if err := app.store.PutProviderThreadCost(store.ProviderThreadCost{
		ThreadID:      id,
		SessionRef:    "codex-thread-before",
		Provider:      string(provider.Codex),
		CostSource:    store.ProviderThreadCostSourceEstimate,
		CostUSDMicros: 2_500_000,
		UpdatedAt:     time.Now().UnixMilli(),
	}); err != nil {
		t.Fatalf("PutProviderThreadCost() error = %v", err)
	}
	if got := app.overlayProviderThreadCost(store.UsageQuery{ThreadID: id}, nil); len(got) != 1 || got[0].CostUSD != 2.5 {
		t.Fatalf("baseline overlay = %+v, want the stored provider figure", got)
	}

	// The rollback forks onto a new Codex thread and persists that first —
	// the order app_conversation_rollback.go uses, because a failed
	// UpdateThread must leave the thread on the ref the stored figure still
	// correctly describes.
	thread.SessionRef = "codex-thread-forked"
	if err := app.store.UpdateThread(thread); err != nil {
		t.Fatalf("UpdateThread() error = %v", err)
	}

	// A BEFORE DELETE trigger is the one injection that reproduces the shape
	// that matters: the store's delete fails while its reads keep working, so
	// the stale row stays physically present and perfectly readable.
	guard, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open guard handle: %v", err)
	}
	t.Cleanup(func() { _ = guard.Close() })
	if _, err := guard.Exec(`CREATE TRIGGER refuse_provider_thread_cost_delete
		BEFORE DELETE ON provider_thread_cost
		BEGIN SELECT RAISE(ABORT, 'delete refused by test'); END`); err != nil {
		t.Fatalf("install delete trigger: %v", err)
	}

	app.forgetCodexThreadCost(id)

	var surviving int
	if err := guard.QueryRow(
		`SELECT COUNT(*) FROM provider_thread_cost WHERE thread_id = ?`, id,
	).Scan(&surviving); err != nil {
		t.Fatalf("count surviving rows: %v", err)
	}
	if surviving != 1 {
		t.Fatalf("the trigger did not keep the row on disk (%d rows) — the test proves nothing", surviving)
	}
	if _, found, err := app.store.GetProviderThreadCost(id); err != nil || found {
		t.Fatalf("a row naming the OLD Codex thread was served (found %v, err %v)", found, err)
	}
	if got := app.overlayProviderThreadCost(store.UsageQuery{ThreadID: id}, nil); len(got) != 0 {
		t.Fatalf("overlay = %+v, want the rate-table answer: a rollback whose delete failed still showed the old Codex thread's total", got)
	}

	// The restart. A second App over the same store holds none of the first
	// one's memory, which is exactly what the old forget-failed mark could not
	// survive. Nothing here has re-attempted the delete, so the row is still
	// on disk.
	restarted := New(Deps{Store: app.store})
	if got := restarted.overlayProviderThreadCost(store.UsageQuery{ThreadID: id}, nil); len(got) != 0 {
		t.Fatalf("overlay after a restart = %+v — the invalidation died with the process and the old Codex thread's total came back", got)
	}

	// Self-healing: the next settled turn prices the thread the rollback moved
	// it to, rewriting the same row under the new identity.
	epoch, ok := app.claimCodexThreadCostRead(id, "tok")
	if !ok {
		t.Fatal("the claim was refused")
	}
	stored, err := app.persistCodexThreadCostIfCurrent(id, epoch, store.ProviderThreadCost{
		ThreadID:      id,
		SessionRef:    "codex-thread-forked",
		Provider:      string(provider.Codex),
		CostSource:    store.ProviderThreadCostSourceEstimate,
		CostUSDMicros: 3_000_000,
		UpdatedAt:     time.Now().UnixMilli(),
	})
	if err != nil || !stored {
		t.Fatalf("re-read persist = (%v, %v), want a stored figure", stored, err)
	}
	if got := app.overlayProviderThreadCost(store.UsageQuery{ThreadID: id}, nil); len(got) != 1 || got[0].CostUSD != 3 {
		t.Fatalf("overlay after the re-read = %+v, want the fresh provider figure", got)
	}
}

func TestProviderCostReplacesPendingEstimatesWithoutALowerBoundMarker(t *testing.T) {
	h := newCostTestHarness(t)
	thread := codexCostThread("pending-cost", "provider-pending")
	if err := h.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutProviderThreadCost(store.ProviderThreadCost{ThreadID: thread.ID, Provider: "codex", SessionRef: thread.SessionRef, CostSource: "provider-estimate", CostUSDMicros: 1_000_000, UpdatedAt: 100}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.PutUsageProgress("scope", "segment", []store.UsageLedgerRow{{ThreadID: thread.ID, TurnID: "t",
		Session: usageSession(t, h.store, thread.ID, 0), Provider: "codex", Model: "no-such-model", OutputTokens: 50, CreatedAt: 1}}); err != nil {
		t.Fatal(err)
	}
	b := h.OverlayProviderThreadCost(store.UsageQuery{ThreadID: thread.ID}, []store.UsageBucket{{OutputTokens: 50, PendingRows: 1, UnpricedRows: 1}})
	if len(b) != 1 || b[0].CostUSD != 1 || b[0].UnpricedRows != 0 || b[0].PendingRows != 1 || b[0].OutputTokens != 50 {
		t.Fatalf("pending provider cost: %+v", b)
	}
}

func TestThreadCostWaitWakesForTurnAndStopsForRollback(t *testing.T) {
	a := newCostTestHarness(t)
	epoch, _ := a.claimThreadCostRead("t", "first")
	if _, ok := a.claimThreadCostRead("t", "latest"); ok {
		t.Fatal("parallel reader admitted")
	}
	token, nextEpoch, again, newTurn := a.waitThreadCostRead(context.Background(), "t", epoch, time.Hour)
	if !again || !newTurn || token != "latest" || nextEpoch <= epoch {
		t.Fatalf("missed turn: %q %d %v %v", token, nextEpoch, again, newTurn)
	}
	epoch = nextEpoch
	_, _, again, newTurn = a.waitThreadCostRead(context.Background(), "t", epoch, 0)
	if !again || newTurn {
		t.Fatal("timer did not retain slot")
	}
	a.ForgetThreadCost("t")
	_, _, again, _ = a.waitThreadCostRead(context.Background(), "t", epoch, time.Hour)
	if again {
		t.Fatal("rollback retained retry")
	}
	if _, ok := a.claimThreadCostRead("t", "new"); !ok {
		t.Fatal("retry leaked slot")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, again, _ = a.waitThreadCostRead(ctx, "t", 0, time.Hour)
	if again {
		t.Fatal("shutdown retained retry")
	}
}

func TestThreadCostTransientZeroAndRestatement(t *testing.T) {
	a := newCostTestHarness(t)
	thread := codexCostThread("t", "provider-t")
	if err := a.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	for i, step := range []struct{ reported, want int64 }{{0, 0}, {100, 100}, {0, 100}, {80, 80}} {
		if err := a.store.PutProviderThreadCost(store.ProviderThreadCost{ThreadID: "t", SessionRef: "provider-t", Provider: "codex", CostUSDMicros: step.reported, UpdatedAt: int64(i)}); err != nil {
			t.Fatal(err)
		}
		cost, found, err := a.store.GetProviderThreadCost("t")
		if err != nil || !found || cost.CostUSDMicros != step.want {
			t.Fatalf("step %d: %+v %v", i, cost, err)
		}
	}
	if err := a.store.PutProviderThreadCost(store.ProviderThreadCost{ThreadID: "t", SessionRef: "provider-t", Provider: "codex", CostUSDMicros: -1}); err == nil {
		t.Fatal("negative estimate accepted")
	}
}

func TestCostCloseStopsAdmission(t *testing.T) {
	a := newCostTestHarness(t)
	a.NoteThreadCost("t", "token")
	a.Close()
	a.Close()
	a.NoteThreadCost("t", "token")
	a.costMu.Lock()
	defer a.costMu.Unlock()
	if len(a.costInflight) != 0 {
		t.Fatal("closed service retained a cost worker")
	}
}

// Close joins a cost read that is still running and refuses a later one.
func TestCostCloseJoinsARunningRead(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	a := New(Deps{
		Context: func() context.Context { return context.Background() },
		Store:   storetest.Clone(t),
		Session: func(string) (LiveSession, bool) {
			close(entered)
			<-release
			return LiveSession{}, false
		},
	})
	a.NoteThreadCost("t", "token")
	waitfor.Until(t, "the cost read to look up its session", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})

	closed := make(chan struct{})
	go func() {
		a.Close()
		close(closed)
	}()
	waitfor.Until(t, "Close to wait on the read or return", func() bool {
		select {
		case <-closed:
			return true
		default:
			return a.costWork.Waiting()
		}
	})
	select {
	case <-closed:
		t.Fatal("Close returned while the cost read still ran")
	default:
	}
	close(release)
	waitfor.Until(t, "Close to return once the read ended", func() bool {
		select {
		case <-closed:
			return true
		default:
			return false
		}
	})

	a.NoteThreadCost("t", "token")
	a.costMu.Lock()
	inflight := len(a.costInflight)
	a.costMu.Unlock()
	if inflight != 0 || a.costWork.Members() != 0 {
		t.Fatalf("after Close: %d reads in flight, %d members; want none admitted", inflight, a.costWork.Members())
	}
}

func TestNewSessionFencesPreviousCostRead(t *testing.T) {
	a := newCostTestHarness(t)
	epoch, _ := a.claimThreadCostRead("t", "old-session")
	if _, ok := a.claimThreadCostRead("t", "new-session"); ok {
		t.Fatal("second reader admitted")
	}
	if a.threadCostReadIsCurrent("t", epoch) {
		t.Fatal("old session estimate can overwrite replacement")
	}
	token, nextEpoch, again := a.nextThreadCostRead(context.Background(), "t")
	if !again || token != "new-session" || !a.threadCostReadIsCurrent("t", nextEpoch) {
		t.Fatal("replacement lost its read")
	}
}

// claimThreadCostRead is claimThreadCostReadLocked under costMu.
func (a *Service) claimThreadCostRead(threadID, sessionToken string) (uint64, bool) {
	a.costMu.Lock()
	defer a.costMu.Unlock()
	return a.claimThreadCostReadLocked(threadID, sessionToken)
}

// threadCostReadIsCurrent is threadCostReadIsCurrentLocked under costMu.
func (a *Service) threadCostReadIsCurrent(threadID string, epoch uint64) bool {
	a.costMu.Lock()
	defer a.costMu.Unlock()
	return a.threadCostReadIsCurrentLocked(threadID, epoch)
}

func usageSession(t *testing.T, st *store.Store, threadID string, turnIndex int) store.UsageSession {
	t.Helper()
	attribution, err := st.UsageAttributionForTurn(threadID, turnIndex)
	if err != nil {
		t.Fatal(err)
	}
	return attribution.Session
}

// A row that lands between the ledger bucket's read and the overlay cannot
// pull the total below a figure or the unpriced count below zero: the
// overlay composes the total from one snapshot of its own, in nonnegative
// parts. The row that lands in a closed session without a figure counts,
// which shows the overlay's own read is the one that saw the write.
func TestAWriteDuringTheBucketReadCannotPullTheTotalBelowAFigure(t *testing.T) {
	for _, c := range []struct {
		name   string
		closed bool
		want   float64
	}{{"a first session", false, 1}, {"a closed session without a figure", true, 3}} {
		t.Run(c.name, func(t *testing.T) {
			h := newCostTestHarness(t)
			thread := codexCostThread("write-during-read", "codex-a")
			if err := h.store.CreateThread(thread); err != nil {
				t.Fatal(err)
			}
			if c.closed {
				if _, err := h.store.AppendItem(store.Item{ID: "u0", ThreadID: thread.ID, TurnIndex: 0, Kind: "user_text", Role: "user",
					Status: "completed", Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
					t.Fatal(err)
				}
				if live, err := h.store.LiveSession(thread.ID); err != nil {
					t.Fatal(err)
				} else if _, _, _, err := h.store.StartNextSession(live, store.ThreadModelSettings{Provider: string(provider.Codex), Model: "gpt-5.4"}, store.SessionBoundary{ItemID: "boundary"}); err != nil {
					t.Fatal(err)
				}
				if _, err := h.store.UpdateSessionRef(thread.ID, "codex-b"); err != nil {
					t.Fatal(err)
				}
			}
			live, err := h.store.LiveSession(thread.ID)
			if err != nil {
				t.Fatal(err)
			}
			current, err := h.store.GetThread(thread.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.store.PutProviderThreadCost(store.ProviderThreadCost{ThreadID: thread.ID, Provider: "codex", SessionRef: current.SessionRef,
				CostSource: store.ProviderThreadCostSourceEstimate, CostUSDMicros: 1_000_000, UpdatedAt: 1}); err != nil {
				t.Fatal(err)
			}
			query := store.UsageQuery{ThreadID: thread.ID}
			before, _, err := h.store.ReadUsageStats(query)
			if err != nil || len(before) != 0 {
				t.Fatalf("the ledger read before the write = %+v, %v; want no rows", before, err)
			}
			liveSession := usageSession(t, h.store, thread.ID, live.FirstTurn())
			rows := []store.UsageLedgerRow{
				{CreatedAt: 1, ThreadID: thread.ID, TurnID: "live", Session: liveSession, Provider: "codex", Model: "m", OutputTokens: 1, CostUSD: 10, CostSource: "wire"},
				{CreatedAt: 1, ThreadID: thread.ID, TurnID: "live", Session: liveSession, Provider: "codex", Model: "no-such-model", OutputTokens: 1, CostSource: "none"},
			}
			if c.closed {
				rows = append(rows, store.UsageLedgerRow{CreatedAt: 1, ThreadID: thread.ID, TurnID: "closed", Session: usageSession(t, h.store, thread.ID, 0),
					Provider: "codex", Model: "m", OutputTokens: 1, CostUSD: 2, CostSource: "wire"})
			}
			if err := h.store.AppendUsage(rows); err != nil {
				t.Fatal(err)
			}
			if after, _, err := h.store.ReadUsageStats(query); err != nil || len(after) != 1 {
				t.Fatalf("the ledger read after the write = %+v, %v; want the written rows", after, err)
			}
			b := h.OverlayProviderThreadCost(query, before)
			if len(b) != 1 || b[0].CostUSD != c.want || b[0].UnpricedRows != 0 {
				t.Fatalf("overlay of the bucket read before the write = %+v, want $%v with no unpriced row", b, c.want)
			}
		})
	}
}

// A figure read that fails leaves the bucket the ledger total it is.
func TestAFailedFigureReadKeepsTheLedgerTotal(t *testing.T) {
	h := newCostTestHarness(t)
	thread := codexCostThread("failed-read", "provider-failed")
	if err := h.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutProviderThreadCost(store.ProviderThreadCost{ThreadID: thread.ID, Provider: "codex", SessionRef: thread.SessionRef,
		CostSource: store.ProviderThreadCostSourceEstimate, CostUSDMicros: 1_000_000, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	want := store.UsageBucket{OutputTokens: 3, CostUSD: 7, UnpricedRows: 1}
	if b := h.OverlayProviderThreadCost(store.UsageQuery{ThreadID: thread.ID}, []store.UsageBucket{want}); len(b) != 1 || b[0] != want {
		t.Fatalf("overlay after a failed read = %+v, want the ledger bucket %+v", b, want)
	}
}

// Codex's figure covers the live session's provider thread only, so a
// thread past its first session keeps the ledger spend of its closed
// sessions that have no figure beside it, missing prices included, and a
// provider filter keeps the spend of that provider only.
func TestProviderCostKeepsTheClosedSessionsSpend(t *testing.T) {
	h := newCostTestHarness(t)
	thread := testCostThread("closed-cost")
	thread.Provider = string(provider.Claude)
	if err := h.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.AppendItem(store.Item{ID: "u0", ThreadID: thread.ID, Kind: "user_text", Role: "user", Status: "completed", Meta: "{}", CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	live, err := h.store.LiveSession(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	live, _, _, err = h.store.StartNextSession(live, store.ThreadModelSettings{Provider: string(provider.Codex), Model: "gpt-5.4"}, store.SessionBoundary{ItemID: "boundary"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateSessionRef(thread.ID, "codex-live"); err != nil {
		t.Fatal(err)
	}
	for _, turn := range []store.Turn{{TurnID: "closed", TurnIndex: 0}, {TurnID: "live", TurnIndex: live.FirstTurn()}} {
		turn.ThreadID, turn.StartedAt = thread.ID, 1
		if err := h.store.InsertTurn(turn); err != nil {
			t.Fatal(err)
		}
	}
	closedSession, liveSession := usageSession(t, h.store, thread.ID, 0), usageSession(t, h.store, thread.ID, live.FirstTurn())
	if err := h.store.AppendUsage([]store.UsageLedgerRow{
		{CreatedAt: 1, ThreadID: thread.ID, TurnID: "closed", Session: closedSession, Provider: "claude", Model: "m", OutputTokens: 1, CostUSD: 1.25, CostSource: "wire"},
		{CreatedAt: 1, ThreadID: thread.ID, TurnID: "closed", Session: closedSession, Provider: "claude", Model: "no-such-model", OutputTokens: 1, CostSource: "none"},
		{CreatedAt: 1, ThreadID: thread.ID, TurnID: "live", Session: liveSession, Provider: "codex", Model: "m", OutputTokens: 1, CostUSD: 10, CostSource: "wire"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutProviderThreadCost(store.ProviderThreadCost{ThreadID: thread.ID, Provider: "codex", SessionRef: "codex-live",
		CostSource: store.ProviderThreadCostSourceEstimate, CostUSDMicros: 2_500_000, UpdatedAt: 100}); err != nil {
		t.Fatal(err)
	}

	// Each incoming bucket carries the ledger's own figure, which the
	// overlay replaces.
	b := h.OverlayProviderThreadCost(store.UsageQuery{ThreadID: thread.ID}, []store.UsageBucket{{OutputTokens: 3, CostUSD: 11.25, UnpricedRows: 1}})
	if len(b) != 1 || b[0].CostUSD != 3.75 || b[0].UnpricedRows != 1 || b[0].CostSource != store.ProviderThreadCostSourceEstimate {
		t.Fatalf("overlay = %+v, want 2.5 + the closed session's 1.25, its unpriced row kept", b)
	}
	b = h.OverlayProviderThreadCost(store.UsageQuery{ThreadID: thread.ID, Provider: "codex"}, []store.UsageBucket{{OutputTokens: 1, CostUSD: 10}})
	if len(b) != 1 || b[0].CostUSD != 2.5 || b[0].UnpricedRows != 0 {
		t.Fatalf("Codex overlay = %+v, want the provider figure alone", b)
	}
}

// settleTestSession is a live Codex session under token whose usage read
// is a state answer: the test session reports no app-server version.
func settleTestSession() LiveSession {
	return LiveSession{Token: "token", Session: codex.NewProbeOnlyTestSession(nil)}
}

// A switch's settle can be the first cost operation a service sees.
func TestSettleThreadCostOnAFreshService(t *testing.T) {
	a := New(Deps{
		Context: func() context.Context { return context.Background() },
		Store:   storetest.Clone(t),
		Session: func(string) (LiveSession, bool) { return settleTestSession(), true },
	})
	// Closed in line, not in a cleanup: a panic under costMu would leave
	// a cleanup's Close waiting on it.
	release, err := a.SettleThreadCost(context.Background(), "t", "token")
	if err != nil {
		t.Fatal(err)
	}
	release()
	a.Close()
}

// A switch's settle reports its outcome: with no session to read from, it
// returns the error and keeps no slot.
func TestSettleThreadCostReportsAFailedRead(t *testing.T) {
	a := New(Deps{
		Context: func() context.Context { return context.Background() },
		Store:   storetest.Clone(t),
		Session: func(string) (LiveSession, bool) { return LiveSession{}, false },
	})
	release, err := a.SettleThreadCost(context.Background(), "t", "token")
	if !errors.Is(err, errCostSessionGone) || release != nil {
		t.Fatalf("settle with no session = %v (release %v), want errCostSessionGone", err, release != nil)
	}
	a.costMu.Lock()
	left := len(a.costInflight)
	a.costMu.Unlock()
	if left != 0 {
		t.Fatalf("a failed settle kept %d slots", left)
	}
	a.Close()
}

// A switch's final cost read waits for the read loop already out to end:
// the loop is fenced and cancelled, and SettleThreadCost returns only once
// its slot is released, so nothing that loop read writes after the switch.
// The slot then stays the switch's until release: a turn that settles
// meanwhile starts no loop.
func TestSettleThreadCostWaitsForTheReadOut(t *testing.T) {
	entered := make(chan struct{})
	gate := make(chan struct{})
	var lookups atomic.Int32
	a := New(Deps{
		Context: func() context.Context { return context.Background() },
		Store:   storetest.Clone(t),
		Session: func(string) (LiveSession, bool) {
			if lookups.Add(1) == 1 {
				close(entered)
				<-gate
			}
			return settleTestSession(), true
		},
	})
	t.Cleanup(a.Close)
	// A failure before the gate opens must not leave Close waiting on the
	// loop the gate holds.
	openGate := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(openGate)
	a.NoteThreadCost("t", "token")
	<-entered

	type settled struct {
		release func()
		err     error
	}
	result := make(chan settled, 1)
	go func() {
		release, err := a.SettleThreadCost(context.Background(), "t", "token")
		result <- settled{release, err}
	}()
	waitfor.Until(t, "the switch to fence the read out", func() bool {
		a.costMu.Lock()
		defer a.costMu.Unlock()
		slot := a.costInflight["t"]
		return slot != nil && !slot.settling && slot.epoch == 1
	})
	select {
	case <-result:
		t.Fatal("the switch read the cost while the previous read was still out")
	default:
	}
	openGate()
	got := <-result
	if got.err != nil {
		t.Fatal(got.err)
	}
	if n := lookups.Load(); n != 2 {
		t.Fatalf("session lookups = %d, want the loop's and the switch's own read", n)
	}

	a.NoteThreadCost("t", "token")
	a.costMu.Lock()
	slot := a.costInflight["t"]
	held := slot != nil && slot.settling && slot.dirty
	a.costMu.Unlock()
	if !held || a.costWork.Members() != 0 {
		t.Fatalf("a settle during the switch: slot %+v, %d readers; want the switch's slot, dirty, no reader", slot, a.costWork.Members())
	}
	// Released dirty, the slot reads again under the switch's token, here
	// a session still live, and the read ends on its state answer.
	got.release()
	waitfor.Until(t, "the settle's rerun to end", func() bool { return lookups.Load() == 3 && !a.costSlotHeld("t") && a.costWork.Members() == 0 })
}

// costFigureSession is a Codex session whose usage reads answer a figure
// for provider thread ref, counting the reads.
func costFigureSession(ref string, reads *atomic.Int32) LiveSession {
	figure := int64(1_000_000)
	return LiveSession{Token: "token", Session: codex.NewThreadUsageTestSession(func(context.Context) (codex.ThreadUsage, error) {
		reads.Add(1)
		return codex.ThreadUsage{ThreadID: ref, USDMicros: &figure}, nil
	})}
}

// costSlotHeld reports whether threadID's read slot is out.
func (a *Service) costSlotHeld(threadID string) bool {
	a.costMu.Lock()
	defer a.costMu.Unlock()
	_, held := a.costInflight[threadID]
	return held
}

// A stored figure is read again at each retry delay, since billing can lag
// the turn: an ordinary turn's poll reads once and then once per delay.
func TestAStoredFigureIsReadAgainWhileBillingSettles(t *testing.T) {
	a := newCostTestHarness(t)
	t.Cleanup(a.Close)
	if err := a.store.CreateThread(codexCostThread("t", "provider-t")); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	a.sessions["t"] = costFigureSession("provider-t", &reads)
	a.costRetryDelays = [3]time.Duration{}
	a.NoteThreadCost("t", "token")
	waitfor.Until(t, "the poll to end", func() bool { return reads.Load() > 0 && !a.costSlotHeld("t") })
	if got := reads.Load(); got != 4 {
		t.Fatalf("an ordinary turn's poll read the figure %d times, want 4: once and once per retry delay", got)
	}
}

// A switch that aborts after its final read leaves polling as it found it:
// the poll it fenced runs again on the session, which is still live.
func TestAnAbortedSwitchLeavesThePollRunning(t *testing.T) {
	a := newCostTestHarness(t)
	t.Cleanup(a.Close)
	if err := a.store.CreateThread(codexCostThread("t", "provider-t")); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	a.sessions["t"] = costFigureSession("provider-t", &reads)
	a.costRetryDelays = [3]time.Duration{time.Hour, time.Hour, time.Hour}
	a.NoteThreadCost("t", "token")
	waitfor.Until(t, "the poll to wait for billing", func() bool { return reads.Load() == 1 })
	release, err := a.SettleThreadCost(context.Background(), "t", "token")
	if err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 2 {
		t.Fatalf("reads after the switch's final read = %d, want 2", reads.Load())
	}
	release()
	waitfor.Until(t, "the poll to run again", func() bool { return reads.Load() == 3 })
	if !a.costSlotHeld("t") {
		t.Fatal("the resumed poll does not hold the slot while billing settles")
	}
}

// A switch canceled while it waits for the poll it fenced to exit leaves
// the poll running: the cancel marks the poll's slot dirty, and a slot
// released dirty reads again, on a context of its own.
func TestASwitchCanceledWhileItWaitsLeavesThePollRunning(t *testing.T) {
	a := newCostTestHarness(t)
	t.Cleanup(a.Close)
	if err := a.store.CreateThread(codexCostThread("t", "provider-t")); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	entered := make(chan struct{})
	gate := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(openGate)
	figure := int64(1_000_000)
	a.sessions["t"] = LiveSession{Token: "token", Session: codex.NewThreadUsageTestSession(func(context.Context) (codex.ThreadUsage, error) {
		// The first read outlives its cancel, as a request already on the
		// wire does.
		if reads.Add(1) == 1 {
			close(entered)
			<-gate
		}
		return codex.ThreadUsage{ThreadID: "provider-t", USDMicros: &figure}, nil
	})}
	a.costRetryDelays = [3]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	a.NoteThreadCost("t", "token")
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := a.SettleThreadCost(ctx, "t", "token")
		result <- err
	}()
	waitfor.Until(t, "the switch to fence the poll", func() bool {
		a.costMu.Lock()
		defer a.costMu.Unlock()
		slot := a.costInflight["t"]
		return slot != nil && !slot.settling && slot.epoch == 1
	})
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled switch = %v, want context.Canceled", err)
	}
	openGate()
	// The fenced read stores nothing; the poll then reads once and once per
	// retry delay, as an ordinary turn's does.
	waitfor.Until(t, "the poll to run again", func() bool { return reads.Load() == 5 && !a.costSlotHeld("t") })
}
