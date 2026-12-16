package app

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/claudeconfig"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccountapp"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/store"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

// No running app binds a thread to a dedicated account or runs one in a
// dedicated home: dedicatedAccountsOn, the one place "off" lives, is
// assigned nowhere in the package's production code, so it keeps its zero
// value outside tests; dedicatedAccounts is its only reader, and the
// account read the resolver uses, the bind, the removal and the start of
// the dedicated usage poll are dedicatedAccounts' only callers.
func TestDedicatedAccountsAreOffOutsideTests(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	readers := map[string]bool{"dedicatedAccounts": true}
	callers := map[string]bool{"threadAccountID": true, "bindThreadAccount": true, "removeDedicatedAccount": true, "startDedicatedUsagePoll": true}
	const field = "dedicatedAccountsOn"
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, _ := decl.(*ast.FuncDecl)
			within := ""
			if fn != nil {
				within = fn.Name.Name
			}
			ast.Inspect(decl, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == field {
							t.Errorf("%s assigns %s: only tests may turn dedicated accounts on", fset.Position(n.Pos()), field)
						}
					}
				case *ast.KeyValueExpr:
					if key, ok := n.Key.(*ast.Ident); ok && key.Name == field {
						t.Errorf("%s sets %s in a literal: only tests may turn dedicated accounts on", fset.Position(n.Pos()), field)
					}
				case *ast.UnaryExpr:
					if sel, ok := n.X.(*ast.SelectorExpr); ok && n.Op == token.AND && sel.Sel.Name == field {
						t.Errorf("%s takes the address of %s: only tests may turn dedicated accounts on", fset.Position(n.Pos()), field)
					}
				case *ast.SelectorExpr:
					if n.Sel.Name == field && !readers[within] {
						t.Errorf("%s reads %s outside dedicatedAccounts", fset.Position(n.Pos()), field)
					}
					if n.Sel.Name == "dedicatedAccounts" && !callers[within] {
						t.Errorf("%s calls dedicatedAccounts outside threadAccountID, bindThreadAccount, removeDedicatedAccount and startDedicatedUsagePoll", fset.Position(n.Pos()))
					}
				}
				return true
			})
		}
	}
}

// noDedicatedSessions is a removal's session port for an account no session
// runs on.
func noDedicatedSessions(context.Context) ([]string, error) { return nil, nil }

// dedicatedRig is an App with an account manager over its own provider home
// and one dedicated account each for Claude and Codex.
type dedicatedRig struct {
	app         *App
	accounts    *provideraccounts.Store
	credentials *provideraccounts.Credentials
	claudeID    string
	codexID     string
}

func newDedicatedRig(t *testing.T) *dedicatedRig {
	t.Helper()
	app := newTestAppWithStore(t)
	accounts, err := provideraccounts.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	credentials := newTestProviderCredentials(t, testProviderHome(t, app))
	app.providerAccounts = newProviderAccountManager(app)
	if err := app.providerAccounts.Attach(accounts, credentials, filepath.Join(t.TempDir(), "audit.log")); err != nil {
		t.Fatal(err)
	}
	rig := &dedicatedRig{app: app, accounts: accounts, credentials: credentials}
	rig.claudeID = rig.addAccount(t, "claude")
	rig.codexID = rig.addAccount(t, "codex")
	return rig
}

