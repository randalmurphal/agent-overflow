package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/forgeapi"
)

// CloneTimeout bounds one repository clone: the transfer and the checkout.
const CloneTimeout = 10 * time.Minute

// Why a repository could not be resolved or cloned on this computer. The
// codes are stable: callers report them per repository.
const (
	CloneNoIdentity       = "no_identity"
	CloneUnsupportedForge = "unsupported_forge"
	CloneForgeNotSignedIn = "forge_not_signed_in"
	CloneNotFound         = "not_found"
	CloneForgeUnavailable = "forge_unavailable"
	CloneFailed           = "clone_failed"
	// CloneAddressRewritten is a clone this computer's git configuration
	// would fetch from another address than the verified one.
	CloneAddressRewritten = "address_rewritten"
)

// CloneRefusal is a repository this computer cannot resolve or clone. Message
// is a sentence for the person with its remedy; it never carries a URL.
type CloneRefusal struct {
	Reason  string
	Message string
}

func (e *CloneRefusal) Error() string { return e.Message }

// CloneSource is a repository resolved through this computer's own forge
// login from a verified repository ID. Its clone URL is built here, from the
// verified host and the path the forge answered, and never leaves this
// computer.
type CloneSource struct {
	RepositoryID string
	Forge        string
	Host         string
	// Path is the forge's path of the repository ("owner/repo",
	// "group/sub/repo").
	Path string
	// Name is the last segment of Path, the default checkout directory.
	Name string
	url  string
}

// cloneSegmentLimit and cloneSegmentChars bound one segment of a forge
// repository path. GitHub and GitLab paths use only these characters.
const (
	cloneSegmentLimit = 100
	clonePathSegments = 20
)

var cloneSegmentChars = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ParseRepositoryID splits a verified repository ID, "forge:host:id", into
// its forge, canonical host authority (which may carry a port) and positive
// numeric id.
func ParseRepositoryID(id string) (forge, host string, number int64, ok bool) {
	first := strings.Index(id, ":")
	last := strings.LastIndex(id, ":")
	if first <= 0 || last <= first+1 || last == len(id)-1 {
		return "", "", 0, false
	}
	forge, host = id[:first], id[first+1:last]
	digits := id[last+1:]
	for _, r := range digits {
		if r < '0' || r > '9' {
			return "", "", 0, false
		}
	}
	number, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || number <= 0 || strconv.FormatInt(number, 10) != digits {
		return "", "", 0, false
	}
	canonical, valid := forgeapi.NormalizeHostAuthority(host, false)
	if !valid || canonical != host {
		return "", "", 0, false
	}
	return forge, host, number, true
}

// validClonePath reports whether path is a forge repository path of plain
// segments: no empty, "." or ".." segment, none starting with "-", and only
// the characters forges allow. GitHub paths are exactly owner/repo.
func validClonePath(forge, path string) bool {
	segments := strings.Split(path, "/")
	if len(segments) < 2 || len(segments) > clonePathSegments || (forge == forgeapi.ForgeGitHub && len(segments) != 2) {
		return false
	}
	for _, s := range segments {
		if s == "." || s == ".." || strings.HasPrefix(s, "-") || len(s) > cloneSegmentLimit || !cloneSegmentChars.MatchString(s) {
			return false
		}
	}
	return true
}

// cloneURL builds the HTTPS clone URL of path on host and checks it at the
// Git boundary: scheme https, the host exactly the verified one, the path
// exactly the forge's with ".git", no user, query or fragment.
func cloneURL(forge, host, path string) (string, error) {
	if !validClonePath(forge, path) {
		return "", fmt.Errorf("the forge answered an invalid repository path")
	}
	u := url.URL{Scheme: "https", Host: host, Path: "/" + path + ".git"}
	built := u.String()
	parsed, err := url.Parse(built)
	if err != nil || parsed.Scheme != "https" || parsed.Host != host || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "/"+path+".git" {
		return "", fmt.Errorf("the repository's clone URL did not validate")
	}
	return built, nil
}

