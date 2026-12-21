package git

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
)

var prRevisionPR = PRReference{Forge: "github", Host: "github.com", Namespace: "owner", Repo: "repo", Number: 5}

// prOrigin builds an origin repository whose main has moved on after a
// feature branch published as refs/pull/5/head, and a clone made before
// either existed: the clone has neither the PR head nor the base tip.
func prOrigin(t *testing.T) (origin, clone string, rev PRRevision) {
	t.Helper()
	origin = testutil.InitGitRepo(t)
	clone = filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", origin, clone)
	testutil.RunGit(t, origin, "checkout", "-q", "-b", "feature")
	commitFile(t, origin, "feature.txt", "feature\n")
	head := revParse(t, origin, "HEAD")
	testutil.RunGit(t, origin, "update-ref", "refs/pull/5/head", head)
	testutil.RunGit(t, origin, "checkout", "-q", "main")
	commitFile(t, origin, "base.txt", "base moved on\n")
	return origin, clone, PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: head}
}

func commitFile(t *testing.T, repo, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, repo, "add", name)
	testutil.RunGit(t, repo, "commit", "-q", "-m", "add "+name)
}

func breakOrigin(t *testing.T, clone string) {
	t.Helper()
	testutil.RunGit(t, clone, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))
}

func TestEnsurePRObjectsFetchesMissingCommits(t *testing.T) {
	_, clone, rev := prOrigin(t)
	core := NewCore()
	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects: %v", err)
	}
	missing, err := core.missingCommits(clone, rev.HeadSHA, rev.BaseSHA)
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing after ensure = %v, %v", missing, err)
	}
	// The base branch is fetched by name, so origin/main follows it.
	if got := revParse(t, clone, "refs/remotes/origin/main"); got != rev.BaseSHA {
		t.Fatalf("origin/main = %s, want %s", got, rev.BaseSHA)
	}
}

// Commits already present need no network: with origin unreachable the
// call still succeeds.
func TestEnsurePRObjectsSkipsTheNetworkWhenCommitsAreLocal(t *testing.T) {
	_, clone, rev := prOrigin(t)
	core := NewCore()
	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatal(err)
	}
	breakOrigin(t, clone)
	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects with local commits and no origin: %v", err)
	}
}

func TestEnsurePRObjectsReportsTheFetchFailureWhenCommitsStayMissing(t *testing.T) {
	_, clone, rev := prOrigin(t)
	breakOrigin(t, clone)
	err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev)
	if err == nil {
		t.Fatal("expected an error with the commits missing and origin unreachable")
	}
	// git's own diagnosis reaches the caller, not just an exit code.
	for _, want := range []string{"fetch pull request commits", "exited with code 128", "fatal:"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to contain %q", err, want)
		}
	}
}

// A fetch that brought the commits but failed a ref update (another git
// process holds the ref) did its job.
func TestEnsurePRObjectsSucceedsWhenTheFetchFailsAfterTransferring(t *testing.T) {
	holdOriginMainLock := func(clone string) {
		lock := filepath.Join(clone, ".git", "refs", "remotes", "origin", "main.lock")
		if err := os.WriteFile(lock, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	core := NewCore()
	// The fixture's fetch does fail under the held lock.
	_, probe, _ := prOrigin(t)
	holdOriginMainLock(probe)
	if _, _, err := core.Execute(probe, "fetch", "origin", "pull/5/head", "main"); err == nil {
		t.Fatal("fixture: expected the held ref lock to fail the fetch")
	}

	_, clone, rev := prOrigin(t)
	holdOriginMainLock(clone)
	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects with a held ref lock: %v", err)
	}
}

func TestEnsurePRObjectsNamesACommitOriginDoesNotHave(t *testing.T) {
	_, clone, rev := prOrigin(t)
	rev.HeadSHA = strings.Repeat("d", 40)
	err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "origin has no commit "+rev.HeadSHA) {
		t.Fatalf("err = %v, want the missing head named", err)
	}
}

// staleBaseOrigin builds an origin whose main gained a commit conflicting
// with the PR head after the PR was recorded, as forges report it: the
// recorded base is the merge base, which main has since moved past. The
// clone predates the head and the conflicting commit.
func staleBaseOrigin(t *testing.T) (origin, clone string, rev PRRevision) {
	t.Helper()
	origin = testutil.InitGitRepo(t)
	commitFile(t, origin, "shared.txt", "original\n")
	clone = filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", origin, clone)
	recorded := revParse(t, origin, "main")
	testutil.RunGit(t, origin, "checkout", "-q", "-b", "feature")
	commitFile(t, origin, "shared.txt", "from the feature\n")
	head := revParse(t, origin, "HEAD")
	testutil.RunGit(t, origin, "update-ref", "refs/pull/5/head", head)
	testutil.RunGit(t, origin, "checkout", "-q", "main")
	commitFile(t, origin, "shared.txt", "from main\n")
	return origin, clone, PRRevision{BaseRef: "main", BaseSHA: recorded, HeadSHA: head}
}

