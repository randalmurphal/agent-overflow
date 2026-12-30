// Package bundle turns the SPA the backend already embeds into the two
// documents a phone shell needs to update itself: a SHA-256 manifest and
// a zip of exactly the files that manifest names.
//
// Why this exists (docs/specs/remote-access.md §9, "Bundle sync: the
// backend is the phone's update server"). Every other client of this
// backend is SERVED the bundle it then runs, so its web code and its
// wire can never skew. The APK is the one client that carries a bundle
// of its own, built whenever the store build was cut, and the answer
// ruled for it is that the backend it pairs with is its update server:
// no update SaaS, no release signing, and no second distribution
// channel. The paired session over pinned TLS is the integrity boundary,
// and the manifest served on that same session is what each file is
// checked against, so a bundle is exactly as trusted as the backend it
// came from — which is the trust the device already extended by pairing.
//
// This package is PURE. It reads an fs.FS and answers bytes; it knows
// nothing about HTTP, sessions, or phones. `internal/transport` owns the
// two routes and the credential in front of them.
//
// **What the walk costs, and when it is paid.** The manifest is built
// once, lazily, on the first caller that asks — which in practice is the
// first WebSocket connection, because the hello frame publishes the id.
// It hashes every served byte and retains nothing but the file list. The
// ARCHIVE is built on its own first caller, because that one retains a
// compressed copy of the whole bundle for the process's life and only a
// phone ever asks for it: a desktop backend with no shell paired must
// not carry ~5 MB and a deflate pass it will never serve. The two cannot
// disagree even so — the archive is built FROM the manifest's file list
// and re-verifies each file's digest as it compresses, so a file that no
// longer matches what the manifest published is an error here rather
// than a download every phone would reject after paying for it.
package bundle

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// MinShellBuild is the lowest Android `versionCode` this bundle's
// `native/` seams can run on.
//
// A bundle is web code, and web code that calls a Capacitor plugin the
// installed APK was never built with does not degrade — it answers null
// forever, or throws where nothing can catch it. So the bundle states
// the floor and the shell compares it against its own build before it
// downloads anything: a shell below the floor keeps the bundle it has
// and says, once, that the phone's app needs an APK update. This floor is
// separate from release ordering: native code cannot ship over this channel.
//
// **Bump it when a seam needs native code or manifest support an older APK lacks**, in the same
// change that adds the seam. Never for a web-only change: a bump costs
// every phone below it its updates until the person installs a new APK.
// Build 10 makes the system camera visible to WebView image capture.
// Newer PushPlugin features (relay grants, E2EE, OS notification settings) are
// guarded via runtime plugin capability checks (`Push.capabilities()`) rather
// than bumping this floor inside the reserved release range (see
// docs/architecture/release-candidates.md).
const MinShellBuild = 10

// ParseShellBuild reads `mobile/shell-build.txt`: the Android `versionCode`
// of the APK released alongside this backend's release. The root package
// embeds that file, and the hello frame advertises the parsed value so a
// phone can offer the matching published APK (frontend/src/lib/native/apkUpdate.ts).
// A build below MinShellBuild could not run the bundle released with it.
func ParseShellBuild(text string) (int, error) {
	build, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || build < MinShellBuild {
		return 0, fmt.Errorf("bundle: Android shell build %q must be a whole number >= the bundle floor %d", strings.TrimSpace(text), MinShellBuild)
	}
	return build, nil
}

// ReleaseFileName binds release ordering to the exact files being installed.
// Unlike IDFileName it is included in the manifest, content hash and archive.
const ReleaseFileName = "bundle-release.json"

var releaseVersionPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)

// IDFileName is where a built bundle records its own id, written into
// `frontend/dist` by the Vite plugin that mirrors the hash rule below
// (`frontend/scripts/bundleId.ts`).
//
// It exists for exactly one reader: a shell running the bundle its APK
// was built with, which holds no state-file entry naming it and must
// still be able to say "the backend's id is the one I am already
// running". Every other case reads the id out of the native state file.
//
// It is EXCLUDED from the manifest, and that exclusion is what makes the
// two computations agree: the Vite plugin hashes `dist` and then writes
// this file into it, so a Go walk that counted it would hash a tree the
// plugin never saw.
const IDFileName = "bundle-id.txt"

// Included reports whether one path inside the dist tree is part of the
// bundle a phone runs.
//
// Two exclusions and no more, both of which must be mirrored exactly by
// `frontend/scripts/bundleId.ts` (a fixture and one golden id pin them
// against each other):
//
//   - `*.map`. Source maps are emitted only by the perf-investigation
//     build (`AO_SOURCEMAP=1`) and no page ever requests one; shipping
//     them would put megabytes on a phone's link for a file nothing
//     loads, and it would make the id differ between two builds of
//     identical application code.
//   - IDFileName, for the reason its own comment gives.
//
// Directories are never offered here: the walk asks about files.
func Included(name string) bool {
	if name == IDFileName {
		return false
	}
	return !strings.HasSuffix(name, ".map")
}

