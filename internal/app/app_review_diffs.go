package app

import (
	"context"
	"fmt"
	"log"
	"strings"

	"agent-overflow/internal/gitdiff"
	"agent-overflow/internal/highlight"
	"agent-overflow/internal/reviewdiffapp"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workspacefiles"
	"agent-overflow/internal/workspacepath"
)

// reviewWorkspace resolves a review RPC's caller-supplied workspace ref
// through the one resolver, prefixed with the caller's action so the
// frontend's userFacingError shows which read was refused.
func (a *App) reviewWorkspace(action string, ws WorkspaceRef) (string, error) {
	_, workspace, err := a.gitApplication().ResolveWorkspace(ws)
	if err != nil {
		return "", fmt.Errorf("%s: %w", action, err)
	}
	return workspace, nil
}

// OpenWorkspaceDiff opens the unified patch of everything currently
// uncommitted in the referenced workspace (tracked changes against HEAD
// plus untracked-not-ignored files), as a snapshot taken now. Empty for
// non-git workspaces. The rest of a patch longer than the first chunk
// reads through ReadReviewDiff.
//
// ignoreWhitespace is the review pane's "hide whitespace changes"
// toggle (`-w`); see gitdiff.Options.
//
//ao:scope files:read
func (a *App) OpenWorkspaceDiff(ctx context.Context, ws WorkspaceRef, ignoreWhitespace bool) (ReviewDiffOpened, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	const action = "open workspace diff"
	if a.shuttingDown.Load() {
		return ReviewDiffOpened{}, ErrShuttingDown
	}
	workspace, err := a.reviewWorkspace(action, ws)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	isRepo, err := gitdiff.IsGitRepository(ctx, workspace)
	if err != nil {
		return ReviewDiffOpened{}, fmt.Errorf("%s: %w", action, err)
	}
	if !isRepo {
		return reviewdiffapp.EmptyOpened(), nil
	}
	return a.reviewDiffService().Open(ctx, conn, action, transport.ScopeFilesRead, gitdiff.Options{IgnoreWhitespace: ignoreWhitespace}, func(tempRoot string) (*gitdiff.Sides, error) {
		return gitdiff.WorktreeSides(ctx, workspace, tempRoot)
	})
}

// OpenBranchBaseDiff opens the combined diff of the referenced workspace
// (committed work since merge-base plus uncommitted changes) against the
// merge base of baseBranch and the workspace HEAD — i.e. what a PR onto
// baseBranch would contain.
//
//ao:scope files:read
func (a *App) OpenBranchBaseDiff(ctx context.Context, ws WorkspaceRef, baseBranch string, ignoreWhitespace bool) (ReviewDiffOpened, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	const action = "open branch base diff"
	if a.shuttingDown.Load() {
		return ReviewDiffOpened{}, ErrShuttingDown
	}
	if strings.TrimSpace(baseBranch) == "" {
		return ReviewDiffOpened{}, fmt.Errorf("%s: base branch is required", action)
	}
	workspace, err := a.reviewWorkspace(action, ws)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	isRepo, err := gitdiff.IsGitRepository(ctx, workspace)
	if err != nil {
		return ReviewDiffOpened{}, fmt.Errorf("%s: %w", action, err)
	}
	if !isRepo {
		return reviewdiffapp.EmptyOpened(), nil
	}
	return a.reviewDiffService().Open(ctx, conn, action, transport.ScopeFilesRead, gitdiff.Options{IgnoreWhitespace: ignoreWhitespace}, func(tempRoot string) (*gitdiff.Sides, error) {
		return gitdiff.BranchBaseSides(ctx, workspace, tempRoot, baseBranch)
	})
}

// ReadReviewDiff returns up to maxBytes of an open review diff from offset,
// which is 0 or a NextOffset an earlier chunk of this diff returned. A
// chunk ends at a line boundary unless one line is longer than the chunk.
// The handle stays open at the end of the patch, so earlier chunks can be
// read again until ReleaseReviewDiff.
//
// Only the connection that opened the diff can read it; the handle means
// nothing on another connection or another computer, so callers pin the
// computer that opened it. The method's floor is any session because the
// handle decides the authority: a read requires the scope its Open
// required.
//
//ao:scope session
//ao:route home
//ao:family subscription
//ao:callerbound
func (a *App) ReadReviewDiff(ctx context.Context, id string, offset int64, maxBytes int) (ReviewDiffChunk, error) {
	return a.reviewDiffService().Read(ctx, id, offset, maxBytes)
}

