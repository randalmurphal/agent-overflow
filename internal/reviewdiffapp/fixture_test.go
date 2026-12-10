package reviewdiffapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"agent-overflow/internal/errorsx"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/gitapp"
	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/transport"
)

// errShuttingDown is the fixture's Deps.ShutdownError.
var errShuttingDown = errors.New("app: shutting down")

// testService is a Service over the dependencies an application gives it,
// each one a field a test sets: the lifetime (background when nil), the
// shutdown flag, the data directory and the scope check (none refuses when
// nil). A workspace ref resolves to its path; an image ticket is the
// entry's id under /img/.
type testService struct {
	*Service
	life         context.Context
	shuttingDown atomic.Bool
	dataDir      string
	requireScope func(ctx context.Context, scope transport.Scope, detail string) error
	gitOnce      sync.Once
	git          *gitops.Core
}

func newTestService(t *testing.T) *testService {
	t.Helper()
	ts := &testService{dataDir: t.TempDir()}
	ts.Service = New(Deps{
		Context: func() context.Context {
			if ts.life != nil {
				return ts.life
			}
			return context.Background()
		},
		Git: func() *gitops.Core {
			ts.gitOnce.Do(func() { ts.git = gitops.NewCore(gitops.WithIsolatedForgeCLIs("", nil)) })
			return ts.git
		},
		DataDir: func() string { return ts.dataDir },
		Workspace: func(action string, ws gitapp.WorkspaceRef) (string, error) {
			if ws.WorkspacePath == "" {
				return "", fmt.Errorf("%s: no workspace", action)
			}
			return ws.WorkspacePath, nil
		},
		RequireScope: func(ctx context.Context, scope transport.Scope, detail string) error {
			if ts.requireScope != nil {
				return ts.requireScope(ctx, scope, detail)
			}
			return nil
		},
		MintImageTicket: func(contentID string) (string, error) { return "/img/" + contentID, nil },
		ShuttingDown:    ts.shuttingDown.Load,
		ShutdownError:   errShuttingDown,
	})
	return ts
}

// newConn returns a call context on a fresh connection, and ends that
// connection when the test does.
func newConn(t *testing.T) (context.Context, *transport.ConnState) {
	t.Helper()
	ctx, state := transport.WithConnState(context.Background(), transport.ConnPrincipal{})
	t.Cleanup(state.RunCleanups)
	return ctx, state
}

// ref is the workspace ref of repo.
func ref(repo string) gitapp.WorkspaceRef {
	return gitapp.WorkspaceRef{ProjectID: "project", WorkspacePath: repo}
}

// openWorktree opens repo's uncommitted patch as OpenWorkspaceDiff does,
// on ctx's connection.
func (ts *testService) openWorktree(ctx context.Context, repo string) (ReviewDiffOpened, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	return ts.Open(ctx, conn, "open workspace diff", transport.ScopeFilesRead, gitdiff.Options{}, func(tempRoot string) (*gitdiff.Sides, error) {
		return gitdiff.WorktreeSides(ctx, repo, tempRoot)
	})
}

// openCommit opens the patch commit sha introduced, as OpenCommitDiff does.
func (ts *testService) openCommit(ctx context.Context, repo, sha string) (ReviewDiffOpened, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	return ts.Open(ctx, conn, "open commit diff", transport.ScopeFilesRead, gitdiff.Options{}, func(string) (*gitdiff.Sides, error) {
		return gitdiff.CommitSides(ctx, repo, sha)
	})
}

// readOpened reads the rest of an opened diff on ctx's connection and
// releases it.
func (ts *testService) readOpened(t *testing.T, ctx context.Context, opened ReviewDiffOpened) (string, error) {
	t.Helper()
	patch := opened.Chunk.Data
	if opened.ID == "" {
		if !opened.Chunk.EOF {
			t.Fatal("an opened diff with more to read must hold a handle")
		}
		return patch, nil
	}
	defer func() {
		if err := ts.Release(ctx, opened.ID); err != nil {
			t.Errorf("Release: %v", err)
		}
	}()
	for chunk := opened.Chunk; !chunk.EOF; {
		var err error
		chunk, err = ts.Read(ctx, opened.ID, chunk.NextOffset, 4<<20)
		if err != nil {
			return "", err
		}
		patch += chunk.Data
	}
	return patch, nil
}