// Merging the head with the recorded base cannot conflict; merging it with
// the base branch's tip on origin, read now, does.
func TestPRBaseTipFindsConflictsTheRecordedBaseHides(t *testing.T) {
	origin, clone, rev := staleBaseOrigin(t)
	core := NewCore()
	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatal(err)
	}
	recorded, err := core.MergeTreeConflicts(clone, rev.BaseSHA, rev.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	if recorded.Conflicted {
		t.Fatalf("fixture: the recorded base conflicts: %+v", recorded)
	}

	tip, err := core.PRBaseTip(clone, prRevisionPR, rev)
	if err != nil {
		t.Fatalf("PRBaseTip: %v", err)
	}
	if want := revParse(t, origin, "main"); tip != want {
		t.Fatalf("tip = %s, want origin's main %s", tip, want)
	}
	live, err := core.MergeTreeConflicts(clone, tip, rev.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !live.Conflicted || strings.Join(live.Paths, ",") != "shared.txt" {
		t.Fatalf("live merge = %+v, want shared.txt conflicted", live)
	}
	content, err := core.ShowTreeFile(clone, live.TreeOID, "shared.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<<<<<<< ", "from main", "=======", "from the feature", ">>>>>>> "} {
		if !strings.Contains(content, want) {
			t.Fatalf("content lacks %q:\n%s", want, content)
		}
	}
}

// countUploadPack has the clone reach origin through a wrapper around
// git-upload-pack that appends one line to the returned log per connection
// (one per ls-remote, one per fetch). With moveTo set, the second
// connection first force-moves origin's main to it, so the branch moves
// between the tip read and the fetch.
func countUploadPack(t *testing.T, origin, clone, moveTo string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the upload-pack wrapper is a POSIX shell script")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "connections")
	move := ""
	if moveTo != "" {
		move = fmt.Sprintf("if [ \"$(wc -l < '%s')\" -eq 2 ]; then git -C '%s' update-ref refs/heads/main %s; fi\n", log, origin, moveTo)
	}
	script := filepath.Join(dir, "upload-pack.sh")
	body := "#!/bin/sh\necho connection >> '" + log + "'\n" + move + "exec git upload-pack \"$@\"\n"
	mockexec.WriteFile(t, script, []byte(body), 0o755)
	testutil.RunGit(t, clone, "config", "remote.origin.uploadpack", script)
	return log
}

func connections(t *testing.T, log string) int {
	t.Helper()
	data, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// A tip the clone already has costs the ls-remote alone: no fetch, and
// origin/main stays where it was.
func TestPRBaseTipUsesALocalTipWithoutFetching(t *testing.T) {
	origin, clone, rev := staleBaseOrigin(t)
	// The commit arrives without origin/main following it: a fetch by path
	// writes FETCH_HEAD only.
	testutil.RunGit(t, clone, "fetch", "-q", origin, "main")
	tracking := revParse(t, clone, "refs/remotes/origin/main")
	log := countUploadPack(t, origin, clone, "")

	tip, err := NewCore().PRBaseTip(clone, prRevisionPR, rev)
	if err != nil {
		t.Fatalf("PRBaseTip: %v", err)
	}
	if want := revParse(t, origin, "main"); tip != want {
		t.Fatalf("tip = %s, want %s", tip, want)
	}
	if n := connections(t, log); n != 1 {
		t.Fatalf("connections to origin = %d, want the ls-remote alone", n)
	}
	if got := revParse(t, clone, "refs/remotes/origin/main"); got != tracking {
		t.Fatalf("origin/main moved to %s, want it left at %s", got, tracking)
	}
}

// A tip the clone lacks is fetched once, and the tip read again later
// follows the branch.
func TestPRBaseTipFetchesAMissingTip(t *testing.T) {
	origin, clone, rev := staleBaseOrigin(t)
	log := countUploadPack(t, origin, clone, "")
	core := NewCore()

	tip, err := core.PRBaseTip(clone, prRevisionPR, rev)
	if err != nil {
		t.Fatalf("PRBaseTip: %v", err)
	}
	if want := revParse(t, origin, "main"); tip != want {
		t.Fatalf("tip = %s, want %s", tip, want)
	}
	if n := connections(t, log); n != 2 {
		t.Fatalf("connections to origin = %d, want ls-remote and one fetch", n)
	}
	if missing, err := core.missingCommits(clone, tip); err != nil || len(missing) != 0 {
		t.Fatalf("tip missing after the read: %v, %v", missing, err)
	}
	// The branch is fetched by name, so origin/main follows it.
	if got := revParse(t, clone, "refs/remotes/origin/main"); got != tip {
		t.Fatalf("origin/main = %s, want %s", got, tip)
	}

	commitFile(t, origin, "later.txt", "later\n")
	later, err := core.PRBaseTip(clone, prRevisionPR, rev)
	if err != nil {
		t.Fatal(err)
	}
	if want := revParse(t, origin, "main"); later != want || later == tip {
		t.Fatalf("later tip = %s (first %s), want origin's new main %s", later, tip, want)
	}
}

func TestPRBaseTipReportsABranchOriginLacks(t *testing.T) {
	_, clone, rev := staleBaseOrigin(t)
	rev.BaseRef = "no-such-branch"
	_, err := NewCore().PRBaseTip(clone, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "origin has no branch no-such-branch") {
		t.Fatalf("err = %v, want the absent branch named", err)
	}
}

// The revision is checked before anything reaches git or origin.
func TestPRBaseTipRejectsAnInvalidRevision(t *testing.T) {
	origin, clone, rev := staleBaseOrigin(t)
	log := countUploadPack(t, origin, clone, "")
	rev.HeadSHA = "--output=x"
	_, err := NewCore().PRBaseTip(clone, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "is not a full object ID") {
		t.Fatalf("err = %v, want the invalid head refused", err)
	}
	if n := connections(t, log); n != 0 {
		t.Fatalf("connections to origin = %d, want none", n)
	}
}

func TestPRBaseTipReportsAnUnreachableOrigin(t *testing.T) {
	_, clone, rev := staleBaseOrigin(t)
	breakOrigin(t, clone)
	_, err := NewCore().PRBaseTip(clone, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "read main on origin") || !strings.Contains(err.Error(), "fatal:") {
		t.Fatalf("err = %v, want the ls-remote failure with git's diagnosis", err)
	}
}

// A branch force-moved between the ls-remote and the fetch leaves the tip
// it named missing; that is an error, read once, not a loop.
func TestPRBaseTipReportsABranchThatMovedDuringTheRead(t *testing.T) {
	origin, clone, rev := staleBaseOrigin(t)
	// A commit that does not contain main's tip, for main to jump to.
	testutil.RunGit(t, origin, "checkout", "-q", "--orphan", "elsewhere")
	commitFile(t, origin, "other.txt", "other\n")
	elsewhere := revParse(t, origin, "HEAD")
	testutil.RunGit(t, origin, "checkout", "-q", "-f", "main")
	tip := revParse(t, origin, "main")
	log := countUploadPack(t, origin, clone, elsewhere)

	_, err := NewCore().PRBaseTip(clone, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "main moved on origin during the read") || !strings.Contains(err.Error(), tip) {
		t.Fatalf("err = %v, want the move during the read named with tip %s", err, tip)
	}
	if n := connections(t, log); n != 2 {
		t.Fatalf("connections to origin = %d, want ls-remote and one fetch", n)
	}
}

// A fetch that brought the tip but lost the origin/main update to a held
// lock still answers the tip.
func TestPRBaseTipSucceedsWhenTheRefUpdateFails(t *testing.T) {
	origin, clone, rev := staleBaseOrigin(t)
	lock := filepath.Join(clone, ".git", "refs", "remotes", "origin", "main.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tip, err := NewCore().PRBaseTip(clone, prRevisionPR, rev)
	if err != nil {
		t.Fatalf("PRBaseTip with a held ref lock: %v", err)
	}
	if want := revParse(t, origin, "main"); tip != want {
		t.Fatalf("tip = %s, want %s", tip, want)
	}
}

// publishPR points origin's refs/pull/5/head at rev.
func publishPR(t *testing.T, origin, rev string) {
	t.Helper()
	testutil.RunGit(t, origin, "update-ref", "refs/pull/5/head", rev)
}

// assertPRHistory checks that a clone reads the merge base and the PR's
// commits as origin, which has the full history, does.
func assertPRHistory(t *testing.T, origin, clone, base, head string) {
	t.Helper()
	want := gitOutput(t, origin, "merge-base", base, head)
	sides, err := gitdiff.MergeBaseSides(context.Background(), clone, base, head)
	if err != nil {
		t.Fatalf("MergeBaseSides: %v", err)
	}
	if got := gitOutput(t, clone, "merge-base", base, head); got != want {
		t.Fatalf("merge base = %s, want %s", got, want)
	}
	if err := sides.Close(); err != nil {
		t.Fatal(err)
	}
	list, err := gitdiff.ListCommitsRange(context.Background(), clone, base, head)
	if err != nil {
		t.Fatalf("ListCommitsRange: %v", err)
	}
	var got []string
	for _, commit := range list.Commits {
		got = append(got, commit.SHA)
	}
	wantCommits := strings.Fields(gitOutput(t, origin, "log", "--format=%H", base+".."+head))
	if strings.Join(got, " ") != strings.Join(wantCommits, " ") {
		t.Fatalf("PR commits = %v, want %v", got, wantCommits)
	}
}

// A `git fetch --depth=1` in any worktree marks the head shallow for the
// whole repository, although its parents are local.
func TestEnsurePRObjectsRestoresHistoryAShallowFetchHid(t *testing.T) {
	for _, reader := range []string{"main worktree", "linked worktree"} {
		t.Run(reader, func(t *testing.T) {
			origin, clone, rev := prOrigin(t)
			testutil.RunGit(t, origin, "checkout", "-q", "feature")
			commitFile(t, origin, "second.txt", "second\n")
			rev.HeadSHA = revParse(t, origin, "HEAD")
			publishPR(t, origin, rev.HeadSHA)
			core := NewCore()
			if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
				t.Fatal(err)
			}
			linked := filepath.Join(t.TempDir(), "linked")
			testutil.RunGit(t, clone, "worktree", "add", "-q", "--detach", linked)
			testutil.RunGit(t, linked, "fetch", "-q", "--depth=1", "origin", "refs/pull/5/head")
			if err := testutil.RunGitAllowError(clone, "merge-base", rev.BaseSHA, rev.HeadSHA); err == nil {
				t.Fatal("fixture: the shallow fetch left the merge base readable")
			}
			cwd := clone
			if reader == "linked worktree" {
				cwd = linked
			}
			if err := core.EnsurePRObjects(cwd, prRevisionPR, rev); err != nil {
				t.Fatalf("EnsurePRObjects: %v", err)
			}
			assertPRHistory(t, origin, cwd, rev.BaseSHA, rev.HeadSHA)
		})
	}
}

// A PR that forked further back than the first deepening step reaches is
// followed until the fork is local.
func TestEnsurePRObjectsDeepensAShallowCloneToTheFork(t *testing.T) {
	origin := testutil.InitGitRepo(t)
	testutil.RunGit(t, origin, "checkout", "-q", "-b", "feature")
	commitFile(t, origin, "feature.txt", "feature\n")
	head := revParse(t, origin, "HEAD")
	publishPR(t, origin, head)
	testutil.RunGit(t, origin, "checkout", "-q", "main")
	var stream strings.Builder
	for i := range 100 {
		from := ""
		if i == 0 {
			from = "from refs/heads/main^0\n"
		}
		fmt.Fprintf(&stream, "commit refs/heads/main\ncommitter A <a@example.com> %d +0000\ndata 1\nm\n%sM 100644 inline n.txt\ndata 3\n%03d\n",
			1_700_000_000+i, from, i)
	}
	core := NewCore()
	if _, _, err := core.executeSpec(commandSpec{binary: "git", cwd: origin, stdin: stream.String(), args: []string{"fast-import", "--quiet"}}); err != nil {
		t.Fatal(err)
	}
	rev := PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: head}
	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", "--depth=1", "file://"+filepath.ToSlash(origin), clone)
	log := countUploadPack(t, origin, clone, "")

	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects: %v", err)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
	if n := connections(t, log); n != 3 {
		t.Fatalf("connections to origin = %d, want the head's fetch and two deepening steps", n)
	}
}

// Main is Y, X, W, G with W and G shallow, and the PR forked at X. Main
// then merges a branch that forked at Y, so the clone finds the common
// ancestor Y while the merge base is X, and would show X as the PR's own
// commit. X is local, behind both cuts.
func TestEnsurePRObjectsDeepensPastAnOlderCommonAncestor(t *testing.T) {
	origin := testutil.InitGitRepo(t)
	y := revParse(t, origin, "main")
	testutil.RunGit(t, origin, "branch", "other")
	commitFile(t, origin, "x.txt", "x\n")
	testutil.RunGit(t, origin, "branch", "feature")
	commitFile(t, origin, "w.txt", "w\n")
	testutil.RunGit(t, origin, "branch", "cut")
	commitFile(t, origin, "g.txt", "g\n")
	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", origin, clone)
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "cut")
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "main")
	if got := strings.Fields(readFile(t, filepath.Join(clone, ".git", "shallow"))); len(got) != 2 {
		t.Fatalf("fixture: shallow commits = %v, want two", got)
	}

	testutil.RunGit(t, origin, "checkout", "-q", "other")
	commitFile(t, origin, "other.txt", "other\n")
	testutil.RunGit(t, origin, "checkout", "-q", "feature")
	commitFile(t, origin, "feature.txt", "feature\n")
	publishPR(t, origin, "feature")
	testutil.RunGit(t, origin, "checkout", "-q", "main")
	mergeCommit(t, origin, "other")
	rev := PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: revParse(t, origin, "feature")}
	testutil.RunGit(t, clone, "fetch", "-q", "origin", "refs/pull/5/head", "main")
	if got := gitOutput(t, clone, "merge-base", rev.BaseSHA, rev.HeadSHA); got != y {
		t.Fatalf("fixture: merge base = %s, want the older ancestor %s", got, y)
	}

	if err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects: %v", err)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
}