// ReleaseReviewDiff closes an open review diff: its git process ends and
// its worktree snapshot is removed. Releasing a handle the connection no
// longer holds is a no-op, because the connection's own cleanup may have
// released it first. Any session may release what its connection holds.
//
//ao:scope session
//ao:route home
//ao:family subscription
func (a *App) ReleaseReviewDiff(ctx context.Context, id string) error {
	return a.reviewDiffService().Release(ctx, id)
}

// BranchCommit is the wire shape of one row in the review pane's
// per-commit selector.
type BranchCommit = gitdiff.Commit

// BranchCommitList is the review pane's per-commit selector: the newest
// commits up to the cap, and the range's real total (null when it could
// not be counted). The list is complete exactly when total equals the
// number of commits.
type BranchCommitList = gitdiff.CommitList

// ListBranchCommits returns the commits a PR from the workspace HEAD
// onto baseBranch would carry (`base..HEAD`, newest first). Empty for
// non-git workspaces.
//
//ao:scope git:operate
func (a *App) ListBranchCommits(ctx context.Context, ws WorkspaceRef, baseBranch string) (BranchCommitList, error) {
	const action = "list branch commits"
	if strings.TrimSpace(baseBranch) == "" {
		return BranchCommitList{}, fmt.Errorf("%s: base branch is required", action)
	}
	workspace, err := a.reviewWorkspace(action, ws)
	if err != nil {
		return BranchCommitList{}, err
	}
	isRepo, err := gitdiff.IsGitRepository(ctx, workspace)
	if err != nil {
		return BranchCommitList{}, fmt.Errorf("%s: %w", action, err)
	}
	if !isRepo {
		none := 0
		return BranchCommitList{Commits: []BranchCommit{}, Total: &none}, nil
	}
	list, err := gitdiff.ListCommits(ctx, workspace, baseBranch)
	if err != nil {
		return BranchCommitList{}, fmt.Errorf("%s: %w", action, err)
	}
	return list, nil
}

// recentCommitLimit matches codex's own "Review a commit" picker
// (recent_commits(cwd, 100)); the `/review` completion mirrors it.
const recentCommitLimit = 100

// ListRecentCommits returns the workspace's most recent commits (plain
// `git log` from HEAD, newest first) — the same source codex's own
// review picker uses, so a workspace on the default branch still gets a
// list. Empty for non-git workspaces.
//
//ao:scope git:operate
func (a *App) ListRecentCommits(ctx context.Context, ws WorkspaceRef) ([]BranchCommit, error) {
	const action = "list recent commits"
	workspace, err := a.reviewWorkspace(action, ws)
	if err != nil {
		return nil, err
	}
	isRepo, err := gitdiff.IsGitRepository(ctx, workspace)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	if !isRepo {
		return []BranchCommit{}, nil
	}
	commits, err := gitdiff.ListRecentCommits(ctx, workspace, recentCommitLimit)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	return commits, nil
}

// OpenCommitDiff opens the unified patch a single local commit introduced
// (first-parent diff; empty-tree diff for a root commit).
//
//ao:scope files:read
func (a *App) OpenCommitDiff(ctx context.Context, ws WorkspaceRef, sha string, ignoreWhitespace bool) (ReviewDiffOpened, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	const action = "open commit diff"
	if a.shuttingDown.Load() {
		return ReviewDiffOpened{}, ErrShuttingDown
	}
	workspace, err := a.reviewWorkspace(action, ws)
	if err != nil {
		return ReviewDiffOpened{}, err
	}
	isRepo, err := gitdiff.IsGitRepository(ctx, workspace)
	if err != nil {
		return ReviewDiffOpened{}, fmt.Errorf("%s: %w", action, err)
	}
	if !isRepo {
		return ReviewDiffOpened{}, fmt.Errorf("%s: workspace is not a git repository", action)
	}
	return a.reviewDiffService().Open(ctx, conn, action, transport.ScopeFilesRead, gitdiff.Options{IgnoreWhitespace: ignoreWhitespace}, func(string) (*gitdiff.Sides, error) {
		return gitdiff.CommitSides(ctx, workspace, sha)
	})
}

