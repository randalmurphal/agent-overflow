package git

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/forgeapi"
	"agent-overflow/internal/repoidentity"
)

type repositoryLookupResult struct {
	id, problem string
	retryable   bool
	until       time.Time
}
type repositoryLookups struct {
	mu      sync.Mutex
	cache   map[string]repositoryLookupResult
	pending map[string]chan struct{}
}

// ResolveRepository enriches local Git coordinates using the owning computer's
// forge login. Failures remain visible; the transient origin is discarded.
// A checkout with no origin, or an origin on a host that is neither GitHub
// nor GitLab, has no forge identity to verify: that is its state, not a
// failure, so it carries no LookupError and is treated like a plain folder.
// No response body enters the returned identity, which is stored
// and sent to paired clients. A failed forge call logs one redacted line on
// this computer instead.
func (c *Core) ResolveRepository(ctx context.Context, cwd string, identity RepoIdentity) RepoIdentity {
	caller := ctx
	raw := identity.RemoteURL
	identity.RemoteURL = ""
	parsed, ok := repoidentity.ParseOrigin(raw)
	if !ok {
		return identity
	}
	locator := parsed.Host + "/" + parsed.Path
	// This checkout-local stamp must also be available when admission or SSH
	// resolution fails. It never matches different projects or computers.
	identity.IdentitySource = fmt.Sprintf("%x", sha256.Sum256([]byte(locator)))
	host, project := parsed.Host, parsed.Path
	res := c.forgeHosts.lookup(host)
	forge := ""
	if res.outcome == forgeHostKnown {
		forge = res.forge
	}
	if res.outcome == forgeHostAmbiguous {
		identity.LookupError = fmt.Sprintf("%s is configured in both gh and glab; remove it from the CLI that does not own it.", host)
		return identity
	}
	if forge == "" && !parsed.IsSSH {
		identity.IdentitySource = ""
		return identity
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	select {
	case c.repositoryLookupSlots <- struct{}{}:
		defer func() { <-c.repositoryLookupSlots }()
	case <-ctx.Done():
		identity.LookupError = "Repository identity lookup was cancelled or timed out."
		identity.LookupRetryable = true
		return identity
	}
	if forge == "" && parsed.IsSSH {
		resolved, err := c.resolveRepositorySSHHost(ctx, cwd, raw, host)
		if err != nil {
			identity.LookupError = "Could not resolve the repository's SSH host. Check this computer's SSH configuration."
			return identity
		}
		if resolved != "" && resolved != host {
			host = resolved
			if host == "ssh.github.com" {
				host = "github.com"
			}
			if host == "github.com" || forgeapi.IsGitHubTenancyHost(host) {
				project = strings.ToLower(project)
			}
			locator = host + "/" + project
			res = c.forgeHosts.lookup(host)
			if res.outcome == forgeHostAmbiguous {
				identity.LookupError = fmt.Sprintf("%s is configured in both gh and glab; remove it from the CLI that does not own it.", host)
				return identity
			}
			if res.outcome == forgeHostKnown {
				forge = res.forge
			}
		}
	}
	if forge == "" {
		identity.IdentitySource = ""
		return identity
	}
	key := forge + ":" + locator
	for {
		c.repositoryLookups.mu.Lock()
		if hit, ok := c.repositoryLookups.cache[key]; ok && time.Now().Before(hit.until) {
			c.repositoryLookups.mu.Unlock()
			identity.RepositoryID, identity.LookupError, identity.LookupRetryable = hit.id, hit.problem, hit.retryable
			return identity
		}
		if pending := c.repositoryLookups.pending[key]; pending != nil {
			c.repositoryLookups.mu.Unlock()
			select {
			case <-ctx.Done():
				identity.LookupError = "Repository identity lookup was cancelled or timed out."
				identity.LookupRetryable = true
				return identity
			case <-pending:
				continue
			}
		}
		if c.repositoryLookups.pending == nil {
			c.repositoryLookups.pending = make(map[string]chan struct{})
		}
		pending := make(chan struct{})
		c.repositoryLookups.pending[key] = pending
		c.repositoryLookups.mu.Unlock()
		result := c.lookupRepository(ctx, forge, host, project)
		c.repositoryLookups.mu.Lock()
		if caller.Err() == nil && (result.id != "" || result.problem != "") {
			if c.repositoryLookups.cache == nil {
				c.repositoryLookups.cache = make(map[string]repositoryLookupResult)
			}
			// Cache size is independent of the number of repositories ever visited.
			if len(c.repositoryLookups.cache) >= 128 {
				oldestKey := ""
				var oldest time.Time
				for k, v := range c.repositoryLookups.cache {
					if oldestKey == "" || v.until.Before(oldest) {
						oldestKey, oldest = k, v.until
					}
				}
				delete(c.repositoryLookups.cache, oldestKey)
			}
			result.until = time.Now().Add(5 * time.Minute)
			if result.id == "" {
				// Share failures across pending readers and the picker's inspect /
				// register pair. Keep retries after login or network recovery quick.
				result.until = time.Now().Add(5 * time.Second)
			}
			c.repositoryLookups.cache[key] = result
		}
		delete(c.repositoryLookups.pending, key)
		close(pending)
		c.repositoryLookups.mu.Unlock()
		identity.RepositoryID, identity.LookupError, identity.LookupRetryable = result.id, result.problem, result.retryable
		return identity
	}
}

func (c *Core) lookupRepository(ctx context.Context, forge, host, project string) repositoryLookupResult {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	// A GitHub subresource can also carry an `id`, but it is not a repository.
	// Decode once before validating and escaping the API path.
	decoded, err := url.PathUnescape(project)
	if err != nil {
		return repositoryLookupResult{problem: "The origin URL does not name a valid forge repository."}
	}
	parts := strings.Split(decoded, "/")
	if len(parts) < 2 || (forge == "github" && len(parts) != 2) {
		return repositoryLookupResult{problem: "The origin URL does not name a valid forge repository."}
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return repositoryLookupResult{problem: "The origin URL does not name a valid forge repository."}
		}
	}
	binary, client, path := "glab", (*forgeapi.Client)(nil), gitlabProjectPath(decoded)
	if forge == "github" {
		binary, path = "gh", "repos/"+url.PathEscape(parts[0])+"/"+url.PathEscape(parts[1])
		client, err = c.forges["github"].(*githubForge).readClient(ctx, host)
	} else {
		client, err = c.gitlabAPI(host)
	}
	var resp *forgeapi.Response
	if err == nil {
		resp, err = client.Do(ctx, forgeapi.Request{Path: path})
	}
	if err != nil {
		return lookupFailure(ctx, binary, host, err, forgeAPIFailureDetail(err))
	}
	var body struct {
		ID json.Number `json:"id"`
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		return repositoryLookupResult{problem: "The forge returned an invalid repository identity."}
	}
	return repositoryIDResult(forge, host, body.ID)
}