// mergeCommit merges branch into repo's checked-out branch.
func mergeCommit(t *testing.T, repo, branch string) {
	t.Helper()
	testutil.RunGit(t, repo, "merge", "-q", "--no-ff", "-m", "merge "+branch, branch)
}

// Main is R, B, T and the PR forked at R. A clone of T alone gets the head
// from a plain fetch, but not B, the base the forge recorded: B is behind
// the shallow T.
func TestEnsurePRObjectsDeepensToARecordedBaseBehindTheShallowTip(t *testing.T) {
	origin := testutil.InitGitRepo(t)
	testutil.RunGit(t, origin, "checkout", "-q", "-b", "feature")
	commitFile(t, origin, "feature.txt", "feature\n")
	publishPR(t, origin, "feature")
	testutil.RunGit(t, origin, "checkout", "-q", "main")
	commitFile(t, origin, "b.txt", "b\n")
	rev := PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: revParse(t, origin, "feature")}
	commitFile(t, origin, "t.txt", "t\n")
	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", "--depth=1", "file://"+filepath.ToSlash(origin), clone)
	log := countUploadPack(t, origin, clone, "")

	core := NewCore()
	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects: %v", err)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
	if n := connections(t, log); n != 2 {
		t.Fatalf("connections to origin = %d, want the plain fetch and one deepening step", n)
	}

	// Out of deepening steps with the base still behind the cut, the error
	// blames the shallow repository, not origin.
	steps := deepenSteps
	t.Cleanup(func() { deepenSteps = steps })
	deepenSteps = []string{"1"}
	for _, name := range []string{"u.txt", "v.txt"} {
		commitFile(t, origin, name, name)
	}
	capped := filepath.Join(t.TempDir(), "capped")
	testutil.RunGit(t, origin, "clone", "-q", "--depth=1", "file://"+filepath.ToSlash(origin), capped)
	err := core.EnsurePRObjects(capped, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "shallow repository is incomplete: commit "+rev.BaseSHA) || strings.Contains(err.Error(), "origin has no commit") {
		t.Fatalf("err = %v, want the incomplete shallow history named", err)
	}
	deepenSteps = steps

	// A commit origin does not have is still named after deepening.
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "main")
	rev.HeadSHA = strings.Repeat("a", 40)
	err = core.EnsurePRObjects(clone, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "origin has no commit "+rev.HeadSHA) {
		t.Fatalf("err = %v, want the commit origin lacks named", err)
	}
}