// DiffContextRequest identifies one hunk-gap slice of a review diff's
// NEW side (expanded context is unchanged on both sides, so the new
// side is the only source needed). Scope mirrors the review pane's
// scope selector; the extra fields disambiguate the new-side source
// where the scope alone can't: CommitSHA for commit scope (a selected
// commit in the workspace repo), HeadSHA for pr scope (the head of the
// revision the diff was opened at).
type DiffContextRequest struct {
	Scope     string `json:"scope"`
	CommitSHA string `json:"commitSHA"`
	HeadSHA   string `json:"headSHA"`
	Path      string `json:"path"`
	// 1-based inclusive line range on the new side.
	StartLine int `json:"startLine"`
	EndLine   int `json:"endLine"`
	// VerifyPatch (edits scope only): the file's historical patch text.
	// A snapshot or workspace file is served only when every new-side
	// patch line still byte-matches it — a drifted file must never
	// masquerade as historical context. Live scopes ignore the field
	// (their content IS the diff's source by construction).
	VerifyPatch string `json:"verifyPatch,omitempty"`
	// Edit selection (edits scope only): which edit's persisted file
	// snapshot resolves this path. EditPayloadID selects one edit's
	// snapshot; when it is empty EditTurnIndex selects the whole turn,
	// whose LAST snapshot of Path is the state the merged section
	// describes. Snapshots are still verified against VerifyPatch, and
	// an absent snapshot (pre-feature history) falls back to workspace
	// verification.
	EditPayloadID string `json:"editPayloadId"`
	EditTurnIndex int    `json:"editTurnIndex"`
}

type DiffContextResult struct {
	Lines     []string `json:"lines"`
	StartLine int      `json:"startLine"`
	// EOF: the range reached (or passed) the file's last line, so the
	// frontend can retire a trailing gap whose size it couldn't know.
	EOF        bool `json:"eof"`
	TotalLines int  `json:"totalLines"`
}

// One expansion click fetches at most this many lines; "expand all"
// on pathological gaps must step instead of shipping a whole file.
const maxDiffContextLines = 1000

// maxDiffContextFileBytes bounds the new-side file read for hunk-gap context
// expansion so a pathological file cannot trigger unbounded allocation.
const maxDiffContextFileBytes int64 = 16 << 20

// GetDiffContextLines returns new-side source lines for review-diff
// hunk-gap expansion in the LIVE scopes — workspace, branch, commit and pr —
// whose new side is content the referenced checkout already holds. The edits
// scope is a different subject (one thread's own history) and has its own
// entry point. Same wire-exposure class as the diff getters: it answers a
// session granted `files:read`, and no other.
//
//ao:scope files:read
func (a *App) GetDiffContextLines(ctx context.Context, ws WorkspaceRef, req DiffContextRequest) (DiffContextResult, error) {
	const action = "get diff context lines"
	if a.shuttingDown.Load() {
		return DiffContextResult{}, ErrShuttingDown
	}
	workspace, err := a.liveDiffWorkspace(action, ws, req.Scope)
	if err != nil {
		return DiffContextResult{}, err
	}
	return a.diffContextLines(ctx, action, workspace, "", req)
}

// GetEditDiffContextLines serves the edits scope, whose new side is a
// historical file state: the snapshot persisted with the edit, falling back to
// the THREAD's own workspace for edits that predate snapshots. Both sources
// are verified against the request's patch before a line is served.
//
//ao:scope files:read
func (a *App) GetEditDiffContextLines(ctx context.Context, threadID string, req DiffContextRequest) (DiffContextResult, error) {
	const action = "get edit diff context lines"
	if a.shuttingDown.Load() {
		return DiffContextResult{}, ErrShuttingDown
	}
	if req.Scope != "edits" {
		return DiffContextResult{}, fmt.Errorf("%s: scope %q is not an edits scope", action, req.Scope)
	}
	workspace, err := a.threadDiffWorkspace(action, threadID)
	if err != nil {
		return DiffContextResult{}, err
	}
	return a.diffContextLines(ctx, action, workspace, threadID, req)
}

// liveDiffWorkspace resolves the checkout a live review scope reads from.
func (a *App) liveDiffWorkspace(action string, ws WorkspaceRef, scope string) (string, error) {
	switch scope {
	case "workspace", "branch", "commit", "pr":
		return a.reviewWorkspace(action, ws)
	default:
		return "", fmt.Errorf("%s: %q is not a live review scope", action, scope)
	}
}

