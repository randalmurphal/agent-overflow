package git

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"agent-overflow/internal/repoidentity"
)

// forgeDetectionTTL bounds how long an origin-URL read stays cached in
// forgeCache. Origin URLs change rarely (the user reconfigures the remote
// or migrates a repo), and the cache prevents `git remote get-url`
// shell-outs in the lookupOpenPR / forgeFor hot path. Classification itself
// runs against the current forgeHostCatalog snapshot on read, so newly
// authenticated CLI hosts take effect without waiting for forgeDetectionTTL.
const forgeDetectionTTL = 5 * time.Minute

type forgeCacheEntry struct {
	canonical string
	origin    originIdentity
	expiresAt time.Time
}

// originIdentity is what a workspace's `origin` remote was observed to be.
// `known` distinguishes "we read the remote config" from "we could not"
// — a failed read is an absence of information, never evidence that the
// remote is gone, and callers that act on a change of identity must treat
// the two differently.
type originIdentity struct {
	url   string
	known bool
	// notRepo marks a directory git confirmed is not inside a git repository
	// (distinct from a repository with no origin remote, or a read failure).
	notRepo bool
	// readErr is why an unknown identity could not be read: git failed to run,
	// cwd does not exist, or the repository configuration is unreadable. Nil
	// for a known identity, a repository with no origin remote, and a
	// directory that is not a git repository.
	readErr error
}

// isNotGitRepositoryStderr reports whether git's C-locale stderr says the
// target directory is not inside a git repository.
func isNotGitRepositoryStderr(stderr string) bool {
	return strings.Contains(strings.ToLower(stderr), "not a git repository")
}

// retargets reports whether o is a successfully-read identity that differs
// from other, i.e. the remote demonstrably moved. Unknown on either side
// yields false: nothing is known to have changed.
func (o originIdentity) retargets(other originIdentity) bool {
	return o.known && other.known && o.url != other.url
}

// gitNoSuchRemoteExit is `git remote get-url`'s exit code for a remote the
// repository does not have ("No such remote"); git's own failures exit 128.
const gitNoSuchRemoteExit = 2

// readOriginRemote runs `git remote get-url origin` and reports the URL.
// The returned identity is unknown when the cwd has no "origin" remote, is
// not a repository (notRepo), or git failed for any other reason (readErr).
// Callers go through originRemote (repo_meta_cache.go), which fronts this
// read with the per-repository TTL cache.
func (c *Core) readOriginRemote(cwd string) originIdentity {
	return c.readOriginRemoteContext(context.Background(), cwd)
}

func (c *Core) readOriginRemoteContext(ctx context.Context, cwd string) originIdentity {
	// C locale: the non-repo branch below matches git's English message.
	spec := commandSpec{ctx: ctx, binary: "git", cwd: cwd, extraEnv: localeCEnv, args: []string{"remote", "get-url", "origin"}}
	result, err := c.runSpec(spec)
	switch {
	case err != nil:
		return originIdentity{readErr: fmt.Errorf("read the origin remote: %w", err)}
	case result.exitCode == gitNoSuchRemoteExit:
		return originIdentity{}
	case result.exitCode != 0:
		if isNotGitRepositoryStderr(result.stderr) {
			return originIdentity{notRepo: true}
		}
		return originIdentity{readErr: fmt.Errorf("read the origin remote: %w", exitError(spec, result))}
	}
	return originIdentity{url: strings.TrimSpace(result.stdout), known: true}
}

// OriginRemoteURL returns the workspace's `origin` remote URL, or "" when the
// path is not a repository, has no such remote, or git failed. The three cases
// are deliberately one answer: every caller so far wants "the URL, if there is
// one", and an error return would only be discarded. Fronted by the same
// per-repository TTL cache DetectForge uses.
func (c *Core) OriginRemoteURL(cwd string) string {
	if cwd == "" {
		return ""
	}
	return c.originRemote(cwd).url
}

