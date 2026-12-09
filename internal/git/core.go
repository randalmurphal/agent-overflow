package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/appimage"
	"agent-overflow/internal/forgeapi"
	"agent-overflow/internal/gitenv"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/stringsx"
)

const (
	// defaultTimeout bounds every git / gh / glab subprocess that runs no
	// hook (HookTimeout). It fits transport.DefaultMethodBudget, which a
	// client waits out plus a margin: when a forge CLI hangs on a dead
	// network, the descriptive error here ("gh ... timed out after 45s")
	// reaches the pane before the opaque client-side "RPC timed out". A
	// command bounded longer belongs to a method that declares a
	// //ao:budget covering it.
	defaultTimeout        = 45 * time.Second
	defaultMaxOutputBytes = int64(1_000_000)

	// prLookupTTL is how long an open-PR lookup result stays cached.
	// PR state changes slowly (the user creates / closes / merges via
	// explicit actions), and our hot path (gitwatch refresh on every
	// fs-event-debounce) would otherwise ask the forge 4×/sec
	// during continuous file activity. A 30s ceiling caps that at ≤1
	// network round-trip per branch per 30s; explicit invalidation
	// after CreatePR keeps the freshly-opened PR visible immediately.
	prLookupTTL = 30 * time.Second
	// prLookupErrorBase and prLookupErrorMax bound how long a failed
	// open-PR lookup is cached: the first failure for a (cwd, branch) for
	// the base, doubling per consecutive failure up to the max, so a forge
	// that keeps failing (an outage, a rate limit, a missing login) is
	// asked less and less often. A success resets it, and explicit
	// refreshes invalidate the cwd cache before re-checking.
	prLookupErrorBase = 20 * time.Second
	prLookupErrorMax  = 15 * time.Minute
	// prCacheMaxEntries bounds the open-PR cache. Entries are kept past
	// their expiry as each branch's last known PR (see
	// storePRLookupLocked), so the bound is a count, not an age: far more
	// (workspace, branch) pairs than a session looks at, at a few hundred
	// bytes each.
	prCacheMaxEntries = 1024

	// FetchStaleWindow is how long after a successful `git fetch` the
	// app considers remote-tracking refs fresh enough to skip another
	// background fetch. The branch picker calls MaybeFetchRemotes on
	// open; staleness shorter than this returns quickly without
	// spawning git.
	FetchStaleWindow = 5 * time.Minute

	// HookTimeout bounds one command that runs a user's hooks: commit,
	// push, pull, checkout, branch creation, worktree add, merge, and the
	// forge CLIs' create, which pushes. A hook that runs a project's checks,
	// a signing prompt, an LFS download in post-checkout, or the transfer a
	// push or pull carries routinely outlasts defaultTimeout; the bound is
	// there to end a hook that hangs, not to rush one that works.
	HookTimeout = 10 * time.Minute
	// HookStopGrace is how long a stopped command's process group, the
	// command and its hooks together, has to exit after SIGTERM before the
	// group is killed.
	HookStopGrace = 5 * time.Second
)

// localeCEnv pins a child git's message catalogue to the C locale. See
// Core.runLocaleC for which invocations need it and why it is not applied
// to every subprocess.
var localeCEnv = []string{"LC_ALL=C", "LANG=C"}

type commandResult struct {
	stdout   string
	stderr   string
	exitCode int
}

// Worktree describes a git worktree attached to a repository.
type Worktree struct {
	Path   string `json:"path"`
	Branch string `json:"branch,omitempty"`
	HEAD   string `json:"head"`
}

