package app

import (
	"context"
	"database/sql"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
)

// A writer that read the thread row and then writes it must write only the
// columns it owns: a write to another column that lands between its read and
// its write (a followed worktree move, a rename) has to survive.

// storeWriteFrame matches a goroutine frame inside a store write.
var storeWriteFrame = regexp.MustCompile(`agent-overflow/internal/store\.\(\*Store\)\.(Update|Upsert|Delete|Commit|Set|Rename|Mark|Create|Record|Clear|HandOff|apply)`)

// landWhileStoreWriteWaits holds SQLite's write lock with landSQL applied but
// not committed, runs op, and commits once op waits inside a store write.
// By then op has read the row, before landSQL was visible to it, so a write
// of the whole row it read would undo landSQL.
//
// The commit has to land inside the store's busy timeout, a fixed real-time
// window, after a scan of every goroutine's stack finds op waiting, so a
// test that uses it runs serial: beside the parallel suite the scan can
// outlast the window and op's write fails with SQLITE_BUSY.
func landWhileStoreWriteWaits(t *testing.T, dbPath, opFrame string, op func() error, landSQL string, args ...any) {
	t.Helper()
	blocker, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("open blocker: %v", err)
	}
	t.Cleanup(func() { _ = blocker.Close() })
	blocker.SetMaxOpenConns(1)
	ctx := context.Background()
	held, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatalf("blocker conn: %v", err)
	}
	defer func() { _ = held.Close() }()
	if _, err := held.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("take write lock: %v", err)
	}
	if _, err := held.ExecContext(ctx, landSQL, args...); err != nil {
		_, _ = held.ExecContext(ctx, "ROLLBACK")
		t.Fatalf("land %q: %v", landSQL, err)
	}
	done := make(chan error, 1)
	go func() { done <- op() }()
	waiting := awaitStoreWriteIn(opFrame, done)
	if _, err := held.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatalf("commit landed write: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("op: %v", err)
	}
	if !waiting {
		t.Fatalf("%s never waited on the store's write lock", opFrame)
	}
}

// awaitStoreWriteIn reports whether a goroutine running fn reached a store
// write before done delivered. done is left for the caller to read.
func awaitStoreWriteIn(fn string, done chan error) bool {
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		n := runtime.Stack(buf, true)
		if n == len(buf) {
			buf = make([]byte, 2*len(buf))
			continue
		}
		for _, stack := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(stack, fn) && storeWriteFrame.MatchString(stack) {
				return true
			}
		}
		select {
		case err := <-done:
			done <- err
			return false
		case <-time.After(time.Millisecond):
		}
	}
	return false
}

// A `/effort` the live session adopted writes the effort and nothing else.
func TestEffortSyncKeepsAMoveThatLandedAfterItsRead(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	thread := testThread("thread-effort-move")
	thread.Provider = string(provider.Claude)
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	const token = "token-effort-move"
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Claude), Token: token})
	elsewhere := thread.WorkspacePath + "-elsewhere"
	landWhileStoreWriteWaits(t, dbPath, "syncThreadEffortFromWire", func() error {
		app.syncThreadEffortFromWire(thread.ID, token, provider.EffortLow, false)
		return nil
	}, `UPDATE threads SET workspace_path = ? WHERE id = ?`, elsewhere, thread.ID)
	stored, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if stored.WorkspacePath != elsewhere || stored.ReasoningEffort != string(provider.EffortLow) {
		t.Fatalf("row = workspace %q effort %q, want %q and low", stored.WorkspacePath, stored.ReasoningEffort, elsewhere)
	}
}

