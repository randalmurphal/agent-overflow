package app

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/attachment"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provideraccountapp"
	"agent-overflow/internal/provideraccounts"
	"agent-overflow/internal/store"
)

// No running app binds a thread to a dedicated account or runs one in a
// dedicated home: dedicatedAccountsOn, the one place "off" lives, is
// assigned nowhere in the package's production code, so it keeps its zero
// value outside tests; dedicatedAccounts is its only reader, and the
// account read the resolver and transfers use and the bind are
// dedicatedAccounts' only callers.
func TestDedicatedAccountsAreOffOutsideTests(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	readers := map[string]bool{"dedicatedAccounts": true}
	callers := map[string]bool{"threadAccountID": true, "bindThreadAccount": true}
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
						t.Errorf("%s calls dedicatedAccounts outside threadAccountID and bindThreadAccount", fset.Position(n.Pos()))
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
	if _, err := r.accounts.AddDedicated(providerName, provideraccounts.DedicatedAccount{ID: id}); err != nil {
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

// With dedicated accounts on, a copy to a new destination installs into the
// canonical home, and a returning target keeps its own binding: the plan
// records it, its home is the account's, and activation refuses it once the
// binding changed. An account removed after the plan keeps its home while
// the target names it, so the move still lands there, and a session on the
// thread is refused with the reason.
func TestATransferTargetRunsOnItsLocalAccount(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	attachments, err := attachment.NewStore(attachment.Config{RootDir: filepath.Join(t.TempDir(), "attachments")}, app.store)
	if err != nil {
		t.Fatal(err)
	}
	app.attachments = attachments

	fresh := testThread("fresh-copy")
	if choice, err := app.transferAccountChoice(fresh); err != nil || choice != "" {
		t.Fatalf("account of a new target = %q, %v; want the pool", choice, err)
	}
	roots, err := app.transferInstallRoots(fresh, "")
	if err != nil {
		t.Fatalf("install roots of a new target: %v", err)
	}
	canonical := rig.canonical(t)
	if want := mustPath(t)(canonical.CodexDir()); roots["codex"] != want {
		t.Fatalf("codex root of a new target = %q, want the canonical %q", roots["codex"], want)
	}

	returning := testThread("returning")
	rig.thread(t, returning.ID, "codex")
	if err := app.bindThreadAccount(t.Context(), returning.ID, rig.codexID); err != nil {
		t.Fatal(err)
	}
	choice, err := app.transferAccountChoice(returning)
	if err != nil || choice != rig.codexID {
		t.Fatalf("account of a returning bound target = %q, %v; want %s", choice, err, rig.codexID)
	}
	roots, err = app.transferInstallRoots(returning, choice)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := rig.credentials.DedicatedHomeDir("codex", rig.codexID); roots["codex"] != want {
		t.Fatalf("codex root of a returning bound target = %q, want its account's home %q", roots["codex"], want)
	}
	if err := app.checkTransferAccount(transferInstallPlan{Thread: returning, AccountID: choice}); err != nil {
		t.Fatalf("activating on the account it was prepared on: %v", err)
	}
	if err := app.checkTransferAccount(transferInstallPlan{Thread: returning}); err == nil {
		t.Fatal("activation took a target whose account changed since its plan")
	}
	named := func() (bool, error) { return app.store.AccountNamedByThreads(rig.codexID) }
	if _, err := app.providerAccounts.RemoveDedicatedAccount(t.Context(), "codex", rig.codexID, provideraccountapp.DedicatedRemovalPorts{Named: named, EndSessions: noDedicatedSessions}); err != nil {
		t.Fatal(err)
	}
	if err := app.checkTransferAccount(transferInstallPlan{Thread: returning, AccountID: choice}); err != nil {
		t.Fatalf("activating after the account was removed: %v", err)
	}
	roots, err = app.transferInstallRoots(returning, choice)
	if err != nil {
		t.Fatalf("install roots after the account was removed: %v", err)
	}
	if want, _ := rig.credentials.DedicatedHomeDir("codex", rig.codexID); roots["codex"] != want {
		t.Fatalf("codex root after the account was removed = %q, want its retained home %q", roots["codex"], want)
	}
	if err := app.startSession(t.Context(), returning.ID); err == nil || !strings.Contains(err.Error(), "which was removed") {
		t.Fatalf("a session start on a thread of a removed account = %v, want the refusal", err)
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
