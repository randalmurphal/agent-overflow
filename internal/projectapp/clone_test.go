package projectapp

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
)

// fakeCloner resolves ids from a table and "clones" by making the directory
// with one file, then answering the checkout's identity as the cloned
// repository's from the fake identity reader, as a real clone's origin
// would. during runs inside a clone, before it answers.
type fakeCloner struct {
	sources  map[string]gitops.CloneSource
	refusals map[string]error
	failWith error
	during   func(dir string)
	// onResolve runs inside a resolution, before it answers.
	onResolve func()
	// identify answers the identity of a clone just made at dir.
	identify func(dir string)
	// roots answers CheckoutRoot for a folder; any other existing folder is
	// its own top level.
	roots    map[string]string
	resolved []string
	cloned   []string
}

func (f *fakeCloner) CheckoutRoot(_ context.Context, dir string) (string, bool, error) {
	if root, ok := f.roots[dir]; ok {
		return root, root != "", nil
	}
	return dir, true, nil
}

func (f *fakeCloner) ResolveCloneSource(_ context.Context, id string) (gitops.CloneSource, error) {
	f.resolved = append(f.resolved, id)
	if f.onResolve != nil {
		f.onResolve()
	}
	if err := f.refusals[id]; err != nil {
		return gitops.CloneSource{}, err
	}
	src, ok := f.sources[id]
	if !ok {
		return gitops.CloneSource{}, &gitops.CloneRefusal{Reason: gitops.CloneNotFound, Message: "not visible"}
	}
	return src, nil
}

func (f *fakeCloner) CloneRepository(_ context.Context, src gitops.CloneSource, dir string) error {
	f.cloned = append(f.cloned, dir)
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte(src.Path), 0o644); err != nil {
		return err
	}
	if f.identify != nil {
		f.identify(dir)
	}
	if f.during != nil {
		f.during(dir)
	}
	if f.failWith != nil {
		return f.failWith
	}
	return nil
}

type cloneRig struct {
	service *Service
	db      *store.Store
	parent  string
	ids     *fakeIdentity
	cloner  *fakeCloner
	writes  []Write
	// clones is the identity a fresh clone of a repository answers, by its
	// folder name, whatever its published checkout answers later.
	clones map[string]identityAnswer
}

func newCloneRig(t *testing.T) *cloneRig {
	t.Helper()
	ids := &fakeIdentity{answers: map[string]identityAnswer{}}
	cloner := &fakeCloner{sources: map[string]gitops.CloneSource{}, refusals: map[string]error{}}
	database := storetest.Clone(t)
	rig := &cloneRig{db: database, parent: t.TempDir(), ids: ids, cloner: cloner, clones: map[string]identityAnswer{}}
	rig.parent, _ = filepath.EvalSymlinks(rig.parent)
	cloner.identify = func(dir string) { ids.answers[dir] = rig.clones[filepath.Base(dir)] }
	rig.service = New(Deps{Store: database, Now: func() time.Time { return time.UnixMilli(1234) }, Identity: ids.derive, Cloner: cloner})
	return rig
}

// source makes id resolvable as path, and the checkout its clone would make
// at the rig's parent identify as id.
func (r *cloneRig) source(id, path string) {
	name := path[strings.LastIndex(path, "/")+1:]
	r.cloner.sources[id] = gitops.CloneSource{RepositoryID: id, Path: path, Name: name}
	answer := repo(id, "stamp-"+id)
	answer.identity.RepositoryID = id
	r.ids.answers[filepath.Join(r.parent, name)] = answer
	r.clones[name] = answer
}

func (r *cloneRig) clone(t *testing.T, ctx context.Context, repos ...CloneRepository) []CloneResult {
	t.Helper()
	results, err := r.service.Clone(ctx, CloneRequest{Parent: r.parent, Repositories: repos}, func(w Write) { r.writes = append(r.writes, w) })
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != len(repos) {
		t.Fatalf("%d results for %d repositories", len(results), len(repos))
	}
	for _, result := range results {
		if strings.Contains(result.Message, "://") {
			t.Fatalf("result message names a URL: %q", result.Message)
		}
	}
	return results
}

