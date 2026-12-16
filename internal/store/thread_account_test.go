package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/provider"
)

// v189 adds threads.account_id, empty on every existing row, and its
// partial index, which holds only bound threads; every other schema object
// and every row stays.
func TestThreadAccountMigrationLeavesEveryThreadInThePool(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, threadAccountMigrationVersion-1)
	mustExec(t, db, `INSERT INTO projects (id, path, name, created_at, updated_at) VALUES ('p', '/p', 'p', 1, 1)`)
	for _, id := range []string{"a", "b"} {
		mustExec(t, db, `INSERT INTO threads (id, project_id, title, provider, workspace_path, created_at, updated_at)
			VALUES (?, 'p', 'T', 'claude', '/p', 1, 1)`, id)
	}
	beforeObjects := snapshotSchemaObjectNames(t, db)
	if err := applyMigration(db, migrationByVersion(t, threadAccountMigrationVersion)); err != nil {
		t.Fatalf("apply v%d: %v", threadAccountMigrationVersion, err)
	}
	after := snapshotSchemaObjectNames(t, db)
	if want := slices.Sorted(slices.Values(append(slices.Clone(beforeObjects), "index:idx_threads_account", "trigger:trg_threads_account_keeps_provider"))); !slices.Equal(slices.Sorted(slices.Values(after)), want) {
		t.Fatalf("schema objects after v189 = %v, want %v", after, want)
	}
	if got := queryStrings(t, db, `SELECT id || ':' || account_id FROM threads ORDER BY id`); !slices.Equal(got, []string{"a:", "b:"}) {
		t.Fatalf("rows after v189 = %q, want both in the pool", got)
	}
	mustExec(t, db, `UPDATE threads SET account_id = 'acct' WHERE id = 'b'`)
	if got := queryStrings(t, db, `SELECT id FROM threads INDEXED BY idx_threads_account WHERE account_id <> ''`); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("the index holds %q, want the bound thread alone", got)
	}
	// A bound row keeps its provider whatever statement tries; a row in the
	// pool still changes provider.
	if _, err := db.Exec(`UPDATE threads SET provider = 'codex' WHERE id = 'b'`); err == nil || !strings.Contains(err.Error(), "bound to a dedicated account") {
		t.Fatalf("changing a bound row's provider = %v, want the trigger's refusal", err)
	}
	mustExec(t, db, `UPDATE threads SET provider = 'codex' WHERE id = 'a'`)
	mustExec(t, db, `UPDATE threads SET model = 'm' WHERE id = 'b'`)
}

// The providers whose threads the store lets take a dedicated account are
// exactly those whose capabilities say so.
func TestDedicatedAccountProvidersMatchProvider(t *testing.T) {
	t.Parallel()
	for _, kind := range provider.AllProviders() {
		if got, want := dedicatedAccountProviders[string(kind)], provider.CapabilitiesForProvider(string(kind)).DedicatedAccounts; got != want {
			t.Errorf("store lets %s threads take a dedicated account: %v; the provider says %v", kind, got, want)
		}
	}
	for name := range dedicatedAccountProviders {
		if !slices.Contains(provider.AllProviders(), provider.ProviderKind(name)) {
			t.Errorf("store names %q, which is no provider", name)
		}
	}
}

