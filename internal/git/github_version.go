package git

import (
	"context"
	"fmt"
	"strings"
	"time"

	"agent-overflow/internal/forgeapi"
)

// githubSupportedFloor is the oldest GitHub Enterprise Server release the app
// supports. Public github.com and *.ghe.com run GitHub's cloud schema and skip
// the version check; GHES hosts are read from GET meta (installed_version,
// falling back to the X-GitHub-Enterprise-Version header) once per host per
// forgeMetaCacheTTL.
var (
	githubSupportedFloor = forgeVersion{3, 20}
	// githubViewerCanAssignSince is the first GHES release with
	// PullRequest.viewerCanAssign. GHES 3.20 through 3.22 omit it from
	// PRTick and derive assignee capability from viewerPermission >= WRITE.
	githubViewerCanAssignSince = forgeVersion{3, 23}
)

type ghesVersionCall struct {
	done chan struct{}
	srv  githubServer
}

// parseGHESVersion parses a GHES release string ("3.20.1", "3.21.0", or the
// header form "enterprise-server@3.20.1").
func parseGHESVersion(s string) (forgeVersion, error) {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimPrefix(trimmed, "enterprise-server@")
	return parseForgeVersion("GitHub Enterprise Server", trimmed)
}

// githubServer is what a read or write knows about a GitHub host: cloud
// (github.com or *.ghe.com, always supported) or a GHES release, or why the
// release could not be read.
type githubServer struct {
	cloud   bool
	version forgeVersion
	err     error
}

// supported is nil for GitHub Cloud or a GHES server at or past
// githubSupportedFloor; an older GHES server is refused with one sentence
// naming both releases, and a failed version read is its error.
func (s githubServer) supported(host string) error {
	if s.cloud {
		return nil
	}
	if s.err != nil {
		return fmt.Errorf("read the GitHub Enterprise Server's version: %w", s.err)
	}
	if !s.version.atLeast(githubSupportedFloor) {
		return &ForgeActionError{
			Kind:    ForgeErrorRefused,
			Message: fmt.Sprintf("GitHub Enterprise Server on %s runs %s; GitHub Enterprise Server %s or later is needed.", host, s.version, githubSupportedFloor),
		}
	}
	return nil
}

// server returns host's release: immediate cloud pass for github.com and
// *.ghe.com; for GHES, cached for forgeMetaCacheTTL, else read from
// GET meta (installed_version, or X-GitHub-Enterprise-Version header) with
// concurrent cold requests coalesced per host. A failed read is not cached.
func (f *githubForge) server(ctx context.Context, client *forgeapi.Client, host string) githubServer {
	if forgeapi.IsGitHubCloudHost(host) {
		return githubServer{cloud: true}
	}
	key := strings.ToLower(host)
	if srv, ok := f.servers.get(key, f.core.nowFn()); ok {
		return srv
	}
	f.versionMu.Lock()
	if srv, ok := f.servers.get(key, f.core.nowFn()); ok {
		f.versionMu.Unlock()
		return srv
	}
	if call, ok := f.versionInflight[key]; ok {
		f.versionMu.Unlock()
		select {
		case <-call.done:
			return call.srv
		case <-ctx.Done():
			return githubServer{err: ctx.Err()}
		}
	}
	call := &ghesVersionCall{done: make(chan struct{})}
	if f.versionInflight == nil {
		f.versionInflight = make(map[string]*ghesVersionCall)
	}
	f.versionInflight[key] = call
	f.versionMu.Unlock()

	go func() {
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		srv := f.probeGHESVersion(probeCtx, client)
		if srv.err == nil {
			f.servers.put(key, srv, f.core.nowFn())
		}
		call.srv = srv
		f.versionMu.Lock()
		delete(f.versionInflight, key)
		f.versionMu.Unlock()
		close(call.done)
	}()

	select {
	case <-call.done:
		return call.srv
	case <-ctx.Done():
		return githubServer{err: ctx.Err()}
	}
}

func (f *githubForge) probeGHESVersion(ctx context.Context, client *forgeapi.Client) githubServer {
	var raw struct {
		InstalledVersion string `json:"installed_version"`
	}
	resp, err := client.JSON(ctx, forgeapi.Request{Path: "meta"}, &raw)
	if err != nil {
		return githubServer{err: err}
	}
	rawVersion := strings.TrimSpace(raw.InstalledVersion)
	if rawVersion == "" && resp != nil {
		rawVersion = strings.TrimSpace(resp.Header.Get("X-GitHub-Enterprise-Version"))
	}
	version, err := parseGHESVersion(rawVersion)
	if err != nil {
		return githubServer{err: err}
	}
	return githubServer{version: version}
}

// has reports whether the server is GitHub Cloud or at least since.
func (s githubServer) has(since forgeVersion) bool {
	return s.cloud || s.version.atLeast(since)
}

// readServer admits host, obtains its GitHub API client, and enforces the GHES
// supported floor before a read runs. Cloud hosts (github.com, *.ghe.com) make
// no extra request.
func (f *githubForge) readServer(ctx context.Context, host string) (*forgeapi.Client, githubServer, error) {
	client, err := f.core.githubAPI(host)
	if err != nil {
		return nil, githubServer{}, err
	}
	srv := f.server(ctx, client, host)
	if err := srv.supported(host); err != nil {
		return nil, githubServer{}, err
	}
	return client, srv, nil
}

// readClient admits host, obtains its GitHub API client, and enforces the GHES
// supported floor before a read runs. Cloud hosts (github.com, *.ghe.com) make
// no extra request.
func (f *githubForge) readClient(ctx context.Context, host string) (*forgeapi.Client, error) {
	client, _, err := f.readServer(ctx, host)
	return client, err
}

// writeClient admits host, obtains its GitHub API client, and enforces the
// GHES supported floor before a write runs. A refusal or version-read failure
// is wrapped in NotSentError so callers never report an unconfirmed write.
func (f *githubForge) writeClient(ctx context.Context, host string) (*forgeapi.Client, error) {
	client, err := f.core.githubAPI(host)
	if err != nil {
		return nil, &forgeapi.NotSentError{Err: err}
	}
	if err := f.server(ctx, client, host).supported(host); err != nil {
		return nil, &forgeapi.NotSentError{Err: err}
	}
	return client, nil
}