// ResolveCloneSource resolves a verified repository ID through this
// computer's forge login: the host must be one this computer admits for
// that forge (built-in, or configured in gh or glab), and the forge must
// answer the repository by its numeric ID to the signed-in account. Only the
// repository's path is read from the answer, and its id must be the one
// asked for.
func (c *Core) ResolveCloneSource(ctx context.Context, repositoryID string) (CloneSource, error) {
	forge, host, number, ok := ParseRepositoryID(repositoryID)
	if !ok {
		return CloneSource{}, &CloneRefusal{Reason: CloneNoIdentity, Message: "The repository has no verified identity to clone it by."}
	}
	if forge != forgeapi.ForgeGitHub && forge != forgeapi.ForgeGitLab {
		return CloneSource{}, &CloneRefusal{Reason: CloneUnsupportedForge, Message: "Only GitHub and GitLab repositories can be cloned by identity. Clone it yourself and pick the existing checkout."}
	}
	labels := forgeLabels(forge)
	var (
		client *forgeapi.Client
		err    error
		path   string
	)
	if forge == forgeapi.ForgeGitHub {
		path = "repositories/" + strconv.FormatInt(number, 10)
		var github *githubForge
		github, ok = c.forges[forgeapi.ForgeGitHub].(*githubForge)
		if !ok {
			return CloneSource{}, &CloneRefusal{Reason: CloneForgeUnavailable, Message: "GitHub is not available on this computer."}
		}
		client, err = github.readClient(ctx, host)
	} else {
		path = "projects/" + strconv.FormatInt(number, 10)
		client, err = c.gitlabAPI(host)
	}
	var resp *forgeapi.Response
	if err == nil {
		resp, err = client.Do(ctx, forgeapi.Request{Path: path})
	}
	if err != nil {
		return CloneSource{}, cloneLookupRefusal(ctx, labels, host, err)
	}
	var body struct {
		ID                json.Number `json:"id"`
		FullName          string      `json:"full_name"`
		PathWithNamespace string      `json:"path_with_namespace"`
	}
	if err := json.Unmarshal(resp.Body, &body); err != nil {
		return CloneSource{}, &CloneRefusal{Reason: CloneForgeUnavailable, Message: fmt.Sprintf("%s returned an invalid repository answer.", labels.host(host))}
	}
	if answered, err := body.ID.Int64(); err != nil || answered != number {
		return CloneSource{}, &CloneRefusal{Reason: CloneForgeUnavailable, Message: fmt.Sprintf("%s answered a different repository than the one asked for.", labels.host(host))}
	}
	project := body.FullName
	if forge == forgeapi.ForgeGitLab {
		project = body.PathWithNamespace
	}
	built, err := cloneURL(forge, host, project)
	if err != nil {
		return CloneSource{}, &CloneRefusal{Reason: CloneForgeUnavailable, Message: fmt.Sprintf("%s answered a repository path this computer will not clone.", labels.host(host))}
	}
	return CloneSource{RepositoryID: repositoryID, Forge: forge, Host: host, Path: project, Name: project[strings.LastIndex(project, "/")+1:], url: built}, nil
}

// cloneLookupRefusal is a failed by-ID read as a refusal with its remedy. The
// forge's answer body and URL never reach it; a transport failure logs one
// redacted line on this computer.
func cloneLookupRefusal(ctx context.Context, labels forgeLabelSet, host string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	signIn := fmt.Sprintf("Sign in to %s on this computer with an account that can read it (`%s auth login --hostname %s`), then refresh installed tools and try again, or choose an existing checkout.", host, labels.binary, hostWithoutPort(host))
	if refused, ok := errors.AsType[*ForgeActionError](err); ok && refused.Kind == ForgeErrorRefused {
		return &CloneRefusal{Reason: CloneForgeNotSignedIn, Message: refused.Message}
	}
	if setup, ok := errors.AsType[*forgeapi.SetupError](err); ok {
		return &CloneRefusal{Reason: CloneForgeNotSignedIn, Message: setup.Message + ". " + signIn}
	}
	if status, ok := errors.AsType[*forgeapi.StatusError](err); ok {
		switch status.Status {
		case 401, 403, 404:
			return &CloneRefusal{Reason: CloneNotFound, Message: fmt.Sprintf("%s did not show this repository to the account signed in here. It may be private or deleted. %s", labels.host(host), signIn)}
		}
	}
	log.Printf("clone: repository lookup with the %s login on %s failed: %s", labels.binary, host, boundLookupDetail(forgeAPIFailureDetail(err)))
	return &CloneRefusal{Reason: CloneForgeUnavailable, Message: fmt.Sprintf("Could not reach %s to look the repository up. Check this computer's network connection, then retry.", labels.host(host))}
}