// The lookup of the threads that name an account reads the partial index,
// not the threads table.
func TestAccountNamedByThreadsReadsTheIndex(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN SELECT EXISTS(SELECT 1 FROM threads
		 WHERE account_id = ? AND account_id <> '' LIMIT 1)`, "acct")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(plan, "\n"); !strings.Contains(joined, "idx_threads_account") {
		t.Fatalf("plan = %s, want it to search idx_threads_account", joined)
	}
}

// A thread takes a dedicated account, or goes back to the pool, only while
// it is an unstarted draft, runs on the provider it was read with, and no
// delete claims it; AccountNamedByThreads finds it, archived or not and
// whatever its provider.
func TestBindThreadAccount(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	thr := makeThread("thread-bind", "claude")
	if err := s.CreateThread(thr); err != nil {
		t.Fatal(err)
	}
	ref := thr.ProviderRef()
	if ref, account, err := s.ThreadAccount(thr.ID); err != nil || account != "" || ref.Provider() != "claude" {
		t.Fatalf("a new thread's account = %q on %q, %v; want the pool", account, ref.Provider(), err)
	}
	for _, step := range []struct {
		account string
		changed bool
	}{{"acct-1", true}, {"acct-1", false}, {"", true}, {"acct-1", true}} {
		changed, err := s.BindThreadAccount(ref, step.account)
		if err != nil || changed != step.changed {
			t.Fatalf("BindThreadAccount(%q) = %v, %v; want %v", step.account, changed, err, step.changed)
		}
		if _, got, err := s.ThreadAccount(thr.ID); err != nil || got != step.account {
			t.Fatalf("after binding %q the account is %q, %v", step.account, got, err)
		}
	}
	if _, _, err := s.ArchiveThread(thr.ID); err != nil {
		t.Fatal(err)
	}
	other := makeThread("thread-bind-other", "codex")
	if err := s.CreateThread(other); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindThreadAccount(other.ProviderRef(), "acct-codex"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		account string
		want    bool
	}{{"acct-1", true}, {"acct-codex", true}, {"acct-2", false}, {"", false}} {
		if named, err := s.AccountNamedByThreads(tc.account); err != nil || named != tc.want {
			t.Errorf("AccountNamedByThreads(%q) = %v, %v; want %v", tc.account, named, err, tc.want)
		}
	}
	if _, err := s.BindThreadAccount(other.ProviderRef(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindThreadAccount(thr.ProviderRef(), "acct-1"); err != nil {
		t.Fatal(err)
	}
	stale := makeThread(other.ID, "claude").ProviderRef()
	if _, err := s.BindThreadAccount(stale, "acct-1"); !errors.Is(err, ErrThreadProviderChanged) {
		t.Errorf("a binding read on another provider = %v, want ErrThreadProviderChanged", err)
	}
	if _, err := s.BindThreadAccount(makeThread("thread-gone", "claude").ProviderRef(), "acct-1"); !errors.Is(err, ErrThreadGone) {
		t.Errorf("binding a thread that does not exist = %v, want ErrThreadGone", err)
	}
	mustExec(t, s.db, `UPDATE threads SET delete_claim = 'delete-1' WHERE id = ?`, other.ID)
	if _, err := s.BindThreadAccount(other.ProviderRef(), "acct-1"); !errors.Is(err, ErrThreadDeleting) {
		t.Errorf("binding a thread a delete claims = %v, want ErrThreadDeleting", err)
	}
	if _, err := s.UpsertItem(Item{ID: "i1", ThreadID: thr.ID, TurnIndex: 1, Kind: "user_text", Role: "user", Status: "completed", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindThreadAccount(thr.ProviderRef(), ""); !errors.Is(err, ErrThreadAccountLocked) {
		t.Errorf("rebinding a thread with history = %v, want ErrThreadAccountLocked", err)
	}
	if _, got, err := s.ThreadAccount(thr.ID); err != nil || got != "acct-1" {
		t.Fatalf("a refused rebinding left the account %q, %v; want acct-1", got, err)
	}
	if _, _, err := s.ThreadAccount("thread-gone"); !errors.Is(err, ErrThreadGone) {
		t.Errorf("the account of a thread that does not exist = %v, want ErrThreadGone", err)
	}
}

// A draft has started once a provider session was recorded for it or fork
// wiring points it at another conversation, even with no timeline row: its
// account is fixed from then on.
func TestAStartedDraftKeepsItsAccount(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for column, value := range map[string]any{
		"session_ref":              "session-1",
		"pending_fork_session_ref": "session-2",
		"fork_source_thread_id":    "source",
		"fork_preparing":           1,
	} {
		thr := makeThread("thread-"+column, "codex")
		if err := s.CreateThread(thr); err != nil {
			t.Fatal(err)
		}
		mustExec(t, s.db, `UPDATE threads SET `+column+` = ? WHERE id = ?`, value, thr.ID)
		if _, err := s.BindThreadAccount(thr.ProviderRef(), "acct-1"); !errors.Is(err, ErrThreadAccountLocked) {
			t.Errorf("binding a draft with %s set = %v, want ErrThreadAccountLocked", column, err)
		}
	}
}

// Only a thread of a provider whose threads can take a dedicated account
// takes one; any thread can go back to the pool.
func TestOnlyClaudeAndCodexThreadsTakeADedicatedAccount(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, providerName := range []string{"agy", "claude-tui"} {
		thr := makeThread("thread-"+providerName, providerName)
		if err := s.CreateThread(thr); err != nil {
			t.Fatal(err)
		}
		if _, err := s.BindThreadAccount(thr.ProviderRef(), "acct-1"); !errors.Is(err, ErrThreadAccountProvider) {
			t.Errorf("binding a %s thread = %v, want ErrThreadAccountProvider", providerName, err)
		}
		if _, err := s.BindThreadAccount(thr.ProviderRef(), ""); err != nil {
			t.Errorf("returning a %s thread to the pool: %v", providerName, err)
		}
		if _, got, err := s.ThreadAccount(thr.ID); err != nil || got != "" {
			t.Errorf("%s thread account = %q, %v; want the pool", providerName, got, err)
		}
	}
}

// A draft bound to a dedicated account keeps its provider: the account is
// that provider's. Its model settings still change, and a draft in the pool
// still switches provider.
func TestABoundDraftKeepsItsProvider(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	thr := makeThread("thread-bound-draft", "claude")
	if err := s.CreateThread(thr); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BindThreadAccount(thr.ProviderRef(), "acct-1"); err != nil {
		t.Fatal(err)
	}
	settings := thr.ModelSettings()
	settings.Provider = "codex"
	if err := s.UpdateThreadModelSettings(thr.ID, "claude", settings); !errors.Is(err, ErrThreadAccountBound) {
		t.Fatalf("a provider switch of a bound draft = %v, want ErrThreadAccountBound", err)
	}
	settings = thr.ModelSettings()
	settings.Model = "another-model"
	if err := s.UpdateThreadModelSettings(thr.ID, "claude", settings); err != nil {
		t.Fatalf("a model change of a bound draft: %v", err)
	}
	if got, err := s.GetThread(thr.ID); err != nil || got.Provider != "claude" || got.Model != "another-model" {
		t.Fatalf("bound draft = %q/%q, %v; want claude/another-model", got.Provider, got.Model, err)
	}

	if _, err := s.BindThreadAccount(thr.ProviderRef(), ""); err != nil {
		t.Fatal(err)
	}
	settings.Provider = "codex"
	if err := s.UpdateThreadModelSettings(thr.ID, "claude", settings); err != nil {
		t.Fatalf("a provider switch of a draft in the pool: %v", err)
	}
}

// A fork runs on its source's account, whatever its provider and cut, and
// a fork of a fork on the account its source took; a fork of a thread in
// the pool stays in the pool. A holder of a bound thread is in the pool.
func TestAForkRunsOnItsSourcesAccount(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	source := func(id, providerName, accountID string) string {
		thread := makeThread(id, providerName)
		if err := s.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		if _, err := s.BindThreadAccount(thread.ProviderRef(), accountID); err != nil {
			t.Fatal(err)
		}
		for turn := range 2 {
			row := Item{ID: fmt.Sprintf("%s-user-%d", id, turn), ThreadID: id, TurnIndex: turn, Kind: "user_text", Role: "user", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}
			if err := insertCarded(s, row); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	fork := func(sourceID, id string, cut ForkCut) string {
		live := mustLiveSession(t, s, sourceID)
		if err := s.CreatePointerFork(makeThread(id, live.provider), live, cut, testInterruptedSummary, 2); err != nil {
			t.Fatal(err)
		}
		return id
	}
	claudeSource := source("bound-claude", "claude", "acct-claude")
	codexSource := source("bound-codex", "codex", "acct-codex")
	poolSource := source("pool-claude", "claude", "")
	claudeFork := fork(claudeSource, "fork-claude", ForkCut{})
	want := map[string]string{
		claudeFork: "acct-claude",
		fork(claudeSource, "fork-at-turn", throughTurn(0)):                               "acct-claude",
		fork(claudeSource, "fork-empty", throughTurn(-1)):                                "acct-claude",
		fork(claudeSource, "fork-at-item", ForkCut{BeforeItemID: "bound-claude-user-1"}): "acct-claude",
		fork(claudeFork, "fork-of-fork", ForkCut{}):                                      "acct-claude",
		fork(codexSource, "fork-codex", throughTurn(0)):                                  "acct-codex",
		fork(poolSource, "fork-pool", ForkCut{}):                                         "",
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	holder, err := createHolderTx(tx, claudeSource)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	want[holder] = ""
	for id, account := range want {
		if _, got, err := s.ThreadAccount(id); err != nil || got != account {
			t.Errorf("thread %s has account %q, %v; want %q", id, got, err, account)
		}
	}

	// A fork of a bound thread into another provider would carry an account
	// that provider cannot run on: refused, with no fork row left.
	live := mustLiveSession(t, s, claudeSource)
	if err := s.CreatePointerFork(makeThread("fork-other-provider", "codex"), live, ForkCut{}, testInterruptedSummary, 2); !errors.Is(err, ErrThreadAccountBound) {
		t.Errorf("a codex fork of a bound claude thread = %v, want ErrThreadAccountBound", err)
	}
	if _, err := s.GetThread("fork-other-provider"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the refused fork left a row: %v", err)
	}
}

// An assistant handoff's settings copy cannot move a bound successor to the
// old thread's provider: the handoff is refused whole, and the successor
// keeps its provider and its account. A successor of the same provider takes
// the copy and keeps its account.
func TestAHandOffKeepsABoundSuccessorsProvider(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, id := range []string{"old", "bound-claude"} {
		mustCreateThread(t, s, id)
	}
	mustCreateAssistant(t, s, "old", "/h/old")
	mustExec(t, s.db, `UPDATE threads SET provider = 'codex' WHERE id = 'old'`)
	successor := makeThread("bound-claude", "claude").ProviderRef()
	if _, err := s.BindThreadAccount(successor, "acct-1"); err != nil {
		t.Fatal(err)
	}
	mustPlaceInHome(t, s, "bound-claude", "/h/old")
	if _, err := s.HandOffAssistant("old", "bound-claude", 500); err == nil || !strings.Contains(err.Error(), "bound to a dedicated account") {
		t.Fatalf("a handoff that moves a bound successor to another provider = %v, want the refusal", err)
	}
	if ref, account, err := s.ThreadAccount("bound-claude"); err != nil || ref.Provider() != "claude" || account != "acct-1" {
		t.Fatalf("successor after the refused handoff = %q bound to %q, %v; want claude bound to acct-1", ref.Provider(), account, err)
	}
	if agent, found, _ := s.GetStandingAgent("old"); !found || agent.ThreadID != "old" {
		t.Fatal("a refused handoff moved the record")
	}

	mustExec(t, s.db, `UPDATE threads SET provider = 'claude', model = 'other-model' WHERE id = 'old'`)
	if _, err := s.HandOffAssistant("old", "bound-claude", 600); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetThread("bound-claude")
	if err != nil || got.Provider != "claude" || got.Model != "other-model" {
		t.Fatalf("successor = %q/%q, %v; want the old thread's claude settings", got.Provider, got.Model, err)
	}
	if _, account, _ := s.ThreadAccount("bound-claude"); account != "acct-1" {
		t.Fatalf("successor account = %q, want acct-1", account)
	}
}

// A thread bound to a dedicated account is not sent to another computer,
// moved or copied; a pool thread is, as before.
func TestABoundThreadStaysOnThisComputer(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, kind := range []string{"move", "copy"} {
		bound, pooled := makeThread("thread-bound-"+kind, "claude"), makeThread("thread-pool-"+kind, "claude")
		for _, thr := range []Thread{bound, pooled} {
			if err := s.CreateThread(thr); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.BindThreadAccount(bound.ProviderRef(), "acct-1"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateThreadTransfer(transferRequest(bound.ID, kind, "outgoing")); !errors.Is(err, ErrThreadAccountStaysHere) {
			t.Errorf("a %s of a bound thread = %v, want ErrThreadAccountStaysHere", kind, err)
		}
		if _, err := s.CreateThreadTransfer(transferRequest(pooled.ID, kind, "outgoing")); err != nil {
			t.Errorf("a %s of a pool thread: %v", kind, err)
		}
	}
}

// A thread this computer is moving, or moved away, is not bound: the bind
// refuses it with the transfer's reason, as every other door does.
func TestAThreadMovedAwayIsNotBound(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	thr := makeThread("thread-moved-away", "claude")
	if err := s.CreateThread(thr); err != nil {
		t.Fatal(err)
	}
	move, err := s.CreateThreadTransfer(transferRequest(thr.ID, "move", "outgoing"))
	if err != nil {
		t.Fatal(err)
	}
	var transfer *ThreadTransferError
	if _, err := s.BindThreadAccount(thr.ProviderRef(), "acct-1"); !errors.As(err, &transfer) || transfer.Moved {
		t.Fatalf("a bind during the move = %v, want the pending transfer's refusal", err)
	}
	advanceTransfer(t, s, move.ID, "prepared", "committed", "complete")
	if _, err := s.BindThreadAccount(thr.ProviderRef(), "acct-1"); !errors.As(err, &transfer) || !transfer.Moved {
		t.Fatalf("a bind after the move = %v, want the moved refusal", err)
	}
	if _, account, err := s.ThreadAccount(thr.ID); err != nil || account != "" {
		t.Fatalf("account after the refusals = %q, %v; want the pool", account, err)
	}
}