// filesHandle is the files handle of an open that must have succeeded.
func filesHandle(t *testing.T, opened ReviewDiffOpened, err error) string {
	t.Helper()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if opened.FilesHandle == "" {
		t.Fatal("a git-backed open answered no files handle")
	}
	return opened.FilesHandle
}

// snapshotDirs counts the worktree snapshots on disk.
func (ts *testService) snapshotDirs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(ts.dataDir, SnapshotDir))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// heldPins makes every pin wait at its start until released, or until it
// is cancelled; started reports each pin as it reaches the hold.
func (ts *testService) heldPins() (started <-chan struct{}, release func()) {
	reached := make(chan struct{}, 128)
	released := make(chan struct{})
	ts.pinHook = func(ctx context.Context) {
		reached <- struct{}{}
		select {
		case <-released:
		case <-ctx.Done():
		}
	}
	var once atomic.Bool
	return reached, func() {
		if once.CompareAndSwap(false, true) {
			close(released)
		}
	}
}

// wantCode asserts err carries the public code and message.
func wantCode(t *testing.T, err error, code, message string) {
	t.Helper()
	gotCode, gotMessage, ok := errorsx.PublicDetails(err)
	if !ok || gotCode != code || gotMessage != message {
		t.Fatalf("err = %v (code %q, message %q), want %q: %q", err, gotCode, gotMessage, code, message)
	}
}

const filesGoneMessage = "This diff's files are no longer held; reload the diff."

func writeRepoBytes(t *testing.T, repo, name string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, name), data, 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// largeRepo returns a repository whose uncommitted patch is several first
// chunks long, and the uncommitted file's content.
func largeRepo(t *testing.T) (string, string) {
	t.Helper()
	repo := testutil.InitGitRepo(t)
	var b strings.Builder
	for b.Len() < 3*FirstChunkBytes {
		b.WriteString("a line of generated content that goes on for a while\n")
	}
	writeRepoBytes(t, repo, "generated.txt", []byte(b.String()))
	return repo, b.String()
}

func revParse(t *testing.T, repo, rev string) string {
	t.Helper()
	out, _, err := gitops.NewCore().Execute(repo, "rev-parse", rev)
	if err != nil {
		t.Fatalf("rev-parse %s: %v", rev, err)
	}
	return strings.TrimSpace(out)
}

// closingDiff is a held diff that counts its closes and fails them with
// err. With entered set, its first Close reports that it began and waits
// for release.
type closingDiff struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	closes  atomic.Int32
	err     error
}

func (d *closingDiff) Read(context.Context, int64, int) (gitdiff.Chunk, error) {
	return gitdiff.Chunk{}, errors.New("not read")
}

func (d *closingDiff) Close() error {
	d.closes.Add(1)
	if d.entered != nil {
		d.once.Do(func() {
			close(d.entered)
			<-d.release
		})
	}
	return d.err
}

// callerConn is ctx's connection.
func callerConn(t *testing.T, ctx context.Context) *transport.ConnState {
	t.Helper()
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// manyPaths answers n working-tree bindings whose names are width bytes.
func manyPaths(prefix string, n, width int) []gitdiff.WorktreeBlob {
	blobs := make([]gitdiff.WorktreeBlob, n)
	for i := range blobs {
		name := fmt.Sprintf("%s%d-", prefix, i)
		blobs[i] = gitdiff.WorktreeBlob{Path: name + strings.Repeat("x", max(0, width-len(name))), Mode: "100644"}
	}
	return blobs
}

func reserveSettled(t *testing.T, r *records, blobs []gitdiff.WorktreeBlob) *filesRecord {
	t.Helper()
	ctx, _ := newConn(t)
	record, evicted, _ := r.reserve("/w", callerConn(t, ctx), transport.ScopeFilesRead, func() {})
	stopRecords(evicted...)
	victims := r.settle(record, gitdiff.Pin{Old: strings.Repeat("a", 40)}, blobs, false, "")
	close(record.done)
	stopRecords(victims...)
	return record
}