// isolatedCloneOrigins maps a forge project path (lowercase) to a local bare
// repository on an isolated Core. An isolated boot has no network: its clones
// are served from the bare origin repositories the harness created, after
// the same resolution and URL validation a real clone passes.
type isolatedCloneOrigins struct {
	mu      sync.Mutex
	origins map[string]string
}

// AddIsolatedCloneOrigin serves clones of the forge project path from the
// local bare repository dir on an isolated Core (HarnessForgeOrigin). It
// does nothing on a desktop Core.
func (c *Core) AddIsolatedCloneOrigin(project, dir string) {
	if !c.forgeCLIs.isolated {
		return
	}
	c.cloneOrigins.mu.Lock()
	defer c.cloneOrigins.mu.Unlock()
	if c.cloneOrigins.origins == nil {
		c.cloneOrigins.origins = map[string]string{}
	}
	c.cloneOrigins.origins[strings.ToLower(project)] = dir
}

// cloneTransport is what one clone fetches from and the only protocol it
// may use. A desktop Core fetches the validated HTTPS URL; an isolated Core
// fetches its harness origin's local bare repository.
type cloneTransport struct {
	from     string
	protocol string
	local    bool
}

func (c *Core) cloneTransportFor(src CloneSource) (cloneTransport, error) {
	if !c.forgeCLIs.isolated {
		return cloneTransport{from: src.url, protocol: "https"}, nil
	}
	c.cloneOrigins.mu.Lock()
	dir := c.cloneOrigins.origins[strings.ToLower(src.Path)]
	c.cloneOrigins.mu.Unlock()
	if dir == "" {
		return cloneTransport{}, &CloneRefusal{Reason: CloneFailed, Message: fmt.Sprintf("This isolated boot has no origin repository for %s.", src.Path)}
	}
	return cloneTransport{from: dir, protocol: "file", local: true}, nil
}

// cloneConfig is the configuration on the command line of every git command
// of one clone, applied to that command only:
//
//   - url.<from>.insteadOf=<from> maps the verified address to itself. Git
//     rewrites an address by the longest matching insteadOf value, and this
//     one is the whole address, so no shorter url.<base>.insteadOf rule in
//     the user's configuration (an HTTPS mirror, an SSH alias) moves the
//     clone. A rule of the same length can still win, which cloneAddress
//     refuses. The rest of the user's configuration, credential helpers
//     (`gh auth setup-git`), proxy and certificates included, still applies.
//   - core.hooksPath=/dev/null runs no hook, neither the user's global hooks
//     directory nor any other; a clone brings no hooks of the source's.
//   - submodule.recurse=false fetches no submodule.
//   - http.followRedirects=false keeps the transfer on the verified host.
//     Git reads http.<url>.* by the most specific matching URL, so the same
//     setting is also given for the host and for the whole address: no
//     http.<url>.followRedirects=true in the user's configuration can be
//     more specific than the address itself, and the command line's value
//     wins a tie.
func cloneConfig(from string) []string {
	config := []string{
		"-c", "url." + from + ".insteadOf=" + from,
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "submodule.recurse=false",
		"-c", "http.followRedirects=false",
	}
	if u, err := url.Parse(from); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
		config = append(config,
			"-c", "http."+u.Scheme+"://"+u.Host+"/.followRedirects=false",
			"-c", "http."+from+".followRedirects=false",
		)
	}
	return config
}

// cloneArgs is the argv of one clone into dir: cloneConfig, then a clone
// that copies no template directory (--template=, init.templateDir
// included) and fetches no submodule. GIT_ALLOW_PROTOCOL (cloneEnv) limits
// the transports git may use, for the address as given and after any
// rewrite.
func cloneArgs(from, dir string, local bool) []string {
	args := append(cloneConfig(from), "clone", "--quiet", "--no-recurse-submodules", "--template=")
	if local {
		// Copy the objects rather than hard-link them out of the origin.
		args = append(args, "--no-local")
	}
	return append(args, "--", from, dir)
}

func cloneEnv(protocol string) []string {
	return append(slices.Clone(localeCEnv), "GIT_ALLOW_PROTOCOL="+protocol)
}