// addAccount saves a dedicated account of providerName with its home.
func (r *dedicatedRig) addAccount(t *testing.T, providerName string) string {
	t.Helper()
	homeOf := func(id string) (string, error) { return r.credentials.DedicatedHomeDir(providerName, id) }
	id, err := r.accounts.ReserveDedicatedHome(providerName, homeOf)
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := homeOf(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.accounts.AddDedicated(providerName, provideraccounts.DedicatedAccount{ID: id, Email: "dedicated@example.com"}); err != nil {
		t.Fatal(err)
	}
	return id
}

func (r *dedicatedRig) thread(t *testing.T, id, providerName string) store.ThreadProviderRef {
	t.Helper()
	thread := testThread(id)
	thread.Provider = providerName
	if err := r.app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	return thread.ProviderRef()
}

func (r *dedicatedRig) canonical(t *testing.T) provider.Home {
	t.Helper()
	home, err := r.app.canonicalHome()
	if err != nil {
		t.Fatal(err)
	}
	return home.Home()
}

// While dedicated accounts are off, nothing binds a thread, and a bound
// thread runs in the canonical home exactly as before. While they are on, a
// bound thread runs in its account's home and an unbound one in the
// canonical home.
func TestAThreadRunsInItsDedicatedHomeOnlyWhileTheSwitchIsOn(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	unbound := rig.thread(t, "unbound", "codex")
	bound := rig.thread(t, "bound", "codex")

	if err := app.bindThreadAccount(t.Context(), bound.ID(), rig.codexID); !errors.Is(err, errDedicatedAccountsOff) {
		t.Fatalf("bind while off = %v, want errDedicatedAccountsOff", err)
	}
	app.dedicatedAccountsOn = true
	if err := app.bindThreadAccount(t.Context(), bound.ID(), rig.codexID); err != nil {
		t.Fatal(err)
	}
	dedicated, err := rig.credentials.DedicatedHome("codex", rig.codexID)
	if err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[store.ThreadProviderRef]provider.Home{unbound: rig.canonical(t), bound: dedicated} {
		if got, err := app.threadHome(ref); err != nil || got != want {
			t.Errorf("threadHome(%s) while on = %v, %v; want %v", ref.ID(), got, err, want)
		}
	}
	app.dedicatedAccountsOn = false
	if got, err := app.threadHome(bound); err != nil || got != rig.canonical(t) {
		t.Errorf("threadHome(bound) while off = %v, %v; want the canonical home", got, err)
	}
}

// A bound thread whose account was removed, or whose account is another
// provider's, is refused with the reason before anything launches; it never
// falls back to the pool. The removed account's home stays while the thread
// names it.
func TestABoundThreadWithNoUsableAccountIsRefused(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	removed := rig.thread(t, "removed", "codex")
	if err := app.bindThreadAccount(t.Context(), removed.ID(), rig.codexID); err != nil {
		t.Fatal(err)
	}
	named := func() (bool, error) { return app.store.AccountNamedByThreads(rig.codexID) }
	if _, err := app.providerAccounts.RemoveDedicatedAccount(t.Context(), "codex", rig.codexID, provideraccountapp.DedicatedRemovalPorts{Named: named, EndSessions: noDedicatedSessions}); err != nil {
		t.Fatal(err)
	}
	crossed := rig.thread(t, "crossed", "codex")
	if err := app.bindThreadAccount(t.Context(), crossed.ID(), rig.claudeID); !errors.Is(err, provideraccountapp.ErrDedicatedAccountMissing) {
		t.Fatalf("binding a Codex thread to a Claude account = %v, want ErrDedicatedAccountMissing", err)
	}
	// A row naming another provider's account cannot be written through
	// the bind; the resolver refuses one all the same.
	if _, err := app.store.BindThreadAccount(crossed, rig.claudeID); err != nil {
		t.Fatal(err)
	}
	for ref, reason := range map[store.ThreadProviderRef]string{
		removed: "which was removed",
		crossed: "which is not a dedicated account of this provider",
	} {
		home, err := app.threadHome(ref)
		if err == nil || !strings.Contains(err.Error(), reason) || !home.IsZero() {
			t.Errorf("threadHome(%s) = %v, %v; want a refusal saying %q", ref.ID(), home, err, reason)
		}
	}
	dir, err := rig.credentials.DedicatedHomeDir("codex", rig.codexID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the home of a removed account a thread names is gone: %v", err)
	}
}

// Neither an Antigravity thread nor a Claude terminal thread can be bound,
// and a Claude terminal thread is refused a dedicated account's home.
func TestAgyAndClaudeTerminalThreadsCannotBeBound(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	for _, providerName := range []string{"agy", "claude-tui"} {
		ref := rig.thread(t, providerName+"-thread", providerName)
		err := app.bindThreadAccount(t.Context(), ref.ID(), rig.claudeID)
		if !errors.Is(err, provideraccounts.ErrNoDedicatedAccounts) {
			t.Errorf("bind a %s thread = %v, want ErrNoDedicatedAccounts", providerName, err)
		}
		if _, accountID, err := app.store.ThreadAccount(ref.ID()); err != nil || accountID != "" {
			t.Errorf("%s thread account = %q, %v; want the pool", providerName, accountID, err)
		}
	}
	tui := store.Thread{ID: "claude-tui-thread", Provider: "claude-tui"}.ProviderRef()
	if home, err := app.threadHomeFor(tui, rig.claudeID); err == nil || !home.IsZero() {
		t.Errorf("the home of a claude-tui thread on a dedicated account = %v, %v; want a refusal", home, err)
	}
}

// The boot step deletes the home of a removed account no thread names and
// keeps the home of one a thread names.
func TestTheBootSettlesRemovedDedicatedHomes(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	ref := rig.thread(t, "bound", "claude")
	if err := app.bindThreadAccount(t.Context(), ref.ID(), rig.claudeID); err != nil {
		t.Fatal(err)
	}
	keepNamed := func() (bool, error) { return true, nil }
	for providerName, id := range map[string]string{"claude": rig.claudeID, "codex": rig.codexID} {
		if _, err := app.providerAccounts.RemoveDedicatedAccount(context.WithoutCancel(t.Context()), providerName, id, provideraccountapp.DedicatedRemovalPorts{Named: keepNamed, EndSessions: noDedicatedSessions}); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.settleDedicatedHomes(); err != nil {
		t.Fatal(err)
	}
	for providerName, want := range map[string]bool{"claude": true, "codex": false} {
		id := map[string]string{"claude": rig.claudeID, "codex": rig.codexID}[providerName]
		dir, err := rig.credentials.DedicatedHomeDir(providerName, id)
		if err != nil {
			t.Fatal(err)
		}
		_, statErr := os.Stat(dir)
		if got := statErr == nil; got != want {
			t.Errorf("%s dedicated home exists = %t, want %t (%v)", providerName, got, want, statErr)
		}
	}
}

// A draft bound to a removed account moves to another checkout: it has no
// transcript to relocate, so no home is resolved for it. A started thread
// bound to a removed account is refused with the reason.
func TestADraftOfARemovedAccountChangesCheckout(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	draft := rig.thread(t, "draft", "claude")
	started := rig.thread(t, "started", "claude")
	for _, ref := range []store.ThreadProviderRef{draft, started} {
		if err := app.bindThreadAccount(t.Context(), ref.ID(), rig.claudeID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := app.store.UpdateSessionRef(started.ID(), "session-1"); err != nil {
		t.Fatal(err)
	}
	named := func() (bool, error) { return app.store.AccountNamedByThreads(rig.claudeID) }
	if _, err := app.providerAccounts.RemoveDedicatedAccount(t.Context(), "claude", rig.claudeID, provideraccountapp.DedicatedRemovalPorts{Named: named, EndSessions: noDedicatedSessions}); err != nil {
		t.Fatal(err)
	}
	move := threadCheckoutMove{previousWorkspace: "/tmp/workspace", label: "attach worktree"}
	for ref, wantErr := range map[store.ThreadProviderRef]bool{draft: false, started: true} {
		thread, err := app.store.GetThread(ref.ID())
		if err != nil {
			t.Fatal(err)
		}
		thread.WorkspacePath, thread.WorktreePath = "/tmp/other-checkout", "/tmp/other-checkout"
		_, err = app.commitThreadCheckout(thread, move)
		switch {
		case wantErr && (err == nil || !strings.Contains(err.Error(), "which was removed")):
			t.Errorf("checkout change of the started thread = %v, want the refusal", err)
		case !wantErr && err != nil:
			t.Errorf("checkout change of the draft: %v", err)
		}
	}
	if got, err := app.store.GetThread(draft.ID()); err != nil || got.WorkspacePath != "/tmp/other-checkout" {
		t.Fatalf("draft workspace = %q, %v; want the other checkout", got.WorkspacePath, err)
	}
	if got, err := app.store.GetThread(started.ID()); err != nil || got.WorkspacePath != "/tmp/workspace" {
		t.Fatalf("started thread workspace = %q, %v; want it unmoved", got.WorkspacePath, err)
	}
}

// A binding is refused while the thread has a provider session, live or
// starting, so no session runs in another home than its row names; the
// draft returns to the pool through the same path.
func TestABindingNeedsAThreadWithNoSession(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	live := rig.thread(t, "live", "codex")
	app.sessionManager().put(live.ID(), session{Provider: "codex", Token: "live-token"})
	if err := app.bindThreadAccount(t.Context(), live.ID(), rig.codexID); !errors.Is(err, store.ErrThreadAccountLocked) {
		t.Fatalf("binding a thread with a live session = %v, want ErrThreadAccountLocked", err)
	}
	app.sessionManager().take(live.ID())

	starting := rig.thread(t, "starting", "codex")
	start, leader := app.sessionManager().beginStart(starting.ID())
	if !leader {
		t.Fatal("no start slot")
	}
	if err := app.bindThreadAccount(t.Context(), starting.ID(), rig.codexID); !errors.Is(err, store.ErrThreadAccountLocked) {
		t.Fatalf("binding a thread whose session is starting = %v, want ErrThreadAccountLocked", err)
	}
	app.sessionManager().finishStart(starting.ID(), start)
	for _, ref := range []store.ThreadProviderRef{live, starting} {
		if _, account, err := app.store.ThreadAccount(ref.ID()); err != nil || account != "" {
			t.Fatalf("%s account after a refused binding = %q, %v; want the pool", ref.ID(), account, err)
		}
	}

	if err := app.bindThreadAccount(t.Context(), starting.ID(), rig.codexID); err != nil {
		t.Fatal(err)
	}
	if app.sessionManager().liveOrStarting(starting.ID()) {
		t.Fatal("the binding left the thread's start slot held")
	}
	if err := app.bindThreadAccount(t.Context(), starting.ID(), ""); err != nil {
		t.Fatalf("returning the draft to the pool: %v", err)
	}
	if _, account, err := app.store.ThreadAccount(starting.ID()); err != nil || account != "" {
		t.Fatalf("account after returning to the pool = %q, %v", account, err)
	}
}

// orphanAccount leaves what a power failure can: threads naming a dedicated
// account whose record and home are gone, because the delete or rebind that
// had left the account unnamed was lost after the home was deleted. It binds
// a started thread and a draft to a new Codex account, then drops the
// account as if no thread named it.
func (r *dedicatedRig) orphanAccount(t *testing.T) (started, draft store.ThreadProviderRef, accountID string) {
	t.Helper()
	accountID = r.addAccount(t, "codex")
	started = r.thread(t, "orphan-started", "codex")
	draft = r.thread(t, "orphan-draft", "codex")
	for _, ref := range []store.ThreadProviderRef{started, draft} {
		if err := r.app.bindThreadAccount(t.Context(), ref.ID(), accountID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.app.store.UpsertItem(store.Item{ID: "orphan-item", ThreadID: started.ID(), TurnIndex: 1, Kind: "user_text",
		Role: "user", Status: "completed", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
		t.Fatal(err)
	}
	unnamed := func() (bool, error) { return false, nil }
	if _, err := r.app.providerAccounts.RemoveDedicatedAccount(t.Context(), "codex", accountID, provideraccountapp.DedicatedRemovalPorts{Named: unnamed, EndSessions: noDedicatedSessions}); err != nil {
		t.Fatal(err)
	}
	dir, err := r.credentials.DedicatedHomeDir("codex", accountID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.accounts.Dedicated("codex", accountID); ok {
		t.Fatal("the account's record survived")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the account's home survived: %v", err)
	}
	return started, draft, accountID
}

// A thread naming an account with no record and no home is refused a start
// with the reason, and nothing runs for it.
func TestAThreadOfALostAccountIsRefusedAStart(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	started, draft, _ := rig.orphanAccount(t)
	for _, ref := range []store.ThreadProviderRef{started, draft} {
		err := app.startSession(t.Context(), ref.ID())
		if err == nil || !strings.Contains(err.Error(), "which is not a dedicated account of this provider") {
			t.Errorf("start of %s = %v, want the refusal with its reason", ref.ID(), err)
		}
		if app.sessionManager().liveOrStarting(ref.ID()) {
			t.Errorf("%s has a session after the refusal", ref.ID())
		}
	}
}

// A thread naming an account with no record and no home is deleted like any
// other, started or a draft.
func TestAThreadOfALostAccountCanBeDeleted(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	started, draft, _ := rig.orphanAccount(t)
	for _, ref := range []store.ThreadProviderRef{started, draft} {
		if _, err := app.DeleteThread(ref.ID()); err != nil {
			t.Fatalf("delete %s: %v", ref.ID(), err)
		}
		if _, _, err := app.store.ThreadAccount(ref.ID()); !errors.Is(err, store.ErrThreadGone) {
			t.Fatalf("%s after its delete: %v, want ErrThreadGone", ref.ID(), err)
		}
	}
}

// A draft naming an account with no record and no home is rebound to a live
// account and returned to the pool.
func TestADraftOfALostAccountCanBeRebound(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	_, draft, _ := rig.orphanAccount(t)
	if err := app.bindThreadAccount(t.Context(), draft.ID(), rig.codexID); err != nil {
		t.Fatalf("rebind the draft to a live account: %v", err)
	}
	want, err := rig.credentials.DedicatedHome("codex", rig.codexID)
	if err != nil {
		t.Fatal(err)
	}
	if home, err := app.threadHome(draft); err != nil || home != want {
		t.Fatalf("home after the rebind = %v, %v; want %v", home, err, want)
	}
	if err := app.bindThreadAccount(t.Context(), draft.ID(), ""); err != nil {
		t.Fatalf("return the draft to the pool: %v", err)
	}
	if home, err := app.threadHome(draft); err != nil || home != rig.canonical(t) {
		t.Fatalf("home in the pool = %v, %v; want the canonical home", home, err)
	}
}

// Every thread and account listing answers with a thread of a lost account
// present, and the boot's settle of dedicated homes succeeds with it.
func TestListingsAndTheSettleTakeAThreadOfALostAccount(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	started, draft, _ := rig.orphanAccount(t)
	threads, err := app.ListThreads()
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	listed := map[string]bool{}
	for _, thread := range threads {
		listed[thread.ID] = true
	}
	// The sidebar lists a never-sent draft only once it is real, bound or
	// not; the draft is read by id.
	if !listed[started.ID()] {
		t.Fatalf("ListThreads left out the started thread of the lost account: %v", listed)
	}
	if _, err := app.GetThread(draft.ID()); err != nil {
		t.Fatalf("GetThread of the draft: %v", err)
	}
	if _, err := app.ListArchivedThreads(); err != nil {
		t.Fatalf("ListArchivedThreads: %v", err)
	}
	if _, err := app.ListProviderAccounts(); err != nil {
		t.Fatalf("ListProviderAccounts: %v", err)
	}
	if err := app.settleDedicatedHomes(); err != nil {
		t.Fatalf("settle the dedicated homes: %v", err)
	}
}

// An app boots with threads naming a dedicated account that has no record
// and no home: every step before clients runs without a failure.
func TestTheAppBootsWithAThreadOfALostAccount(t *testing.T) {
	a := newBootTestApp(t)
	a.dedicatedAccountsOn = true
	dbDir := filepath.Join(a.dataDirOverride, "agent-overflow")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	seed, err := store.New(filepath.Join(dbDir, databaseFileName))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if _, err := seed.CreateProject(store.Project{ID: defaultTestProjectID, Path: "/tmp/workspace", Name: "p", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"lost-started", "lost-draft"} {
		thread := testThread(id)
		if err := seed.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		if _, err := seed.BindThreadAccount(thread.ProviderRef(), "lost-account"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := seed.UpsertItem(store.Item{ID: "lost-item", ThreadID: "lost-started", TurnIndex: 1, Kind: "user_text",
		Role: "user", Status: "completed", Summary: "hi", CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	progress := newRecordingBootProgress("")
	SetBootProgress(a, progress)
	ParkUnattendedWork(a)
	t.Cleanup(func() {
		if err := a.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for i, step := range a.startBeforeClients() {
		if err := step(); err != nil {
			t.Fatalf("boot step %d: %v", i, err)
		}
	}
	if failures := progress.failures(); len(failures) != 0 {
		t.Fatalf("boot failures = %q, want none", failures)
	}
	if _, err := a.ListThreads(); err != nil {
		t.Fatalf("ListThreads after the boot: %v", err)
	}
}

// removalWaitProbe is a context that reports when a removal first waits on
// it: for the uses of its account in flight.
type removalWaitProbe struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (p *removalWaitProbe) Done() <-chan struct{} {
	p.once.Do(func() { close(p.waiting) })
	return p.Context.Done()
}

// beginRemoval starts removing providerName's dedicated account accountID
// while a use of it is in flight, and returns once the removal waits for
// that use; done answers when it finishes.
func beginRemoval(t *testing.T, app *App, providerName, accountID string) (done chan error) {
	t.Helper()
	probe := &removalWaitProbe{Context: t.Context(), waiting: make(chan struct{})}
	done = make(chan error, 1)
	go func() {
		_, err := app.removeDedicatedAccount(probe, providerName, accountID)
		done <- err
	}()
	select {
	case <-probe.waiting:
	case err := <-done:
		t.Fatalf("the removal finished (%v) while a use of its account was in flight", err)
	}
	return done
}

// A removal ends the session of every thread bound to its account and
// returns those threads; a pool thread's session and another account's
// stay. The thread then refuses a start with the reason. A removal is
// refused while dedicated accounts are off.
func TestARemovalEndsTheSessionsOfItsThreads(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	if _, err := app.removeDedicatedAccount(t.Context(), "codex", rig.codexID); !errors.Is(err, errDedicatedAccountsOff) {
		t.Fatalf("a removal while dedicated accounts are off = %v, want errDedicatedAccountsOff", err)
	}
	app.dedicatedAccountsOn = true
	bound := rig.thread(t, "bound", "codex")
	pool := rig.thread(t, "pool", "codex")
	other := rig.thread(t, "other", "claude")
	if err := app.bindThreadAccount(t.Context(), bound.ID(), rig.codexID); err != nil {
		t.Fatal(err)
	}
	if err := app.bindThreadAccount(t.Context(), other.ID(), rig.claudeID); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []store.ThreadProviderRef{bound, pool, other} {
		app.sessionManager().put(ref.ID(), session{Provider: ref.Provider(), Token: ref.ID() + "-token"})
	}

	ended, err := app.removeDedicatedAccount(t.Context(), "codex", rig.codexID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ended) != 1 || ended[0] != bound.ID() {
		t.Fatalf("ended = %v, want the bound thread", ended)
	}
	if app.sessionManager().liveOrStarting(bound.ID()) {
		t.Fatal("the bound thread's session survived the removal of its account")
	}
	for _, ref := range []store.ThreadProviderRef{pool, other} {
		if _, ok := app.sessionManager().get(ref.ID()); !ok {
			t.Errorf("the removal ended %s's session", ref.ID())
		}
	}
	if err := app.startSession(t.Context(), bound.ID()); err == nil || !strings.Contains(err.Error(), "which was removed") {
		t.Fatalf("a start after the removal = %v, want the refusal with its reason", err)
	}
}

// A session start holds a use of its thread's account, so a removal waits
// for it, and a start while a removal waits is refused with the reason.
func TestASessionStartHoldsItsAccount(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	draft := rig.thread(t, "draft", "codex")
	if err := app.bindThreadAccount(t.Context(), draft.ID(), rig.codexID); err != nil {
		t.Fatal(err)
	}
	home, _, release, err := app.sessionThreadHome(draft, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := rig.credentials.DedicatedHome("codex", rig.codexID); home != want {
		t.Fatalf("session home = %v, want the account's home %v", home, want)
	}
	done := beginRemoval(t, app, "codex", rig.codexID)
	if err := app.startSession(t.Context(), draft.ID()); err == nil || !strings.Contains(err.Error(), "which is being removed") {
		t.Fatalf("a start while the account is being removed = %v, want the refusal with its reason", err)
	}
	if app.sessionManager().liveOrStarting(draft.ID()) {
		t.Fatal("a refused start left a session")
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A checkout change of a thread with a live session holds its account from
// before the commit through the restart: while a removal waits, the change
// is refused before anything is committed, and a removal that begins during
// the restart waits for the whole move, whose restart runs on the use the
// checkout holds.
func TestALiveCheckoutHoldsItsAccountThroughTheRestart(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	live := rig.thread(t, "live", "codex")
	if err := app.bindThreadAccount(t.Context(), live.ID(), rig.codexID); err != nil {
		t.Fatal(err)
	}
	app.sessionManager().put(live.ID(), session{Provider: "codex", Token: "live-token"})
	move := threadCheckoutMove{previousWorkspace: "/tmp/workspace", label: "attach worktree"}
	thread, err := app.store.GetThread(live.ID())
	if err != nil {
		t.Fatal(err)
	}
	thread.WorkspacePath, thread.WorktreePath = "/tmp/other-checkout", "/tmp/other-checkout"

	use, err := app.providerAccounts.UseDedicatedHome("codex", rig.codexID)
	if err != nil {
		t.Fatal(err)
	}
	defer use.Release()
	done := beginRemoval(t, app, "codex", rig.codexID)
	if _, err := app.commitThreadCheckout(thread, move); err == nil || !strings.Contains(err.Error(), "which is being removed") {
		t.Fatalf("a live checkout change while the account is being removed = %v, want the refusal", err)
	}
	if got, err := app.store.GetThread(live.ID()); err != nil || got.WorkspacePath != "/tmp/workspace" {
		t.Fatalf("workspace after the refusal = %q, %v; want it unmoved", got.WorkspacePath, err)
	}
	use.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// Again on a fresh account, the removal beginning inside the restart.
	accountID := rig.addAccount(t, "codex")
	again := rig.thread(t, "again", "codex")
	if err := app.bindThreadAccount(t.Context(), again.ID(), accountID); err != nil {
		t.Fatal(err)
	}
	app.sessionManager().put(again.ID(), session{Provider: "codex", Token: "again-token"})
	errorItems := collectErrorItemUpserts(t, app, 4)
	removed := make(chan chan error, 1)
	app.stopSessionFn = func(threadID string) error {
		app.sessionManager().take(threadID)
		removed <- beginRemoval(t, app, "codex", accountID)
		return nil
	}
	thread, err = app.store.GetThread(again.ID())
	if err != nil {
		t.Fatal(err)
	}
	thread.WorkspacePath, thread.WorktreePath = "/tmp/other-checkout", "/tmp/other-checkout"
	if _, err := app.commitThreadCheckout(thread, move); err != nil {
		t.Fatal(err)
	}
	if got, err := app.store.GetThread(again.ID()); err != nil || got.WorkspacePath != "/tmp/other-checkout" {
		t.Fatalf("workspace after the move = %q, %v; want the other checkout", got.WorkspacePath, err)
	}
	// The restart fails here for want of a provider, after the home: what
	// matters is that its start did not ask for a use of its own.
	select {
	case item := <-errorItems:
		t.Logf("restart: %s", item.Summary)
		if strings.Contains(item.Summary, "being removed") {
			t.Fatalf("the restart asked for a use of its own instead of the checkout's: %s", item.Summary)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the restart reported no outcome")
	}
	if err := <-<-removed; err != nil {
		t.Fatal(err)
	}
}

// A removal returns the queued messages of a thread whose session it ends
// to the thread's composer: nobody asked that thread to stop.
func TestARemovalReturnsAThreadsQueueToItsComposer(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	app.ensureTriageRouter()
	holdFlushQueue(app)
	bound := rig.thread(t, "bound", "codex")
	if err := app.bindThreadAccount(t.Context(), bound.ID(), rig.codexID); err != nil {
		t.Fatal(err)
	}
	app.sessionManager().put(bound.ID(), session{Provider: "codex", Token: "bound-token", Liveness: newSessionLiveness(time.Now())})
	if _, err := app.RegisterQueueItem(t.Context(), bound.ID(), "my follow-up", SendMessageOptions{SendID: "follow-up"}); err != nil {
		t.Fatal(err)
	}

	if _, err := app.removeDedicatedAccount(t.Context(), "codex", rig.codexID); err != nil {
		t.Fatal(err)
	}
	draft, ok, err := app.store.GetThreadDraft(bound.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !strings.Contains(draft.Content, "my follow-up") {
		t.Fatalf("composer after the removal = %q (saved %v); want the queued follow-up", draft.Content, ok)
	}
}

// A removal whose session stop fails keeps the login, since the session may
// still run on it, and the account stays removed; removing it again
// deletes the login. A failed stop took the session out of the registry,
// so the second removal has nothing left to end.
func TestARemovalWhoseStopFailsKeepsTheLoginUntilItIsRemovedAgain(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	bound := rig.thread(t, "bound", "codex")
	if err := app.bindThreadAccount(t.Context(), bound.ID(), rig.codexID); err != nil {
		t.Fatal(err)
	}
	app.sessionManager().put(bound.ID(), session{Provider: "codex", Token: "bound-token"})
	home, err := rig.credentials.DedicatedHome("codex", rig.codexID)
	if err != nil {
		t.Fatal(err)
	}
	login, err := home.CredentialFile(provider.Codex)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(login, []byte(`{"login":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stopErr := errors.New("the session did not close")
	app.stopSessionFn = func(threadID string) error {
		app.sessionManager().take(threadID)
		return stopErr
	}

	if _, err := app.removeDedicatedAccount(t.Context(), "codex", rig.codexID); !errors.Is(err, stopErr) {
		t.Fatalf("removal = %v, want the stop's failure", err)
	}
	if _, err := os.Stat(login); err != nil {
		t.Fatalf("the login after a failed stop: %v; want it kept", err)
	}
	if account, ok := rig.accounts.Dedicated("codex", rig.codexID); !ok || !account.Removed() {
		t.Fatalf("account = %+v, %v; want it marked removed", account, ok)
	}
	ended, err := app.removeDedicatedAccount(t.Context(), "codex", rig.codexID)
	if err != nil || len(ended) != 0 {
		t.Fatalf("removing it again = %v, %v; want it finished with no session to end", ended, err)
	}
	if _, err := os.Stat(login); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the login after removing the account again: %v; want it deleted", err)
	}
}

// A session start holds its account's use until the start returns, its
// session registered: a removal that begins while the provider is starting
// waits, marking nothing, and then ends the registered session.
func TestARemovalWaitsForAStartThenEndsItsSession(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	thread := testThread("starting")
	thread.Provider = "codex"
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	if err := app.bindThreadAccount(t.Context(), thread.ID, rig.codexID); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	spawned, gate := filepath.Join(dir, "spawned"), filepath.Join(dir, "gate")
	t.Cleanup(func() { _ = os.WriteFile(gate, nil, 0o600) })
	mock := testutil.WriteMockCodexSession(t, t.TempDir(), map[string]string{
		`"method":"initialize"`:   `{"jsonrpc":"2.0","id":%s,"result":{}}`,
		`"method":"thread/start"`: `{"jsonrpc":"2.0","id":%s,"result":{"thread":{"id":"codex-starting"}}}`,
		`"method":"config/read"`:  `{"jsonrpc":"2.0","id":%s,"result":{"config":{},"origins":{}}}`,
		`"method":"account/read"`: `{"jsonrpc":"2.0","id":%s,"result":{"account":{"type":"chatgpt","email":"dedicated@example.com"}}}`,
	})
	// The provider answers nothing until the gate opens, so the start is
	// held before it registers its session.
	binary := mockexec.Write(t, filepath.Join(t.TempDir(), "gated-codex.sh"), fmt.Sprintf(
		"#!/bin/sh\necho \"$CODEX_HOME\" > %s\nwhile [ ! -e %s ]; do kill -0 %d 2>/dev/null || exit 1; sleep 0.02; done\nexec %s \"$@\"\n",
		stringsx.ShellQuote(spawned), stringsx.ShellQuote(gate), os.Getpid(), stringsx.ShellQuote(mock)))
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() { started <- app.startSessionTakingLock(context.Background(), thread.ID) }()
	waitfor.Until(t, "the start to spawn its provider", func() bool {
		data, err := os.ReadFile(spawned)
		return err == nil && len(data) > 0
	})

	rig.checkLaunchHome(t, "codex", rig.codexID, spawned)
	probe := &removalWaitProbe{Context: t.Context(), waiting: make(chan struct{})}
	type outcome struct {
		ended []string
		err   error
	}
	removed := make(chan outcome, 1)
	go func() {
		ended, err := app.removeDedicatedAccount(probe, "codex", rig.codexID)
		removed <- outcome{ended, err}
	}()
	marked := func() bool {
		account, _ := rig.accounts.Dedicated("codex", rig.codexID)
		return account.Removed()
	}
	waitfor.Until(t, "the removal to wait for the start or mark the account", func() bool {
		select {
		case <-probe.waiting:
			return true
		default:
			return marked()
		}
	})
	if marked() {
		t.Fatal("the removal marked the account while a start on it was in flight")
	}

	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-started; err != nil {
		t.Fatalf("the start: %v", err)
	}
	got := <-removed
	if got.err != nil || len(got.ended) != 1 || got.ended[0] != thread.ID {
		t.Fatalf("removal = %v, %v; want the started thread's session ended", got.ended, got.err)
	}
	if app.sessionRuntime.Connections().ActiveCount() != 0 {
		t.Fatal("removed account left an idle app-server")
	}
	if app.sessionManager().liveOrStarting(thread.ID) {
		t.Fatal("the started session survived the removal of its account")
	}
}

// writeAccountLogin puts a login in providerName's dedicated account
// accountID's home and returns its path.
func (r *dedicatedRig) writeAccountLogin(t *testing.T, providerName, accountID string) string {
	t.Helper()
	home, err := r.credentials.DedicatedHome(providerName, accountID)
	if err != nil {
		t.Fatal(err)
	}
	login, err := home.CredentialFile(provider.ProviderKind(providerName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(login, []byte(`{"login":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return login
}

func loginExists(t *testing.T, login string) bool {
	t.Helper()
	_, err := os.Stat(login)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// beginRemovalWaitingForSessions starts removing providerName's dedicated
// account accountID and returns once the removal waits on its context: for
// the account's sessions that are still closing.
func beginRemovalWaitingForSessions(t *testing.T, app *App, providerName, accountID string) (done chan error) {
	t.Helper()
	probe := &removalWaitProbe{Context: t.Context(), waiting: make(chan struct{})}
	done = make(chan error, 1)
	go func() {
		_, err := app.removeDedicatedAccount(probe, providerName, accountID)
		done <- err
	}()
	waitfor.Until(t, "the removal to wait for a session or finish", func() bool {
		select {
		case <-probe.waiting:
			return true
		default:
			return len(done) == 1
		}
	})
	return done
}

// exitingStubSession is a provider session whose process exits when the
// test closes exited, apart from its Close.
type exitingStubSession struct {
	shutdownStubProviderSession
	exited chan struct{}
}

func (s *exitingStubSession) Connection() provider.Connection {
	return provider.FuncConnection{DoneCh: s.exited, ExitedCh: s.exited}
}

// A removal that begins while a reconnect is closing a bound thread's old
// session, which the reconnect took out of the registry, waits for that
// session's process to exit before it deletes the login, past the return
// of its Close.
func TestARemovalWaitsForAReconnectsCloseBeforeItDeletesTheLogin(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	bound := rig.thread(t, "bound", "claude")
	if err := app.bindThreadAccount(t.Context(), bound.ID(), rig.claudeID); err != nil {
		t.Fatal(err)
	}
	login := rig.writeAccountLogin(t, "claude", rig.claudeID)
	use, err := app.providerAccounts.UseDedicatedHome("claude", rig.claudeID)
	if err != nil {
		t.Fatal(err)
	}
	closing, gate, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	exit := sync.OnceFunc(func() { close(exited) })
	t.Cleanup(open)
	t.Cleanup(exit)
	old := session{
		Provider: "claude",
		Token:    "bound-token",
		Session: &exitingStubSession{exited: exited, shutdownStubProviderSession: shutdownStubProviderSession{closeFn: func() error {
			close(closing)
			<-gate
			return nil
		}}},
	}
	app.holdAccountUntilExit(old, use.HoldForSession())
	app.sessionManager().put(bound.ID(), old)
	use.Release()
	app.setStartSessionFn(func(string) error { return nil })
	reconnected := make(chan error, 1)
	go func() { reconnected <- app.ReconnectSession(bound.ID()) }()
	waitfor.Until(t, "the reconnect to close the old session", func() bool {
		select {
		case <-closing:
			return true
		default:
			return false
		}
	})

	removed := beginRemovalWaitingForSessions(t, app, "claude", rig.claudeID)
	if len(removed) == 1 || !loginExists(t, login) {
		t.Fatal("the removal deleted the login while the old session was closing")
	}
	open()
	if err := <-reconnected; err != nil {
		t.Fatal(err)
	}
	if len(removed) == 1 || !loginExists(t, login) {
		t.Fatal("the removal deleted the login when the close returned, before the process exited")
	}
	exit()
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if loginExists(t, login) {
		t.Fatal("the removal kept the login once the process exited")
	}
}

// heldOpenClaude is a Claude binary that runs as the mock CLI until trigger
// exists, then closes its output, writes closed, and stays alive until gate
// exists, as a CLI still cleaning up after it stopped writing does.
func heldOpenClaude(t *testing.T) (binary, trigger, closed, gate string) {
	t.Helper()
	dir := t.TempDir()
	mock := testutil.WriteMockLoginClaudeScript(t, t.TempDir(), nil)
	trigger, closed, gate = filepath.Join(dir, "trigger"), filepath.Join(dir, "closed"), filepath.Join(dir, "gate")
	t.Cleanup(func() { _ = os.WriteFile(gate, nil, 0o600) })
	binary = mockexec.Write(t, filepath.Join(dir, "held-open-claude.sh"), fmt.Sprintf(`#!/bin/bash
echo "$CLAUDE_CONFIG_DIR" > %[2]s.home
exec 3<&0
%[1]s "$@" <&3 &
cli=$!
while [ ! -e %[2]s ]; do kill -0 %[5]d 2>/dev/null || exit 1; sleep 0.02; done
kill $cli
wait $cli
exec 1>&- 3<&-
: > %[3]s
while [ ! -e %[4]s ]; do kill -0 %[5]d 2>/dev/null || exit 1; sleep 0.02; done
`, stringsx.ShellQuote(mock), stringsx.ShellQuote(trigger), stringsx.ShellQuote(closed), stringsx.ShellQuote(gate), os.Getpid()))
	return binary, trigger, closed, gate
}

// A bound Claude thread's session holds its account until its process
// exits, not when the process closes its output: the session leaves the
// registry then, and a removal waits on until the process has ended.
func TestAClaudeSessionHoldsItsAccountUntilItsProcessExits(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	binary, trigger, closed, gate := heldOpenClaude(t)
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatal(err)
	}
	thread := testThread("held")
	thread.Provider = "claude"
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	if err := app.bindThreadAccount(t.Context(), thread.ID, rig.claudeID); err != nil {
		t.Fatal(err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err != nil {
		t.Fatal(err)
	}
	rig.checkLaunchHome(t, "claude", rig.claudeID, trigger+".home")
	app.applyProviderAccountSelectionToSessions("claude", 42, "pool")
	sess, release, err := app.lockProviderAccountForSendLocked(thread)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if sess.CredentialAccountID != rig.claudeID {
		t.Fatal("pool selection changed the bound session")
	}
	login := rig.writeAccountLogin(t, "claude", rig.claudeID)

	if err := os.WriteFile(trigger, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the process to close its output", func() bool {
		_, err := os.Stat(closed)
		return err == nil
	})
	waitfor.Until(t, "the session whose output closed to leave the registry", func() bool {
		return !app.sessionManager().liveOrStarting(thread.ID)
	})
	removed := beginRemovalWaitingForSessions(t, app, "claude", rig.claudeID)
	if len(removed) == 1 || !loginExists(t, login) {
		t.Fatal("the removal deleted the login while the session's process was alive")
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if loginExists(t, login) {
		t.Fatal("the removal kept the login once the process exited")
	}
}

// A bound Claude thread's session starts with CLAUDE_CONFIG_DIR naming its
// account's home and with no other login variable in its environment,
// inherited or custom; the model choice stays. A pool thread's session gets
// all of them and no CLAUDE_CONFIG_DIR. Serial: it sets the process
// environment.
func TestABoundClaudeSessionWithholdsOtherLoginsFromItsEnvironment(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "inherited-key")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "inherited-token")
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	dumps := t.TempDir()
	mock := testutil.WriteMockLoginClaudeScript(t, t.TempDir(), nil)
	binary := mockexec.Write(t, filepath.Join(t.TempDir(), "env-claude.sh"), fmt.Sprintf(`#!/bin/bash
env > %[1]s/"$CLAUDE_CODE_TASK_LIST_ID"
exec %[2]s "$@"
`, stringsx.ShellQuote(dumps), stringsx.ShellQuote(mock)))
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"ANTHROPIC_BASE_URL": "https://custom.test", "ANTHROPIC_MODEL": "custom-model"} {
		if _, err := app.SetProviderCustomEnvVar(t.Context(), "claude", name, value, false); err != nil {
			t.Fatal(err)
		}
	}
	childEnv := func(id string, bind bool) map[string]string {
		t.Helper()
		thread := testThread(id)
		thread.Provider = "claude"
		thread.WorkspacePath = t.TempDir()
		if err := app.store.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		if bind {
			if err := app.bindThreadAccount(t.Context(), id, rig.claudeID); err != nil {
				t.Fatal(err)
			}
		}
		if err := app.startSessionTakingLock(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		var dump []byte
		waitfor.Until(t, "the child to write its environment", func() bool {
			var err error
			dump, err = os.ReadFile(filepath.Join(dumps, id))
			return err == nil && len(dump) > 0
		})
		values := map[string]string{}
		for _, line := range strings.Split(string(dump), "\n") {
			if name, value, ok := strings.Cut(line, "="); ok {
				values[name] = value
			}
		}
		return values
	}

	home, err := rig.credentials.DedicatedHome("claude", rig.claudeID)
	if err != nil {
		t.Fatal(err)
	}
	homeDir, err := home.ClaudeConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	bound := childEnv("bound", true)
	if got := bound["CLAUDE_CONFIG_DIR"]; got != homeDir {
		t.Errorf("bound CLAUDE_CONFIG_DIR = %q, want %q", got, homeDir)
	}
	for _, name := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_BASE_URL"} {
		if got, ok := bound[name]; ok {
			t.Errorf("bound session got %s=%q, want it withheld", name, got)
		}
	}
	if got := bound["ANTHROPIC_MODEL"]; got != "custom-model" {
		t.Errorf("bound ANTHROPIC_MODEL = %q, want the custom model", got)
	}

	pooled := childEnv("pooled", false)
	if got, ok := pooled["CLAUDE_CONFIG_DIR"]; ok {
		t.Errorf("pool session got CLAUDE_CONFIG_DIR=%q, want it unset", got)
	}
	for name, want := range map[string]string{
		"ANTHROPIC_API_KEY":       "inherited-key",
		"CLAUDE_CODE_OAUTH_TOKEN": "inherited-token",
		"ANTHROPIC_BASE_URL":      "https://custom.test",
		"ANTHROPIC_MODEL":         "custom-model",
	} {
		if got := pooled[name]; got != want {
			t.Errorf("pool session %s = %q, want %q", name, got, want)
		}
	}
}

// A bound Claude thread's session starts in a home that mirrors the main
// home: the copied settings keep the model and drop the API key, the
// retention read sees them, and its command line carries the main home's
// plugin and its user and local MCP servers. A pool thread's session does
// no mirror work: the main home's files are untouched and its command line
// carries none of that, the CLI reading the main home itself.
func TestABoundClaudeSessionMirrorsTheMainHome(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	dumps := t.TempDir()
	mock := testutil.WriteMockLoginClaudeScript(t, t.TempDir(), nil)
	binary := mockexec.Write(t, filepath.Join(t.TempDir(), "args-claude.sh"), fmt.Sprintf(`#!/bin/bash
out=%[1]s/"$CLAUDE_CODE_TASK_LIST_ID"
prev=
for arg in "$@"; do [ "$prev" = --mcp-config ] && cat "$arg" > "$out.mcp"; prev=$arg; done
printf '%%s\n' "$@" > "$out.tmp" && mv "$out.tmp" "$out"
exec %[2]s "$@"
`, stringsx.ShellQuote(dumps), stringsx.ShellQuote(mock)))
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	user := testProviderHome(t, app)
	mainFiles := map[string]string{
		filepath.Join(user, ".claude", "settings.json"): `{"cleanupPeriodDays": 1, "enabledPlugins": {"on@market": true},
			"env": {"ANTHROPIC_API_KEY": "main-key", "ANTHROPIC_MODEL": "main-model",
				"CLAUDE_CONFIG_DIR": "/elsewhere", "CLAUDE_SECURESTORAGE_CONFIG_DIR": "/elsewhere"}}`,
		filepath.Join(user, ".claude", "plugins", "installed_plugins.json"): `{"plugins": {"on@market": [{"scope": "user", "installPath": "/plugins/on"}]}}`,
		filepath.Join(user, ".claude.json"): fmt.Sprintf(`{"mcpServers": {"main-user": {"command": "u"}},
			"projects": {%q: {"mcpServers": {"main-local": {"command": "l"}}}}}`, claudeconfig.ProjectKey(workspace)),
	}
	for path, body := range mainFiles {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	start := func(id string, bind bool) (args, mcp string) {
		t.Helper()
		thread := testThread(id)
		thread.Provider = "claude"
		thread.WorkspacePath = workspace
		if err := app.store.CreateThread(thread); err != nil {
			t.Fatal(err)
		}
		if bind {
			if err := app.bindThreadAccount(t.Context(), id, rig.claudeID); err != nil {
				t.Fatal(err)
			}
		}
		if err := app.startSessionTakingLock(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		var dump []byte
		waitfor.Until(t, "the child to write its arguments", func() bool {
			var err error
			dump, err = os.ReadFile(filepath.Join(dumps, id))
			return err == nil
		})
		mcpDump, _ := os.ReadFile(filepath.Join(dumps, id+".mcp"))
		return string(dump), string(mcpDump)
	}

	args, mcp := start("bound", true)
	for _, want := range []string{"--plugin-dir\n/plugins/on\n", `"cleanupPeriodDays":30`} {
		if !strings.Contains(args, want) {
			t.Errorf("bound argv lacks %q:\n%s", want, args)
		}
	}
	if !strings.Contains(mcp, `"main-user"`) || !strings.Contains(mcp, `"main-local"`) {
		t.Errorf("bound --mcp-config lacks the main home's servers: %s", mcp)
	}
	home, err := rig.credentials.DedicatedHome("claude", rig.claudeID)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := home.ClaudeConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	settings, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil || !strings.Contains(string(settings), "main-model") {
		t.Errorf("the dedicated settings = %s, %v; want the model kept", settings, err)
	}
	for _, dropped := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CONFIG_DIR", "CLAUDE_SECURESTORAGE_CONFIG_DIR"} {
		if strings.Contains(string(settings), dropped) {
			t.Errorf("the dedicated settings keep %s: %s", dropped, settings)
		}
	}

	args, mcp = start("pooled", false)
	if strings.Contains(args, "--plugin-dir") || strings.Contains(mcp, "main-user") || strings.Contains(mcp, "main-local") {
		t.Errorf("the pool session carries the main home's mirror:\n%s\n%s", args, mcp)
	}
	for path, body := range mainFiles {
		if got, err := os.ReadFile(path); err != nil || string(got) != body {
			t.Errorf("a start changed the main home's %s: %s, %v", path, got, err)
		}
	}
}

// A bound Claude thread whose start fails holds nothing: a removal right
// after it finishes.
func TestAFailedClaudeStartHoldsNoAccount(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": filepath.Join(t.TempDir(), "missing-claude")}); err != nil {
		t.Fatal(err)
	}
	thread := testThread("failed")
	thread.Provider = "claude"
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	if err := app.bindThreadAccount(t.Context(), thread.ID, rig.claudeID); err != nil {
		t.Fatal(err)
	}
	if err := app.startSessionTakingLock(context.Background(), thread.ID); err == nil {
		t.Fatal("the start with no binary succeeded")
	}
	login := rig.writeAccountLogin(t, "claude", rig.claudeID)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := app.removeDedicatedAccount(ctx, "claude", rig.claudeID); err != nil {
		t.Fatalf("removing the account after a failed start: %v", err)
	}
	if loginExists(t, login) {
		t.Fatal("the removal kept the login")
	}
}

func (r *dedicatedRig) checkLaunchHome(t *testing.T, name, id, path string) {
	t.Helper()
	want, err := r.credentials.DedicatedHomeDir(name, id)
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	waitfor.Until(t, "provider to report its configuration directory", func() bool {
		got, err = os.ReadFile(path)
		return err == nil && len(got) > 0
	})
	if strings.TrimSpace(string(got)) != want {
		t.Errorf("%s launched in %q, want %q", name, got, want)
	}
}