// Core wraps git command execution with timeouts and bounded output capture.
type Core struct {
	repositoryLookups     repositoryLookups
	repositoryLookupSlots chan struct{}
	timeout               time.Duration
	// hookTimeout and hookStopGrace replace HookTimeout and HookStopGrace
	// for a test; zero keeps them.
	hookTimeout    time.Duration
	hookStopGrace  time.Duration
	maxOutputBytes int64

	// prCache memoizes lookupOpenPR results so a refresh storm (gitwatch
	// firing every fs-event-debounce) doesn't translate into a `gh pr
	// list` storm. Keyed on (cwd, branch); made stale per-cwd after PR/MR
	// creation and explicit refresh paths, and dropped per-cwd when the
	// worktree is removed. A process-global TTL'd cache is the documented
	// carve-out in internal/CLAUDE.md anti-patterns.
	//
	// RWMutex: the hot path (gitwatch refresh → lookupOpenPR) hits the
	// cache as a read most of the time; only cache misses + explicit
	// invalidation take the writer lock.
	prCacheMu sync.RWMutex
	prCache   map[string]prCacheEntry
	// prEpochs tracks invalidation epochs strictly for cwds with an active
	// open-PR lookup in flight (empty at rest, isolated per cwd).
	prEpochs keyEpochs
	// prObserveQueue holds accepted open-PR observations queued under prCacheMu
	// and drained in FIFO commit order under prObserveMu.
	prObserveMu    sync.Mutex
	prObserveQueue []OpenPRObservation
	// prLookupErrorBase replaces the constant of that name as the time a
	// first failed open-PR lookup is cached (prLookupErrorDelay); zero
	// keeps the constant. Set only by WithPRLookupErrorBase.
	prLookupErrorBase time.Duration
	// openPRObserver receives every fresh open-PR answer (pr_state.go).
	openPRObserver atomic.Pointer[func(OpenPRObservation)]

	// forgeCache memoizes origin-URL classification per cwd. TTL'd via
	// forgeDetectionTTL (5 min); written by Core.Status each refresh
	// and Core.DetectForge on cache miss so both paths share warmup.
	// RWMutex for the same hot-read reason as prCacheMu.
	forgeCacheMu sync.RWMutex
	forgeCache   map[string]forgeCacheEntry
	forgeEpochs  keyEpochs

	// forges is the registered set of forge implementations indexed by
	// id ("github", "gitlab"). Populated in NewCore; not mutated after
	// construction so reads are lock-free.
	forges map[string]Forge

	// forgeHosts classifies custom forge host authorities (from gh/glab CLI
	// configs in production, or explicit isolated hosts in tests/harness)
	// and gates authenticated forge client acquisition.
	forgeHosts *forgeHostCatalog

	// cloneOrigins serves an isolated Core's clones from the harness's
	// local origin repositories (clone.go).
	cloneOrigins isolatedCloneOrigins

	// untrackedLines memoizes per-file added-line counts for the
	// untracked-insertions badge: rel path → (stat, lines) per workspace,
	// written by every untrackedStats scan.
	untrackedLines workspaceMemo[map[string]untrackedLineEntry]

	// trackedChurnMemos memoizes the churn of changed tracked paths per
	// workspace, and what keys it, written by every trackedChurn scan.
	trackedChurnMemos workspaceMemo[trackedChurnMemo]
	// attributeFilesUnnamed is set once this git has shown it cannot name
	// its attribute files (gitVarPath).
	attributeFilesUnnamed atomic.Bool

	// gitDirCache memoizes successful resolveGitDir results per cwd. The
	// resolved git directory is immutable for a given cwd (a repo's .git
	// location never moves under it), and pendingOperation resolves it on
	// every gitwatch refresh edge — the memo drops one `git rev-parse
	// --git-dir` subprocess per refresh. Failures ("" — not a repo, or a
	// transient git error) are never cached so a later `git init` is seen.
	// Bounded by the number of distinct repo cwds touched in a session,
	// each entry two short path strings; RemoveWorktreeForce drops the
	// removed path's entry so a re-created worktree re-resolves.
	gitDirCacheMu sync.RWMutex
	gitDirCache   map[string]dirCacheEntry
	gitDirEpochs  keyEpochs

	// commonDirCache memoizes successful CommonDir results per cwd, for
	// the same reason (and with the same invalidation) as gitDirCache:
	// a repository's shared git directory never moves under a live path,
	// and the background-fetch cadence asks for it once per project per
	// tick. Failures are never cached.
	commonDirCacheMu sync.RWMutex
	commonDirCache   map[string]dirCacheEntry
	commonDirEpochs  keyEpochs

	// repoMetaMu guards the two repo-metadata probe caches below, both
	// keyed by canonical git common dir and TTL'd via repoMetaTTL (see
	// repo_meta_cache.go). They keep baseStatus's per-refresh
	// default-branch and origin-remote probes from spawning a subprocess
	// each on every gitwatch debounce edge.
	repoMetaMu         sync.RWMutex
	repoMetaEpochs     keyEpochs
	defaultBranchCache map[string]repoMetaEntry[string]
	originCache        map[string]repoMetaEntry[originIdentity]

	// fetchCache records the last time a `git fetch` succeeded against a
	// given repository, whoever ran it (MaybeFetchRemotes,
	// FetchRemotesBackground, PruneRemotes). Keyed by the CANONICAL GIT
	// COMMON DIR, not the repo root: every worktree of a repository
	// shares one common dir and one set of remote-tracking refs, so
	// keying on the root would let N worktrees of the same repo each
	// fetch it. RWMutex matches the other caches above.
	fetchCacheMu sync.RWMutex
	fetchEpochs  keyEpochs
	fetchCache   map[string]time.Time
	// fetchFailures holds the repositories whose unattended fetches are
	// failing (fetch_failure.go), keyed like fetchCache and guarded by
	// fetchCacheMu. A successful fetch drops the repository's record.
	fetchFailures map[string]fetchFailure
	// remoteSignInObserver is told when a repository's RemoteSignInError
	// changes (SetRemoteSignInObserver).
	remoteSignInObserver atomic.Pointer[func(commonDir string)]

	// fetchFlight collapses concurrent fetches of the same repository into
	// one subprocess. Keyed like fetchCache.
	fetchFlight fetchFlights

	// nowFn returns the current time. Production uses time.Now; tests
	// override to drive TTL expiry deterministically.
	nowFn func() time.Time

	// forgeCLIs decides what executes for "gh" and "glab". Set once by
	// NewCore's options; see WithIsolatedForgeCLIs.
	forgeCLIs forgeCLIPolicy

	// forgeAPI is the forge HTTP transport the Core's owner built, nil
	// when it installed none. Set once by NewCore's options; see
	// WithForgeAPI.
	forgeAPI *forgeapi.Service

	// fetchFn runs the actual background `git fetch` for a repository.
	// Production wires fetchOriginQuiet; tests substitute it to count
	// and sequence invocations (single-flight has no observable effect
	// otherwise) without touching a network. Never reassigned in
	// production code.
	fetchFn func(ctx context.Context, cwd string) error

	// beforeWorktreeAdd runs just before checkoutWorktree's
	// `git worktree add`. Nil in production; tests set it to hold one
	// checkout there while another runs.
	beforeWorktreeAdd func(path string)

	// localFacts holds the commit:, image: and lines: facts by workspace
	// and resolved key, and blobImages each image blob's classification
	// or parsed LFS pointer by blob id, each local LFS object's
	// classification by its sha256, size and file time, and each workspace's LFS
	// store directory (local_facts.go, local_lfs.go). Each is bounded and
	// evicts the least recently used.
	localFacts *factCache[ForgeFact]
	blobImages *factCache[BlobImage]
	// beforeFactGit runs before each git command of the facts reads with
	// its arguments, and beforeLFSObjectRead before a lookup opens a local
	// LFS object to read its header, with its path. lfsObjectClosed
	// answers the outcome of closing an LFS object a read opened, given
	// the close's. Nil in production; tests count the first two and fail
	// closes with the third.
	beforeFactGit       func(args []string)
	beforeLFSObjectRead func(path string)
	lfsObjectClosed     func(err error) error
}

// dirCacheEntry memoizes a resolved git-dir or common-dir alongside its
// pre-resolved canonical cwd and common-dir so ForgetWorktree / ForgetProject
// match aliases purely in memory without filesystem I/O under cache locks.
type dirCacheEntry struct {
	dir       string
	commonDir string
	canonical string
}

type prCacheEntry struct {
	canonicalCwd string
	url          string
	number       int
	lookupError  string
	// expiresAt ends the entry's use as a current answer; zero once
	// InvalidatePRCache made it stale.
	expiresAt time.Time
	// storedAt is when the entry was written, for the eviction order of
	// prCacheMaxEntries.
	storedAt time.Time
	// failures counts the consecutive failed lookups this entry's
	// expiresAt backs off over (prLookupErrorDelay); zero after a success.
	failures int
	// origin is the origin-remote identity observed when url/number were
	// last read from the forge. A failed lookup carries the previous PR
	// forward only while this still matches (see lookupOpenPR), so a
	// workspace re-pointed at a different remote cannot keep showing a PR
	// that belongs to the old one. Unknown means "not observed" — never
	// "no remote" — and so never invalidates on its own.
	origin originIdentity
	// forge is the forge id ("github" | "gitlab") under which this entry was
	// recorded. If a custom host is later switched between gh and glab, the
	// mismatched entry is discarded rather than served or carried forward.
	forge string
}

func prCacheKey(cwd, branch string) string {
	return cwd + "\x00" + branch
}

