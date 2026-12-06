package forgeapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"agent-overflow/internal/appimage"
	"agent-overflow/internal/procutil"
)

// The forge ids a Service serves.
const (
	ForgeGitHub = "github"
	ForgeGitLab = "gitlab"
)

// SourceInfo is what a token source learned about a host's login beside
// the token.
type SourceInfo struct {
	// Header is how the token is presented.
	Header AuthHeader
	// APIHost and APIProtocol are glab's per-host api_host and
	// api_protocol, empty when unset. A GitLab REST base is
	// APIProtocol://APIHost/api/v4/, defaulting to https and the host.
	APIHost     string
	APIProtocol string
	// ExpiryLookup marks a GitLab personal access token from glab's
	// config, whose expiry the client asks personal_access_tokens/self
	// for once (expiry.go). An OAuth2 login is refreshed by glab instead.
	ExpiryLookup bool
	// Network is glab's per-host TLS and proxy settings.
	Network HostNetwork
}

// HostNetwork is how glab reaches a host: ca_cert ("Path to a CA
// certificate (PEM) used to verify the GitLab server's TLS
// certificate"), client_cert and client_key (mutual TLS, PEM),
// skip_tls_verify ("Skip TLS certificate verification when talking to
// this host (true/false)") and proxy ("Custom proxy for this host.
// Overrides environment proxy settings when set."), each empty when
// unset. The client's transport follows them (Service.hostClient).
type HostNetwork struct {
	CACert        string
	ClientCert    string
	ClientKey     string
	SkipTLSVerify bool
	Proxy         string
}

// TokenSource reads a host's token. forge is ForgeGitHub or ForgeGitLab;
// host is spelled as PRReference.Host (a port possibly included). It
// returns *SetupError when the login is missing, *TransientError when the
// read failed for another reason, and the caller's context error when the
// caller cancelled. The returned bytes belong to the caller, which zeroes
// them.
type TokenSource interface {
	Token(ctx context.Context, forge, host string) ([]byte, SourceInfo, error)
}

// Process is one handoff command a CLITokenSource runs.
type Process struct {
	Name string
	Args []string
	// Env is appended to the runner's base environment.
	Env []string
}

// ProcessResult is a finished handoff command. A non-zero ExitCode is a
// result, not an error.
type ProcessResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// ProcessRunner runs one handoff command under ctx. It returns an error
// only when the command could not run to an exit status: not found
// (exec.ErrNotFound in the chain), context cancelled or timed out, or
// output over its bound.
type ProcessRunner func(ctx context.Context, p Process) (ProcessResult, error)

// handoffTimeout bounds every handoff command.
const handoffTimeout = 10 * time.Second

// handoffEnv keeps the CLIs non-interactive and their output plain.
var handoffEnv = []string{"GH_PROMPT_DISABLED=1", "GH_DEBUG=", "GLAB_CHECK_UPDATE=false", "GLAB_DEBUG_HTTP=false"}

// maxHandoffOutput bounds what a handoff command may print.
const maxHandoffOutput = 64 << 10

// CLITokenSource reads tokens through the user's own gh and glab logins,
// running the handoff commands listed in
// docs/architecture/forge-transport.md#what-still-runs-a-cli. It keeps no
// state: the Service caches what it returns.
type CLITokenSource struct {
	// Run executes a command; nil uses ExecProcess.
	Run ProcessRunner
}