// The feature merged main's tip B, which is shallow. B is the merge base,
// but the feature forked before B, and B no longer names that history as
// its own: B..head would list it as the PR's commits.
func TestEnsurePRObjectsDeepensUnderAMergedShallowBase(t *testing.T) {
	for _, tc := range []struct {
		name string
		// build commits main's history, ending with main checked out and
		// shallow naming the commit the clone cuts, and the branch the PR
		// starts from.
		build func(t *testing.T, origin string) (shallow string)
	}{
		{"the fork is the root", func(t *testing.T, origin string) string {
			testutil.RunGit(t, origin, "branch", "feature")
			commitFile(t, origin, "b.txt", "b\n")
			return revParse(t, origin, "main")
		}},
		// Main also reaches the root through another branch, so no root
		// commit is the head's alone.
		{"main still reaches the root", func(t *testing.T, origin string) string {
			testutil.RunGit(t, origin, "branch", "other")
			commitFile(t, origin, "x.txt", "x\n")
			testutil.RunGit(t, origin, "branch", "feature")
			commitFile(t, origin, "g.txt", "g\n")
			shallow := revParse(t, origin, "main")
			testutil.RunGit(t, origin, "checkout", "-q", "other")
			commitFile(t, origin, "other.txt", "other\n")
			testutil.RunGit(t, origin, "checkout", "-q", "main")
			mergeCommit(t, origin, "other")
			return shallow
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := testutil.InitGitRepo(t)
			shallow := tc.build(t, origin)
			testutil.RunGit(t, origin, "checkout", "-q", "feature")
			commitFile(t, origin, "feature.txt", "feature\n")
			mergeCommit(t, origin, "main")
			publishPR(t, origin, "feature")
			rev := PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: revParse(t, origin, "feature")}
			clone := filepath.Join(t.TempDir(), "clone")
			testutil.RunGit(t, origin, "clone", "-q", origin, clone)
			testutil.RunGit(t, clone, "fetch", "-q", "origin", "refs/pull/5/head")
			testutil.RunGit(t, origin, "branch", "cut", shallow)
			testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "cut")
			if got := gitOutput(t, clone, "merge-base", rev.BaseSHA, rev.HeadSHA); got != rev.BaseSHA {
				t.Fatalf("fixture: merge base = %s, want main's tip %s", got, rev.BaseSHA)
			}

			if err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
				t.Fatalf("EnsurePRObjects: %v", err)
			}
			assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
		})
	}
}