// WithForgeAPI hands the Core the process's forge API transport. The
// owner that built svc closes it; the Core never does. A transport the
// owner cannot build fails the owner, not the Core.
func WithForgeAPI(svc *forgeapi.Service) CoreOption {
	return func(c *Core) { c.forgeAPI = svc }
}

// WithPRLookupErrorBase replaces prLookupErrorBase, the time a first
// failed open-PR lookup is cached before the forge is asked again. For a
// harness boot, whose tests do not wait out the product backoff; a
// non-positive base keeps the product value.
func WithPRLookupErrorBase(base time.Duration) CoreOption {
	return func(c *Core) {
		if base > 0 {
			c.prLookupErrorBase = base
		}
	}
}

// ForgeAPI returns the transport WithForgeAPI installed, nil when the
// owner installed none.
func (c *Core) ForgeAPI() *forgeapi.Service { return c.forgeAPI }

// ErrNoForgeAPI is a forge request through a Core whose owner installed
// no forge API transport (WithForgeAPI).
var ErrNoForgeAPI = errors.New("forge API transport is not available")

// githubAPI admits host for GitHub and returns its forge API client, spelled
// as PRReference.Host. Unadmitted hosts fail before touching credentials or HTTP.
func (c *Core) githubAPI(host string) (*forgeapi.Client, error) {
	if c.forgeAPI == nil {
		return nil, ErrNoForgeAPI
	}
	if err := c.admitForgeHost(forgeapi.ForgeGitHub, host); err != nil {
		return nil, err
	}
	return c.forgeAPI.GitHub(host), nil
}

// gitlabAPI admits host for GitLab and returns its forge API client, spelled
// as PRReference.Host. Unadmitted hosts fail before touching credentials or HTTP.
func (c *Core) gitlabAPI(host string) (*forgeapi.Client, error) {
	if c.forgeAPI == nil {
		return nil, ErrNoForgeAPI
	}
	if err := c.admitForgeHost(forgeapi.ForgeGitLab, host); err != nil {
		return nil, err
	}
	return c.forgeAPI.GitLab(host), nil
}

// NewCore returns a Core configured with the default timeout and output
// limit, then applies opts.
func NewCore(opts ...CoreOption) *Core {
	core := &Core{
		timeout:        defaultTimeout,
		maxOutputBytes: defaultMaxOutputBytes,
		prCache:        make(map[string]prCacheEntry),
		forgeCache:     make(map[string]forgeCacheEntry),
		gitDirCache:    make(map[string]dirCacheEntry),
		commonDirCache: make(map[string]dirCacheEntry),

		defaultBranchCache:    make(map[string]repoMetaEntry[string]),
		originCache:           make(map[string]repoMetaEntry[originIdentity]),
		repositoryLookupSlots: make(chan struct{}, 4),
		fetchCache:            make(map[string]time.Time),
		fetchFailures:         make(map[string]fetchFailure),
		nowFn:                 time.Now,
	}
	core.forgeHosts = newForgeHostCatalog(func() time.Time { return core.nowFn() })
	core.forgeHosts.onRevoked = func(forge, host string) {
		if core.forgeAPI != nil {
			core.forgeAPI.ZeroToken(forge, host)
		}
	}
	core.fetchFn = core.fetchOriginQuiet
	core.localFacts, core.blobImages = newLocalFactCaches()
	core.forges = map[string]Forge{
		"github": &githubForge{core: core, facts: newForgeFactCache()},
		"gitlab": &gitlabForge{core: core, facts: newForgeFactCache()},
	}
	for _, opt := range opts {
		opt(core)
	}
	return core
}

// ResetForgeCaches forgets everything the forge adapters remember of a
// host, project or repository: merge settings, viewers, schema answers,
// route memory, CI capabilities and the state events backoff. For a
// harness reset, whose next fixture can contradict any of it; its
// callers stop the reads that use them first.
func (c *Core) ResetForgeCaches() {
	for _, forge := range c.forges {
		if r, ok := forge.(interface{ resetCaches() }); ok {
			r.resetCaches()
		}
	}
}

// ReleaseIdleMemory drops what an idle process need not hold: each fact
// cache's expired entries, then its least recently used ones past its idle
// floor (localFactIdleBytes, blobImageIdleBytes, forgeFactIdleBytes), the
// status memos of workspaces no scan has touched for workspaceMemoTTL, and
// the forge transport's cold ETag bodies. The most recently used facts
// stay, so a view reopened after the idle period answers from them as
// before; a trimmed fact is read again when next asked for. The open-PR
// cache keeps its expired entries: each is its branch's last known PR.
func (c *Core) ReleaseIdleMemory() {
	now := c.nowFn()
	c.localFacts.releaseIdle(now, localFactIdleBytes)
	c.blobImages.releaseIdle(now, blobImageIdleBytes)
	for _, forge := range c.forges {
		if p, ok := forge.(interface{ releaseIdleFacts(time.Time) }); ok {
			p.releaseIdleFacts(now)
		}
	}
	c.untrackedLines.pruneExpired(now)
	c.trackedChurnMemos.pruneExpired(now)
	if c.forgeAPI != nil {
		c.forgeAPI.ReleaseIdleMemory()
	}
}

// forgeFor returns the Forge for cwd's detected origin remote. Returns
// nullForge when the origin is missing or the host is not a supported
// forge — every nullForge operation returns ErrUnsupportedForge so
// the caller can surface a single "not supported" message.
func (c *Core) forgeFor(cwd string) Forge {
	id := c.DetectForge(cwd)
	if id == "" {
		return nullForge{}
	}
	if f, ok := c.forges[id]; ok {
		return f
	}
	return nullForge{}
}

// ForgeByID returns the registered Forge with the given id, or
// nullForge if no such forge is registered. Used by callers that
// already know the forge id (e.g., a frontend-supplied "github" /
// "gitlab" string from a parsed PR/MR URL) so they can skip detection.
func (c *Core) ForgeByID(id string) Forge {
	if f, ok := c.forges[id]; ok {
		return f
	}
	return nullForge{}
}

// Execute runs git with the provided arguments. Non-zero exits are returned as errors.
func (c *Core) Execute(cwd string, args ...string) (stdout, stderr string, err error) {
	return c.executeSpec(commandSpec{binary: "git", cwd: cwd, args: args})
}

// executeLocaleC is Execute with git's messages pinned to the C locale.
// See runLocaleC for when that is required.
func (c *Core) executeLocaleC(cwd string, args ...string) (stdout, stderr string, err error) {
	return c.executeSpec(commandSpec{binary: "git", cwd: cwd, extraEnv: localeCEnv, args: args})
}