// threadDiffWorkspace resolves the checkout a THREAD-keyed diff read uses: its
// own workspace, off its own row. Thread-keyed on purpose — an edit happened
// in whatever checkout the thread occupied, and only the row knows which — and
// deliberately not a path-validation path: nothing here comes from a caller.
func (a *App) threadDiffWorkspace(action, threadID string) (string, error) {
	if err := a.store.CheckForkReady(threadID); err != nil {
		return "", err
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		return "", fmt.Errorf("%s: %w", action, err)
	}
	_, workspace, err := a.resolveGitPaths(thread)
	if err != nil {
		return "", fmt.Errorf("%s: %w", action, err)
	}
	return workspace, nil
}

func (a *App) diffContextLines(ctx context.Context, action, workspace, threadID string, req DiffContextRequest) (DiffContextResult, error) {
	if req.StartLine < 1 || req.EndLine < req.StartLine {
		return DiffContextResult{}, fmt.Errorf("%s: invalid line range %d-%d", action, req.StartLine, req.EndLine)
	}
	if req.EndLine-req.StartLine+1 > maxDiffContextLines {
		return DiffContextResult{}, fmt.Errorf("%s: range exceeds %d lines", action, maxDiffContextLines)
	}
	content, tabExpanded, err := a.diffContextContent(ctx, action, workspace, threadID, req, maxDiffContextFileBytes)
	if err != nil {
		return DiffContextResult{}, err
	}
	lines := splitContentLines(content)
	total := len(lines)
	if req.StartLine > total {
		return DiffContextResult{Lines: []string{}, StartLine: req.StartLine, EOF: true, TotalLines: total}, nil
	}
	end := min(req.EndLine, total)
	served := append([]string(nil), lines[req.StartLine-1:end]...)
	if tabExpanded {
		// The verified patch carries Claude's tab mangling (leading tabs
		// shipped as two spaces); served lines sit between its hunk lines,
		// so they get the same transform or the indentation visibly jumps.
		for i, line := range served {
			served[i] = highlight.ExpandLeadingTabs(line)
		}
	}
	return DiffContextResult{
		Lines:      served,
		StartLine:  req.StartLine,
		EOF:        end >= total,
		TotalLines: total,
	}, nil
}

// VerifyEditDiffsRequest carries one edits-scope load's candidate files
// for batch expandability verification. The edit selection mirrors
// DiffContextRequest; each file's VerifyPatch is its merged historical
// patch text.
type VerifyEditDiffsRequest struct {
	EditPayloadID string               `json:"editPayloadId"`
	EditTurnIndex int                  `json:"editTurnIndex"`
	Files         []EditDiffVerifyFile `json:"files"`
}

// EditDiffVerifyFile is one candidate file of a VerifyEditDiffs batch.
type EditDiffVerifyFile struct {
	Path        string `json:"path"`
	VerifyPatch string `json:"verifyPatch"`
}

// VerifyEditDiffsResult lists the paths whose expansion requests would
// be served — the positive gate for rendering gap arrows.
type VerifyEditDiffsResult struct {
	ExpandablePaths []string `json:"expandablePaths"`
}

// maxVerifyEditDiffFiles bounds one verification batch; overflow files
// simply stay unexpandable (fail-closed keeps arrows honest).
const maxVerifyEditDiffFiles = 200