// Another read deepens the repository between this read's look at the
// shallow file and its walk, which then ends at a commit the list does not
// name. Taken for a root commit, it would make the PR unrelated to main.
func TestEnsurePRObjectsWalksAgainWhenTheRepositoryDeepensMeanwhile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the git wrapper is a POSIX shell script")
	}
	origin := testutil.InitGitRepo(t)
	testutil.RunGit(t, origin, "checkout", "-q", "-b", "feature")
	commitFile(t, origin, "feature.txt", "feature\n")
	publishPR(t, origin, "feature")
	testutil.RunGit(t, origin, "checkout", "-q", "main")
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		commitFile(t, origin, name, name)
	}
	rev := PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: revParse(t, origin, "feature")}
	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", "--depth=1", "file://"+filepath.ToSlash(origin), clone)
	testutil.RunGit(t, clone, "fetch", "-q", "origin", "refs/pull/5/head")

	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "deepened")
	script := "#!/bin/sh\nif [ \"$1\" = merge-base ] && [ ! -e '" + marker + "' ]; then\n" +
		": > '" + marker + "'\n'" + git + "' fetch -q --deepen=1 origin main || exit 1\nfi\nexec '" + git + "' \"$@\"\n"
	mockexec.WriteFile(t, filepath.Join(dir, "git"), []byte(script), 0o755)
	path := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+path)
	err = NewCore().EnsurePRObjects(clone, prRevisionPR, rev)
	t.Setenv("PATH", path)
	if err != nil {
		t.Fatalf("EnsurePRObjects: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("fixture: nothing deepened the clone during the walk: %v", err)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
}

// A feature that forked inside a depth-limited clone's history and merged
// main since needs nothing from behind the cut: no fetch.
func TestEnsurePRObjectsLeavesAMergedBaseAboveTheCutAlone(t *testing.T) {
	origin := testutil.InitGitRepo(t)
	commitFile(t, origin, "cut.txt", "cut\n")
	commitFile(t, origin, "fork.txt", "fork\n")
	testutil.RunGit(t, origin, "checkout", "-q", "-b", "feature")
	commitFile(t, origin, "feature.txt", "feature\n")
	testutil.RunGit(t, origin, "checkout", "-q", "main")
	commitFile(t, origin, "tip.txt", "tip\n")
	testutil.RunGit(t, origin, "checkout", "-q", "feature")
	mergeCommit(t, origin, "main")
	publishPR(t, origin, "feature")
	rev := PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: revParse(t, origin, "feature")}
	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", "--depth=3", "--branch=main", "file://"+filepath.ToSlash(origin), clone)
	testutil.RunGit(t, clone, "fetch", "-q", "origin", "refs/pull/5/head")
	if gitOutput(t, clone, "rev-parse", "--is-shallow-repository") != "true" {
		t.Fatal("fixture: the clone is not shallow")
	}
	breakOrigin(t, clone)
	if err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects with the fork local and no origin: %v", err)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
}

