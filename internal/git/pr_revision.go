package git

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// PRRevision is the pull request state a local read is computed at, as the
// forge last reported it: the head commit and the base commit the forge
// recorded for the PR. The diff and the commit list of one snapshot use the
// same pair, so they agree with each other and with the forge. The merge
// conflict read merges the head with the base branch's live tip instead
// (PRBaseTip), because the recorded base does not follow the branch.
type PRRevision struct {
	BaseRef string `json:"baseRef"`
	// BaseSHA is the base commit the forge recorded for the PR
	// (PRDetail.BaseRefSHA). It is not the base branch's current tip:
	// GitLab's start_sha is the target tip when the diff was last
	// computed, usually the merge base, and GitHub's baseRefOid can lag
	// the branch by several merges.
	BaseSHA string `json:"baseSHA"`
	HeadSHA string `json:"headSHA"`
}

// Validate reports whether r names a base branch and two full object IDs.
func (r PRRevision) Validate() error {
	if strings.TrimSpace(r.BaseRef) == "" {
		return fmt.Errorf("base branch is required")
	}
	if err := ValidateBranchName(r.BaseRef); err != nil {
		return err
	}
	if !treeOIDPattern.MatchString(r.BaseSHA) {
		return fmt.Errorf("base commit %q is not a full object ID", r.BaseSHA)
	}
	if !treeOIDPattern.MatchString(r.HeadSHA) {
		return fmt.Errorf("head commit %q is not a full object ID", r.HeadSHA)
	}
	return nil
}

// EnsurePRObjects makes rev's head and base commits present in cwd's
// repository. Both are usually local already (the branch was pushed from
// here, or a fetch brought them), and then nothing touches the network.
// Otherwise one fetch from origin asks for the PR head ref and the base
// branch, the refs the forge publishes those commits under.
//
// Success is the commits being present afterwards, not the fetch's exit
// status: a fetch that transferred everything but lost a ref update to
// another git process still did its job. A fetch failure is returned only
// when a commit is still missing, and a commit origin does not have (the
// PR moved after the snapshot) is reported as such.
//
// In a shallow repository the two commits can be present with the history
// that joins them cut off, so that history is fetched too
// (ensureSharedHistory).
//
// EnsurePRObjects is for a read the user asked for, so the fetch may ask
// for credentials; EnsurePRObjectsUnattended is the same read run
// automatically.
func (c *Core) EnsurePRObjects(cwd string, pr PRReference, rev PRRevision) error {
	return c.ensurePRObjects(cwd, pr, rev, true)
}

// EnsurePRObjectsUnattended is EnsurePRObjects for a read nobody asked for
// at that moment (a reconcile on a forge poll, a retry after a failed
// read): a credential prompt fails fast instead of opening a dialog.
func (c *Core) EnsurePRObjectsUnattended(cwd string, pr PRReference, rev PRRevision) error {
	return c.ensurePRObjects(cwd, pr, rev, false)
}

func (c *Core) ensurePRObjects(cwd string, pr PRReference, rev PRRevision, allowCredentialPrompt bool) error {
	if err := rev.Validate(); err != nil {
		return err
	}
	headRef, err := PRHeadRef(pr.Forge, pr.Number)
	if err != nil {
		return err
	}
	missing, err := c.missingCommits(cwd, rev.HeadSHA, rev.BaseSHA)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		_, _, fetchErr := c.executeNetwork(cwd, allowCredentialPrompt, "fetch", "origin", headRef, rev.BaseRef)
		missing, err = c.missingCommits(cwd, missing...)
		if err != nil {
			return err
		}
		if len(missing) > 0 {
			if fetchErr != nil {
				return fmt.Errorf("fetch pull request commits: %w", fetchErr)
			}
			return fmt.Errorf("origin has no commit %s for %s or %s; the pull request changed since the forge reported it",
				strings.Join(missing, ", "), headRef, rev.BaseRef)
		}
	}
	return c.ensureSharedHistory(cwd, allowCredentialPrompt, rev.BaseSHA, rev.HeadSHA, headRef, rev.BaseRef)
}

// deepenSteps are the commit counts ensureSharedHistory deepens a shallow
// repository by, one fetch each. Deepening persists, so a later read
// continues from where the last one stopped.
var deepenSteps = []string{"64", "256", "1024"}