// VerifyEditDiffs reports which of an edits-scope diff's files can
// serve hunk-gap expansion, so the frontend renders arrows only where a
// click would succeed. Each file runs the SAME resolution the serving
// path uses (snapshot first, workspace fallback, verified against the
// patch either way), bounded at MaxPrimeBytes per file so one giant
// generated file can't force unbounded reads on every load — the one
// deliberate divergence from click-time resolution, and it only errs
// fail-closed: an over-cap file shows no arrow (snapshots never exceed
// the cap either; only a huge pre-snapshot workspace file can hit it).
// Same wire-exposure class as GetDiffContextLines: `files:read`. A
// session without that grant is refused here and refused at click time
// too, so the arrows it sees match the expansions it can perform.
//
//ao:scope files:read
func (a *App) VerifyEditDiffs(ctx context.Context, threadID string, req VerifyEditDiffsRequest) (VerifyEditDiffsResult, error) {
	const action = "verify edit diffs"
	if a.shuttingDown.Load() {
		return VerifyEditDiffsResult{}, ErrShuttingDown
	}
	files := req.Files
	if len(files) > maxVerifyEditDiffFiles {
		files = files[:maxVerifyEditDiffFiles]
	}
	workspace, err := a.threadDiffWorkspace(action, threadID)
	if err != nil {
		return VerifyEditDiffsResult{}, err
	}
	var turnPayloadByPath map[string]string
	if req.EditPayloadID == "" && len(files) > 0 {
		want := make(map[string]struct{}, len(files))
		for _, f := range files {
			want[f.Path] = struct{}{}
		}
		if resolved, err := a.lastTurnEditOfPaths(ctx, threadID, req.EditTurnIndex, want); err == nil {
			turnPayloadByPath = resolved
		} else if ctx.Err() == nil {
			log.Printf("app: scan turn edits of %s/%d: %v", threadID, req.EditTurnIndex, err)
		}
	}
	expandable := []string{}
	for _, file := range files {
		payloadID := req.EditPayloadID
		if payloadID == "" && turnPayloadByPath != nil {
			if id, ok := turnPayloadByPath[file.Path]; ok {
				payloadID = id
			} else {
				// No edit payload in this turn touched file.Path: skip the
				// per-file scan; workspace fallback still runs below.
				payloadID = noEditPayloadSentinel
			}
		}
		_, _, err := a.diffContextContent(ctx, action, workspace, threadID, DiffContextRequest{
			Scope:         "edits",
			Path:          file.Path,
			VerifyPatch:   file.VerifyPatch,
			EditPayloadID: payloadID,
			EditTurnIndex: req.EditTurnIndex,
		}, highlight.MaxPrimeBytes)
		// A read the request's end cut is no verdict on the file.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return VerifyEditDiffsResult{}, fmt.Errorf("%s: %w", action, ctxErr)
		}
		if err == nil {
			expandable = append(expandable, file.Path)
		}
	}
	return VerifyEditDiffsResult{ExpandablePaths: expandable}, nil
}

// diffContextContent resolves the new-side file content for a diff scope in
// an ALREADY-resolved workspace: the entry point owns "which checkout", this
// owns "where in it". threadID is set only for the edits scope, whose
// snapshots are keyed on the thread.
//
// maxBytes > 0 rejects oversized files — workspace scopes do a
// descriptor-bounded read (readWorkspaceFile); ref scopes read the
// blob and length-check it (git plumbing has no cheap pre-read size
// probe worth an extra process). tabExpanded is edits-scope only: the
// verification patch matched via ExpandLeadingTabs, so lines served
// beside its hunks need the same transform.
func (a *App) diffContextContent(ctx context.Context, action, workspace, threadID string, req DiffContextRequest, maxBytes int64) (content string, tabExpanded bool, err error) {
	if err := ctx.Err(); err != nil {
		return "", false, fmt.Errorf("%s: %w", action, err)
	}
	switch req.Scope {
	case "workspace", "branch":
		// These scopes diff against the working tree — the new side is
		// the file on disk, uncommitted edits included.
		rel, err := workspacepath.NormalizeRelative(req.Path)
		if err != nil {
			return "", false, fmt.Errorf("%s: %w", action, err)
		}
		content, err := readWorkspaceFile(workspace, rel, maxBytes)
		if err != nil {
			return "", false, fmt.Errorf("%s: %s: %w", action, rel, err)
		}
		return content, false, nil
	case "commit":
		// Commit diffs are parent → commit; the new side is the
		// selected commit's tree, which can lag the worktree.
		sha := strings.TrimSpace(req.CommitSHA)
		if sha == "" {
			return "", false, fmt.Errorf("%s: commit SHA is required", action)
		}
		content, err := gitdiff.ShowFileAtCommit(ctx, workspace, sha, req.Path, maxBytes)
		if err != nil {
			return "", false, fmt.Errorf("%s: %w", action, err)
		}
		return content, false, nil
	case "pr":
		// The head commit is present locally once OpenPRDiff has run (and
		// with it every commit the PR carries). A selected per-commit diff
		// reads that commit's tree instead of the head.
		sha := strings.TrimSpace(req.CommitSHA)
		if sha == "" {
			sha = strings.TrimSpace(req.HeadSHA)
		}
		if sha == "" {
			return "", false, fmt.Errorf("%s: head SHA is required", action)
		}
		content, err := gitdiff.ShowFileAtCommit(ctx, workspace, sha, req.Path, maxBytes)
		if err != nil {
			return "", false, fmt.Errorf("%s: %w", action, err)
		}
		return content, false, nil
	case "edits":
		// An edit diff is historical: only its hunks were persisted as
		// the patch, and no tree from that moment exists. Resolution is
		// snapshot-first — the file content captured at persist time,
		// when it provably matched the patch — with the current
		// workspace file as the fallback for edits that predate
		// snapshots. Either source is served ONLY when it still matches
		// the patch (every new-side hunk line equal at its line number,
		// exactly or modulo Claude's leading-tab mangling) — otherwise
		// refuse, and the frontend disables the file's expansion
		// affordances. Default-closed: no VerifyPatch or an oversized
		// one refuses too.
		if req.VerifyPatch == "" || len(req.VerifyPatch) > highlight.MaxRequestBytes {
			return "", false, fmt.Errorf("%s: edit diff verification patch is required", action)
		}
		content, ok, err := a.editFileSnapshot(ctx, threadID, req)
		if err != nil {
			return "", false, fmt.Errorf("%s: %w", action, err)
		}
		if ok && (maxBytes <= 0 || int64(len(content)) <= maxBytes) {
			if matched, expanded := highlight.PatchContentMatch(req.VerifyPatch, content); matched {
				return content, expanded, nil
			}
		}
		rel, err := workspacepath.NormalizeRelative(req.Path)
		if err != nil {
			return "", false, fmt.Errorf("%s: %w", action, err)
		}
		content, err = readWorkspaceFile(workspace, rel, maxBytes)
		if err != nil {
			return "", false, fmt.Errorf("%s: %s: %w", action, rel, err)
		}
		matched, expanded := highlight.PatchContentMatch(req.VerifyPatch, content)
		if !matched {
			return "", false, fmt.Errorf("%s: %s has changed since this edit", action, rel)
		}
		return content, expanded, nil
	default:
		return "", false, fmt.Errorf("%s: unknown scope %q", action, req.Scope)
	}
}

