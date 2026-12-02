package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"agent-overflow/internal/eventchan"
)

const (
	// ChannelInstall is the transport event channel the backend emits an
	// InstallDirective on and the Windows launcher subscribes to. Defined
	// AS its internal/eventchan constant so the two spellings cannot
	// drift, but typed `string` because the launcher carries it in a
	// subscribe frame; the emit site uses eventchan.UpdaterInstall.
	ChannelInstall = string(eventchan.UpdaterInstall)

	// StagingDirName is the directory, relative to the app-managed root on each
	// side of the WSL boundary, that holds per-backend staging subdirectories:
	// `%APPDATA%\agent-overflow\update\<scope>` for the launcher, seen through
	// /mnt/c as `<wsldistro.WSLConfigDir()>/update/<scope>` for the backend.
	// Legacy backends without Scope stage directly under `update/`.
	StagingDirName = "update"

	// MarkerFileName is the Marker file inside the backend's data dir.
	MarkerFileName = "update-intent.json"

	// maxFilenameLen bounds a staged artifact's file name. Release asset names
	// are well under this; the cap keeps a hostile directive from producing an
	// unwieldy path on the Windows side.
	maxFilenameLen = 128

	// maxVersionLen bounds a release version string, mirroring the tag-body cap
	// the updater's release-tag validation uses.
	maxVersionLen = 64
)

// stagedExeNamePattern constrains a staged artifact's file name to the shape our
// release pipeline publishes: an .exe whose name is alphanumeric plus dot, dash
// and underscore. It is anchored, so anything with a separator, a drive letter,
// a space or a control character is rejected outright.
var stagedExeNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.exe$`)

// stagingScopePattern constrains a per-backend staging subdirectory name under
// StagingDirName to a single safe component with no separators or leading dot.
var stagingScopePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// releaseVersionPattern constrains a release version. It is an independent copy
// of the shape the main package's release-tag validation enforces (this package
// must not import main), minus the optional leading "v" — directives carry the
// bare version.
var releaseVersionPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.\-_+]*$`)

// InstallDirective is the wire payload the backend emits on ChannelInstall once
// it has staged a verified release, and the launcher consumes to drive its own
// swap. Filename is a BARE file name (never a path) and Scope is an optional
// bare subdirectory name under StagingDirName scoping each WSL backend's own
// staged files. Both are validated as single path components so a directive can
// never escape the launcher's staging root.
type InstallDirective struct {
	Filename string `json:"filename"`        // e.g. "agent-overflow-wsl-amd64.exe"
	Scope    string `json:"scope,omitempty"` // optional per-backend subdir under update/
	SHA256   string `json:"sha256"`          // 64 hex chars: the release digest from SHASUMS256
	Version  string `json:"version"`         // release version, no "v" prefix
}

// Validate reports the first thing wrong with d, or nil when every field is
// safe to act on. It is the launcher's gate before touching the filesystem.
func (d InstallDirective) Validate() error {
	if err := validateBareFilename(d.Filename); err != nil {
		return err
	}
	if !stagedExeNamePattern.MatchString(d.Filename) {
		return fmt.Errorf("selfupdate: filename %q is not a staged .exe artifact name", d.Filename)
	}
	if err := validateStagingScope(d.Scope); err != nil {
		return err
	}
	if _, err := decodeSHA256(d.SHA256); err != nil {
		return err
	}
	return validateVersion(d.Version)
}

// StagingScopeDir returns a deterministic, single-component directory name
// scoping one WSL backend's staged updates under <configDir>/update/<scope>.
// Combining distro and markerDir isolates distinct WSL distros and distinct
// data roots (e.g. prod vs dev) sharing one Windows %APPDATA% tree while
// remaining stable across restarts of the same backend so boot-time marker
// reconciliation cleans only that backend's files.
func StagingScopeDir(distro, markerDir string) string {
	key := strings.ToLower(strings.TrimSpace(distro)) + "\x00" + filepath.Clean(markerDir)
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// ResolveStagedPath validates d and returns the path to its staged executable
// under <configDir>/update[/<scope>]/<filename>. An empty Scope resolves the
// legacy flat <configDir>/update/<filename> layout for older backends.
func ResolveStagedPath(configDir string, d InstallDirective) (string, error) {
	if configDir == "" {
		return "", fmt.Errorf("selfupdate: config dir is empty")
	}
	if err := d.Validate(); err != nil {
		return "", err
	}
	if d.Scope != "" {
		return filepath.Join(configDir, StagingDirName, d.Scope, d.Filename), nil
	}
	return filepath.Join(configDir, StagingDirName, d.Filename), nil
}

func validateStagingScope(scope string) error {
	if scope == "" {
		return nil
	}
	if err := validatePathComponent("scope", "directory", scope); err != nil {
		return err
	}
	if !stagingScopePattern.MatchString(scope) {
		return fmt.Errorf("selfupdate: scope %q is not a valid staging directory name", scope)
	}
	return nil
}

// Digest returns the decoded 32-byte SHA-256 the directive carries.
func (d InstallDirective) Digest() ([]byte, error) {
	return decodeSHA256(d.SHA256)
}

// validateBareFilename enforces that name is a single path component usable on
// both sides of the WSL boundary.
func validateBareFilename(name string) error {
	if name == "" {
		return fmt.Errorf("selfupdate: filename is empty")
	}
	return validatePathComponent("filename", "file", name)
}

// validatePathComponent enforces that value is a single path component usable
// on both sides of the WSL boundary. filepath.Base alone is not enough: it is
// OS-dependent, so a backslash-separated Windows path survives it unchanged on
// Linux, which is where these directives are produced.
func validatePathComponent(field, noun, value string) error {
	switch {
	case len(value) > maxFilenameLen:
		return fmt.Errorf("selfupdate: %s is %d bytes, over the %d-byte limit", field, len(value), maxFilenameLen)
	case strings.ContainsAny(value, `/\`):
		return fmt.Errorf("selfupdate: %s %q contains a path separator", field, value)
	case value == "." || value == ".." || strings.Contains(value, ".."):
		return fmt.Errorf("selfupdate: %s %q contains a parent-directory reference", field, value)
	case filepath.Base(value) != value:
		return fmt.Errorf("selfupdate: %s %q is not a bare %s name", field, value, noun)
	}
	return nil
}

func validateVersion(version string) error {
	switch {
	case version == "":
		return fmt.Errorf("selfupdate: version is empty")
	case len(version) > maxVersionLen:
		return fmt.Errorf("selfupdate: version is %d bytes, over the %d-byte limit", len(version), maxVersionLen)
	case !releaseVersionPattern.MatchString(version):
		return fmt.Errorf("selfupdate: version %q is not a valid release version", version)
	}
	return nil
}

// decodeSHA256 decodes a hex SHA-256 and enforces its length, so callers can
// never hand a short or garbled digest to the verifier.
func decodeSHA256(s string) ([]byte, error) {
	if s == "" {
		return nil, fmt.Errorf("selfupdate: sha256 is empty")
	}
	if len(s) != hex.EncodedLen(sha256.Size) {
		return nil, fmt.Errorf("selfupdate: sha256 is %d chars, want %d", len(s), hex.EncodedLen(sha256.Size))
	}
	digest, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("selfupdate: sha256 %q is not hex: %w", s, err)
	}
	return digest, nil
}

// validateDigest enforces that a raw digest is a SHA-256 the verifier can use.
func validateDigest(digest []byte) error {
	if len(digest) != sha256.Size {
		return fmt.Errorf("selfupdate: digest is %d bytes, want %d", len(digest), sha256.Size)
	}
	return nil
}