// DetectForge returns the canonical forge id ("github" | "gitlab") for
// cwd's origin remote, or "" when the remote is missing or the host is
// unconfigured or ambiguous. The origin URL read is memoized for
// forgeDetectionTTL; host classification runs against the current
// forgeHostCatalog snapshot outside forgeCacheMu.
func (c *Core) DetectForge(cwd string) string {
	return c.detectForge(cwd, c.originRemote)
}

// detectForgeContext is DetectForge with ctx as the owner of an origin read
// the cache does not answer.
func (c *Core) detectForgeContext(ctx context.Context, cwd string) string {
	return c.detectForge(cwd, func(cwd string) originIdentity { return c.originRemoteContext(ctx, cwd) })
}

func (c *Core) detectForge(cwd string, originRemote func(string) originIdentity) string {
	if cwd == "" {
		return ""
	}
	now := c.nowFn()

	c.forgeCacheMu.RLock()
	entry, ok := c.forgeCache[cwd]
	c.forgeCacheMu.RUnlock()
	if ok && entry.expiresAt.After(now) {
		return c.classifyOrigin(entry.origin)
	}

	canonical, epoch, endRead := c.beginForgeRead(cwd)
	defer endRead()
	return c.recordOriginIfEpoch(cwd, canonical, originRemote(cwd), now, epoch)
}

func (c *Core) beginForgeRead(cwd string) (string, uint64, func()) {
	canonical := CanonicalPath(cwd)
	c.forgeCacheMu.Lock()
	epoch := c.forgeEpochs.begin(cwd, canonical)
	c.forgeCacheMu.Unlock()
	return canonical, epoch, func() {
		c.forgeCacheMu.Lock()
		c.forgeEpochs.end(cwd, canonical)
		c.forgeCacheMu.Unlock()
	}
}

// recordOrigin memoizes the observed origin identity for cwd and classifies it
// against the current forgeHostCatalog snapshot. Called by tests and direct
// warmups; Status and DetectForge use recordOriginIfEpoch so reads that started
// before ForgetWorktree cannot repopulate an evicted path.
func (c *Core) recordOrigin(cwd string, origin originIdentity, now time.Time) string {
	canonical := CanonicalPath(cwd)
	c.forgeCacheMu.Lock()
	c.recordOriginLocked(cwd, canonical, origin, now)
	c.forgeCacheMu.Unlock()
	return c.classifyOrigin(origin)
}

func (c *Core) recordOriginIfEpoch(cwd, canonical string, origin originIdentity, now time.Time, epoch uint64) string {
	c.forgeCacheMu.Lock()
	if c.forgeEpochs.current(cwd, epoch) {
		c.recordOriginLocked(cwd, canonical, origin, now)
	}
	c.forgeCacheMu.Unlock()
	return c.classifyOrigin(origin)
}

func (c *Core) recordOriginLocked(cwd, canonical string, origin originIdentity, now time.Time) {
	c.forgeCache[cwd] = forgeCacheEntry{
		canonical: canonical,
		origin:    origin,
		expiresAt: now.Add(forgeDetectionTTL),
	}
	for k, entry := range c.forgeCache {
		if entry.expiresAt.Before(now) {
			delete(c.forgeCache, k)
		}
	}
}

// classifyOrigin classifies an origin identity against the current
// forgeHostCatalog snapshot. Always called outside forgeCacheMu so CLI config
// stat/read I/O never holds the cache lock.
func (c *Core) classifyOrigin(origin originIdentity) string {
	if !origin.known {
		return ""
	}
	parsed, ok := repoidentity.ParseOrigin(origin.url)
	if !ok {
		return ""
	}
	res := c.forgeHosts.lookup(parsed.Host)
	if res.outcome != forgeHostKnown {
		return ""
	}
	return res.forge
}

// cachedOrigin returns the origin identity recorded for cwd without shelling
// out. A miss or an expired entry returns an unknown identity — callers must
// read that as "no information about the remote", never as "no remote".
func (c *Core) cachedOrigin(cwd string) originIdentity {
	c.forgeCacheMu.RLock()
	defer c.forgeCacheMu.RUnlock()
	if entry, ok := c.forgeCache[cwd]; ok && entry.expiresAt.After(c.nowFn()) {
		return entry.origin
	}
	return originIdentity{}
}

