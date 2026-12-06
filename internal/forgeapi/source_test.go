package forgeapi

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRunner answers handoff commands from a table keyed by the joined
// argv and records every call.
type fakeRunner struct {
	mu      sync.Mutex
	answers map[string]fakeAnswer
	calls   []Process
	block   bool
}

type fakeAnswer struct {
	result ProcessResult
	err    error
}

func (f *fakeRunner) run(ctx context.Context, p Process) (ProcessResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, p)
	answer, ok := f.answers[p.Name+" "+strings.Join(p.Args, " ")]
	block := f.block
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return ProcessResult{}, ctx.Err()
	}
	if !ok {
		return ProcessResult{}, fmt.Errorf("fake runner: unexpected %s %v", p.Name, p.Args)
	}
	return answer.result, answer.err
}

func (f *fakeRunner) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.calls))
	for _, call := range f.calls {
		out = append(out, call.Name+" "+strings.Join(call.Args, " "))
	}
	return out
}

func ok(stdout string) fakeAnswer { return fakeAnswer{result: ProcessResult{Stdout: []byte(stdout)}} }

func exit(code int, stderr string) fakeAnswer {
	return fakeAnswer{result: ProcessResult{Stderr: []byte(stderr), ExitCode: code}}
}

func gitlabConfig(oauth2, apiHost, apiProtocol, token string) map[string]fakeAnswer {
	answers := map[string]fakeAnswer{
		"glab config get is_oauth2 --host gl.example":    ok(oauth2 + "\n"),
		"glab config get api_host --host gl.example":     ok(apiHost + "\n"),
		"glab config get api_protocol --host gl.example": ok(apiProtocol + "\n"),
		"glab config get token --host gl.example":        ok(token + "\n"),
	}
	for _, key := range []string{"ca_cert", "client_cert", "client_key", "proxy", "skip_tls_verify"} {
		answers["glab config get "+key+" --host gl.example"] = ok("\n")
	}
	return answers
}

