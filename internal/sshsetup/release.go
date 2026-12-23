package sshsetup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"agent-overflow/internal/appupdate"
)

// headlessLinuxArtifact is the platform token of the headless Linux binary
// (internal/appupdate.ServiceArtifactPlatform names it for the host that runs it).
const headlessLinuxArtifact = "headless-linux"

// feedRelease installs the initiating computer's own version on an SSH host,
// fetched and verified on the initiating computer against its release feed.
type feedRelease struct {
	version string
	gitlab  func(host string) appupdate.GitLabClient
}

// NewRelease is the release feed of a computer running version. gitlab is
// the GitLab API client of a build linked to a GitLab release project, or nil.
func NewRelease(version string, gitlab func(host string) appupdate.GitLabClient) Release {
	return feedRelease{version: version, gitlab: gitlab}
}

func (r feedRelease) source() (*appupdate.ReleaseSource, error) {
	if testing.Testing() {
		return nil, errors.New("tests must inject a release feed")
	}
	// No client timeout: the same client streams the artifact, and the
	// caller's context bounds each phase.
	return appupdate.NewReleaseSource(appupdate.Config{
		CurrentVersion: r.version,
		Platform:       headlessLinuxArtifact,
		Arch:           "amd64",
		HTTPClient:     &http.Client{},
		GitLab:         r.gitlab,
	})
}

// Version installs only this computer's own release, so the two computers
// run the same version. A development build has none.
func (r feedRelease) Version(ctx context.Context) (string, error) {
	source, err := r.source()
	if err != nil {
		return "", err
	}
	releases, err := source.List(ctx)
	if err != nil {
		return "", err
	}
	for _, release := range releases {
		if release.IsCurrent {
			return release.Tag, nil
		}
	}
	return "", fmt.Errorf("no published release matches this computer's version (%s), so setup cannot install the same version there", r.version)
}

func (r feedRelease) Fetch(ctx context.Context, tag string, dst io.Writer) (string, error) {
	source, err := r.source()
	if err != nil {
		return "", err
	}
	resolved, err := source.Fetch(ctx, tag, dst, nil)
	if err != nil {
		return "", err
	}
	return resolved.Digest, nil
}