// A checkout move writes the workspace, worktree and branch and nothing
// else; create and switch commit through the same commitThreadCheckout.
func TestCheckoutMoveKeepsARenameThatLandedAfterItsRead(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	repo := initMainGitRepo(t)
	testutil.RunGit(t, repo, "branch", "feature/rename-meanwhile")
	project, err := app.ensureProjectForWorkspace(repo)
	if err != nil {
		t.Fatalf("ensureProjectForWorkspace: %v", err)
	}
	thread := testThread("thread-checkout-rename")
	thread.ProjectID = project.ID
	thread.WorkspacePath = repo
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	var worktree string
	landWhileStoreWriteWaits(t, dbPath, "AttachThreadWorktree", func() error {
		updated, err := app.AttachThreadWorktree(thread.ID, "feature/rename-meanwhile")
		worktree = updated.WorktreePath
		return err
	}, `UPDATE threads SET title = ? WHERE id = ?`, "Renamed meanwhile", thread.ID)
	t.Cleanup(func() { _ = app.gitCore().RemoveWorktreeForce(repo, worktree, true) })
	stored, err := app.store.GetThread(thread.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if stored.Title != "Renamed meanwhile" || !samePath(stored.WorkspacePath, worktree) || worktree == "" {
		t.Fatalf("row = title %q workspace %q, want the rename and %q", stored.Title, stored.WorkspacePath, worktree)
	}
}

// An assistant handoff reads the old thread first and archives it last: the
// archive writes that column alone, so a rename landing between keeps.
func TestAssistantHandOffKeepsARenameThatLandedAfterItsRead(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	project := store.Project{ID: "handoff-project", Path: t.TempDir(), Name: "Handoff", CreatedAt: 1, UpdatedAt: 1}
	if _, err := app.store.CreateProject(project); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	// The successor's opening block starts a session.
	installMockClaudeReplies(t, app, "ready")
	old := testThread("thread-handoff-rename")
	old.ProjectID = project.ID
	old.WorkspacePath = project.Path
	old.Provider, old.Model = string(provider.Claude), "claude-opus-4-7"
	if err := app.store.CreateThread(old); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	testAssistant(t, app, old.ID)
	next, err := app.StartNextAssistantThread(t.Context(), old.ID)
	if err != nil {
		t.Fatalf("StartNextAssistantThread: %v", err)
	}
	landWhileStoreWriteWaits(t, dbPath, "handOffToNextThread", func() error {
		handOff, err := app.handOffToNextThread(t.Context(), next.ID)
		if handOff != nil {
			app.finishNextThreadHandOff(handOff)
		}
		return err
	}, `UPDATE threads SET title = ? WHERE id = ?`, "Renamed meanwhile", old.ID)
	stored, err := app.store.GetThread(old.ID)
	if err != nil {
		t.Fatalf("GetThread: %v", err)
	}
	if stored.Title != "Renamed meanwhile" || !stored.Archived || stored.PastAgentID != old.ID {
		t.Fatalf("old row = title %q archived %v past agent %q, want the rename kept on the archived past thread", stored.Title, stored.Archived, stored.PastAgentID)
	}
}

// A draft save and erase read the thread's listing before they write, inside
// one transaction; a write another connection holds is waited out, not
// failed.
func TestDraftWritesWaitForAWriteThatLandedAfterTheirRead(t *testing.T) {
	app, dbPath := newTestAppWithStorePath(t)
	thread := testThread("thread-draft-wait")
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	landWhileStoreWriteWaits(t, dbPath, "SaveDraft", func() error {
		return app.SaveDraft(t.Context(), thread.ID, "typed", nil, nil, nil)
	}, `UPDATE threads SET title = ? WHERE id = ?`, "Renamed meanwhile", thread.ID)
	if listed, err := app.store.ThreadListed(thread.ID); err != nil || !listed {
		t.Fatalf("ThreadListed after the save = %v, %v", listed, err)
	}
	landWhileStoreWriteWaits(t, dbPath, "SaveDraft", func() error {
		return app.SaveDraft(t.Context(), thread.ID, "", nil, nil, nil)
	}, `UPDATE threads SET title = ? WHERE id = ?`, "Renamed again", thread.ID)
	if listed, err := app.store.ThreadListed(thread.ID); err != nil || listed {
		t.Fatalf("ThreadListed after the erase = %v, %v", listed, err)
	}
}