func TestCLITokenSourceReadsEachLoginKind(t *testing.T) {
	t.Parallel()
	t.Run("gh preserves explicit authority and distinguishes two ports", func(t *testing.T) {
		runner := &fakeRunner{answers: map[string]fakeAnswer{
			"gh auth token --hostname ghe.example":      ok("tok-default\n"),
			"gh auth token --hostname ghe.example:8443": ok("tok-8443\n"),
		}}
		tok1, info1, err := CLITokenSource{Run: runner.run}.Token(t.Context(), ForgeGitHub, "ghe.example")
		if err != nil || string(tok1) != "tok-default" || info1.Header != AuthBearer {
			t.Fatalf("default Token = %q, %+v, %v", tok1, info1, err)
		}
		tok2, info2, err := CLITokenSource{Run: runner.run}.Token(t.Context(), ForgeGitHub, "ghe.example:8443")
		if err != nil || string(tok2) != "tok-8443" || info2.Header != AuthBearer {
			t.Fatalf("port Token = %q, %+v, %v", tok2, info2, err)
		}
		for _, call := range runner.calls {
			for _, want := range handoffEnv {
				if !slices.Contains(call.Env, want) {
					t.Fatalf("%v ran without %s", call.Args, want)
				}
			}
		}
	})
	t.Run("glab keeps port-qualified logins distinct and supports same-host api_host fallback", func(t *testing.T) {
		answers := gitlabConfig("", "", "", "tok-default")
		for _, key := range []string{"is_oauth2", "api_host", "api_protocol", "ca_cert", "client_cert", "client_key", "proxy", "skip_tls_verify"} {
			answers["glab config get "+key+" --host gl.example:8443"] = ok("\n")
		}
		answers["glab config get token --host gl.example:8443"] = ok("tok-8443\n")
		// Split config: gl-split.example has api_host gl-split.example:3443.
		for _, key := range []string{"is_oauth2", "api_host", "api_protocol", "ca_cert", "client_cert", "client_key", "proxy", "skip_tls_verify", "token"} {
			answers["glab config get "+key+" --host gl-split.example:3443"] = ok("\n")
			answers["glab config get "+key+" --host gl-split.example"] = ok("\n")
		}
		answers["glab auth status --hostname gl-split.example:3443 -t"] = exit(1, "no token found")
		answers["glab config get api_host --host gl-split.example"] = ok("gl-split.example:3443\n")
		answers["glab config get token --host gl-split.example"] = ok("tok-split\n")
		// Unmatched port on gl.example (whose api_host is empty) must NOT fall back to tok-default.
		for _, key := range []string{"is_oauth2", "api_host", "api_protocol", "ca_cert", "client_cert", "client_key", "proxy", "skip_tls_verify", "token"} {
			answers["glab config get "+key+" --host gl.example:9999"] = ok("\n")
		}
		answers["glab auth status --hostname gl.example:9999 -t"] = exit(1, "no token found")

		runner := &fakeRunner{answers: answers}
		src := CLITokenSource{Run: runner.run}
		tokDefault, _, err := src.Token(t.Context(), ForgeGitLab, "gl.example")
		if err != nil || string(tokDefault) != "tok-default" {
			t.Fatalf("gl.example = %q, %v", tokDefault, err)
		}
		tok8443, _, err := src.Token(t.Context(), ForgeGitLab, "gl.example:8443")
		if err != nil || string(tok8443) != "tok-8443" {
			t.Fatalf("gl.example:8443 = %q, %v", tok8443, err)
		}
		tokSplit, infoSplit, err := src.Token(t.Context(), ForgeGitLab, "gl-split.example:3443")
		if err != nil || string(tokSplit) != "tok-split" || infoSplit.APIHost != "gl-split.example:3443" {
			t.Fatalf("gl-split.example:3443 = %q, %+v, %v", tokSplit, infoSplit, err)
		}
		if _, _, err := src.Token(t.Context(), ForgeGitLab, "gl.example:9999"); !isUnauthenticated(err) {
			t.Fatalf("unmatched port gl.example:9999 = %v, want unauthenticated", err)
		}
	})
	t.Run("glab personal token with api_host", func(t *testing.T) {
		runner := &fakeRunner{answers: gitlabConfig("", "api.gl.example:8080", "http", "glpat-fake.token-1")}
		token, info, err := CLITokenSource{Run: runner.run}.Token(t.Context(), ForgeGitLab, "gl.example")
		if err != nil || string(token) != "glpat-fake.token-1" {
			t.Fatalf("Token = %q, %v", token, err)
		}
		if info.Header != AuthPrivateToken || info.APIHost != "api.gl.example:8080" || info.APIProtocol != "http" {
			t.Fatalf("info = %+v", info)
		}
		if slices.Contains(runner.commands(), "glab api --hostname gl.example version") {
			t.Fatal("a personal token was refreshed through glab api")
		}
	})
	t.Run("glab per-host TLS and proxy settings", func(t *testing.T) {
		answers := gitlabConfig("", "", "", testSecret)
		answers["glab config get ca_cert --host gl.example"] = ok("/etc/gl/ca.pem\n")
		answers["glab config get client_cert --host gl.example"] = ok("/etc/gl/me.crt\n")
		answers["glab config get client_key --host gl.example"] = ok("/etc/gl/me.key\n")
		answers["glab config get proxy --host gl.example"] = ok("http://proxy.example:3128\n")
		answers["glab config get skip_tls_verify --host gl.example"] = ok("true\n")
		runner := &fakeRunner{answers: answers}
		_, info, err := CLITokenSource{Run: runner.run}.Token(t.Context(), ForgeGitLab, "gl.example")
		want := HostNetwork{CACert: "/etc/gl/ca.pem", ClientCert: "/etc/gl/me.crt", ClientKey: "/etc/gl/me.key", SkipTLSVerify: true, Proxy: "http://proxy.example:3128"}
		if err != nil || info.Network != want {
			t.Fatalf("Network = %+v, %v, want %+v", info.Network, err, want)
		}
	})
	t.Run("glab OAuth2 refreshes before the read and sends Bearer", func(t *testing.T) {
		answers := gitlabConfig("true", "", "", testSecret)
		answers["glab api --hostname gl.example version"] = ok(`{"version":"17"}`)
		runner := &fakeRunner{answers: answers}
		_, info, err := CLITokenSource{Run: runner.run}.Token(t.Context(), ForgeGitLab, "gl.example")
		if err != nil || info.Header != AuthBearer {
			t.Fatalf("info = %+v, err %v", info, err)
		}
		cmds := runner.commands()
		refresh := slices.Index(cmds, "glab api --hostname gl.example version")
		read := slices.Index(cmds, "glab config get token --host gl.example")
		if refresh < 0 || read < refresh {
			t.Fatalf("commands = %v, want the refresh before the token read", cmds)
		}
	})
	t.Run("glab keyring token from auth status, even on a failed exit", func(t *testing.T) {
		for _, line := range []string{
			"  ✓ Token: " + testSecret + "\n",
			"  ✓ Token found: " + testSecret + "\n",
			"  ✓ Token found: " + testSecret + " (keyring)\n",
		} {
			answers := gitlabConfig("", "", "", "")
			answers["glab auth status --hostname gl.example -t"] = exit(1, "gl.example\n  ✓ Logged in to gl.example as someone\n  x API check failed\n"+line)
			runner := &fakeRunner{answers: answers}
			token, _, err := CLITokenSource{Run: runner.run}.Token(t.Context(), ForgeGitLab, "gl.example")
			if err != nil || string(token) != testSecret {
				t.Fatalf("line %q: Token = %q, %v", line, token, err)
			}
		}
	})
}

func TestCLITokenSourceClassifiesFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		forge   string
		answers map[string]fakeAnswer
		block   bool
		kind    string // SetupError kind, or "transient"
	}{
		{name: "gh missing", forge: ForgeGitHub, answers: map[string]fakeAnswer{"gh auth token --hostname github.com": {err: &exec.Error{Name: "gh", Err: exec.ErrNotFound}}}, kind: SetupMissing},
		{name: "gh no oauth token", forge: ForgeGitHub, answers: map[string]fakeAnswer{"gh auth token --hostname github.com": exit(1, "no oauth token found for github.com")}, kind: SetupUnauthenticated},
		{name: "gh not logged in hint", forge: ForgeGitHub, answers: map[string]fakeAnswer{"gh auth token --hostname github.com": exit(4, "To get started with GitHub CLI, please run:  gh auth login")}, kind: SetupUnauthenticated},
		{name: "gh empty token", forge: ForgeGitHub, answers: map[string]fakeAnswer{"gh auth token --hostname github.com": ok("\n")}, kind: SetupUnauthenticated},
		{name: "gh locked keyring is transient", forge: ForgeGitHub, answers: map[string]fakeAnswer{"gh auth token --hostname github.com": exit(1, "failed to read from keyring: the keyring is locked")}, kind: "transient"},
		{name: "gh timeout is transient", forge: ForgeGitHub, block: true, kind: "transient"},
		{name: "gh token with a space is refused", forge: ForgeGitHub, answers: map[string]fakeAnswer{"gh auth token --hostname github.com": ok("two words\n")}, kind: "transient"},
		{name: "glab missing", forge: ForgeGitLab, answers: map[string]fakeAnswer{"glab config get is_oauth2 --host gitlab.com": {err: fmt.Errorf("exec: %w", exec.ErrNotFound)}}, kind: SetupMissing},
		{name: "glab not authenticated", forge: ForgeGitLab, answers: func() map[string]fakeAnswer {
			a := map[string]fakeAnswer{}
			for k, v := range gitlabConfig("", "", "", "") {
				a[strings.ReplaceAll(k, "gl.example", "gitlab.com")] = v
			}
			a["glab auth status --hostname gitlab.com -t"] = exit(1, "x gitlab.com has not been authenticated with glab. Run `glab auth login --hostname gitlab.com`")
			return a
		}(), kind: SetupUnauthenticated},
		{name: "glab OAuth2 refresh refused", forge: ForgeGitLab, answers: map[string]fakeAnswer{
			"glab config get is_oauth2 --host gitlab.com":    ok("true"),
			"glab config get api_host --host gitlab.com":     ok(""),
			"glab config get api_protocol --host gitlab.com": ok(""),
			"glab api --hostname gitlab.com version":         exit(1, "glab: 401 Unauthorized (HTTP 401)"),
		}, kind: SetupUnauthenticated},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := &fakeRunner{answers: tc.answers, block: tc.block}
			host := "github.com"
			if tc.forge == ForgeGitLab {
				host = "gitlab.com"
			}
			ctx := t.Context()
			if tc.block {
				// The handoff's own 10s deadline is what fires in
				// production; a shorter caller deadline exercises the
				// same path without the wait.
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
			}
			_, _, err := CLITokenSource{Run: runner.run}.Token(ctx, tc.forge, host)
			if tc.block {
				if err == nil || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("err = %v, want the deadline", err)
				}
				return
			}
			var setup *SetupError
			switch {
			case tc.kind == "transient":
				var transient *TransientError
				if !errors.As(err, &transient) {
					t.Fatalf("err = %T %v, want *TransientError", err, err)
				}
			case !errors.As(err, &setup) || setup.Kind != tc.kind || setup.Forge != tc.forge:
				t.Fatalf("err = %T %v, want *SetupError{Kind: %s}", err, err, tc.kind)
			}
		})
	}
}

