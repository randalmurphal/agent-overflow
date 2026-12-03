package git

import (
	"context"
	"fmt"
)

func (c *Core) CommonDir(cwd string) (string, error) {
	return c.CommonDirContext(context.Background(), cwd)
}

// CommonDirContext is CommonDir bounded by ctx so background callers stop
// promptly during shutdown.
func (c *Core) CommonDirContext(ctx context.Context, cwd string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.commonDirCacheMu.RLock()
	cached, ok := c.commonDirCache[cwd]
	c.commonDirCacheMu.RUnlock()
	if ok {
		return cached.dir, nil
	}

	canonical := CanonicalPath(cwd)
	c.commonDirCacheMu.Lock()
	if cached, ok := c.commonDirCache[cwd]; ok {
		c.commonDirCacheMu.Unlock()
		return cached.dir, nil
	}
	epoch := c.commonDirEpochs.begin(cwd, canonical)
	c.commonDirCacheMu.Unlock()
	defer func() {
		c.commonDirCacheMu.Lock()
		c.commonDirEpochs.end(cwd, canonical)
		c.commonDirCacheMu.Unlock()
	}()

	commonDir, ok, err := c.revParsePathContext(ctx, cwd, "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("git common dir: %s is not a git repository", cwd)
	}
	commonDir = CanonicalPath(commonDir)

	c.commonDirCacheMu.Lock()
	if c.commonDirEpochs.current(cwd, epoch) {
		c.commonDirCache[cwd] = dirCacheEntry{dir: commonDir, canonical: canonical}
	}
	c.commonDirCacheMu.Unlock()
	return commonDir, nil
}

// lookupCommonDirNoPopulate resolves cwd's canonical git common directory
// without populating commonDirCache.
func (c *Core) lookupCommonDirNoPopulate(cwd string) (string, bool) {
	if cwd == "" {
		return "", false
	}
	c.commonDirCacheMu.RLock()
	cached, ok := c.commonDirCache[cwd]
	c.commonDirCacheMu.RUnlock()
	if ok {
		return cached.dir, true
	}
	commonDir, found, err := c.revParsePath(cwd, "--git-common-dir")
	if err != nil || !found {
		return "", false
	}
	return CanonicalPath(commonDir), true
}

// lookupOwnedCommonDirNoPopulate returns root's canonical git common dir
// without populating commonDirCache, returning ("", false) unless root itself
// is the discovered repository's checkout root (or bare git dir). This stops a
// deleted nested project whose own .git vanished from resolving to an
// enclosing parent repository.
func (c *Core) lookupOwnedCommonDirNoPopulate(root string) (string, bool) {
	if root == "" {
		return "", false
	}
	paths, found, err := c.revParsePaths(context.Background(), root, 2, "--git-common-dir", "--show-toplevel")
	if err == nil && found && len(paths) == 2 {
		if SameFilesystemPath(paths[1], root) {
			return CanonicalPath(paths[0]), true
		}
		return "", false
	}
	// Bare repositories fail `--show-toplevel`; match only when root is the common dir itself.
	commonDir, ok, err := c.revParsePath(root, "--git-common-dir")
	if err != nil || !ok {
		return "", false
	}
	if SameFilesystemPath(commonDir, root) {
		return CanonicalPath(commonDir), true
	}
	return "", false
}

// commonDirMatches reports whether cwd currently resolves to expectedKey
// without populating commonDirCache.
func (c *Core) commonDirMatches(cwd, expectedKey string) bool {
	if expectedKey == "" {
		return false
	}
	commonDir, ok := c.lookupCommonDirNoPopulate(cwd)
	return ok && commonDir == expectedKey
}