// lookupFailure is the result of a forge identity read that failed: a
// caller-safe problem, retryable unless the forge's CLI, whose login the
// transport borrows, is missing or too old (forgeapi.SetupOutdated).
// detail goes to the local log
// only, redacted and bounded; it never carries a response body.
func lookupFailure(ctx context.Context, binary, host string, err error, detail string) repositoryLookupResult {
	problem := fmt.Sprintf("Could not verify repository identity with %s on %s. Check its login and network connection, then retry.", binary, host)
	if ctx.Err() != nil {
		problem = "Repository identity lookup timed out or was cancelled. Retry when the computer is available."
		detail = "timed out"
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		log.Printf("repository identity: lookup with the %s login on %s failed: %s", binary, host, boundLookupDetail(detail))
	}
	// A CLI that is missing or too old for the login handoff stays so until
	// someone installs or updates it; its own sentence says how.
	if setup, ok := errors.AsType[*forgeapi.SetupError](err); ok && (setup.Kind == forgeapi.SetupMissing || setup.Kind == forgeapi.SetupOutdated) {
		return repositoryLookupResult{problem: setup.Message + "."}
	}
	// An explicit forge refusal (e.g. unsupported GHES release below 3.20 or
	// host admission mismatch) is non-retryable and carries its own message.
	if refused, ok := errors.AsType[*ForgeActionError](err); ok && refused.Kind == ForgeErrorRefused {
		return repositoryLookupResult{problem: refused.Message}
	}
	return repositoryLookupResult{problem: problem, retryable: true}
}

// forgeAPIFailureDetail is a transport error for the local log: a status
// error by its method, redacted URL and status, without the body it
// carries.
func forgeAPIFailureDetail(err error) string {
	if status, ok := errors.AsType[*forgeapi.StatusError](err); ok {
		return fmt.Sprintf("%s %s: HTTP %d", status.Method, status.URL, status.Status)
	}
	return err.Error()
}

// repositoryIDResult validates a forge's repository id.
func repositoryIDResult(forge, host string, raw json.Number) repositoryLookupResult {
	id, err := raw.Int64()
	if err != nil || id <= 0 {
		return repositoryLookupResult{problem: "The forge returned no repository ID."}
	}
	return repositoryLookupResult{id: fmt.Sprintf("%s:%s:%d", forge, host, id)}
}

// lookupFailureDetailRunes bounds the failure detail a lookup logs.
const lookupFailureDetailRunes = 300

// boundLookupDetail redacts remote URLs from a failure detail and bounds
// it to lookupFailureDetailRunes.
func boundLookupDetail(detail string) string {
	detail = repoidentity.RedactText(detail)
	if runes := []rune(detail); len(runes) > lookupFailureDetailRunes {
		detail = string(runes[:lookupFailureDetailRunes]) + "..."
	}
	return detail
}

var sshIdentityHost = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

func isSSHRemote(raw string) bool {
	return strings.HasPrefix(raw, "ssh://") || (!strings.Contains(raw, "://") && strings.Contains(raw, ":"))
}

func (c *Core) resolveRepositorySSHHost(ctx context.Context, cwd, raw, host string) (string, error) {
	if !sshIdentityHost.MatchString(host) {
		return "", fmt.Errorf("invalid SSH host")
	}
	args := []string{"-G", "-o", "CanonicalizeHostname=no", "-o", "PermitLocalCommand=no"}
	if strings.HasPrefix(raw, "ssh://") {
		if u, err := url.Parse(raw); err == nil && u.User != nil {
			args = append(args, "-l", u.User.Username())
		}
	} else if at := strings.Index(raw, "@"); at >= 0 {
		args = append(args, "-l", raw[:at])
	}
	args = append(args, host)
	result, err := c.runSpec(commandSpec{ctx: ctx, binary: "ssh", cwd: cwd, args: args})
	if err != nil || result.exitCode != 0 {
		return "", fmt.Errorf("SSH configuration unavailable")
	}
	for _, line := range strings.Split(result.stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "hostname" && sshIdentityHost.MatchString(fields[1]) {
			return strings.ToLower(fields[1]), nil
		}
	}
	return "", fmt.Errorf("SSH configuration contains no hostname")
}