// ensureSharedHistory makes the history between commits a and b, back to
// their merge bases, present in cwd's repository. Both commits must be
// local. In a repository with full history it reads one path and returns.
//
// A shallow repository (a clone made with --depth, or a full one where any
// worktree ran `git fetch --depth`) hides the parents of the commits
// listed in its shallow file. Such a commit between a and b leaves them
// without a merge base, or with an older one than they really have, and a
// diff or commit list measured from that shows changes the PR does not
// carry. refs, the refs origin publishes a and b under, are then fetched
// deeper in bounded steps, until no such commit is left or a step leaves
// the shallow file as it was. History still hidden after that is an error.
func (c *Core) ensureSharedHistory(cwd string, allowCredentialPrompt bool, a, b string, refs ...string) error {
	shallow, err := c.shallowCommits(cwd)
	if err != nil || len(shallow) == 0 {
		return err
	}
	related, hidden, err := c.sharedHistory(cwd, shallow, a, b)
	if err != nil {
		return err
	}
	var fetchErr error
	for _, step := range deepenSteps {
		if !hidden {
			break
		}
		_, _, fetchErr = c.executeNetwork(cwd, allowCredentialPrompt, append([]string{"fetch", "--deepen=" + step, "origin"}, refs...)...)
		before := shallow
		if shallow, err = c.shallowCommits(cwd); err != nil {
			return err
		}
		if slices.Equal(before, shallow) {
			break
		}
		if related, hidden, err = c.sharedHistory(cwd, shallow, a, b); err != nil {
			return err
		}
	}
	switch {
	case hidden && fetchErr != nil:
		return fmt.Errorf("deepen shallow clone for pull request history: %w", fetchErr)
	case hidden:
		return fmt.Errorf("the history between %s and %s is incomplete in this shallow repository; unshallow the clone to compare them", a, b)
	case !related:
		return fmt.Errorf("%s and %s have no common ancestor", a, b)
	}
	return nil
}

// shallowCommits returns the commits whose parents cwd's repository hides,
// none when it has full history. The shallow file belongs to the
// repository, so every linked worktree shares it.
func (c *Core) shallowCommits(cwd string) ([]string, error) {
	commonDir, err := c.CommonDir(cwd)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(commonDir, "shallow"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read shallow commits: %w", err)
	}
	return strings.Fields(string(data)), nil
}

// sharedHistory reports whether a and b have a common ancestor, and
// whether one of the shallow commits hides history between them and their
// merge bases. Behind a merge base a shallow commit hides nothing that a
// comparison of a and b reads.
func (c *Core) sharedHistory(cwd string, shallow []string, a, b string) (related, hidden bool, err error) {
	args := []string{"merge-base", "--all", a, b}
	result, err := c.run(cwd, args...)
	if err != nil {
		return false, false, err
	}
	if result.exitCode != 0 && (result.exitCode != 1 || strings.TrimSpace(result.stderr) != "") {
		return false, false, exitError(commandSpec{binary: "git", args: args}, result)
	}
	mergeBases := strings.Fields(result.stdout)
	// Git reads a shallow commit as one without parents.
	args = append([]string{"rev-list", "--max-parents=0", a, b, "--not"}, mergeBases...)
	roots, _, err := c.Execute(cwd, append(args, "--")...)
	if err != nil {
		return false, false, err
	}
	for _, root := range strings.Fields(roots) {
		if slices.Contains(shallow, root) {
			return len(mergeBases) > 0, true, nil
		}
	}
	return len(mergeBases) > 0, false, nil
}

// PRBaseTip returns the commit rev's base branch names on origin now, with
// its objects, and the history it shares with rev's head (EnsurePRObjects
// brings the head), present in cwd's repository. `git ls-remote` resolves
// the tip; when all of that is already local nothing else touches the
// network and no ref moves. Otherwise one fetch of the branch downloads a
// missing tip, ensureSharedHistory brings missing history, and, as with
// EnsurePRObjects, a fetch names the branch, so git also moves
// origin/<branch>. Success is the commit being present afterwards, not the
// fetch's exit status. A tip still missing after a successful fetch means
// the branch moved between the two calls; that is an error, not a retry.
//
// PRBaseTip is for a read the user asked for, so its network steps may ask
// for credentials; PRBaseTipUnattended is the same read run automatically.
func (c *Core) PRBaseTip(cwd string, pr PRReference, rev PRRevision) (string, error) {
	return c.prBaseTip(cwd, pr, rev, true)
}