func TestHandoffDeadlineIsTransient(t *testing.T) {
	t.Parallel()
	err := classifyRunError(t.Context(), ForgeGitHub, "gh auth token", context.DeadlineExceeded)
	var transient *TransientError
	if !errors.As(err, &transient) || !strings.Contains(err.Error(), "timed out after 10s") {
		t.Fatalf("err = %v, want a transient timeout", err)
	}
}

func TestHandoffOutputNeverReachesAnError(t *testing.T) {
	t.Parallel()
	answers := map[string]fakeAnswer{
		"glab config get is_oauth2 --host gitlab.com":    ok(""),
		"glab config get api_host --host gitlab.com":     ok(""),
		"glab config get api_protocol --host gitlab.com": ok(""),
		"glab config get token --host gitlab.com":        exit(3, "keyring daemon crashed"),
	}
	for _, key := range []string{"ca_cert", "client_cert", "client_key", "proxy", "skip_tls_verify"} {
		answers["glab config get "+key+" --host gitlab.com"] = ok("")
	}
	runner := &fakeRunner{answers: answers}
	_, _, err := CLITokenSource{Run: runner.run}.Token(t.Context(), ForgeGitLab, "gitlab.com")
	if err == nil {
		t.Fatal("want an error")
	}
	// auth status prints the token and exits non-zero with a message that
	// names no login; neither the token nor that output may surface.
	answers = gitlabConfig("", "", "", "")
	answers["glab auth status --hostname gl.example -t"] = exit(1, "Token: "+"bad token with spaces "+testSecret)
	runner = &fakeRunner{answers: answers}
	_, _, err = CLITokenSource{Run: runner.run}.Token(t.Context(), ForgeGitLab, "gl.example")
	if err == nil || strings.Contains(err.Error(), testSecret) {
		t.Fatalf("err = %v leaked the auth status output", err)
	}
}

// A gh older than 2.17.0 has no `gh auth token`: it prints its usage
// beside "unknown command", which can name the login command, and exits
// 1. That is a CLI to update, not a login to fix or a network to retry.
func TestCLITokenSourceReportsAGhWithoutAuthToken(t *testing.T) {
	t.Parallel()
	stderr := "unknown command \"token\" for \"gh auth\"\n\nUsage:  gh auth <command> [flags]\n\nAvailable commands:\n  login\n  logout\n  refresh\n  status\n\nRun 'gh auth login' to authenticate.\n"
	runner := &fakeRunner{answers: map[string]fakeAnswer{"gh auth token --hostname github.com": exit(1, stderr)}}
	_, _, err := CLITokenSource{Run: runner.run}.Token(t.Context(), ForgeGitHub, "github.com")
	setup, ok := errors.AsType[*SetupError](err)
	if !ok || setup.Kind != SetupOutdated || setup.Binary != "gh" || !strings.Contains(setup.Message, "2.17.0") {
		t.Fatalf("Token error = %#v, want a SetupError of kind %q naming gh 2.17.0", err, SetupOutdated)
	}
	if !WriteNotApplied(err) {
		t.Fatal("a token that was never read sent nothing, so a write it stopped was not applied")
	}
}