// executeInteractive is Execute for a network command the user just asked
// for and is waiting on, so a credential prompt is the right answer rather
// than a hard failure. See commandSpec.allowCredentialPrompt for the rule
// deciding which commands qualify.
func (c *Core) executeInteractive(cwd string, args ...string) (stdout, stderr string, err error) {
	return c.executeSpec(commandSpec{binary: "git", cwd: cwd, allowCredentialPrompt: true, args: args})
}

// executeNetwork is Execute for a network command whose caller decides
// whether a credential prompt may appear: Execute when it may not,
// executeInteractive when it may.
func (c *Core) executeNetwork(cwd string, allowCredentialPrompt bool, args ...string) (stdout, stderr string, err error) {
	return c.executeSpec(commandSpec{binary: "git", cwd: cwd, allowCredentialPrompt: allowCredentialPrompt, args: args})
}

// runBinaryInteractive runs a forge-CLI command under ctx, the forge
// operation's owner, for a command that shells out to `git push` on the
// user's behalf (`gh pr create`, `glab mr create`).
// The nested git inherits our environment, so the opt-out has to be made
// here rather than at a git call site we never see.
func (c *Core) runBinaryInteractive(ctx context.Context, binary, cwd string, args ...string) (commandResult, error) {
	return c.runSpec(commandSpec{ctx: ctx, binary: binary, cwd: cwd, allowCredentialPrompt: true, updatesRemoteRefs: true, runsHooks: true, args: args})
}

// executeWithHooks is Execute for a git command that runs the user's hooks
// (commandSpec.runsHooks).
func (c *Core) executeWithHooks(cwd string, args ...string) (stdout, stderr string, err error) {
	return c.executeSpec(commandSpec{binary: "git", cwd: cwd, runsHooks: true, args: args})
}

func (c *Core) executeSpec(spec commandSpec) (stdout, stderr string, err error) {
	result, err := c.runSpec(spec)
	if err != nil {
		return "", "", err
	}
	if result.exitCode != 0 {
		return result.stdout, result.stderr, exitError(spec, result)
	}
	return result.stdout, result.stderr, nil
}

// exitErrorStderrBytes bounds the stderr an exit error carries. git prints
// its diagnosis last, so the tail is the part kept.
const exitErrorStderrBytes = 4 << 10

// exitError describes a non-zero exit with the command's own diagnosis:
// the exit code alone cannot tell a network failure from a lock or a
// missing ref.
func exitError(spec commandSpec, result commandResult) error {
	command := formatCommand(spec.binary, spec.args...)
	stderr := strings.TrimSpace(result.stderr)
	if stderr == "" {
		return fmt.Errorf("%s exited with code %d", command, result.exitCode)
	}
	if len(stderr) > exitErrorStderrBytes {
		stderr = "…" + strings.ToValidUTF8(stderr[len(stderr)-exitErrorStderrBytes:], "")
	}
	return fmt.Errorf("%s exited with code %d: %s", command, result.exitCode, stderr)
}

// RemoveWorktree removes a worktree from a repository.
func (c *Core) RemoveWorktree(cwd, path string) error {
	return c.RemoveWorktreeForce(cwd, path, false)
}

// RemoveWorktreeForce removes a worktree from a repository, optionally using
// git's force flag for app-owned cleanup paths. It lifts any lock first: the
// removal is one a person, or the app on behalf of the worktree's owner,
// decided on.
func (c *Core) RemoveWorktreeForce(cwd, path string, force bool) error {
	return c.removeWorktree(cwd, path, force, func(string) bool { return true })
}

// RemoveWorktreeUnattended removes a worktree for a removal nobody asked for
// (the merged-PR cleanup), without git's force flag. It lifts only a lock
// with no reason (Claude Code's `EnterWorktree`) or one Agent Overflow wrote;
// a lock with any other reason is a person's, and the removal is refused
// with *WorktreeLockedError.
func (c *Core) RemoveWorktreeUnattended(cwd, path string) error {
	return c.removeWorktree(cwd, path, false, unattendedLift)
}

// unattendedLift accepts the locks a removal nobody asked for may lift: one
// with no reason, or one Agent Overflow wrote.
func unattendedLift(reason string) bool { return reason == "" || isAppLockReason(reason) }

// WorktreeLockedError is an unattended removal refused because a person
// locked the worktree: its lock carries a reason Agent Overflow did not
// write.
type WorktreeLockedError struct {
	Path   string
	Reason string
}

func (e *WorktreeLockedError) Error() string {
	return fmt.Sprintf("worktree %s is locked: %s", e.Path, e.Reason)
}

// ErrWorktreeHasSubmodules is git refusing to remove a worktree with
// initialized submodules without --force. Waiting does not change it.
var ErrWorktreeHasSubmodules = errors.New("the worktree has initialized submodules")

// isAppLockReason reports a lock reason Agent Overflow writes: a checkout's
// (checkoutLockReason) or a transfer preparation's (transferWorktreeReason).
func isAppLockReason(reason string) bool {
	return strings.HasPrefix(reason, checkoutLockReason) || strings.HasPrefix(reason, transferWorktreeReasonPrefix)
}

// removeWorktree removes the worktree at path, lifting its lock first when
// lift accepts the lock's reason (empty for a lock without one). Claude Code
// locks the worktrees it enters so `git worktree prune` leaves them alone,
// and git refuses to remove a locked worktree with one --force; lifting the
// lock rather than double-forcing keeps the dirty-tree guard the caller
// chose.
func (c *Core) removeWorktree(cwd, path string, force bool, lift func(reason string) bool) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("git worktree path is required")
	}
	entry, listed, err := c.worktreeEntry(cwd, path)
	if err != nil {
		return err
	}
	if listed && entry.locked {
		if !lift(entry.lockReason) {
			return &WorktreeLockedError{Path: path, Reason: entry.lockReason}
		}
		if _, stderr, err := c.Execute(cwd, "worktree", "unlock", "--", path); err != nil {
			return fmt.Errorf("git worktree unlock failed: %s", stringsx.FirstNonBlank(strings.TrimSpace(stderr), err.Error()))
		}
	}

	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	// "--" so a flag-shaped path can never parse as a git option — this is
	// the one worktree argv that can carry a wire-supplied path.
	args = append(args, "--", path)
	// C locale: the submodule refusal is recognized by its message.
	_, stderr, err := c.executeLocaleC(cwd, args...)
	if err != nil {
		message := strings.TrimSpace(stderr)
		if message == "" {
			message = err.Error()
		}
		if strings.Contains(message, "working trees containing submodules cannot be moved or removed") {
			return fmt.Errorf("git worktree remove failed: %s: %w", message, ErrWorktreeHasSubmodules)
		}
		return fmt.Errorf("git worktree remove failed: %s", message)
	}
	// A worktree re-created at this path may get a different admin dir
	// under .git/worktrees/ — or belong to a different repository
	// entirely — so no per-worktree cached metadata may outlive it.
	absPath := path
	if cwd != "" && path != "" && !filepath.IsAbs(path) {
		absPath = filepath.Join(cwd, path)
	}
	c.ForgetWorktree(path, absPath)
	return nil
}