// noStaging fails when a staging directory is left in the parent.
func (r *cloneRig) noStaging(t *testing.T) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(r.parent, ".ao-clone-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("staging left behind: %v %v", matches, err)
	}
}

func TestCloneClonesRegistersAndReportsEachRepository(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	r.source("github:github.com:1", "acme/widgets")
	r.source("gitlab:gitlab.com:2", "grp/sub/tool")
	existing := mustDir(t, t.TempDir(), "elsewhere")
	known := repo("github:github.com:3", "s3")
	known.identity.RepositoryID = "github:github.com:3"
	r.ids.answers[existing] = known
	registered, err := r.service.Create(existing)
	if err != nil {
		t.Fatal(err)
	}

	results := r.clone(t, context.Background(),
		CloneRepository{RepositoryID: "github:github.com:1", Name: "Widgets"},
		CloneRepository{RepositoryID: "github:github.com:3", Name: "Known"},
		CloneRepository{RepositoryID: "gitlab:gitlab.com:2", Name: "Tool"},
		CloneRepository{RepositoryID: "github:github.com:9", Name: "Hidden"},
	)
	if got := results[0]; got.Status != CloneStatusCloned || got.Path != filepath.Join(r.parent, "widgets") || got.Project == nil || got.Project.RepositoryID != "github:github.com:1" || got.Name != "Widgets" {
		t.Fatalf("cloned: %+v", got)
	}
	if got := results[1]; got.Status != CloneStatusAlreadyRegistered || got.Project == nil || got.Project.ID != registered.ID || got.Path != existing {
		t.Fatalf("already registered: %+v", got)
	}
	if got := results[2]; got.Status != CloneStatusCloned || got.Path != filepath.Join(r.parent, "tool") || got.Name != "Tool" {
		t.Fatalf("gitlab: %+v", got)
	}
	if got := results[3]; got.Status != CloneStatusFailed || got.Reason != gitops.CloneNotFound || got.Message != "not visible" {
		t.Fatalf("not visible: %+v", got)
	}
	if len(r.writes) != 2 || r.writes[0].Project.Path != filepath.Join(r.parent, "widgets") {
		t.Fatalf("published %+v", r.writes)
	}
	if !strings.HasPrefix(filepath.Base(filepath.Dir(r.cloner.cloned[0])), ".ao-clone-") || filepath.Dir(filepath.Dir(r.cloner.cloned[0])) != r.parent {
		t.Fatalf("cloned into %v, want a staging folder in the parent", r.cloner.cloned)
	}
	r.noStaging(t)
}