// sideMerge builds an origin whose main is F, M, B, where B merges a side
// branch F, S1, S2, and whose PR adds one commit to F, and a full clone in
// which a shallow fetch cut S2. Everything behind S2 stays local.
func sideMerge(t *testing.T) (origin, clone string, rev PRRevision) {
	t.Helper()
	origin = testutil.InitGitRepo(t)
	testutil.RunGit(t, origin, "branch", "side")
	testutil.RunGit(t, origin, "checkout", "-q", "-b", "feature")
	commitFile(t, origin, "feature.txt", "feature\n")
	publishPR(t, origin, "feature")
	testutil.RunGit(t, origin, "checkout", "-q", "side")
	commitFile(t, origin, "s1.txt", "s1\n")
	commitFile(t, origin, "s2.txt", "s2\n")
	testutil.RunGit(t, origin, "checkout", "-q", "main")
	commitFile(t, origin, "m.txt", "m\n")
	mergeCommit(t, origin, "side")
	clone = filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", origin, clone)
	testutil.RunGit(t, clone, "fetch", "-q", "origin", "refs/pull/5/head")
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "side")
	return origin, clone, PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: revParse(t, origin, "feature")}
}

// The history behind a cut side branch of main is local and rejoins main
// below the fork, so it holds nothing of the PR: no fetch.
func TestEnsurePRObjectsAcceptsACutSideBranchThatRejoinsMain(t *testing.T) {
	origin, clone, rev := sideMerge(t)
	breakOrigin(t, clone)
	core := NewCore()
	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects with the side branch local and no origin: %v", err)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)

	// A second cut behind the first is followed the same way.
	testutil.RunGit(t, origin, "branch", "deeper", "side~1")
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", origin, "deeper")
	if got := strings.Fields(readFile(t, filepath.Join(clone, ".git", "shallow"))); len(got) != 2 {
		t.Fatalf("fixture: shallow commits = %v, want two", got)
	}
	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects with two cuts and no origin: %v", err)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
}

// The same cut in a clone that lacks the side branch's history proves
// nothing, so origin is asked.
func TestEnsurePRObjectsFetchesBehindACutSideBranchThatIsNotLocal(t *testing.T) {
	origin, _, rev := sideMerge(t)
	clone := filepath.Join(t.TempDir(), "depth")
	testutil.RunGit(t, origin, "branch", "before-merge", "main~1")
	testutil.RunGit(t, origin, "clone", "-q", "--single-branch", "--branch=before-merge", "file://"+filepath.ToSlash(origin), clone)
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "side")
	testutil.RunGit(t, clone, "fetch", "-q", "origin", "main", "refs/pull/5/head")
	if err := testutil.RunGitAllowError(clone, "cat-file", "-e", revParse(t, origin, "side~1")); err == nil {
		t.Fatal("fixture: the history behind the cut is local")
	}
	log := countUploadPack(t, origin, clone, "")
	if err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects: %v", err)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
	if n := connections(t, log); n != 1 {
		t.Fatalf("connections to origin = %d, want one deepening step", n)
	}
}