// ForgetWorktree drops all per-worktree cached metadata (git-dir, common-dir,
// forge detection, open-PR cache, tracked-churn and untracked-line memos) for
// paths and their cached aliases, bumping active per-key epochs so in-flight
// reads for the evicted worktree cannot repopulate the cache.
func (c *Core) ForgetWorktree(paths ...string) {
	seen := make(map[string]struct{}, len(paths)*3)
	add := func(p string) {
		if p == "" {
			return
		}
		seen[p] = struct{}{}
		if cleaned := filepath.Clean(p); cleaned != "." {
			seen[cleaned] = struct{}{}
		}
	}
	for _, p := range paths {
		if p == "" {
			continue
		}
		add(p)
		add(CanonicalPath(p))
	}
	if len(seen) == 0 {
		return
	}

	// Phase 1: discover any alternate spellings (e.g. symlink vs canonical)
	// already stored in memory so every cache evicts them consistently.
	c.gitDirCacheMu.RLock()
	for k, entry := range c.gitDirCache {
		if matchesPathSet(seen, k, entry.canonical) {
			add(k)
			add(entry.canonical)
		}
	}
	c.gitDirEpochs.discoverMatching(seen, add)
	c.gitDirCacheMu.RUnlock()

	c.commonDirCacheMu.RLock()
	for k, entry := range c.commonDirCache {
		if matchesPathSet(seen, k, entry.canonical) {
			add(k)
			add(entry.canonical)
		}
	}
	c.commonDirEpochs.discoverMatching(seen, add)
	c.commonDirCacheMu.RUnlock()

	c.forgeCacheMu.RLock()
	for k, entry := range c.forgeCache {
		if matchesPathSet(seen, k, entry.canonical) {
			add(k)
			add(entry.canonical)
		}
	}
	c.forgeEpochs.discoverMatching(seen, add)
	c.forgeCacheMu.RUnlock()

	c.discoverPRCacheMatching(seen, add)
	c.trackedChurnMemos.discoverMatching(seen, add)
	c.untrackedLines.discoverMatching(seen, add)

	// Phase 2: evict matching entries and bump active epochs.
	c.gitDirCacheMu.Lock()
	for k, entry := range c.gitDirCache {
		if matchesPathSet(seen, k, entry.canonical) {
			delete(c.gitDirCache, k)
		}
	}
	c.gitDirEpochs.bumpMatching(seen)
	c.gitDirCacheMu.Unlock()

	c.commonDirCacheMu.Lock()
	for k, entry := range c.commonDirCache {
		if matchesPathSet(seen, k, entry.canonical) {
			delete(c.commonDirCache, k)
		}
	}
	c.commonDirEpochs.bumpMatching(seen)
	c.commonDirCacheMu.Unlock()

	c.forgeCacheMu.Lock()
	for k, entry := range c.forgeCache {
		if matchesPathSet(seen, k, entry.canonical) {
			delete(c.forgeCache, k)
		}
	}
	c.forgeEpochs.bumpMatching(seen)
	c.forgeCacheMu.Unlock()

	c.forgetPRCacheMatching(seen)
	c.trackedChurnMemos.deleteMatching(seen)
	c.untrackedLines.deleteMatching(seen)
}

// ForgetProject drops per-worktree and repository-scoped caches (default
// branch, origin remote, fetch freshness, fetch failures and active fetch
// flights) for root and its associated worktrees.
func (c *Core) ForgetProject(root string, extraWorktrees ...string) {
	if root == "" && len(extraWorktrees) == 0 {
		return
	}

	rootSeen := make(map[string]struct{}, 3)
	if root != "" {
		rootSeen[root] = struct{}{}
		if cleaned := filepath.Clean(root); cleaned != "." {
			rootSeen[cleaned] = struct{}{}
		}
		if canon := CanonicalPath(root); canon != "" {
			rootSeen[canon] = struct{}{}
		}
	}

	commonDirs := make(map[string]struct{}, 1)
	if root != "" {
		if cd, ok := c.lookupOwnedCommonDirNoPopulate(root); ok && cd != "" {
			commonDirs[cd] = struct{}{}
		}
		c.commonDirCacheMu.RLock()
		for k, entry := range c.commonDirCache {
			if matchesPathSet(rootSeen, k, entry.canonical) && entry.dir != "" {
				commonDirs[entry.dir] = struct{}{}
			}
		}
		c.commonDirCacheMu.RUnlock()
		c.gitDirCacheMu.RLock()
		for k, entry := range c.gitDirCache {
			if matchesPathSet(rootSeen, k, entry.canonical) && entry.commonDir != "" {
				commonDirs[entry.commonDir] = struct{}{}
			}
		}
		c.gitDirCacheMu.RUnlock()
	}

	worktreePaths := make([]string, 0, 1+len(extraWorktrees))
	if root != "" {
		worktreePaths = append(worktreePaths, root)
	}
	rootHasCommonDir := len(commonDirs) > 0
	for _, wt := range extraWorktrees {
		if wt == "" {
			continue
		}
		if rootHasCommonDir {
			// Guard against callers passing a path that now holds an unrelated
			// repository: skip it if its live/cached commonDir differs from root's.
			if wtCommon, ok := c.lookupCommonDirNoPopulate(wt); ok && wtCommon != "" {
				if _, same := commonDirs[wtCommon]; !same {
					continue
				}
			}
		} else if wtCommon, ok := c.lookupCommonDirNoPopulate(wt); ok && wtCommon != "" {
			commonDirs[wtCommon] = struct{}{}
		}
		worktreePaths = append(worktreePaths, wt)
	}

	// Also forget any other cached linked worktrees that share the deleted
	// project's common dir (including worktrees stored outside root).
	if len(commonDirs) > 0 {
		c.commonDirCacheMu.RLock()
		for k, entry := range c.commonDirCache {
			if _, ok := commonDirs[entry.dir]; ok {
				worktreePaths = append(worktreePaths, k)
			}
		}
		c.commonDirCacheMu.RUnlock()

		c.gitDirCacheMu.RLock()
		for k, entry := range c.gitDirCache {
			if _, ok := commonDirs[entry.commonDir]; ok {
				worktreePaths = append(worktreePaths, k)
			}
		}
		c.gitDirCacheMu.RUnlock()
	}

	c.ForgetWorktree(worktreePaths...)

	for commonDir := range commonDirs {
		c.repoMetaMu.Lock()
		c.repoMetaEpochs.bump(commonDir)
		delete(c.defaultBranchCache, commonDir)
		delete(c.originCache, commonDir)
		c.repoMetaMu.Unlock()

		var signInCleared bool
		c.fetchFlight.detachWith(commonDir, func() {
			c.fetchCacheMu.Lock()
			c.fetchEpochs.bump(commonDir)
			delete(c.fetchCache, commonDir)
			signInCleared = c.forgetFetchFailureLocked(commonDir)
			c.fetchCacheMu.Unlock()
		})
		if signInCleared {
			c.notifyRemoteSignIn(commonDir)
		}
	}
}