// noEditPayloadSentinel marks a pre-scanned turn path known to have no
// matching edit payload so editFileSnapshot skips redundant SQLite chunk scans.
const noEditPayloadSentinel = "\x00none"

// editFileSnapshot resolves the persisted new-side snapshot for the
// request's edit selection. Store read errors log and report no
// snapshot — the workspace fallback may still verify, and refusing
// expansion over a cache-read hiccup would retire arrows needlessly.
// The one error is ctx ending during the turn scan.
func (a *App) editFileSnapshot(ctx context.Context, threadID string, req DiffContextRequest) (string, bool, error) {
	if req.EditPayloadID == noEditPayloadSentinel {
		return "", false, nil
	}
	if req.EditPayloadID != "" {
		content, found, err := a.store.GetEditFileSnapshot(threadID, req.EditPayloadID, req.Path)
		if err != nil {
			log.Printf("app: read edit file snapshot %s %s: %v", req.EditPayloadID, req.Path, err)
			return "", false, nil
		}
		return content, found, nil
	}
	// The turn's last edit of the path decides: an earlier edit's snapshot
	// is not the file the turn left.
	payloadID, found, err := a.lastTurnEditOfPath(ctx, threadID, req.EditTurnIndex, req.Path)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", false, ctxErr
		}
		log.Printf("app: find turn edit of %s/%d %s: %v", threadID, req.EditTurnIndex, req.Path, err)
		return "", false, nil
	}
	if !found {
		return "", false, nil
	}
	content, found, err := a.store.GetEditFileSnapshot(threadID, payloadID, req.Path)
	if err != nil {
		log.Printf("app: read turn edit file snapshot %s/%d %s: %v", threadID, req.EditTurnIndex, req.Path, err)
		return "", false, nil
	}
	return content, found, nil
}

// readWorkspaceFile reads a workspace-confined file that a coding agent may be
// mutating concurrently (workspacefiles.ReadRegularInRoot). Symlinks escaping
// workspace are rejected. maxBytes <= 0 means unbounded; the regular-file check
// still applies.
func readWorkspaceFile(workspace, rel string, maxBytes int64) (string, error) {
	data, err := workspacefiles.ReadRegularInRoot(workspace, rel, maxBytes)
	return string(data), err
}

// splitContentLines splits file content into lines the way diff line
// numbering counts them: a trailing newline terminates the last line
// rather than opening an empty one.
func splitContentLines(content string) []string {
	if content == "" {
		return nil
	}
	content = strings.TrimSuffix(content, "\n")
	return strings.Split(content, "\n")
}