// PRBaseTipUnattended is PRBaseTip for an automatic read: a credential
// prompt fails fast instead of opening a dialog.
func (c *Core) PRBaseTipUnattended(cwd string, pr PRReference, rev PRRevision) (string, error) {
	return c.prBaseTip(cwd, pr, rev, false)
}

func (c *Core) prBaseTip(cwd string, pr PRReference, rev PRRevision, allowCredentialPrompt bool) (string, error) {
	headRef, err := PRHeadRef(pr.Forge, pr.Number)
	if err != nil {
		return "", err
	}
	tip, err := c.remoteBranchTip(cwd, rev.BaseRef, allowCredentialPrompt)
	if err != nil {
		return "", err
	}
	// EnsurePRObjects already joined the recorded base to the head.
	if tip == rev.BaseSHA {
		return tip, nil
	}
	if err := c.ensureSharedHistory(cwd, allowCredentialPrompt, tip, rev.HeadSHA, headRef, "refs/heads/"+rev.BaseRef); err != nil {
		return "", err
	}
	return tip, nil
}

func (c *Core) remoteBranchTip(cwd, branch string, allowCredentialPrompt bool) (string, error) {
	if err := ValidateBranchName(branch); err != nil {
		return "", err
	}
	ref := "refs/heads/" + branch
	stdout, _, err := c.executeNetwork(cwd, allowCredentialPrompt, "ls-remote", "origin", ref)
	if err != nil {
		return "", fmt.Errorf("read %s on origin: %w", branch, err)
	}
	tip, err := lsRemoteTip(stdout, ref)
	if err != nil {
		return "", fmt.Errorf("read %s on origin: %w", branch, err)
	}
	missing, err := c.missingCommits(cwd, tip)
	if err != nil || len(missing) == 0 {
		return tip, err
	}
	_, _, fetchErr := c.executeNetwork(cwd, allowCredentialPrompt, "fetch", "origin", ref)
	missing, err = c.missingCommits(cwd, tip)
	if err != nil {
		return "", err
	}
	if len(missing) == 0 {
		return tip, nil
	}
	if fetchErr != nil {
		return "", fmt.Errorf("fetch %s from origin: %w", branch, fetchErr)
	}
	return "", fmt.Errorf("%s moved on origin during the read: it named %s, which the fetch did not bring; try again", branch, tip)
}

// lsRemoteTip returns the object ID of the one `git ls-remote` line
// ("<oid>\t<ref>") naming ref exactly. ls-remote matches its pattern
// against trailing path components, so lines for other refs are skipped.
func lsRemoteTip(stdout, ref string) (string, error) {
	tip := ""
	for _, line := range strings.Split(stdout, "\n") {
		oid, name, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "\t")
		if !ok || name != ref {
			continue
		}
		if tip != "" {
			return "", fmt.Errorf("git ls-remote listed %s more than once", ref)
		}
		if !treeOIDPattern.MatchString(oid) {
			return "", fmt.Errorf("git ls-remote listed %s at %q, not an object ID", ref, oid)
		}
		tip = oid
	}
	if tip == "" {
		return "", fmt.Errorf("origin has no branch %s", strings.TrimPrefix(ref, "refs/heads/"))
	}
	return tip, nil
}

// missingCommits returns the oids that do not name a commit in cwd's
// repository, in one `git cat-file --batch-check`.
func (c *Core) missingCommits(cwd string, oids ...string) ([]string, error) {
	var input strings.Builder
	for _, oid := range oids {
		input.WriteString(oid + "^{commit}\n")
	}
	stdout, _, err := c.executeSpec(commandSpec{binary: "git", cwd: cwd, stdin: input.String(), args: []string{"cat-file", "--batch-check"}})
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != len(oids) {
		return nil, fmt.Errorf("git cat-file --batch-check answered %d lines for %d objects", len(lines), len(oids))
	}
	var missing []string
	for i, line := range lines {
		if strings.HasSuffix(line, " missing") {
			missing = append(missing, oids[i])
		}
	}
	return missing, nil
}