// InvalidateForgeCache drops the cached origin identity for cwd, together with
// its cached default branch, and bypasses the CLI-host stat coalesce window so
// the next DetectForge / Status call observes both remote changes and recent
// gh/glab logins immediately.
func (c *Core) InvalidateForgeCache(cwd string) {
	c.forgeCacheMu.Lock()
	c.forgeEpochs.bump(cwd)
	delete(c.forgeCache, cwd)
	c.forgeCacheMu.Unlock()
	c.invalidateRepoMeta(cwd)
	c.forgeHosts.forceRefresh()
}

// InvalidateAllForgeCache drops every cached origin identity and forces the
// next custom-host lookup to re-stat CLI configs.
func (c *Core) InvalidateAllForgeCache() {
	c.forgeCacheMu.Lock()
	for k := range c.forgeEpochs.inFlight {
		c.forgeEpochs.bump(k)
	}
	clear(c.forgeCache)
	c.forgeCacheMu.Unlock()
	c.forgeHosts.forceRefresh()
}

// OriginUnknownError is a repository-scoped forge operation on a checkout
// whose origin remote is missing or does not name a repository on a
// supported forge, so the forge, host and project it would address are
// unknown. The operation fails instead of guessing them. The remote URL
// is not part of the message: it can carry credentials.
type OriginUnknownError struct {
	// Cwd is the checkout whose origin was read.
	Cwd string
	// Reason says what the origin lacked.
	Reason string
}

func (e *OriginUnknownError) Error() string {
	return fmt.Sprintf("origin remote of %s: %s", e.Cwd, e.Reason)
}

// Is matches ErrOriginNotForge, whatever the origin lacked.
func (e *OriginUnknownError) Is(target error) bool { return target == ErrOriginNotForge }

// originCoordinates is the forge, canonical web authority host, and unescaped
// project path a repository-scoped forge operation on cwd addresses, from the
// origin identity forge detection cached for cwd (read again when none is
// cached).
func (c *Core) originCoordinates(cwd string) (forge, host, project string, err error) {
	if cwd == "" {
		return "", "", "", &OriginUnknownError{Cwd: cwd, Reason: "no checkout path"}
	}
	origin := c.cachedOrigin(cwd)
	if !origin.known {
		origin = c.originRemote(cwd)
	}
	switch {
	case origin.readErr != nil:
		// Not an OriginUnknownError: a checkout git cannot read says nothing
		// about what its origin names.
		return "", "", "", fmt.Errorf("origin remote of %s: %w", cwd, origin.readErr)
	case origin.notRepo:
		return "", "", "", &OriginUnknownError{Cwd: cwd, Reason: "not a git repository"}
	case !origin.known:
		return "", "", "", &OriginUnknownError{Cwd: cwd, Reason: "there is none"}
	}
	parsed, ok := repoidentity.ParseOrigin(origin.url)
	if !ok {
		return "", "", "", &OriginUnknownError{Cwd: cwd, Reason: "the origin URL does not name a network repository"}
	}
	host = parsed.Host
	res := c.forgeHosts.lookup(host)
	switch res.outcome {
	case forgeHostKnown:
		forge = res.forge
	case forgeHostAmbiguous:
		return "", "", "", &OriginUnknownError{
			Cwd:    cwd,
			Reason: "the origin host " + host + " is configured in both gh and glab; remove it from the CLI that does not own it",
		}
	case forgeHostUnknown:
		return "", "", "", &OriginUnknownError{Cwd: cwd, Reason: "the origin host " + host + " is not a configured forge"}
	}
	project, err = url.PathUnescape(parsed.Path)
	if err == nil {
		_, _, err = SplitProjectForForge(forge, project)
	}
	if err != nil {
		return "", "", "", &OriginUnknownError{Cwd: cwd, Reason: "the origin URL does not name a " + forge + " repository"}
	}
	return forge, host, project, nil
}