// A directory already at the destination is adopted only when it is a
// checkout whose verified identity is the requested one; anything else is
// reported and left exactly as it was, with no clone attempted.
func TestCloneAdoptsOnlyAMatchingExistingCheckout(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	const id = "github:github.com:1"
	r.source(id, "acme/widgets")
	matching := mustDir(t, r.parent, "widgets")
	if err := os.WriteFile(filepath.Join(matching, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	results := r.clone(t, context.Background(), CloneRepository{RepositoryID: id})
	if got := results[0]; got.Status != CloneStatusRegistered || got.Project == nil || got.Project.Path != matching {
		t.Fatalf("matching checkout: %+v", got)
	}
	if len(r.cloner.cloned) != 0 {
		t.Fatalf("cloned over an existing checkout: %v", r.cloner.cloned)
	}
	if data, err := os.ReadFile(filepath.Join(matching, "dirty.txt")); err != nil || string(data) != "uncommitted\n" {
		t.Fatalf("adopted checkout changed: %q %v", data, err)
	}

	for name, answer := range map[string]identityAnswer{
		"other": func() identityAnswer {
			a := repo("github:github.com:2", "x")
			a.identity.RepositoryID = "github:github.com:2"
			return a
		}(),
		"plain":   {},
		"unknown": {identity: gitops.RepoIdentity{Repository: true}},
		"offline": {identity: gitops.RepoIdentity{Repository: true, LookupError: "Could not verify."}},
		"broken":  {err: errors.New("git failed")},
	} {
		dir := mustDir(t, r.parent, name+"-dir")
		if err := os.WriteFile(filepath.Join(dir, "keep"), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		r.ids.answers[dir] = answer
		r.cloner.sources["github:github.com:7"] = gitops.CloneSource{RepositoryID: "github:github.com:7", Path: "acme/" + name + "-dir", Name: name + "-dir"}
		got := r.clone(t, context.Background(), CloneRepository{RepositoryID: "github:github.com:7"})[0]
		want := CloneReasonExistsUnrelated
		if name == "offline" || name == "broken" {
			want = CloneReasonExistsAmbiguous
		}
		if got.Status != CloneStatusFailed || got.Reason != want || got.Path != dir {
			t.Fatalf("%s: %+v, want %s", name, got, want)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "keep")); err != nil || string(data) != name {
			t.Fatalf("%s changed: %q %v", name, data, err)
		}
	}
	file := filepath.Join(r.parent, "a-file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.cloner.sources["github:github.com:7"] = gitops.CloneSource{RepositoryID: "github:github.com:7", Path: "acme/a-file", Name: "a-file"}
	if got := r.clone(t, context.Background(), CloneRepository{RepositoryID: "github:github.com:7"})[0]; got.Reason != CloneReasonExistsUnrelated {
		t.Fatalf("file: %+v", got)
	}
	if len(r.cloner.cloned) != 0 {
		t.Fatalf("an existing destination was cloned or looked up: cloned %v resolved %v", r.cloner.cloned, r.cloner.resolved)
	}
	rows, err := r.db.ListAllProjects()
	if err != nil || len(rows) != 1 {
		t.Fatalf("projects %+v %v, want only the adopted checkout", rows, err)
	}
}

// A folder name is one plain path component, and a link at the destination
// that leads outside the parent is refused; nothing is cloned or created
// outside the parent.
func TestCloneRefusesTraversalAndLinkEscapes(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	const id = "github:github.com:1"
	for _, name := range []string{"../widgets", "a/b", `a\b`, "-x", ".", "..", " widgets", "wid\x00gets", "wid\ngets", strings.Repeat("a", 256)} {
		r.cloner.sources[id] = gitops.CloneSource{RepositoryID: id, Path: "acme/x", Name: name}
		got := r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]
		if got.Status != CloneStatusFailed || got.Reason != CloneReasonInvalidDirectory {
			t.Fatalf("directory %q: %+v", name, got)
		}
	}
	r.source(id, "acme/widgets")
	outside := t.TempDir()
	answer := repo(id, "s")
	answer.identity.RepositoryID = id
	r.ids.answers[outside] = answer
	if err := os.Symlink(outside, filepath.Join(r.parent, "widgets")); err != nil {
		t.Fatal(err)
	}
	got := r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]
	if got.Status != CloneStatusFailed || got.Reason != CloneReasonInvalidDirectory {
		t.Fatalf("link escape: %+v", got)
	}
	if len(r.cloner.cloned) != 0 {
		t.Fatalf("cloned: %v", r.cloner.cloned)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("outside touched: %v %v", entries, err)
	}
	if rows, err := r.db.ListAllProjects(); err != nil || len(rows) != 0 {
		t.Fatalf("registered %+v %v", rows, err)
	}

}

// A parent reached through a link is used where it really is.
func TestCloneParentThroughALink(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	r.source("github:github.com:1", "acme/widgets")
	link := filepath.Join(t.TempDir(), "repos")
	if err := os.Symlink(r.parent, link); err != nil {
		t.Fatal(err)
	}
	results, err := r.service.Clone(context.Background(), CloneRequest{Parent: link, Repositories: []CloneRepository{{RepositoryID: "github:github.com:1"}}}, func(Write) {})
	if err != nil || results[0].Status != CloneStatusCloned || results[0].Path != filepath.Join(r.parent, "widgets") {
		t.Fatalf("%+v %v", results, err)
	}
}

// A failed clone leaves no checkout and no staging folder, and a checkout
// that appears at the destination during the clone is never replaced.
func TestCloneFailuresLeaveNothingBehind(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	const id = "github:github.com:1"
	r.source(id, "acme/widgets")
	r.cloner.failWith = &gitops.CloneRefusal{Reason: gitops.CloneFailed, Message: "Could not clone acme/widgets: fatal: early EOF"}
	got := r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]
	if got.Status != CloneStatusFailed || got.Reason != gitops.CloneFailed || !strings.Contains(got.Message, "early EOF") {
		t.Fatalf("%+v", got)
	}
	if _, err := os.Lstat(filepath.Join(r.parent, "widgets")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checkout left: %v", err)
	}
	r.noStaging(t)

	r.cloner.failWith = nil
	target := filepath.Join(r.parent, "widgets")
	// An empty folder is what a plain rename would silently replace.
	r.cloner.during = func(string) {
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Error(err)
		}
	}
	got = r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]
	if got.Status != CloneStatusFailed || !strings.Contains(got.Message, "appeared") {
		t.Fatalf("race: %+v", got)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("the folder that appeared was replaced: %v %v", entries, err)
	}
	r.noStaging(t)
}