// File is one served file, as the manifest publishes it.
type File struct {
	// Path is slash-separated and relative to the bundle root, exactly
	// as the page requests it and exactly as the zip entry is named.
	Path string `json:"path"`
	// SHA256 is the hex digest of the file's bytes. The shell checks
	// every unzipped file against it before the bundle is allowed to
	// become the next one.
	SHA256 string `json:"sha256"`
	// Size is the byte count, so a shell can refuse a truncated entry
	// before it has hashed it.
	Size int64 `json:"size"`
}

// Manifest is what a shell compares its running bundle against, and the
// document each downloaded file is verified with.
type Manifest struct {
	// ID identifies this bundle's CONTENT: the hex SHA-256 over the
	// sorted `path\x00sha256\n` lines of Files.
	//
	// Identical release bytes share an id across hosts. A different id
	// identifies different content; Version separately orders releases.
	ID string `json:"id"`
	// Version comes from hashed release metadata; only legacy trees without
	// metadata use the link-time stamp. Automatic installation requires a
	// strictly newer semantic version, never a different hash alone. A
	// release build stamps the package version; a development build stamps
	// a dated prerelease of the next patch (frontend/scripts/bundleId.ts).
	Version string `json:"version"`
	// MinShellBuild is the constant above, carried so a shell can answer
	// the question without a second route.
	MinShellBuild int `json:"minShellBuild"`
	// Files is sorted by Path, which is what makes ID reproducible and
	// what lets a shell walk it against a staged directory in one pass.
	Files []File `json:"files"`
}

// Bundle is one embedded SPA, and the lazy cache in front of it.
//
// Safe for concurrent use: both documents are produced under a sync.Once
// and never mutated afterwards, so every reader after the first shares
// one immutable answer.
type Bundle struct {
	fsys    fs.FS
	version string

	manifestOnce sync.Once
	manifest     Manifest
	manifestErr  error

	archiveOnce sync.Once
	archive     []byte
	archiveErr  error
}

// New wraps the served file tree. `fsys` is the SPA root — the same
// `fs.Sub(assets, "frontend/dist")` the asset handler serves — and
// `version` is the legacy link-time fallback for trees without release metadata.
//
// Nothing is read here. A backend that never has a client ask never
// walks the tree at all.
func New(fsys fs.FS, version string) *Bundle {
	return &Bundle{fsys: fsys, version: version}
}

// Manifest answers the file list and the content id, building it on the
// first call.
func (b *Bundle) Manifest() (Manifest, error) {
	if b == nil || b.fsys == nil {
		return Manifest{}, errors.New("bundle: no served file tree")
	}
	b.manifestOnce.Do(func() {
		b.manifest, b.manifestErr = b.build()
	})
	return b.manifest, b.manifestErr
}

// Archive answers the deflated zip of exactly the manifest's files,
// building it on the first call and retaining it afterwards.
//
// The returned slice is shared and MUST NOT be written to. Callers write
// it to a response and nothing else.
func (b *Bundle) Archive() ([]byte, error) {
	manifest, err := b.Manifest()
	if err != nil {
		return nil, err
	}
	b.archiveOnce.Do(func() {
		b.archive, b.archiveErr = b.compress(manifest)
	})
	return b.archive, b.archiveErr
}