// Main is Y, X, G with G shallow, merged with a branch from Y; the PR
// forked at Y and merged G. Y and G both look like merge bases, but Y is an
// ancestor of G, and a diff from Y would show main's X and G.
func TestEnsurePRObjectsDeepensWhenACutSplitsTheMergeBases(t *testing.T) {
	origin := testutil.InitGitRepo(t)
	testutil.RunGit(t, origin, "branch", "other")
	testutil.RunGit(t, origin, "branch", "feature")
	commitFile(t, origin, "x.txt", "x\n")
	commitFile(t, origin, "g.txt", "g\n")
	testutil.RunGit(t, origin, "branch", "cut")
	testutil.RunGit(t, origin, "checkout", "-q", "feature")
	commitFile(t, origin, "feature.txt", "feature\n")
	mergeCommit(t, origin, "cut")
	publishPR(t, origin, "feature")
	testutil.RunGit(t, origin, "checkout", "-q", "other")
	commitFile(t, origin, "other.txt", "other\n")
	testutil.RunGit(t, origin, "checkout", "-q", "main")
	mergeCommit(t, origin, "other")
	rev := PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: revParse(t, origin, "feature")}
	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", origin, clone)
	testutil.RunGit(t, clone, "fetch", "-q", "origin", "refs/pull/5/head")
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "cut")
	mergeBases := func() int {
		return len(strings.Fields(gitOutput(t, clone, "merge-base", "--all", rev.BaseSHA, rev.HeadSHA)))
	}
	if n := mergeBases(); n != 2 {
		t.Fatalf("fixture: %d merge bases, want 2", n)
	}
	if err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects: %v", err)
	}
	if n := mergeBases(); n != 1 {
		t.Fatalf("%d merge bases after the read, want 1", n)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
}

// A shallow clone whose hidden history lies behind the merge base compares
// the PR as it is: no fetch.
func TestEnsurePRObjectsLeavesACompleteShallowCloneAlone(t *testing.T) {
	origin := testutil.InitGitRepo(t)
	commitFile(t, origin, "base.txt", "base\n")
	testutil.RunGit(t, origin, "checkout", "-q", "-b", "feature")
	commitFile(t, origin, "feature.txt", "feature\n")
	publishPR(t, origin, "feature")
	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", "--depth=1", "--branch=main", "file://"+filepath.ToSlash(origin), clone)
	testutil.RunGit(t, clone, "fetch", "-q", "origin", "refs/pull/5/head")
	rev := PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: revParse(t, origin, "feature")}
	breakOrigin(t, clone)
	if err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatalf("EnsurePRObjects with the merge base local and no origin: %v", err)
	}
	assertPRHistory(t, origin, clone, rev.BaseSHA, rev.HeadSHA)
}

func TestEnsurePRObjectsReportsUnrelatedHistoryInAShallowClone(t *testing.T) {
	origin := testutil.InitGitRepo(t)
	commitFile(t, origin, "base.txt", "base\n")
	testutil.RunGit(t, origin, "checkout", "-q", "--orphan", "elsewhere")
	commitFile(t, origin, "other.txt", "other\n")
	publishPR(t, origin, "elsewhere")
	rev := PRRevision{BaseRef: "main", BaseSHA: revParse(t, origin, "main"), HeadSHA: revParse(t, origin, "elsewhere")}
	clone := filepath.Join(t.TempDir(), "clone")
	testutil.RunGit(t, origin, "clone", "-q", "--depth=1", "--branch=main", "file://"+filepath.ToSlash(origin), clone)
	log := countUploadPack(t, origin, clone, "")
	err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "have no common ancestor") {
		t.Fatalf("err = %v, want the unrelated histories named", err)
	}
	if n := connections(t, log); n != 2 {
		t.Fatalf("connections to origin = %d, want the head's fetch and one deepening step", n)
	}
}

// No ref on origin reaches the shallow head any more (the PR was
// force-pushed), so deepening cannot bring the head's parents.
func TestEnsurePRObjectsStopsWhenDeepeningBringsNothing(t *testing.T) {
	origin, clone, rev := prOrigin(t)
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "refs/pull/5/head")
	testutil.RunGit(t, clone, "fetch", "-q", "origin", "main")
	publishPR(t, origin, "main")
	testutil.RunGit(t, origin, "branch", "-q", "-D", "feature")
	log := countUploadPack(t, origin, clone, "")
	err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "incomplete in this shallow repository") {
		t.Fatalf("err = %v, want the shallow repository named", err)
	}
	if n := connections(t, log); n != 1 {
		t.Fatalf("connections to origin = %d, want one deepening step", n)
	}
}

func TestEnsurePRObjectsReportsAFailedDeepening(t *testing.T) {
	_, clone, rev := prOrigin(t)
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "refs/pull/5/head")
	testutil.RunGit(t, clone, "fetch", "-q", "origin", "main")
	breakOrigin(t, clone)
	err := NewCore().EnsurePRObjects(clone, prRevisionPR, rev)
	if err == nil || !strings.Contains(err.Error(), "deepen shallow clone for pull request history") || !strings.Contains(err.Error(), "fatal:") {
		t.Fatalf("err = %v, want the failed deepening with git's diagnosis", err)
	}
}