// A clone whose registration fails is kept, and the same request again
// registers the completed checkout without cloning it again.
func TestCloneRegistrationFailureRetriesAgainstTheCheckout(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	const id = "github:github.com:1"
	r.source(id, "acme/widgets")
	target := filepath.Join(r.parent, "widgets")
	good := r.ids.answers[target]
	r.ids.answers[target] = identityAnswer{identity: gitops.RepoIdentity{Repository: true, LookupError: "GitHub is unavailable."}}
	got := r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]
	if got.Status != CloneStatusFailed || got.Reason != CloneReasonRegisterFailed || got.Path != target {
		t.Fatalf("first: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(target, "README")); err != nil {
		t.Fatalf("the clone was not kept: %v", err)
	}
	r.ids.answers[target] = good
	got = r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]
	if got.Status != CloneStatusRegistered || got.Project == nil || got.Project.Path != target {
		t.Fatalf("retry: %+v", got)
	}
	if len(r.cloner.cloned) != 1 {
		t.Fatalf("cloned %d times", len(r.cloner.cloned))
	}
	if len(r.writes) != 1 {
		t.Fatalf("published %d writes", len(r.writes))
	}
}

func TestCloneArchivedProjectAndStoppedRun(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	r.source("github:github.com:1", "acme/widgets")
	r.source("github:github.com:2", "acme/gadgets")
	path := mustDir(t, t.TempDir(), "old")
	answer := repo("github:github.com:1", "s")
	answer.identity.RepositoryID = "github:github.com:1"
	r.ids.answers[path] = answer
	row, err := r.service.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.service.Archive(row.ID); err != nil {
		t.Fatal(err)
	}
	got := r.clone(t, context.Background(), CloneRepository{RepositoryID: "github:github.com:1"})[0]
	if got.Status != CloneStatusSkipped || got.Reason != CloneReasonArchivedProject || got.Path != path {
		t.Fatalf("archived: %+v", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	r.cloner.during = func(string) { cancel() }
	results := r.clone(t, ctx, CloneRepository{RepositoryID: "github:github.com:2"}, CloneRepository{RepositoryID: "gitlab:gitlab.com:3"})
	if results[1].Status != CloneStatusSkipped || results[1].Reason != CloneReasonStopped {
		t.Fatalf("after the cut: %+v", results[1])
	}
	if results[0].Status == CloneStatusCloned {
		t.Fatalf("a cut registration reported cloned: %+v", results[0])
	}
	r.noStaging(t)
}

func TestCloneRequestRefusals(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	file := filepath.Join(r.parent, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	one := []CloneRepository{{RepositoryID: "github:github.com:1"}}
	many := make([]CloneRepository, MaxCloneRepositories+1)
	for i := range many {
		many[i] = CloneRepository{RepositoryID: "github:github.com:" + string(rune('1'+i%9)) + strings.Repeat("0", i/9)}
	}
	for name, req := range map[string]CloneRequest{
		"relative parent": {Parent: "repos", Repositories: one},
		"empty parent":    {Repositories: one},
		"missing parent":  {Parent: filepath.Join(r.parent, "missing"), Repositories: one},
		"file parent":     {Parent: file, Repositories: one},
		"no repositories": {Parent: r.parent},
		"too many":        {Parent: r.parent, Repositories: many},
		"duplicates":      {Parent: r.parent, Repositories: append(one, one...)},
	} {
		if _, err := r.service.Clone(context.Background(), req, func(Write) {}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if len(r.cloner.resolved) != 0 {
		t.Fatalf("a refused request looked repositories up: %v", r.cloner.resolved)
	}
}

// A clone is checked in its staging folder before it is published: one that
// is not the requested repository, or whose identity cannot be checked, is
// removed and never reaches the destination.
func TestCloneVerifiesTheStagedCheckoutBeforePublishing(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	const id = "github:github.com:1"
	r.source(id, "acme/widgets")
	target := filepath.Join(r.parent, "widgets")
	other := repo("github:github.com:2", "s")
	other.identity.RepositoryID = "github:github.com:2"
	for answer, want := range map[*identityAnswer]string{
		&other: CloneReasonIdentityMismatch,
		{identity: gitops.RepoIdentity{Repository: true, LookupError: "GitHub is unavailable."}}: CloneReasonIdentityUnknown,
		{}: CloneReasonIdentityMismatch,
	} {
		r.clones["widgets"] = *answer
		got := r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]
		if got.Status != CloneStatusFailed || got.Reason != want {
			t.Fatalf("%+v, want %s", got, want)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("published an unverified clone (%s): %v", want, err)
		}
		r.noStaging(t)
	}
	if rows, err := r.db.ListAllProjects(); err != nil || len(rows) != 0 {
		t.Fatalf("registered %+v %v", rows, err)
	}
}

// A staging folder that is gone when the clone is to be published (its
// parent moved away meanwhile) is a failure, never taken for a publish.
func TestCloneNeverTakesAMissingStageForAPublish(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	const id = "github:github.com:1"
	r.source(id, "acme/widgets")
	moved := r.parent + "-moved"
	r.ids.during = func() {
		if asked := r.ids.asked[len(r.ids.asked)-1].path; strings.Contains(asked, ".ao-clone-") {
			if err := os.Rename(r.parent, moved); err != nil {
				t.Error(err)
			}
		}
	}
	got := r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]
	if got.Status != CloneStatusFailed || got.Reason != CloneReasonParentChanged || got.Project != nil {
		t.Fatalf("%+v", got)
	}
	if rows, err := r.db.ListAllProjects(); err != nil || len(rows) != 0 {
		t.Fatalf("registered %+v %v", rows, err)
	}
}

// A folder inside a checkout of the requested repository identifies as the
// repository, but only the checkout's own top level is adopted.
func TestCloneAdoptsOnlyACheckoutsTopLevel(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	const id = "github:github.com:1"
	r.source(id, "acme/widgets")
	inner := mustDir(t, r.parent, "widgets")
	r.cloner.roots = map[string]string{inner: r.parent}
	got := r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]
	if got.Status != CloneStatusFailed || got.Reason != CloneReasonExistsUnrelated || got.Project != nil {
		t.Fatalf("%+v", got)
	}
	if rows, err := r.db.ListAllProjects(); err != nil || len(rows) != 0 {
		t.Fatalf("registered %+v %v", rows, err)
	}
	delete(r.cloner.roots, inner)
	if got := r.clone(t, context.Background(), CloneRepository{RepositoryID: id})[0]; got.Status != CloneStatusRegistered {
		t.Fatalf("the checkout itself: %+v", got)
	}
}

// CreateParent makes the parent's own folder inside a folder that exists,
// and nothing else.
func TestCloneCreatesItsParentFolder(t *testing.T) {
	t.Parallel()
	r := newCloneRig(t)
	const id = "github:github.com:1"
	r.source(id, "acme/widgets")
	repos := filepath.Join(r.parent, "repos")
	answer := r.clones["widgets"]
	r.ids.answers[filepath.Join(repos, "widgets")] = answer
	results, err := r.service.Clone(context.Background(), CloneRequest{Parent: repos, CreateParent: true, Repositories: []CloneRepository{{RepositoryID: id}}}, func(Write) {})
	if err != nil || results[0].Status != CloneStatusCloned || results[0].Path != filepath.Join(repos, "widgets") {
		t.Fatalf("%+v %v", results, err)
	}
	// Again, with the folder there now.
	if _, err := r.service.Clone(context.Background(), CloneRequest{Parent: repos, CreateParent: true, Repositories: []CloneRepository{{RepositoryID: id}}}, func(Write) {}); err != nil {
		t.Fatalf("existing parent: %v", err)
	}

	outside := t.TempDir()
	dangling := filepath.Join(r.parent, "dangling")
	if err := os.Symlink(filepath.Join(outside, "gone"), dangling); err != nil {
		t.Fatal(err)
	}
	for name, parent := range map[string]string{
		"nested":   filepath.Join(r.parent, "a", "b"),
		"bad name": filepath.Join(r.parent, "-x"),
		"dangling": dangling,
		"relative": "repos",
	} {
		if _, err := r.service.Clone(context.Background(), CloneRequest{Parent: parent, CreateParent: true, Repositories: []CloneRepository{{RepositoryID: id}}}, func(Write) {}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, made := range []string{filepath.Join(r.parent, "a"), filepath.Join(r.parent, "-x"), filepath.Join(outside, "gone")} {
		if _, err := os.Lstat(made); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("made %s: %v", made, err)
		}
	}
}

// The chosen folder moved or replaced while a repository was resolved or
// cloned: nothing is staged in, published into or registered from the folder
// now at that path.
func TestCloneRefusesAParentThatWasSwapped(t *testing.T) {
	t.Parallel()
	for name, swapDuring := range map[string]func(r *cloneRig, swap func()){
		"resolution": func(r *cloneRig, swap func()) { r.cloner.onResolve = swap },
		"clone":      func(r *cloneRig, swap func()) { r.cloner.during = func(string) { swap() } },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCloneRig(t)
			r.source("github:github.com:1", "acme/widgets")
			moved := r.parent + "-moved"
			swapDuring(r, func() {
				if err := os.Rename(r.parent, moved); err != nil {
					t.Error(err)
				}
				if err := os.Mkdir(r.parent, 0o755); err != nil {
					t.Error(err)
				}
			})
			results := r.clone(t, context.Background(), CloneRepository{RepositoryID: "github:github.com:1", Name: "widgets"})
			if results[0].Status != CloneStatusFailed || results[0].Reason != CloneReasonParentChanged {
				t.Fatalf("result = %+v, want parent_changed", results[0])
			}
			for _, dir := range []string{r.parent, moved} {
				if _, err := os.Lstat(filepath.Join(dir, "widgets")); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("a checkout was published into %s: %v", dir, err)
				}
			}
			if len(r.writes) != 0 {
				t.Fatalf("registered %+v", r.writes)
			}
		})
	}
}