// CloneRepository clones src into dir, which must not exist yet; git creates
// it. The command never prompts for credentials (gitenv), uses only the
// transport cloneTransportFor allows, runs no hook, copies no template and
// fetches no submodule. Its errors carry git's redacted stderr, never the
// URL. On an isolated Core the clone's origin is then set to the canonical
// URL, as a real clone leaves it, so identity reads see the forge's own.
func (c *Core) CloneRepository(ctx context.Context, src CloneSource, dir string) error {
	if src.url == "" {
		return &CloneRefusal{Reason: CloneFailed, Message: "The repository was not resolved on this computer."}
	}
	transport, err := c.cloneTransportFor(src)
	if err != nil {
		return err
	}
	if err := c.cloneFrom(ctx, transport, dir, src.Path, src.Host); err != nil {
		return err
	}
	if !transport.local {
		return nil
	}
	result, err := c.runSpec(commandSpec{ctx: ctx, binary: "git", cwd: dir, extraEnv: localeCEnv, args: []string{"remote", "set-url", "origin", src.url}})
	if err != nil || result.exitCode != 0 {
		return &CloneRefusal{Reason: CloneFailed, Message: fmt.Sprintf("Could not set the origin of the clone of %s.", src.Path)}
	}
	return nil
}

// cloneAddress asks git, under the clone's own configuration, which address
// it would fetch from, and refuses when that is not the verified one: a
// url.<base>.insteadOf rule cloneConfig could not override would move the
// clone to another place.
func (c *Core) cloneAddress(ctx context.Context, transport cloneTransport, path string) error {
	args := append(cloneConfig(transport.from), "ls-remote", "--get-url", "--", transport.from)
	result, err := c.runSpec(commandSpec{ctx: ctx, binary: "git", extraEnv: cloneEnv(transport.protocol), args: args})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil || result.exitCode != 0 {
		return &CloneRefusal{Reason: CloneFailed, Message: fmt.Sprintf("Could not run git to check where %s would be cloned from.", path)}
	}
	if strings.TrimSpace(result.stdout) != transport.from {
		return &CloneRefusal{Reason: CloneAddressRewritten, Message: fmt.Sprintf("This computer's git configuration rewrites the address of %s (a url.insteadOf rule), so it was not cloned. Remove the rule, or clone it yourself and choose the existing checkout.", path)}
	}
	return nil
}

// cloneFrom runs the clone itself, after cloneAddress. path and host name
// the repository in messages.
func (c *Core) cloneFrom(ctx context.Context, transport cloneTransport, dir, path, host string) error {
	if err := c.cloneAddress(ctx, transport, path); err != nil {
		return err
	}
	result, err := c.runSpec(commandSpec{
		ctx:      ctx,
		binary:   "git",
		timeout:  CloneTimeout,
		extraEnv: cloneEnv(transport.protocol),
		args:     cloneArgs(transport.from, dir, transport.local),
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		if _, stopped := errors.AsType[*commandStoppedError](err); stopped {
			return &CloneRefusal{Reason: CloneFailed, Message: fmt.Sprintf("Cloning %s took longer than %s, so it was stopped.", path, CloneTimeout)}
		}
		return &CloneRefusal{Reason: CloneFailed, Message: fmt.Sprintf("Could not run git to clone %s.", path)}
	}
	if result.exitCode == 0 {
		return nil
	}
	stderr := strings.TrimSpace(result.stderr)
	if cloneNeedsCredentials(stderr) {
		return &CloneRefusal{Reason: CloneForgeNotSignedIn, Message: fmt.Sprintf("Git on this computer has no credentials for %s. Set up git sign-in for it (`gh auth setup-git` or glab's credential helper), then refresh installed tools and try again, or clone it yourself and choose the existing checkout.", host)}
	}
	detail := boundLookupDetail(firstLine(stderr))
	if detail == "" {
		detail = fmt.Sprintf("git exited with status %d", result.exitCode)
	}
	return &CloneRefusal{Reason: CloneFailed, Message: fmt.Sprintf("Could not clone %s: %s", path, detail)}
}

// cloneNeedsCredentials reports git's answers for a transfer that needed
// credentials this computer's git could not supply without a prompt.
func cloneNeedsCredentials(stderr string) bool {
	lower := strings.ToLower(stderr)
	for _, sign := range []string{"terminal prompts disabled", "could not read username", "could not read password", "authentication failed"} {
		if strings.Contains(lower, sign) {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// CheckoutRoot answers the top level of the working tree dir is in, and
// false when dir is in no repository. A folder inside a checkout answers the
// checkout's top level, not itself.
func (c *Core) CheckoutRoot(ctx context.Context, dir string) (string, bool, error) {
	return c.revParsePathContext(ctx, dir, "--show-toplevel")
}