// Main moved on and a shallow fetch brought its new tip without the
// history that joins it to the PR.
func TestPRBaseTipDeepensToTheHeadsHistory(t *testing.T) {
	origin, clone, rev := staleBaseOrigin(t)
	core := NewCore()
	if err := core.EnsurePRObjects(clone, prRevisionPR, rev); err != nil {
		t.Fatal(err)
	}
	testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "main")
	if _, err := core.MergeTreeConflicts(clone, revParse(t, origin, "main"), rev.HeadSHA); err == nil {
		t.Fatal("fixture: the shallow tip merges with the head")
	}
	tip, err := core.PRBaseTip(clone, prRevisionPR, rev)
	if err != nil {
		t.Fatalf("PRBaseTip: %v", err)
	}
	merge, err := core.MergeTreeConflicts(clone, tip, rev.HeadSHA)
	if err != nil {
		t.Fatalf("MergeTreeConflicts: %v", err)
	}
	if !merge.Conflicted || strings.Join(merge.Paths, ",") != "shared.txt" {
		t.Fatalf("merge = %+v, want shared.txt conflicted", merge)
	}
}

// Deepening asks for credentials only in a read the user asked for. The
// upload-pack origin runs is a child of the fetch and logs what it inherits.
func TestDeepeningPromptsFollowTheReadsIntent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the upload-pack wrapper is a POSIX shell script")
	}
	pinUserCredentialEnv(t)
	core := NewCore()
	ensure := map[bool]func(string, PRReference, PRRevision) error{true: core.EnsurePRObjects, false: core.EnsurePRObjectsUnattended}
	baseTip := map[bool]func(string, PRReference, PRRevision) (string, error){true: core.PRBaseTip, false: core.PRBaseTipUnattended}
	for _, userInitiated := range []bool{true, false} {
		_, clone, rev := staleBaseOrigin(t)
		dir := t.TempDir()
		log := filepath.Join(dir, "prompts")
		script := filepath.Join(dir, "upload-pack.sh")
		mockexec.WriteFile(t, script, []byte("#!/bin/sh\necho \"$GIT_TERMINAL_PROMPT\" >> '"+log+"'\nexec git upload-pack \"$@\"\n"), 0o755)
		testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "refs/pull/5/head")
		testutil.RunGit(t, clone, "config", "remote.origin.uploadpack", script)
		if err := ensure[userInitiated](clone, prRevisionPR, rev); err != nil {
			t.Fatal(err)
		}
		testutil.RunGit(t, clone, "config", "--unset", "remote.origin.uploadpack")
		testutil.RunGit(t, clone, "fetch", "-q", "--depth=1", "origin", "main")
		testutil.RunGit(t, clone, "config", "remote.origin.uploadpack", script)
		if _, err := baseTip[userInitiated](clone, prRevisionPR, rev); err != nil {
			t.Fatal(err)
		}
		// One deepening for the head; the tip read and one deepening for it.
		want := "0 0 0"
		if userInitiated {
			want = "1 1 1"
		}
		if got := strings.Join(strings.Fields(readFile(t, log)), " "); got != want {
			t.Errorf("userInitiated %v: GIT_TERMINAL_PROMPT per connection = %q, want %q", userInitiated, got, want)
		}
	}
}

func TestLSRemoteTip(t *testing.T) {
	sha := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	const ref = "refs/heads/main"
	for _, tc := range []struct {
		name, stdout, want, err string
	}{
		{"one line", sha + "\t" + ref + "\n", sha, ""},
		{"other refs skipped", other + "\trefs/heads/x/refs/heads/main\n" + sha + "\t" + ref + "\n", sha, ""},
		{"none", "", "", "origin has no branch main"},
		{"only a suffix match", other + "\trefs/remotes/origin/refs/heads/main\n", "", "origin has no branch main"},
		{"twice", sha + "\t" + ref + "\n" + other + "\t" + ref + "\n", "", "more than once"},
		{"not an oid", "nope\t" + ref + "\n", "", "not an object ID"},
	} {
		got, err := lsRemoteTip(tc.stdout, ref)
		if tc.err == "" {
			if err != nil || got != tc.want {
				t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.err)
		}
	}
}

func TestPRRevisionValidate(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name string
		rev  PRRevision
		ok   bool
	}{
		{"valid", PRRevision{BaseRef: "main", BaseSHA: sha, HeadSHA: sha}, true},
		{"sha256", PRRevision{BaseRef: "main", BaseSHA: strings.Repeat("b", 64), HeadSHA: sha}, true},
		{"no base ref", PRRevision{BaseSHA: sha, HeadSHA: sha}, false},
		{"flag base ref", PRRevision{BaseRef: "-main", BaseSHA: sha, HeadSHA: sha}, false},
		{"no base sha", PRRevision{BaseRef: "main", HeadSHA: sha}, false},
		{"short head", PRRevision{BaseRef: "main", BaseSHA: sha, HeadSHA: "abc123"}, false},
		{"rev expression", PRRevision{BaseRef: "main", BaseSHA: sha, HeadSHA: "HEAD~1"}, false},
	} {
		if err := tc.rev.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}