// Token implements TokenSource. A GitLab OAuth2 login is refreshed
// through `glab api --hostname H version` before every read, the first
// included, so the token read after it is current. Host ports are preserved so
// two authorities on the same DNS name never share credentials; for GitLab, if
// a port-qualified host has no direct login, a bare-host login is used only
// when its configured api_host explicitly matches host.
func (s CLITokenSource) Token(ctx context.Context, forge, host string) ([]byte, SourceInfo, error) {
	u := &url.URL{Host: strings.TrimSpace(host)}
	if u.Hostname() == "" {
		return nil, SourceInfo{}, fmt.Errorf("forgeapi: no host to read a %s token for", forge)
	}
	target := strings.ToLower(u.Host)
	switch forge {
	case ForgeGitHub:
		out, err := s.run(ctx, forge, target, "https", true, "gh", "auth", "token", "--hostname", target)
		if err != nil {
			return nil, SourceInfo{}, err
		}
		defer clear(out.Stdout)
		token, err := handoffToken(forge, bytes.TrimSpace(out.Stdout))
		return token, SourceInfo{Header: AuthBearer}, err
	case ForgeGitLab:
		token, info, err := s.gitlabToken(ctx, target)
		if err == nil {
			return token, info, nil
		}
		bare, port, splitErr := net.SplitHostPort(target)
		if splitErr != nil || port == "" || !isUnauthenticated(err) {
			return nil, SourceInfo{}, err
		}
		if apiHost, cfgErr := s.glabConfigGet(ctx, bare, "api_host"); cfgErr == nil && strings.EqualFold(strings.TrimSpace(apiHost), target) {
			return s.gitlabToken(ctx, bare)
		}
		return nil, SourceInfo{}, err
	}
	return nil, SourceInfo{}, fmt.Errorf("forgeapi: unknown forge %q", forge)
}

func isUnauthenticated(err error) bool {
	var setup *SetupError
	return errors.As(err, &setup) && setup.Kind == SetupUnauthenticated
}

func (s CLITokenSource) glabConfigGet(ctx context.Context, name, key string) (string, error) {
	// Non-secret config reads never need environment tokens; pass an empty
	// scope so env tokens are always scrubbed on metadata lookups.
	out, err := s.run(ctx, ForgeGitLab, "", "", false, "glab", "config", "get", key, "--host", name)
	if err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(out.Stdout)), nil
}

func (s CLITokenSource) gitlabToken(ctx context.Context, name string) ([]byte, SourceInfo, error) {
	config := func(key string) (string, error) {
		return s.glabConfigGet(ctx, name, key)
	}
	oauth2, err := config("is_oauth2")
	if err != nil {
		return nil, SourceInfo{}, err
	}
	info := SourceInfo{Header: AuthPrivateToken, ExpiryLookup: oauth2 != "true"}
	if info.APIHost, err = config("api_host"); err != nil {
		return nil, SourceInfo{}, err
	}
	if info.APIProtocol, err = config("api_protocol"); err != nil {
		return nil, SourceInfo{}, err
	}
	// Scope environment credentials against the resolved API endpoint
	// (api_protocol://api_host, defaulting to https://name) before any
	// credential-capable glab subprocess runs.
	credScheme := strings.ToLower(strings.TrimSpace(info.APIProtocol))
	if credScheme == "" {
		credScheme = "https"
	}
	credHost := strings.TrimSpace(info.APIHost)
	if credHost == "" {
		credHost = name
	}
	if oauth2 == "true" {
		info.Header = AuthBearer
		if _, err := s.run(ctx, ForgeGitLab, credHost, credScheme, false, "glab", "api", "--hostname", name, "version"); err != nil {
			return nil, SourceInfo{}, err
		}
	}
	network := &info.Network
	for _, key := range []struct {
		name string
		into *string
	}{{"ca_cert", &network.CACert}, {"client_cert", &network.ClientCert}, {"client_key", &network.ClientKey}, {"proxy", &network.Proxy}} {
		if *key.into, err = config(key.name); err != nil {
			return nil, SourceInfo{}, err
		}
	}
	skip, err := config("skip_tls_verify")
	if err != nil {
		return nil, SourceInfo{}, err
	}
	network.SkipTLSVerify = strings.EqualFold(skip, "true")
	out, err := s.run(ctx, ForgeGitLab, credHost, credScheme, true, "glab", "config", "get", "token", "--host", name)
	if err != nil {
		return nil, SourceInfo{}, err
	}
	defer clear(out.Stdout)
	if secret := bytes.TrimSpace(out.Stdout); len(secret) > 0 {
		token, err := handoffToken(ForgeGitLab, secret)
		return token, info, err
	}
	// The token lives in the OS keyring. glab prints it on stderr, and
	// exits non-zero when its own API check fails even though it printed
	// the token, so a token line is taken whatever the exit status and
	// this command's output never reaches an error.
	status, err := s.handoff(ctx, ForgeGitLab, credHost, credScheme, "glab", "auth", "status", "--hostname", name, "-t")
	if err != nil {
		return nil, SourceInfo{}, err
	}
	combined := append(append([]byte(nil), status.Stderr...), status.Stdout...)
	defer clear(combined)
	clear(status.Stderr)
	clear(status.Stdout)
	if m := glabStatusToken.FindSubmatch(combined); m != nil {
		token, err := handoffToken(ForgeGitLab, m[1])
		return token, info, err
	}
	if status.ExitCode == 0 || namesMissingLogin(string(combined)) {
		return nil, SourceInfo{}, UnauthenticatedError(ForgeGitLab, fmt.Errorf("glab auth status --hostname %s printed no token", name))
	}
	return nil, SourceInfo{}, &TransientError{Err: fmt.Errorf("glab auth status --hostname %s exited with status %d and printed no token", name, status.ExitCode)}
}

