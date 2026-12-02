package git

import (
	"context"
	"fmt"
	"strings"

	"agent-overflow/internal/forgeapi"
)

// The oldest GitLab release the app supports is gitlabSupportedFloor,
// read from GET /metadata (GitLab 15.2 and later) once per host per
// gitlabCacheTTL. Everything the app uses is in that release, so a server
// at or past it has it all and an older one is refused with one sentence
// naming both releases. No decision reads the schema: GitLab 18.9 and
// later refuse introspection in an ordinary document ("Field '__type'
// doesn't exist on type 'Query'").

// gitlabVersion aliases forgeVersion for GitLab release comparisons.
type gitlabVersion = forgeVersion

// parseGitLabVersion reads the release of a /metadata version
// ("17.9.2-ee", "18.0.0-pre").
func parseGitLabVersion(s string) (forgeVersion, error) {
	return parseForgeVersion("GitLab", s)
}

// gitlabSupportedFloor is the oldest GitLab release the app supports.
var gitlabSupportedFloor = forgeVersion{18, 0}

// The capabilities past the floor, each the first release that has it.
// A request that depends on one asks gitlabServer.has.
var (
	// gitlabReviewerStateSince: the draft notes API documents
	// bulk_publish's reviewer_state (docs.gitlab.com/19.3/api/draft_notes;
	// absent from the 19.2 page).
	gitlabReviewerStateSince = forgeVersion{19, 3}
	// gitlabCancelAutoMergeSince: POST .../cancel_auto_merge ("Introduced
	// in GitLab 19.5", merge requests API). Before it the route is
	// .../cancel_merge_when_pipeline_succeeds.
	gitlabCancelAutoMergeSince = forgeVersion{19, 5}
)

// gitlabServer is what a read or a write knows of the host: its release
// and edition (GET /metadata's version and enterprise, "Indicates whether
// GitLab instance is Enterprise Edition"), or why they could not be read.
type gitlabServer struct {
	version forgeVersion
	// enterprise is GitLab EE, licensed or not; CE lacks the EE schema
	// (MergeRequest.approvalState) and its approval rules.
	enterprise bool
	err        error
}

// has reports whether the server is known to run since or later.
func (s gitlabServer) has(since forgeVersion) bool {
	return s.err == nil && s.version.atLeast(since)
}

// supported is nil for a server at or past gitlabSupportedFloor; an
// older one is refused, naming its release and the floor, and a failed
// version read is its error.
func (s gitlabServer) supported(host string) error {
	if s.err != nil {
		return fmt.Errorf("read the GitLab server's version: %w", s.err)
	}
	if !s.version.atLeast(gitlabSupportedFloor) {
		return &ForgeActionError{Kind: ForgeErrorRefused, Message: fmt.Sprintf("GitLab on %s runs %s; GitLab %s or later is needed.", host, s.version, gitlabSupportedFloor)}
	}
	return nil
}

// server is host's release and edition: cached for gitlabCacheTTL, else
// read from GET /metadata. A failed read is not cached.
func (f *gitlabForge) server(ctx context.Context, client *forgeapi.Client, host string) gitlabServer {
	key := strings.ToLower(host)
	if server, ok := f.servers.get(key, f.core.nowFn()); ok {
		return server
	}
	var raw struct {
		Version    string `json:"version"`
		Enterprise bool   `json:"enterprise"`
	}
	if _, err := client.JSON(ctx, forgeapi.Request{Path: "metadata"}, &raw); err != nil {
		return gitlabServer{err: err}
	}
	version, err := parseGitLabVersion(raw.Version)
	if err != nil {
		return gitlabServer{err: err}
	}
	server := gitlabServer{version: version, enterprise: raw.Enterprise}
	f.servers.put(key, server, f.core.nowFn())
	return server
}

// writeClient is the client for a write to ref, refused before anything
// is sent unless the host's server is supported (gitlabServer.supported).
// A failed version read is a write not sent, so its caller never reports
// it as one the forge may have applied.
func (f *gitlabForge) writeClient(ctx context.Context, ref PRReference) (*forgeapi.Client, error) {
	client, _, err := f.writeServer(ctx, ref)
	return client, err
}

// writeServer is writeClient with the server, for a write whose request
// depends on its release (gitlabServer.has).
func (f *gitlabForge) writeServer(ctx context.Context, ref PRReference) (*forgeapi.Client, gitlabServer, error) {
	client, err := f.core.gitlabAPI(ref.Host)
	if err != nil {
		return nil, gitlabServer{}, err
	}
	server := f.server(ctx, client, ref.Host)
	if err := server.supported(ref.Host); err != nil {
		return nil, gitlabServer{}, &forgeapi.NotSentError{Err: err}
	}
	return client, server, nil
}