// gitDirToCommonDirClean derives the common dir from an already-canonicalized
// git-dir purely in memory: for a linked worktree (`<commonDir>/worktrees/<name>`)
// it returns `<commonDir>`; otherwise it returns the git-dir itself.
func gitDirToCommonDirClean(canonicalGitDir string) string {
	if canonicalGitDir == "" {
		return ""
	}
	parent := filepath.Dir(canonicalGitDir)
	if filepath.Base(parent) == "worktrees" {
		return filepath.Dir(parent)
	}
	return canonicalGitDir
}

// ListWorktrees returns all worktrees attached to the repository.
func (c *Core) ListWorktrees(cwd string) ([]Worktree, error) {
	return c.ListWorktreesContext(context.Background(), cwd)
}

// ListWorktreesContext allows discovery callers to bound the complete scan.
func (c *Core) ListWorktreesContext(ctx context.Context, cwd string) ([]Worktree, error) {
	entries, err := c.listWorktreeEntriesContext(ctx, cwd)
	if err != nil {
		return nil, err
	}
	return selectableWorktrees(entries), nil
}

func (c *Core) run(cwd string, args ...string) (commandResult, error) {
	return c.runSpec(commandSpec{binary: "git", cwd: cwd, args: args})
}

// revParsePath resolves a directory-valued `git rev-parse` flag
// (--absolute-git-dir, --git-common-dir, …) to a cleaned absolute path.
// The bool is false — with a nil error — when cwd is not inside a
// repository, so callers can distinguish "no repo here" from "git
// failed". Relative output is resolved against cwd, which is what git
// itself means by it.
//
// Shared by watch-root discovery and CommonDir; keep it neutral about
// which one is calling.
func (c *Core) revParsePath(cwd string, arg string) (string, bool, error) {
	return c.revParsePathContext(context.Background(), cwd, arg)
}

// revParsePathContext is revParsePath bounded by ctx.
func (c *Core) revParsePathContext(ctx context.Context, cwd string, arg string) (string, bool, error) {
	paths, found, err := c.revParsePaths(ctx, cwd, 1, arg)
	if !found || err != nil {
		return "", found, err
	}
	return paths[0], true, nil
}