// glabStatusToken finds the token line of `glab auth status -t`, accepting both
// legacy `Token: <tok>` and newer `Token found: <tok> (keyring)` spellings.
var glabStatusToken = regexp.MustCompile(`(?m)Token(?:\s+found)?:\s*([!-~]+)(?:\s+\([^)\r\n]*\))?\s*$`)

func (s CLITokenSource) runner() ProcessRunner {
	if s.Run != nil {
		return s.Run
	}
	return ExecProcess
}

// handoffEnvFor returns the child environment overrides for a handoff command
// targeting host. Enterprise token variables are scrubbed unless the user's
// host selector variable explicitly targets host, preventing gh from handing
// GH_ENTERPRISE_TOKEN to arbitrary *.ghe.com tenants or other hosts and
// preventing glab from handing GITLAB_TOKEN to a different GitLab host.
func handoffEnvFor(forge, host, scheme string) []string {
	env := slices.Clone(handoffEnv)
	targetScheme := strings.ToLower(strings.TrimSpace(scheme))
	if targetScheme == "" {
		targetScheme = "https"
	}
	targetHost := ""
	targetOK := false
	if (targetScheme == "https" || targetScheme == "http") && strings.TrimSpace(host) != "" {
		if !strings.Contains(host, "://") {
			_, targetHost, targetOK = parseHostAuthority(host, false, targetScheme)
		} else {
			var parsedScheme string
			parsedScheme, targetHost, targetOK = parseHostAuthority(host, true, targetScheme)
			targetOK = targetOK && parsedScheme == targetScheme
		}
	}
	switch forge {
	case ForgeGitHub:
		ghScheme, ghHost, ghOK := parseHostAuthority(os.Getenv("GH_HOST"), true, targetScheme)
		schemeMatches := ghScheme == "" || ghScheme == targetScheme
		if !targetOK || targetHost == "github.com" || !ghOK || !schemeMatches || ghHost != targetHost {
			env = append(env, "GH_ENTERPRISE_TOKEN=", "GITHUB_ENTERPRISE_TOKEN=")
		}
	case ForgeGitLab:
		glabScheme, glabHost, set := envGitLabHostEndpoint(os.Getenv, targetScheme)
		if !set {
			glabScheme, glabHost = "", "gitlab.com"
		}
		schemeMatches := glabScheme == "" || glabScheme == targetScheme
		if !targetOK || !schemeMatches || glabHost != targetHost {
			env = append(env, "GITLAB_TOKEN=", "GITLAB_ACCESS_TOKEN=", "OAUTH_TOKEN=")
		}
	}
	return env
}

// handoff runs one handoff command under its deadline. It fails only when
// the command did not reach an exit status.
func (s CLITokenSource) handoff(ctx context.Context, forge, host, scheme, name string, args ...string) (ProcessResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, handoffTimeout)
	defer cancel()
	out, err := s.runner()(runCtx, Process{Name: name, Args: args, Env: handoffEnvFor(forge, host, scheme)})
	if err != nil {
		return ProcessResult{}, classifyRunError(ctx, forge, name+" "+strings.Join(args, " "), err)
	}
	return out, nil
}