func TestCLITokenSourceScopesEnvironmentTokensToSelectedHost(t *testing.T) {
	t.Run("gh scrubs enterprise token vars unless GH_HOST matches target", func(t *testing.T) {
		t.Setenv("GH_HOST", "")
		runner := &fakeRunner{answers: map[string]fakeAnswer{
			"gh auth token --hostname acme.ghe.com": ok("tok-ghe\n"),
			"gh auth token --hostname ghes.corp":    ok("tok-ghes\n"),
		}}
		if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitHub, "acme.ghe.com"); err != nil {
			t.Fatalf("acme.ghe.com: %v", err)
		}
		if len(runner.calls) != 1 || !slices.Contains(runner.calls[0].Env, "GH_ENTERPRISE_TOKEN=") || !slices.Contains(runner.calls[0].Env, "GITHUB_ENTERPRISE_TOKEN=") {
			t.Fatalf("unset GH_HOST env = %v, want enterprise token vars scrubbed", runner.calls[0].Env)
		}

		t.Setenv("GH_HOST", "https://GHES.CORP/")
		runner = &fakeRunner{answers: map[string]fakeAnswer{
			"gh auth token --hostname acme.ghe.com": ok("tok-ghe\n"),
			"gh auth token --hostname ghes.corp":    ok("tok-ghes\n"),
		}}
		if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitHub, "ghes.corp"); err != nil {
			t.Fatalf("ghes.corp: %v", err)
		}
		if slices.Contains(runner.calls[0].Env, "GH_ENTERPRISE_TOKEN=") || slices.Contains(runner.calls[0].Env, "GITHUB_ENTERPRISE_TOKEN=") {
			t.Fatalf("matching GH_HOST env = %v, want enterprise token vars preserved", runner.calls[0].Env)
		}
		if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitHub, "acme.ghe.com"); err != nil {
			t.Fatalf("acme.ghe.com with other GH_HOST: %v", err)
		}
		if !slices.Contains(runner.calls[1].Env, "GH_ENTERPRISE_TOKEN=") || !slices.Contains(runner.calls[1].Env, "GITHUB_ENTERPRISE_TOKEN=") {
			t.Fatalf("mismatched GH_HOST env = %v, want enterprise token vars scrubbed", runner.calls[1].Env)
		}
	})

	t.Run("glab scrubs environment token vars unless GITLAB_HOST matches target", func(t *testing.T) {
		gitlabAnswers := func(host string) map[string]fakeAnswer {
			m := map[string]fakeAnswer{
				"glab config get token --host " + host: ok("tok\n"),
			}
			for _, key := range []string{"is_oauth2", "api_host", "api_protocol", "ca_cert", "client_cert", "client_key", "proxy", "skip_tls_verify"} {
				m["glab config get "+key+" --host "+host] = ok("\n")
			}
			return m
		}

		t.Setenv("GITLAB_HOST", "")
		t.Setenv("GITLAB_URI", "")
		t.Setenv("GL_HOST", "")
		runner := &fakeRunner{answers: gitlabAnswers("gl.example")}
		if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitLab, "gl.example"); err != nil {
			t.Fatalf("gl.example: %v", err)
		}
		tokenCall := func(calls []Process, wantCmd string) Process {
			t.Helper()
			for _, c := range calls {
				if c.Name+" "+strings.Join(c.Args, " ") == wantCmd {
					return c
				}
			}
			t.Fatalf("missing call %q in %v", wantCmd, calls)
			return Process{}
		}
		c := tokenCall(runner.calls, "glab config get token --host gl.example")
		for _, want := range []string{"GITLAB_TOKEN=", "GITLAB_ACCESS_TOKEN=", "OAUTH_TOKEN="} {
			if !slices.Contains(c.Env, want) {
				t.Fatalf("gl.example with default GITLAB_HOST env = %v, want %s", c.Env, want)
			}
		}

		t.Setenv("GITLAB_HOST", "gl.example")
		runner = &fakeRunner{answers: gitlabAnswers("gl.example")}
		if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitLab, "gl.example"); err != nil {
			t.Fatalf("matching gl.example: %v", err)
		}
		c = tokenCall(runner.calls, "glab config get token --host gl.example")
		for _, forbidden := range []string{"GITLAB_TOKEN=", "GITLAB_ACCESS_TOKEN=", "OAUTH_TOKEN="} {
			if slices.Contains(c.Env, forbidden) {
				t.Fatalf("matching GITLAB_HOST token-read env = %v, unexpected %s", c.Env, forbidden)
			}
		}

		runner = &fakeRunner{answers: gitlabAnswers("gitlab.com")}
		if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitLab, "gitlab.com"); err != nil {
			t.Fatalf("mismatched gitlab.com: %v", err)
		}
		c = tokenCall(runner.calls, "glab config get token --host gitlab.com")
		for _, want := range []string{"GITLAB_TOKEN=", "GITLAB_ACCESS_TOKEN=", "OAUTH_TOKEN="} {
			if !slices.Contains(c.Env, want) {
				t.Fatalf("gitlab.com when GITLAB_HOST=gl.example env = %v, want %s", c.Env, want)
			}
		}
	})

	t.Run("glab honors GITLAB_URI and GL_HOST fallbacks, resolved API endpoints, and fails closed", func(t *testing.T) {
		glabTokens := []string{"GITLAB_TOKEN=", "GITLAB_ACCESS_TOKEN=", "OAUTH_TOKEN="}
		ghTokens := []string{"GH_ENTERPRISE_TOKEN=", "GITHUB_ENTERPRISE_TOKEN="}
		cases := []struct {
			name         string
			forge        string
			targetHost   string
			targetScheme string
			ghHost       string
			gitlabHost   string
			gitlabURI    string
			glHost       string
			wantScrub    []string
			wantNoScrub  []string
		}{
			{
				name:       "GITLAB_URI targets self-hosted and scrubs gitlab.com to prevent token leak",
				forge:      ForgeGitLab,
				targetHost: "gitlab.com",
				gitlabURI:  "https://gitlab.corp.example",
				wantScrub:  glabTokens,
			},
			{
				name:        "GITLAB_URI preserves tokens for its own self-hosted target",
				forge:       ForgeGitLab,
				targetHost:  "gitlab.corp.example",
				gitlabURI:   "https://gitlab.corp.example",
				wantNoScrub: glabTokens,
			},
			{
				name:       "GL_HOST targets self-hosted and scrubs gitlab.com to prevent token leak",
				forge:      ForgeGitLab,
				targetHost: "gitlab.com",
				glHost:     "https://gitlab.gl.example",
				wantScrub:  glabTokens,
			},
			{
				name:        "GL_HOST preserves tokens for its own self-hosted target",
				forge:       ForgeGitLab,
				targetHost:  "gitlab.gl.example",
				glHost:      "gitlab.gl.example",
				wantNoScrub: glabTokens,
			},
			{
				name:       "GITLAB_HOST takes precedence over GITLAB_URI and GL_HOST",
				forge:      ForgeGitLab,
				targetHost: "gitlab.secondary.example",
				gitlabHost: "gitlab.primary.example",
				gitlabURI:  "https://gitlab.secondary.example",
				glHost:     "gitlab.secondary.example",
				wantScrub:  glabTokens,
			},
			{
				name:        "GITLAB_HOST strips default https port 443",
				forge:       ForgeGitLab,
				targetHost:  "gitlab.corp.example",
				gitlabHost:  "https://gitlab.corp.example:443/",
				wantNoScrub: glabTokens,
			},
			{
				name:        "port-qualified :443 target matches port-qualified :443 selector",
				forge:       ForgeGitLab,
				targetHost:  "gitlab.corp.example:443",
				gitlabHost:  "https://gitlab.corp.example:443",
				wantNoScrub: glabTokens,
			},
			{
				name:       "http:// port 80 selector does not match HTTPS target",
				forge:      ForgeGitLab,
				targetHost: "gitlab.corp.example",
				gitlabURI:  "http://gitlab.corp.example:80",
				wantScrub:  glabTokens,
			},
			{
				name:         "http:// port 80 selector matches explicit http target",
				forge:        ForgeGitLab,
				targetHost:   "gitlab.corp.example",
				targetScheme: "http",
				gitlabURI:    "http://gitlab.corp.example:80",
				wantNoScrub:  glabTokens,
			},
			{
				name:         "https:// selector does not match explicit http target",
				forge:        ForgeGitLab,
				targetHost:   "gitlab.corp.example",
				targetScheme: "http",
				gitlabHost:   "https://gitlab.corp.example:443",
				wantScrub:    glabTokens,
			},
			{
				name:       "GITLAB_HOST non-default port stays distinct from bare host",
				forge:      ForgeGitLab,
				targetHost: "gitlab.corp.example",
				gitlabHost: "https://gitlab.corp.example:8443",
				wantScrub:  glabTokens,
			},
			{
				name:       "malformed GITLAB_HOST fails closed even for gitlab.com",
				forge:      ForgeGitLab,
				targetHost: "gitlab.com",
				gitlabHost: "https://user:pass@gitlab.evil/path",
				wantScrub:  glabTokens,
			},
			{
				name:       "empty port and bracketed DNS name fail closed",
				forge:      ForgeGitLab,
				targetHost: "gitlab.com",
				gitlabHost: "[gitlab.com]:",
				wantScrub:  glabTokens,
			},
			{
				name:        "IPv6 literal with default https port matches bare bracketed IPv6",
				forge:       ForgeGitLab,
				targetHost:  "[2001:db8::1]",
				gitlabHost:  "https://[2001:db8::1]:443",
				wantNoScrub: glabTokens,
			},
			{
				name:        "GH_HOST strips default https port 443",
				forge:       ForgeGitHub,
				targetHost:  "ghes.corp",
				ghHost:      "ghes.corp:443",
				wantNoScrub: ghTokens,
			},
			{
				name:        "GH_HOST with https URL and port 443 matches port-qualified target",
				forge:       ForgeGitHub,
				targetHost:  "ghes.corp:443",
				ghHost:      "https://GHES.CORP:443/",
				wantNoScrub: ghTokens,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("GH_HOST", tc.ghHost)
				t.Setenv("GITLAB_HOST", tc.gitlabHost)
				t.Setenv("GITLAB_URI", tc.gitlabURI)
				t.Setenv("GL_HOST", tc.glHost)
				env := handoffEnvFor(tc.forge, tc.targetHost, tc.targetScheme)
				for _, want := range tc.wantScrub {
					if !slices.Contains(env, want) {
						t.Fatalf("handoffEnvFor(%s, %s, %s) = %v, want %s scrubbed", tc.forge, tc.targetHost, tc.targetScheme, env, want)
					}
				}
				for _, forbidden := range tc.wantNoScrub {
					if slices.Contains(env, forbidden) {
						t.Fatalf("handoffEnvFor(%s, %s, %s) = %v, unexpected scrub of %s", tc.forge, tc.targetHost, tc.targetScheme, env, forbidden)
					}
				}
			})
		}

		// End-to-end through CLITokenSource.Token: verify resolved API endpoint
		// scoping on credential-capable calls (OAuth refresh + token read) across
		// bare target, :443 target, HTTP endpoint, mismatched protocol/api_host,
		// and port fallback.
		assertScrub := func(t *testing.T, calls []Process, cmd string, wantScrubbed bool) {
			t.Helper()
			for _, c := range calls {
				if c.Name+" "+strings.Join(c.Args, " ") != cmd {
					continue
				}
				for _, tok := range glabTokens {
					has := slices.Contains(c.Env, tok)
					if wantScrubbed && !has {
						t.Fatalf("%s env = %v, want %s scrubbed", cmd, c.Env, tok)
					}
					if !wantScrubbed && has {
						t.Fatalf("%s env = %v, unexpected scrub of %s", cmd, c.Env, tok)
					}
				}
				return
			}
			t.Fatalf("missing call %q", cmd)
		}

		// 1. Matching HTTP endpoint via api_protocol=http + GL_HOST=http://gl.example:80.
		t.Run("end-to-end matching HTTP endpoint preserves env token on refresh and token read", func(t *testing.T) {
			t.Setenv("GITLAB_HOST", "")
			t.Setenv("GITLAB_URI", "")
			t.Setenv("GL_HOST", "http://gl.example:80")
			answers := gitlabConfig("true", "", "http", "tok")
			answers["glab api --hostname gl.example version"] = ok(`{"version":"17"}`)
			runner := &fakeRunner{answers: answers}
			if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitLab, "gl.example"); err != nil {
				t.Fatalf("Token: %v", err)
			}
			assertScrub(t, runner.calls, "glab config get is_oauth2 --host gl.example", true)
			assertScrub(t, runner.calls, "glab api --hostname gl.example version", false)
			assertScrub(t, runner.calls, "glab config get token --host gl.example", false)
		})

		// 1b. Bare GITLAB_HOST=gl.example with api_protocol=http preserves env tokens
		// on both OAuth refresh and token read (preserving compatibility for scheme-less selectors).
		t.Run("end-to-end bare selector preserves env token for HTTP login", func(t *testing.T) {
			t.Setenv("GITLAB_HOST", "gl.example")
			t.Setenv("GITLAB_URI", "")
			t.Setenv("GL_HOST", "")
			answers := gitlabConfig("true", "", "http", "tok")
			answers["glab api --hostname gl.example version"] = ok(`{"version":"17"}`)
			runner := &fakeRunner{answers: answers}
			if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitLab, "gl.example"); err != nil {
				t.Fatalf("Token: %v", err)
			}
			assertScrub(t, runner.calls, "glab api --hostname gl.example version", false)
			assertScrub(t, runner.calls, "glab config get token --host gl.example", false)
		})

		// 2. HTTPS selector scrubs when login's api_protocol is http or api_host differs.
		t.Run("end-to-end mismatched protocol or api_host scrubs env tokens", func(t *testing.T) {
			t.Setenv("GITLAB_HOST", "https://gl.example:443")
			t.Setenv("GITLAB_URI", "")
			t.Setenv("GL_HOST", "")
			answers := gitlabConfig("true", "other.example:8443", "https", "tok")
			answers["glab api --hostname gl.example version"] = ok(`{"version":"17"}`)
			runner := &fakeRunner{answers: answers}
			if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitLab, "gl.example"); err != nil {
				t.Fatalf("Token: %v", err)
			}
			assertScrub(t, runner.calls, "glab api --hostname gl.example version", true)
			assertScrub(t, runner.calls, "glab config get token --host gl.example", true)
		})

		// 3. Port fallback: target gl.example:8443 falls back to bare login gl.example
		// whose api_host is gl.example:8443; env selector for :8443 is preserved.
		t.Run("end-to-end port fallback scopes by resolved api_host", func(t *testing.T) {
			t.Setenv("GITLAB_HOST", "https://gl.example:8443")
			t.Setenv("GITLAB_URI", "")
			t.Setenv("GL_HOST", "")
			answers := gitlabConfig("", "gl.example:8443", "https", "tok")
			for _, key := range []string{"is_oauth2", "api_host", "api_protocol", "ca_cert", "client_cert", "client_key", "proxy", "skip_tls_verify", "token"} {
				answers["glab config get "+key+" --host gl.example:8443"] = ok("\n")
			}
			answers["glab auth status --hostname gl.example:8443 -t"] = exit(1, "x gl.example:8443 has not been authenticated with glab")
			runner := &fakeRunner{answers: answers}
			if _, _, err := (CLITokenSource{Run: runner.run}).Token(t.Context(), ForgeGitLab, "gl.example:8443"); err != nil {
				t.Fatalf("Token: %v", err)
			}
			assertScrub(t, runner.calls, "glab config get token --host gl.example", false)
		})

		// Validate malformed bracketed DNS and trailing-colon ports directly.
		for _, bad := range []string{"gitlab.com:", "[::1]:", "[gitlab.com]", "[127.0.0.1]"} {
			if got, ok := NormalizeHostAuthority(bad, true); ok {
				t.Errorf("NormalizeHostAuthority(%q) = %q, want rejected", bad, got)
			}
		}
	})
}