// FetchRemotesBackground runs `git fetch --quiet origin` for cwd's
// repository on behalf of a cadence nobody asked for, so that ahead/behind
// counts stop freezing at the user's last manual fetch. Returns
// (true, nil) when a fetch actually ran, (false, nil) when it was
// deliberately skipped.
//
// Skips, in order:
//   - the repository was fetched (by this path, by the branch picker's
//     MaybeFetchRemotes, or by PruneRemotes) less than FetchStaleWindow
//     ago — the throttle is keyed on the git common dir, so N worktrees
//     of one repository collapse to one fetch per window instead of N;
//   - the repository has no remote named "origin". A repo with no remote
//     at all has nothing to be behind, and a repo whose only remote is
//     named something else is out of scope for an automatic fetch: the
//     throttle is per-repository while "which remote is my upstream" is
//     per-branch, so chasing them here would make what gets fetched
//     depend on which worktree happened to win the tick.
//
// A repository whose last unattended fetch failed is not fetched again
// until its retry is due (fetch_failure.go): until then the call returns
// that failure again without fetching, unless origin's URL has changed.
//
// Concurrent calls for the same repository share one subprocess
// (single-flight keyed on the common dir) instead of queueing a second
// identical fetch behind the remote-refs lock.
//
// Deliberately NOT `--prune` and NOT `--tags`: both silently move or
// delete local refs the user can see, which is a surprise when it comes
// from a background timer instead of a button. Pruning stays on the
// explicit PruneRemotes action.
//
// This is a background command by construction, so it keeps the package
// default non-interactive env (see gitenv.NonInteractive) — against a
// credential-requiring remote it fails fast with a readable error rather
// than raising a credential dialog behind the app window. A failure that
// names a missing login reaches clients as GitStatus.RemoteSignInError;
// beyond that the caller decides what a failure is worth saying out loud,
// and for the app cadence that is one memoized log line per repo
// (gitapp/background_fetch.go).
//
// ctx bounds this caller's wait. Cancelling it kills the fetch when no
// other caller waits for it, so the owner of the cadence can shut down
// without waiting out a fetch hanging on a dead network (fetch_flight.go).
func (c *Core) FetchRemotesBackground(ctx context.Context, cwd string) (bool, error) {
	key, err := c.CommonDirContext(ctx, cwd)
	if err != nil {
		return false, err
	}
	fetchEpoch, endFetch := c.beginFetchWrite(key)
	defer endFetch()

	if c.fetchIsFresh(key) {
		return false, nil
	}
	// A read that failed says nothing about where origin points, so it
	// neither fetches nor ends a recorded failure.
	identity := c.readOriginRemoteContext(ctx, cwd)
	if identity.readErr != nil {
		return false, identity.readErr
	}
	origin := identity.url
	backoffErr, stale := c.fetchBackingOffIfEpoch(key, origin, fetchEpoch)
	if stale {
		return false, nil
	}
	if backoffErr != nil {
		return false, backoffErr
	}
	if !identity.known {
		return false, nil
	}

	started := c.nowFn()
	admitted, fetched, err := c.runFetchFlight(ctx, key, fetchEpoch, func(ctx context.Context, workerEpoch uint64) (bool, error) {
		// Re-check inside the flight: a caller that queued behind a
		// just-finished fetch must not spawn a second one.
		if c.fetchIsFresh(key) {
			return false, nil
		}
		if !c.fetchEpochCurrent(key, workerEpoch) {
			return false, nil
		}
		if err := c.fetchFn(ctx, cwd); err != nil {
			return false, err
		}
		return c.stampFetchCacheIfEpoch(key, workerEpoch), nil
	})
	if !admitted {
		return false, nil
	}
	// Recorded by this caller, not inside the flight: the flight it joined
	// may be a worktree cut's, which records nothing. A fetch ctx ended
	// says nothing about the remote.
	if err != nil && ctx.Err() == nil {
		c.recordFetchFailureIfEpoch(key, origin, started, err, fetchEpoch)
	}
	return fetched, err
}

// fetchOriginQuiet is the production body behind Core.fetchFn.
func (c *Core) fetchOriginQuiet(ctx context.Context, cwd string) error {
	return c.fetchOrigin(ctx, cwd, false)
}

// FetchOrigin fetches origin into cwd's repository for a user who asked for
// it, so a credential prompt may answer it: the way back from
// GitStatus.RemoteSignInError. It runs the unattended fetch's command and,
// like it, prunes nothing. A success stamps the freshness clock, which
// forgets the recorded failure.
func (c *Core) FetchOrigin(ctx context.Context, cwd string) error {
	key, err := c.CommonDirContext(ctx, cwd)
	if err != nil {
		return err
	}
	fetchEpoch, endFetch := c.beginFetchWrite(key)
	defer endFetch()

	if err := c.fetchOrigin(ctx, cwd, true); err != nil {
		return err
	}
	c.stampFetchCacheIfEpoch(key, fetchEpoch)
	return nil
}

// fetchOrigin is the one `git fetch origin` behind the unattended cadence
// and FetchOrigin; the two differ only in whether a credential prompt may
// appear. Its messages are pinned to the C locale because a failure is
// matched against signInDiagnoses.
func (c *Core) fetchOrigin(ctx context.Context, cwd string, allowCredentialPrompt bool) error {
	_, _, err := c.executeSpec(commandSpec{
		binary:                "git",
		cwd:                   cwd,
		ctx:                   ctx,
		allowCredentialPrompt: allowCredentialPrompt,
		extraEnv:              localeCEnv,
		args:                  []string{"fetch", "--quiet", "origin"},
	})
	return err
}

// fetchIsFresh reports whether key's last successful fetch is inside
// FetchStaleWindow.
func (c *Core) fetchIsFresh(key string) bool {
	c.fetchCacheMu.RLock()
	defer c.fetchCacheMu.RUnlock()
	last, ok := c.fetchCache[key]
	return ok && c.nowFn().Sub(last) < FetchStaleWindow
}