// run executes one handoff command and classifies a non-zero exit. secret
// marks a command whose stdout is a token: its output never reaches an
// error.
func (s CLITokenSource) run(ctx context.Context, forge, host, scheme string, secret bool, name string, args ...string) (ProcessResult, error) {
	out, err := s.handoff(ctx, forge, host, scheme, name, args...)
	if err != nil || out.ExitCode == 0 {
		return out, err
	}
	if secret {
		clear(out.Stdout)
	}
	command := name + " " + strings.Join(args, " ")
	stderr := string(bytes.TrimSpace(out.Stderr))
	failure := fmt.Errorf("%s exited with status %d: %s", command, out.ExitCode, boundText(stderr))
	// Checked first: the usage an old gh prints beside it can name the
	// login command.
	if name == "gh" && ghLacksAuthToken.MatchString(stderr) {
		return ProcessResult{}, OutdatedCLIError(failure)
	}
	if namesMissingLogin(stderr) {
		return ProcessResult{}, UnauthenticatedError(forge, failure)
	}
	return ProcessResult{}, &TransientError{Err: failure}
}

// classifyRunError maps a command that did not reach an exit status. ctx
// is the caller's: its cancellation is returned as is, while the handoff
// deadline is a transient failure.
func classifyRunError(ctx context.Context, forge, command string, err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return MissingCLIError(forge, err)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", command, ctx.Err())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &TransientError{Err: fmt.Errorf("%s timed out after %s", command, handoffTimeout)}
	}
	return &TransientError{Err: fmt.Errorf("%s: %w", command, err)}
}

// missingLogin matches the stderr of a CLI that has no usable login for
// the host: gh's "no oauth token found for H" and its "gh auth login"
// hint, glab's "has not been authenticated", its "glab auth login" hint
// and a refresh glab's API answered 401 Unauthorized.
var missingLogin = regexp.MustCompile(`(?i)auth login|not logged in|not been authenticated|no (oauth )?token|unauthorized`)

func namesMissingLogin(stderr string) bool { return missingLogin.MatchString(stderr) }

// ghLacksAuthToken matches the stderr of a gh older than 2.17.0 asked
// for `gh auth token`: cobra's `unknown command "token" for "gh auth"`.
var ghLacksAuthToken = regexp.MustCompile(`unknown command "token" for "gh auth"`)

// handoffToken validates a printed token: one line of printable ASCII
// with no spaces, so it can never split a header. An empty one is no
// login.
func handoffToken(forge string, secret []byte) ([]byte, error) {
	if len(secret) == 0 {
		return nil, UnauthenticatedError(forge, errors.New("the CLI printed no token"))
	}
	for _, c := range secret {
		if c < '!' || c > '~' {
			return nil, &TransientError{Err: errors.New("the CLI printed a token with characters a header cannot carry")}
		}
	}
	return append([]byte(nil), secret...), nil
}

func boundText(s string) string {
	const limit = 512
	if len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}

// ExecProcess is the production ProcessRunner: the named binary on PATH,
// with the scrubbed process environment plus p.Env. It is the only place
// this package starts a process.
func ExecProcess(ctx context.Context, p Process) (ProcessResult, error) {
	path, err := exec.LookPath(p.Name)
	if err != nil {
		return ProcessResult{}, err
	}
	cmd := exec.CommandContext(ctx, path, p.Args...)
	cmd.Args[0] = p.Name
	cmd.Env = append(appimage.Scrub(os.Environ()), p.Env...)
	stdout := &boundedBuffer{limit: maxHandoffOutput}
	stderr := &boundedBuffer{limit: maxHandoffOutput}
	err = procutil.RunDrained(ctx, cmd, stdout, stderr, 2*time.Second)
	wipe := func() {
		clear(stdout.buf.Bytes())
		clear(stderr.buf.Bytes())
	}
	if ctx.Err() != nil {
		wipe()
		return ProcessResult{}, ctx.Err()
	}
	if stdout.over || stderr.over {
		wipe()
		return ProcessResult{}, fmt.Errorf("%s printed more than %d bytes", p.Name, maxHandoffOutput)
	}
	result := ProcessResult{Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes()}
	if err == nil {
		return result, nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	wipe()
	return ProcessResult{}, err
}

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); len(p) > room {
		b.over = true
		b.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return b.buf.Write(p)
}