// build walks the tree once and produces the manifest.
func (b *Bundle) build() (Manifest, error) {
	files := make([]File, 0, 64)
	version := b.version
	digest := sha256.New()
	copyBuf := make([]byte, 32*1024)
	err := fs.WalkDir(b.fsys, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !Included(name) {
			return nil
		}
		if !CleanPath(name) {
			return fmt.Errorf("%q is not a path a shell may write", name)
		}
		var sum string
		var size int64
		if name == ReleaseFileName {
			var data []byte
			data, err = b.releaseMetadata()
			if err != nil {
				return err
			}
			var metadata map[string]json.RawMessage
			if err = json.Unmarshal(data, &metadata); err != nil || len(metadata) != 1 {
				return errors.New("invalid bundle release metadata")
			}
			version = ""
			if err = json.Unmarshal(metadata["version"], &version); err != nil || len(version) > 256 || !releaseVersionPattern.MatchString(version) {
				return errors.New("invalid bundle release version")
			}
			hash := sha256.Sum256(data)
			sum, size = hex.EncodeToString(hash[:]), int64(len(data))
		} else {
			sum, size, err = b.hashFile(name, digest, copyBuf)
		}
		if err != nil {
			return err
		}
		files = append(files, File{Path: name, SHA256: sum, Size: size})
		return nil
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("bundle: walk served files: %w", err)
	}
	if len(files) == 0 {
		// An empty tree is a build that did not happen, not a bundle
		// with nothing in it. Publishing one would let a phone stage an
		// empty directory over a working app.
		return Manifest{}, errors.New("bundle: the served file tree is empty")
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return Manifest{
		ID:            ID(files),
		Version:       version,
		MinShellBuild: MinShellBuild,
		Files:         files,
	}, nil
}

func (b *Bundle) releaseMetadata() (_ []byte, err error) {
	file, err := b.fsys.Open(ReleaseFileName)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil {
		return nil, err
	}
	if len(data) > 4096 {
		return nil, errors.New("bundle release metadata exceeds 4096 bytes")
	}
	return data, nil
}

// ID is the content-id rule, in one place because two implementations
// have to agree on it (`frontend/scripts/bundleId.ts`).
//
// The hash covers `path\x00sha256\n` per file over files sorted by path.
// NUL is the separator because it is the one byte a path cannot contain,
// so no path can spell a field boundary; the newline terminates each
// record so a digest cannot be shifted by a path that ends where the
// next one begins. Nothing else is covered: not sizes (implied by the
// digest), not the version (two builds of identical content are the same
// bundle), and not modification times, which are not content.
func ID(files []File) string {
	sorted := append([]File(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	digest := sha256.New()
	var nul = [1]byte{0}
	var nl = [1]byte{'\n'}
	for _, file := range sorted {
		_, _ = io.WriteString(digest, file.Path)
		_, _ = digest.Write(nul[:])
		_, _ = io.WriteString(digest, file.SHA256)
		_, _ = digest.Write(nl[:])
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// hashFile streams one file through the shared hasher. Streaming rather
// than fs.ReadFile: the largest entry in a production dist is a few MB,
// and there is no reason for the manifest walk's peak to be the size of
// the biggest chunk.
func (b *Bundle) hashFile(name string, digest hash.Hash, copyBuf []byte) (_ string, _ int64, err error) {
	file, err := b.fsys.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	digest.Reset()
	size, err := io.CopyBuffer(digest, file, copyBuf)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(digest.Sum(nil)), size, nil
}

// compress builds the zip from the MANIFEST's file list rather than from
// a second walk, and re-verifies each digest as it goes.
//
// That is what makes the two documents unable to disagree: the archive
// holds exactly the entries the manifest names, in the manifest's order,
// and a file whose bytes no longer hash to what was published stops here
// rather than reaching a phone.
func (b *Bundle) compress(manifest Manifest) ([]byte, error) {
	// Deflate lands a production dist at roughly a third of its size, so
	// reserving half the served bytes takes the growth path out of the
	// common case without over-reserving.
	total := int64(0)
	for _, file := range manifest.Files {
		total += file.Size
	}
	buf := bytes.NewBuffer(make([]byte, 0, total/2))
	archive := zip.NewWriter(buf)
	digest := sha256.New()
	copyBuf := make([]byte, 32*1024)
	for _, file := range manifest.Files {
		// No Modified: a zero time is written identically on every
		// build, so two builds of identical content produce identical
		// archive bytes — the same property the id has.
		entry, err := archive.CreateHeader(&zip.FileHeader{Name: file.Path, Method: zip.Deflate})
		if err != nil {
			return nil, fmt.Errorf("bundle: archive %s: %w", file.Path, err)
		}
		sum, size, err := b.copyVerified(file.Path, entry, digest, copyBuf)
		if err != nil {
			return nil, fmt.Errorf("bundle: archive %s: %w", file.Path, err)
		}
		if sum != file.SHA256 || size != file.Size {
			return nil, fmt.Errorf("bundle: %s changed under the manifest", file.Path)
		}
	}
	if err := archive.Close(); err != nil {
		return nil, fmt.Errorf("bundle: finish archive: %w", err)
	}
	return buf.Bytes(), nil
}

// copyVerified writes one file into the archive and hashes it on the way
// through, so verification costs one read rather than two.
func (b *Bundle) copyVerified(name string, dst io.Writer, digest hash.Hash, copyBuf []byte) (_ string, _ int64, err error) {
	file, err := b.fsys.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	digest.Reset()
	size, err := io.CopyBuffer(io.MultiWriter(dst, digest), file, copyBuf)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(digest.Sum(nil)), size, nil
}

// CleanPath reports whether a manifest path is one a shell may write to
// disk under a bundle directory. `build` refuses a tree holding any
// other kind, so every manifest this package publishes passes it; the
// Android plugin re-checks the same rule on every entry it unzips. The
// producer enforces it and the consumer enforces it, so neither has to
// trust the other.
//
// It refuses an absolute path, any `..` or `.` element, a backslash or a
// drive letter, and any path that does not survive path.Clean unchanged.
func CleanPath(name string) bool {
	switch {
	case name == "", strings.HasPrefix(name, "/"), strings.Contains(name, `\`), strings.Contains(name, ":"):
		return false
	}
	if path.Clean(name) != name {
		return false
	}
	for _, element := range strings.Split(name, "/") {
		if element == "" || element == "." || element == ".." {
			return false
		}
	}
	return true
}