// revParsePaths is revParsePath for args that ask one `git rev-parse` for
// count paths, which git prints one per line in the order asked. A single
// path keeps any newline it holds. Several paths are an error when any
// holds a newline, since the lines no longer say where each one ends. The
// bool is false when cwd is not inside a repository or git printed an
// empty path.
func (c *Core) revParsePaths(ctx context.Context, cwd string, count int, args ...string) ([]string, bool, error) {
	// C locale: the non-repo branch below matches git's English message.
	result, err := c.runSpec(commandSpec{ctx: ctx, binary: "git", cwd: cwd, extraEnv: localeCEnv, args: append([]string{"rev-parse"}, args...)})
	command := strings.Join(args, " ")
	if err != nil {
		return nil, false, fmt.Errorf("git rev-parse %s: %w", command, err)
	}
	if result.exitCode != 0 {
		stderr := strings.TrimSpace(result.stderr)
		if strings.Contains(strings.ToLower(stderr), "not a git repository") {
			return nil, false, nil
		}
		if stderr == "" {
			stderr = strings.TrimSpace(result.stdout)
		}
		return nil, false, fmt.Errorf("git rev-parse %s failed: %s", command, stderr)
	}

	lines := strings.SplitN(strings.TrimSuffix(result.stdout, "\n"), "\n", count)
	if len(lines) < count {
		return nil, false, fmt.Errorf("git rev-parse %s printed %d lines, want %d", command, len(lines), count)
	}
	if count > 1 && strings.Contains(lines[count-1], "\n") {
		return nil, false, fmt.Errorf("git rev-parse %s printed more than %d lines: a path holds a newline", command, count)
	}
	paths := make([]string, len(lines))
	for i, line := range lines {
		path := strings.TrimSpace(line)
		if path == "" {
			return nil, false, nil
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		paths[i] = filepath.Clean(path)
	}
	return paths, true, nil
}

// runLocaleC runs git with its own messages pinned to the C locale. Use it
// for — and only for — invocations whose stdout/stderr this package
// pattern-matches in English: a git built with NLS translates "fatal: not a
// git repository", "No local changes to save", "CONFLICT (content):" and
// friends, so a non-English user would otherwise fall through the match
// into the wrong branch (a hard error instead of "not a repo", a phantom
// stash instead of "nothing to stash").
//
// Deliberately per-command rather than a blanket setting on the shared
// runner: LC_ALL also pins date, number, and collation formatting that
// other commands' output may legitimately want in the user's locale.
// LANG is set alongside it for belt and braces; LANGUAGE needs no handling
// because GNU gettext ignores it once the locale is C/POSIX.
func (c *Core) runLocaleC(cwd string, args ...string) (commandResult, error) {
	return c.runSpec(commandSpec{binary: "git", cwd: cwd, extraEnv: localeCEnv, args: args})
}

// commandSpec fully describes one subprocess run. Every runner in this
// package funnels into runSpec with one of these, so a new dimension
// (extra env, stdin, a raised output cap) is expressed as a named field
// rather than as another positional overload of the low-level runner.
type commandSpec struct {
	// binary names the program: "git", "gh", or "glab". The Core's
	// forgeCLIs policy decides what executes for it (forge_cli.go).
	binary string
	// cwd is the child's working directory; empty inherits ours.
	cwd string
	// ctx, when non-nil, is the parent of the command's timeout context:
	// cancelling it kills the child. Set by callers whose work outlives
	// no one — the background fetch cadence hands in a context tied to
	// the app's lifetime so shutdown doesn't have to wait out a `git
	// fetch` hanging on a dead network. nil means "no owner", i.e. the
	// command is bounded only by the timeout.
	ctx context.Context
	// stdin is written to the child when non-empty.
	stdin string
	// input/output stream large object packs without retaining them as strings.
	// input and stdin are mutually exclusive; output requires a positive cap.
	input       io.Reader
	output      io.Writer
	outputLimit int64
	// timeout overrides the interactive default for app-lifetime transfer jobs.
	timeout time.Duration
	// runsHooks marks a command that runs the user's hooks (HookTimeout):
	// it is bounded by HookTimeout, unless timeout says otherwise, runs in
	// its own process group, and is stopped, at its bound or its context's
	// end, with SIGTERM to the group (then SIGKILL to the group after
	// HookStopGrace), so the hooks it started stop with it. The run returns
	// once the group is gone.
	runsHooks bool
	// maxBytes caps stdout and stderr independently; <= 0 falls back to
	// the Core's configured cap, then the package default.
	maxBytes int64
	// allowCredentialPrompt lets THIS command ask the user for credentials
	// (see gitenv.NonInteractive, applied to every other command).
	//
	// The default is the safe one on purpose: a new background caller that
	// forgets to think about prompting gets a fast, descriptive failure,
	// while a new user-initiated network command that forgets this flag
	// fails loudly at the moment the user pressed the button. The inverse
	// default would make the dangerous case — a silent GUI dialog behind
	// the app window during the gitwatch cadence — the one you get by
	// omission.
	//
	// Set it ONLY for commands a human just asked for and is waiting on:
	// push, pull, explicit fetch/prune, the commits an open review pane's
	// PR read lacks (EnsurePRObjects), the base tip an opened conflict view
	// reads (RemoteBranchTip), and the forge CLIs' create paths (which
	// shell out to `git push` themselves). Never for anything on a timer, a
	// watcher edge, a forge poll's reconcile, or a picker's opportunistic
	// warm-up (the Unattended variants).
	allowCredentialPrompt bool
	// updatesRemoteRefs takes the repository's remote-refs lock for a
	// command lockRemoteRefs cannot recognize from its argv: a forge CLI
	// that runs `git push` itself.
	updatesRemoteRefs bool
	// extraEnv is appended after the shared environment. os/exec keeps the
	// last occurrence of a duplicated key, so entries here override both
	// the inherited environment and the shared defaults below.
	extraEnv []string
	args     []string
}

// pipeWaitDelay is how long runSpec waits on an empty output pipe that a
// process the command started still holds after the command exits.
var pipeWaitDelay = time.Second

// runSpec is the shared runner behind every git / gh / glab subprocess.
func (c *Core) runSpec(spec commandSpec) (commandResult, error) {
	if (spec.input != nil && spec.stdin != "") || (spec.output != nil && spec.outputLimit <= 0) {
		return commandResult{}, errors.New("git: invalid streaming command configuration")
	}
	timeout := c.timeout
	if spec.runsHooks {
		timeout = c.hookTimeout
		if timeout <= 0 {
			timeout = HookTimeout
		}
	}
	if spec.timeout > 0 {
		timeout = spec.timeout
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	maxBytes := spec.maxBytes
	if maxBytes <= 0 {
		maxBytes = c.maxOutputBytes
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxOutputBytes
	}

	// A spec built by an entry point that takes no caller context has no
	// owner to cancel it; the timeout alone bounds it. This is the one place
	// such a spec gets its context, so everything below sees a non-nil one.
	if spec.ctx == nil {
		spec.ctx = context.Background()
	}

	// Taken before the timeout starts, so waiting for another worktree
	// or remote-refs command does not spend this one's budget.
	unlockWorktreeAdmin, err := c.lockWorktreeAdmin(spec)
	if err != nil {
		return commandResult{}, err
	}
	defer unlockWorktreeAdmin()
	remoteRefsRepo, unlockRemoteRefs, err := c.lockRemoteRefs(spec)
	if err != nil {
		return commandResult{}, err
	}
	defer unlockRemoteRefs()

	ctx, cancel := context.WithTimeout(spec.ctx, timeout)
	defer cancel()

	target, err := c.forgeCLIs.resolve(spec.binary)
	if err != nil {
		return commandResult{}, err
	}
	cmd := exec.CommandContext(ctx, target.path, spec.args...)
	cmd.Args[0] = target.argv0
	// stopErr is what left the group running after a stop. exec calls
	// Cancel before its Wait returns and RunDrained calls it from this
	// goroutine, so it is read below without a lock.
	var stopErr error
	if spec.runsHooks {
		grace := c.hookStopGrace
		if grace <= 0 {
			grace = HookStopGrace
		}
		procutil.ConfigureGroup(cmd)
		cmd.Cancel = func() error {
			err := procutil.StopConfiguredGroup(cmd, grace)
			if err != nil && !errors.Is(err, os.ErrProcessDone) {
				stopErr = errors.Join(stopErr, err)
			}
			return err
		}
	}
	// Background-cadence git (`status` every debounce edge) must not
	// opportunistically rewrite .git/index: the write is a pure cache
	// optimization for git, but it fires an fs event under the watched
	// git dir — feeding the very refresh loop that ran the status, and
	// tripping the watcher's index-write rebuild trigger. Mandatory
	// locks (add, commit) are unaffected. Harmless for gh/glab.
	//
	// The base is scrubbed of AppImage launch artifacts like every other
	// child environment: git itself resolves hooks, credential helpers,
	// and gh/glab resolve editors via PATH, none of which should point
	// into the squashfs mount.
	env := append(appimage.Scrub(os.Environ()), "GIT_OPTIONAL_LOCKS=0")
	if !spec.allowCredentialPrompt {
		env = gitenv.NonInteractive(env)
	}
	cmd.Env = append(append(env, spec.extraEnv...), target.env...)
	if spec.cwd != "" {
		cmd.Dir = spec.cwd
	}
	if spec.stdin != "" {
		cmd.Stdin = strings.NewReader(spec.stdin)
	} else if spec.input != nil {
		cmd.Stdin = spec.input
	}

	stdoutBuf := newLimitedBuffer(maxBytes)
	stderrBuf := newLimitedBuffer(maxBytes)
	var stdout io.Writer = stdoutBuf
	var streamed *commandStreamWriter
	if spec.output != nil {
		streamed = &commandStreamWriter{writer: spec.output, remaining: spec.outputLimit, cancel: cancel}
		stdout = streamed
	}

	// A child the CLI leaves behind (a hook, a helper) can hold stdout or
	// stderr open after the CLI exits or is killed; RunDrained stops waiting
	// for it once the CLI's own output is drained.
	err = procutil.RunDrained(ctx, cmd, stdout, stderrBuf, pipeWaitDelay)
	result := commandResult{
		stdout: stdoutBuf.String(),
		stderr: stderrBuf.String(),
	}
	if stopErr != nil {
		stopErr = fmt.Errorf("stop %s: %w", formatCommand(spec.binary, spec.args...), stopErr)
	}
	if streamed != nil && streamed.err != nil {
		return result, errors.Join(fmt.Errorf("%s output stream failed: %w", formatCommand(spec.binary, spec.args...), streamed.err), stopErr)
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return result, errors.Join(&commandStoppedError{fmt.Sprintf("%s timed out after %s", formatCommand(spec.binary, spec.args...), timeout)}, stopErr)
	}
	// Cancelled by the caller's context rather than by our own timeout —
	// app shutdown killing a background command mid-flight. Distinct
	// message so it never reads as a repository or network problem.
	if errors.Is(ctx.Err(), context.Canceled) {
		return result, errors.Join(&commandStoppedError{fmt.Sprintf("%s cancelled", formatCommand(spec.binary, spec.args...))}, stopErr)
	}
	if stdoutBuf.Truncated() || stderrBuf.Truncated() {
		return result, &outputLimitError{command: formatCommand(spec.binary, spec.args...), limit: maxBytes}
	}
	if err == nil {
		if remoteRefsRepo != "" {
			c.retryFetchNow(remoteRefsRepo)
		}
		return result, nil
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		result.exitCode = exitErr.ExitCode()
		return result, nil
	}

	return result, fmt.Errorf("%s failed: %w", formatCommand(spec.binary, spec.args...), err)
}

// commandStoppedError is a command ended by its bound or its owner's
// context rather than by its own exit: what it did before it stopped is
// unknown, so no caller reads its effects as the command's answer.
type commandStoppedError struct{ message string }

func (e *commandStoppedError) Error() string { return e.message }

func formatCommand(binary string, args ...string) string {
	var b strings.Builder
	b.WriteString(binary)
	for _, arg := range args {
		b.WriteByte(' ')
		if strings.ContainsAny(arg, " \t\"'\\") {
			b.WriteString(strconv.Quote(arg))
		} else {
			b.WriteString(arg)
		}
	}
	return b.String()
}

func trimBranchRef(ref string) string {
	return strings.TrimPrefix(ref, "refs/heads/")
}

type limitedBuffer struct {
	buf       bytes.Buffer
	maxBytes  int64
	truncated bool
}

// outputLimitError is a command whose stdout or stderr passed its byte
// cap, so its answer was not read whole.
type outputLimitError struct {
	command string
	limit   int64
}

func (e *outputLimitError) Error() string {
	return fmt.Sprintf("%s output exceeded %d bytes", e.command, e.limit)
}

func newLimitedBuffer(maxBytes int64) *limitedBuffer {
	return &limitedBuffer{maxBytes: maxBytes}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.maxBytes <= 0 {
		return len(p), nil
	}

	remaining := b.maxBytes - int64(b.buf.Len())
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}

	if int64(len(p)) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}

	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

func (b *limitedBuffer) Truncated() bool {
	return b.truncated
}

// worktreeEntry is one `git worktree list --porcelain -z` record before the
// selectable-workspace filter: a transfer reservation is not a workspace the
// user can pick, but it is a checkout removal must be able to unlock.
type worktreeEntry struct {
	Worktree
	locked     bool
	lockReason string
}

// worktreeEntry returns path's record among the repository's worktrees at
// cwd, and whether git lists it. A path git does not list is not locked; the
// caller's own git command reports it as unknown.
func (c *Core) worktreeEntry(cwd, path string) (worktreeEntry, bool, error) {
	entries, err := c.listWorktreeEntries(cwd)
	if err != nil {
		return worktreeEntry{}, false, err
	}
	for _, entry := range entries {
		if SameFilesystemPath(entry.Path, path) {
			return entry, true, nil
		}
	}
	return worktreeEntry{}, false, nil
}

// listWorktreeEntries is every worktree record of the repository at cwd,
// with its lock.
func (c *Core) listWorktreeEntries(cwd string) ([]worktreeEntry, error) {
	return c.listWorktreeEntriesContext(context.Background(), cwd)
}

func (c *Core) listWorktreeEntriesContext(ctx context.Context, cwd string) ([]worktreeEntry, error) {
	result, err := c.runSpec(commandSpec{ctx: ctx, binary: "git", cwd: cwd, args: []string{"worktree", "list", "--porcelain", "-z"}})
	if err != nil {
		return nil, err
	}
	if result.exitCode != 0 {
		return nil, fmt.Errorf("git worktree list failed: %s", strings.TrimSpace(result.stderr))
	}
	return parseWorktreeEntries(result.stdout), nil
}

// selectableWorktrees drops the records that are not workspaces.
func selectableWorktrees(entries []worktreeEntry) []Worktree {
	var worktrees []Worktree
	for _, entry := range entries {
		// A transfer's registered staging index retains its objects through
		// GC, but is not a workspace the user can select before activation.
		if !isTransferPreparationWorktree(entry.Path, entry.lockReason) {
			worktrees = append(worktrees, entry.Worktree)
		}
	}
	return worktrees
}

// parseWorktreeEntries reads every record of
// `git worktree list --porcelain -z`: each attribute ends in NUL and an
// empty one ends the record. Paths and lock reasons are verbatim there, so
// nothing is trimmed: a path that differs from another by a trailing space
// or holds a newline is its own. The `locked` attribute is bare when the
// lock carries no reason (Claude Code's EnterWorktree) and
// `locked <reason>` otherwise.
func parseWorktreeEntries(stdout string) []worktreeEntry {
	var entries []worktreeEntry
	current := worktreeEntry{}

	flush := func() {
		if current.Path != "" {
			entries = append(entries, current)
		}
		current = worktreeEntry{}
	}

	for _, field := range strings.Split(stdout, "\x00") {
		switch {
		case field == "":
			flush()
		case strings.HasPrefix(field, "worktree "):
			flush()
			current.Path = strings.TrimPrefix(field, "worktree ")
		case strings.HasPrefix(field, "HEAD "):
			current.HEAD = strings.TrimPrefix(field, "HEAD ")
		case strings.HasPrefix(field, "branch "):
			current.Branch = trimBranchRef(strings.TrimPrefix(field, "branch "))
		case field == "locked":
			current.locked = true
		case strings.HasPrefix(field, "locked "):
			current.locked = true
			current.lockReason = strings.TrimPrefix(field, "locked ")
		}
	}

	flush()
	return entries
}
