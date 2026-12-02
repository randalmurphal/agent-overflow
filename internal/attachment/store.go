// Package attachment manages disk storage for the files tied to threads.
// The SQLite side keeps metadata (id, size, mime, path, kind); this package
// decides the KIND, validates it, and streams the raw bytes to a bounded
// on-disk layout.
//
// Two kinds, and the kind is what every other layer switches on
// (docs/specs/file-attachments.md):
//
//   - store.AttachmentKindImage — a declared image MIME or image extension
//     whose bytes really are that image. Delivered to the provider as inline
//     bytes or a local path, bound positionally to a `[Image #N]` marker, and
//     the only kind whose bytes are ever served back to a client.
//   - store.AttachmentKindFile — everything else, at face value. Copied to
//     the root under its own directory so the agent-facing path carries the
//     real filename, referenced by that path in the prompt, and never
//     decoded, thumbnailed, or served.
//
// Nothing is ever reclassified INTO an image: a payload that declares itself
// an image and is not one is refused, not demoted to a file.
package attachment

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"agent-overflow/internal/store"

	"github.com/google/uuid"
)

// DefaultMaxSize is the largest IMAGE payload we accept. The knob is
// configurable via Config.MaxSize but defaults to 10 MiB.
const DefaultMaxSize int64 = 10 * 1024 * 1024

// DefaultMaxFileSize is the largest non-image payload we accept
// (Config.MaxFileSize). Bigger than the image cap because an image is
// re-encoded into a model's context while a file is only referenced by
// path. Still bounded: the upload ticket carries the declared size, and this
// is the number the ticket is refused against before a byte moves.
const DefaultMaxFileSize int64 = 50 * 1024 * 1024

// DefaultMaxCount is the largest number of attachments accepted for a single
// user turn, images and files together. Kept with the attachment policy
// constants so UI/backend mirrors have one backend source of truth.
const DefaultMaxCount = 8

// ErrNotAnImage is what the image-only accessors return for a `file` row.
// Typed so a caller can tell "this attachment cannot be decoded" from "this
// attachment is broken" without matching on message text.
var ErrNotAnImage = errors.New("attachment: not an image")

const (
	privateDirPerm    os.FileMode = 0o700
	sensitiveFilePerm os.FileMode = 0o600
)

// maxFilenameBytes bounds the sanitized on-disk name of a `file`
// attachment. Well under the 255-byte NAME_MAX every filesystem we run on
// allows, with room for the `.tmp` suffix the staged write appends.
const maxFilenameBytes = 128

// allowedMIMEs maps image MIME types to the filename extension we persist
// them as. A declared MIME on this list makes the upload an IMAGE, which
// means its bytes must match — see classifyUpload.
var allowedMIMEs = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/jpg":  ".jpg",
	"image/webp": ".webp",
	"image/gif":  ".gif",
}

// allowedExtensions is the same list keyed by filename extension, for the
// upload that declares no MIME (or a non-image one) but names an image file.
var allowedExtensions = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
}

// fallbackFileMIME is what a `file` upload records when the caller declared
// no content type. A browser drop of an unknown extension carries exactly
// that, and an empty mime_type column would be a second spelling of it.
const fallbackFileMIME = "application/octet-stream"

// MaxDeclaredMIMEBytes bounds the caller-declared content type a `file`
// upload is stored with. Files skip the MIME allowlist entirely, so this is
// the only thing between an unbounded wire string and the metadata row.
const MaxDeclaredMIMEBytes = 128

// Config describes runtime knobs for the store. A zero MaxSize / MaxFileSize
// means "use the default"; a negative one means "no upload allowed" and is
// rejected so a misconfiguration fails loudly rather than silently rejecting
// everything.
type Config struct {
	RootDir     string
	MaxSize     int64
	MaxFileSize int64
}

// Store writes attachments to disk and records metadata via the SQLite
// store. Callers must supply a store.Store; metadata-only round-trips go
// through that, and this package owns the byte layout on disk.
type Store struct {
	root                    string
	maxSize                 int64
	maxFileSize             int64
	meta                    *store.Store
	syncCopy                func(root, path string) error
	afterAttachmentDirLstat func()
}

// NewStore initializes the exclusively owned root before uploads begin and
// removes abandoned upload stages. Never reopen a root with active uploads.
// Errors are fatal — callers are expected to return them from startup.
func NewStore(cfg Config, meta *store.Store) (*Store, error) {
	if cfg.RootDir == "" {
		return nil, fmt.Errorf("attachment: root directory is required")
	}
	if meta == nil {
		return nil, fmt.Errorf("attachment: store reference is required")
	}
	if cfg.MaxSize < 0 || cfg.MaxFileSize < 0 {
		return nil, fmt.Errorf("attachment: negative max size is invalid")
	}
	if cfg.MaxSize == 0 {
		cfg.MaxSize = DefaultMaxSize
	}
	if cfg.MaxFileSize == 0 {
		cfg.MaxFileSize = DefaultMaxFileSize
	}
	if err := ensurePrivateTree(cfg.RootDir); err != nil {
		return nil, fmt.Errorf("attachment: create root %s: %w", cfg.RootDir, err)
	}
	entries, err := os.ReadDir(cfg.RootDir)
	if err != nil {
		return nil, fmt.Errorf("attachment: read staging directory: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, ".upload-") || !strings.HasSuffix(name, ".tmp") {
			continue
		}
		if _, err := uuid.Parse(strings.TrimSuffix(strings.TrimPrefix(name, ".upload-"), ".tmp")); err != nil {
			continue
		}
		if err := os.Remove(filepath.Join(cfg.RootDir, name)); err != nil {
			return nil, fmt.Errorf("attachment: remove abandoned upload: %w", err)
		}
	}
	return &Store{root: cfg.RootDir, maxSize: cfg.MaxSize, maxFileSize: cfg.MaxFileSize, meta: meta, syncCopy: syncCopiedAttachment}, nil
}

// Root is the directory every attachment lives under.
func (s *Store) Root() string { return s.root }

// EnsureThreadDir returns the private on-disk directory for threadID's
// attachments, creating it (0700) when needed so callers that pass it to
// Claude's `--add-dir` always hand the CLI an existing directory scoped
// strictly to that thread.
func (s *Store) EnsureThreadDir(threadID string) (string, error) {
	if strings.TrimSpace(threadID) == "" {
		return "", errors.New("attachment: thread id is required")
	}
	dir, err := s.resolveAbsolute(sanitizeThreadID(threadID))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, privateDirPerm); err != nil {
		return "", fmt.Errorf("attachment: create thread dir: %w", err)
	}
	return dir, nil
}

// ReadableAccessForThread returns the directories (`dirs`) and exact file paths
// (`files`) holding attachments threadID may read:
//   - `dirs` always starts with threadID's own private directory (created if
//     absent) followed by the existing per-attachment directories
//     (`<root>/<ancestor>/<id>`) of any inherited attachments. It never
//     includes `s.root` or an ancestor's top-level thread directory.
//   - `files` lists the exact paths of any inherited legacy flat attachments
//     (`<root>/<ancestor>/<id>.<ext>`) whose parent is an ancestor's top-level
//     thread directory, so launchers can grant exact-file Read access without
//     exposing post-cut sibling files in the ancestor directory.
func (s *Store) ReadableAccessForThread(threadID string) (dirs, files []string, err error) {
	threadDir, err := s.EnsureThreadDir(threadID)
	if err != nil {
		return nil, nil, err
	}
	relPaths, err := s.meta.ReadableAttachmentRelativePaths(threadID)
	if err != nil {
		return nil, nil, err
	}
	dirs = []string{threadDir}
	seenDirs := map[string]bool{threadDir: true}
	seenFiles := map[string]bool{}
	threadPrefix := threadDir + string(os.PathSeparator)
	cleanRoot := filepath.Clean(s.root)
	for _, rel := range relPaths {
		abs, err := s.resolveAbsolute(rel)
		if err != nil {
			continue
		}
		dir := filepath.Clean(filepath.Dir(abs))
		if dir == cleanRoot || dir == threadDir || strings.HasPrefix(dir, threadPrefix) {
			continue
		}
		// Legacy flat attachment directly inside an ancestor thread directory
		// (`<root>/<ancestor>/<id>.<ext>`): grant only the exact file, never
		// `<root>/<ancestor>`.
		if filepath.Dir(dir) == cleanRoot {
			cleanAbs := filepath.Clean(abs)
			if seenFiles[cleanAbs] {
				continue
			}
			info, err := os.Stat(cleanAbs)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			seenFiles[cleanAbs] = true
			files = append(files, cleanAbs)
			continue
		}
		if seenDirs[dir] {
			continue
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		seenDirs[dir] = true
		dirs = append(dirs, dir)
	}
	return dirs, files, nil
}

// ReadableDirsForThread returns the directory portion of ReadableAccessForThread.
func (s *Store) ReadableDirsForThread(threadID string) ([]string, error) {
	dirs, _, err := s.ReadableAccessForThread(threadID)
	return dirs, err
}

// MaxSizeFor is the per-kind payload cap: images are re-encoded into a
// model's context, a file is only ever referenced by path. Exported so a
// caller that must refuse an oversize transfer BEFORE it starts (the upload
// ticket mint) reads the same number the write path enforces rather than
// restating the default.
func (s *Store) MaxSizeFor(kind string) int64 {
	if kind == store.AttachmentKindFile {
		return s.maxFileSize
	}
	return s.maxSize
}

// ClassifyUpload is the kind rule as a pre-check: the kind an upload of
// this declared MIME and filename will land as, and the MIME its row will
// carry. It exists so the ticket mint can pick the right size cap and refuse
// an over-long MIME before the bytes move; it is never a substitute, because
// Upload classifies again and, for an image, checks the bytes as well.
func ClassifyUpload(mimeType, filename string) (kind, mime string, err error) {
	upload, err := classifyUpload(mimeType, filename)
	if err != nil {
		return "", "", err
	}
	return upload.kind, upload.mime, nil
}

// copyBufferSize is how much of an upload is in memory at once. The whole
// point of the streaming write is that a 50 MiB file never exists as a
// single heap buffer, so this is sized for syscall efficiency rather than
// for the payload: it also backs the header peek below, which needs 12
// bytes.
const copyBufferSize = 32 << 10

// Upload STREAMS one attachment body onto disk, decides its kind, validates
// it, and inserts a metadata row atomically from the caller's point of view.
// The sequence is: write to a root-private staging file, INSERT the DB row,
// then atomic rename to the final path on commit. If the DB insert fails
// the staged bytes are removed; if the atomic rename fails the DB row is
// deleted. ThreadID must reference an existing thread (FK enforced).
//
// Staged bytes are never referenced by metadata. NewStore removes abandoned
// root staging files before serving uploads. Failed commits remove their row
// and staged bytes; process death between metadata INSERT and rename retains
// the existing crash window where a row can reference a missing final file.
//
// The kind is decided BEFORE the size check, so a 30 MiB PNG is still
// refused at the image cap rather than sliding under the file one.
//
// declaredSize is what the caller was told to expect, and the body must
// deliver EXACTLY that many bytes. Two parties agreeing on a length
// before the transfer is what lets an HTTP caller refuse an oversize
// request from its headers instead of after 50 MiB of it arrived, and it
// is why a short body is a failure here rather than a truncated file
// nobody notices until it is read. The cap is enforced inside this
// function too (io.LimitReader below), so a caller that forgot its own
// bound still cannot make this store write past the kind's cap.
//
// An image's signature check reads the first bytes through a peek rather
// than the whole payload: the format is decided by at most 12 bytes, and
// buffering the rest to look at them would put back exactly the
// allocation this path exists to remove. A file streams verbatim: there is
// no signature that would mean anything for an arbitrary file.
func (s *Store) Upload(threadID, filename, mimeType string, declaredSize int64, body io.Reader, createdAt int64) (store.Attachment, error) {
	staged, err := s.StageUpload(threadID, filename, mimeType, declaredSize, body, createdAt)
	if err != nil {
		return store.Attachment{}, err
	}
	defer staged.Abort()
	return staged.Commit()
}

// StagedUpload owns unpublished bytes. Call Abort on every exit; Commit consumes
// the stage once. The caller serializes Commit with thread deletion/transfer.
// Stage/Commit/Abort are single-owner operations, not concurrent methods.
type StagedUpload struct {
	owner            *Store
	record           store.Attachment
	temporary, final string
}

// StageUpload validates and streams bounded bytes outside the thread directory.
// No metadata or final path exists until Commit; a thread can be deleted or
// transferred during the upload without capturing incomplete bytes.
func (s *Store) StageUpload(threadID, filename, mimeType string, declaredSize int64, body io.Reader, createdAt int64) (*StagedUpload, error) {
	if strings.TrimSpace(threadID) == "" {
		return nil, errors.New("attachment: thread id is required")
	}
	if strings.TrimSpace(filename) == "" {
		return nil, errors.New("attachment: filename is required")
	}
	if body == nil {
		return nil, errors.New("attachment: body is required")
	}
	if declaredSize <= 0 {
		return nil, errors.New("attachment: payload is empty")
	}

	upload, err := classifyUpload(mimeType, filename)
	if err != nil {
		return nil, err
	}
	if limit := s.MaxSizeFor(upload.kind); declaredSize > limit {
		return nil, fmt.Errorf("attachment: payload %d bytes exceeds limit %d", declaredSize, limit)
	}

	id := uuid.NewString()
	relativePath := upload.relativePath(threadID, id)
	final, err := s.resolveWritePath(relativePath)
	if err != nil {
		return nil, err
	}
	staged := &StagedUpload{owner: s, temporary: filepath.Join(s.root, ".upload-"+id+".tmp"), final: final,
		record: store.Attachment{ID: id, ThreadID: threadID, Filename: filename, MimeType: upload.mime, Size: declaredSize,
			RelativePath: filepath.ToSlash(relativePath), CreatedAt: createdAt, Kind: upload.kind}}
	written, err := s.writeTemp(staged.temporary, upload, declaredSize, body)
	if err != nil {
		staged.Abort()
		return nil, err
	}
	if written != declaredSize {
		staged.Abort()
		return nil, fmt.Errorf("attachment: body delivered %d bytes, declared %d", written, declaredSize)
	}
	return staged, nil
}

func (u *StagedUpload) Abort() {
	if u.temporary != "" {
		_ = os.Remove(u.temporary)
		u.temporary = ""
	}
}

func (u *StagedUpload) Commit() (store.Attachment, error) {
	if u.temporary == "" {
		return store.Attachment{}, errors.New("attachment: upload already finished")
	}
	temporary := u.temporary
	u.temporary = ""
	committed := false
	defer func() {
		if !committed {
			u.owner.rollbackStagedWrite(u.record.ID, temporary, u.final)
		}
	}()
	if err := os.MkdirAll(filepath.Dir(u.final), privateDirPerm); err != nil {
		return store.Attachment{}, fmt.Errorf("attachment: mkdir: %w", err)
	}
	if err := u.owner.commitStagedWrite(u.record, temporary, u.final); err != nil {
		return store.Attachment{}, err
	}
	committed = true
	return u.record, nil
}

// writeTemp streams the body into the staging file and reports how many
// bytes landed. The caller owns removing the file on any error.
//
// The limit is declaredSize+1 rather than declaredSize so an over-long
// body is DETECTED (the extra byte makes the count disagree) instead of
// being silently truncated to exactly the length it claimed.
func (s *Store) writeTemp(tmpPath string, upload uploadType, declaredSize int64, body io.Reader) (int64, error) {
	file, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, sensitiveFilePerm)
	if err != nil {
		return 0, fmt.Errorf("attachment: create tmp file: %w", err)
	}
	reader := bufio.NewReaderSize(io.LimitReader(body, declaredSize+1), copyBufferSize)
	if upload.kind == store.AttachmentKindImage {
		header, err := reader.Peek(signatureBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			_ = file.Close()
			return 0, fmt.Errorf("attachment: read payload: %w", err)
		}
		// An image says what it is, so it has to be it, and it is judged on
		// the signature before a single byte is committed. A mismatch is
		// refused rather than demoted to a file: the caller asked for the
		// image path (inline bytes, a `[Image #N]` slot, a thumbnail) and
		// silently giving it something else would be the surprise.
		if err := validateImagePayload(upload.mime, header); err != nil {
			_ = file.Close()
			return 0, err
		}
	}
	written, copyErr := io.Copy(file, reader)
	closeErr := file.Close()
	if copyErr != nil {
		return written, fmt.Errorf("attachment: write payload: %w", copyErr)
	}
	if closeErr != nil {
		return written, fmt.Errorf("attachment: close tmp file: %w", closeErr)
	}
	return written, nil
}

// commitStagedWrite is the second half of every write path: INSERT the row,
// then publish the staged bytes with an atomic rename, deleting the row
// again if the rename fails. Shared by Upload and CopyToThread so the "DB
// row + final file both exist, or neither does" invariant has one
// implementation. The staged bytes themselves are the caller's to remove on
// any error (its deferred rollbackStagedWrite), so this never touches them.
func (s *Store) commitStagedWrite(record store.Attachment, tmpPath, absolutePath string) error {
	if err := s.meta.InsertAttachment(record); err != nil {
		return err
	}
	// Atomic rename publishes the file at its final path. If this fails
	// (e.g. FS error between directories), roll back the DB row so we
	// don't leave a metadata row pointing at a path that doesn't exist.
	if err := os.Rename(tmpPath, absolutePath); err != nil {
		if derr := s.meta.DeleteAttachment(record.ID); derr != nil {
			return fmt.Errorf("attachment: rename %s → %s: %w (rollback also failed: %v)",
				tmpPath, absolutePath, err, derr)
		}
		return fmt.Errorf("attachment: rename %s → %s: %w", tmpPath, absolutePath, err)
	}
	return nil
}

// rollbackStagedWrite removes what a failed write left behind. Every newly
// staged attachment owns its own `<thread>/<id>` directory, so removing that
// directory when its base matches `id` leaves no empty directory per attempt
// while refusing to touch a shared parent directory.
func (s *Store) rollbackStagedWrite(id, tmpPath, absolutePath string) {
	_ = os.Remove(tmpPath)
	if dir := filepath.Dir(absolutePath); id != "" && filepath.Base(dir) == id {
		_ = os.RemoveAll(dir)
	}
}

// resolveWritePath joins a freshly built relative path onto the root and
// re-verifies containment. Defence in depth: the thread id and the filename
// are both sanitized before the join, so this can only fire if one of those
// sanitizers regressed — which is exactly when it is worth having.
func (s *Store) resolveWritePath(relativePath string) (string, error) {
	absolutePath := filepath.Join(s.root, relativePath)
	absRoot, err := filepath.Abs(s.root)
	if err != nil {
		return "", fmt.Errorf("attachment: absolute root: %w", err)
	}
	absFile, err := filepath.Abs(absolutePath)
	if err != nil {
		return "", fmt.Errorf("attachment: absolute file: %w", err)
	}
	if !strings.HasPrefix(absFile, absRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("attachment: refusing to write outside %s", absRoot)
	}
	return absolutePath, nil
}

// Content is one attachment opened for streaming: its metadata row, an
// open handle on the bytes, and the modification time a conditional
// request is answered from.
//
// The CALLER closes File. Handing back a handle rather than a []byte is
// the point: the byte route streams a 10 MiB image through a 32 KiB
// buffer instead of holding the whole file — and, before wave 6b, its
// base64 inflation as well — in the heap at once.
type Content struct {
	Record  store.Attachment
	File    *os.File
	ModTime time.Time
}

// OpenThread opens an attachment's bytes for streaming, on the same terms
// as ReadThreadBytes: the row must belong to the thread AND be an image.
// Both checks run on metadata, before the file is touched. This is what
// the download route serves from, so the kind check here is what keeps a
// `file` from ever being handed back to a client.
func (s *Store) OpenThread(threadID, attachmentID string) (Content, error) {
	record, absolutePath, err := s.resolveThreadAttachment(threadID, attachmentID)
	if err != nil {
		return Content{}, err
	}
	if record.Kind != store.AttachmentKindImage {
		return Content{}, fmt.Errorf("%w: %q is a %s attachment", ErrNotAnImage, attachmentID, record.Kind)
	}
	file, err := os.Open(absolutePath)
	if err != nil {
		return Content{}, fmt.Errorf("attachment: open file: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return Content{}, fmt.Errorf("attachment: stat file: %w", err)
	}
	return Content{Record: record, File: file, ModTime: info.ModTime()}, nil
}

// Get returns the metadata row and the resolved absolute on-disk path.
// Second return value is false when no attachment has that id.
func (s *Store) Get(attachmentID string) (store.Attachment, string, bool, error) {
	record, ok, err := s.meta.GetAttachment(attachmentID)
	if err != nil || !ok {
		return store.Attachment{}, "", ok, err
	}
	absolutePath, err := s.resolveAbsolute(record.RelativePath)
	if err != nil {
		return store.Attachment{}, "", false, err
	}
	return record, absolutePath, true, nil
}

// ReadBytes returns the raw on-disk bytes for an attachment.
func (s *Store) ReadBytes(attachmentID string) (store.Attachment, []byte, error) {
	record, absolutePath, ok, err := s.Get(attachmentID)
	if err != nil {
		return store.Attachment{}, nil, err
	}
	if !ok {
		return store.Attachment{}, nil, fmt.Errorf("attachment: id %q not found", attachmentID)
	}
	data, err := os.ReadFile(absolutePath)
	if err != nil {
		return store.Attachment{}, nil, fmt.Errorf("attachment: read file: %w", err)
	}
	return record, data, nil
}

// resolveThreadAttachment resolves an attachment's metadata and absolute path,
// enforcing thread ownership so a stale cross-thread id cannot reference another
// thread's file. Shared by the byte-read and path-only accessors; the ownership
// check is the boundary that keeps one thread from forcing a read of (or a
// reference to) another thread's attachment.
func (s *Store) resolveThreadAttachment(threadID, attachmentID string) (store.Attachment, string, error) {
	record, absolutePath, ok, err := s.Get(attachmentID)
	if err != nil {
		return store.Attachment{}, "", err
	}
	if !ok {
		return store.Attachment{}, "", fmt.Errorf("attachment: id %q not found", attachmentID)
	}
	owned, err := s.meta.OwnsAttachment(threadID, attachmentID)
	if err != nil {
		return store.Attachment{}, "", err
	}
	if !owned {
		return store.Attachment{}, "", fmt.Errorf("attachment %q belongs to thread %s, not %s", attachmentID, record.ThreadID, threadID)
	}
	record.ThreadID = threadID
	return record, absolutePath, nil
}

// ReadThreadBytes returns bytes only when the attachment belongs to the
// expected thread AND is an image. Ownership is checked from metadata before
// reading the file so stale cross-thread IDs cannot force unnecessary large
// reads.
//
// The kind check is the one that used to be the MIME allowlist: the
// attachment root now holds arbitrary bytes, so "safe to hand back to a
// client" is a property of the ROW, not of the directory. Every caller that
// serves or inlines bytes goes through here or OpenThread, so the guarantee
// holds without each of them remembering it. A `file` is reached by PATH
// (PathForThread) and copied by CopyToThread; nothing needs its bytes in
// process.
func (s *Store) ReadThreadBytes(threadID, attachmentID string) (store.Attachment, []byte, error) {
	record, absolutePath, err := s.resolveThreadAttachment(threadID, attachmentID)
	if err != nil {
		return store.Attachment{}, nil, err
	}
	if record.Kind != store.AttachmentKindImage {
		return store.Attachment{}, nil, fmt.Errorf("%w: %q is a %s attachment", ErrNotAnImage, attachmentID, record.Kind)
	}
	data, err := os.ReadFile(absolutePath)
	if err != nil {
		return store.Attachment{}, nil, fmt.Errorf("attachment: read file: %w", err)
	}
	return record, data, nil
}

// PathForThread returns the absolute on-disk path for an attachment, enforcing
// the same thread-ownership check as ReadThreadBytes but skipping the file read.
// Used by providers that ingest an image by path (claude-tui pastes the path
// into the real TUI composer) rather than by inline bytes, so a send never reads
// image bytes it won't use.
func (s *Store) PathForThread(threadID, attachmentID string) (store.Attachment, string, error) {
	return s.resolveThreadAttachment(threadID, attachmentID)
}

// List returns metadata for every attachment on a thread.
func (s *Store) List(threadID string) ([]store.Attachment, error) {
	return s.meta.ListAttachments(threadID)
}

// DeleteThreadDir releases this thread's assets and removes its unretained
// files. Inherited assets retain their canonical provider-visible paths until
// their final owner is deleted, including when the original thread goes first.
// The assets of messages the thread's pointer forks show stay owned: the
// thread keeps them as the holder of those messages
// (store.ReleasableAttachments).
func (s *Store) DeleteThreadDir(threadID string) error {
	if strings.TrimSpace(threadID) == "" {
		return errors.New("attachment: thread id is required")
	}
	owned, err := s.meta.ReleasableAttachments(threadID)
	if err != nil {
		return err
	}
	for _, a := range owned {
		if err := s.Delete(threadID, a.ID); err != nil {
			return err
		}
	}
	retained, err := s.meta.RetainedAttachmentPaths(threadID)
	if err != nil {
		return err
	}
	threadDir, err := s.resolveAbsolute(sanitizeThreadID(threadID))
	if err != nil {
		return err
	}
	keep := make(map[string]bool)
	for _, path := range retained {
		absolute, err := s.resolveAbsolute(path)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(absolute, threadDir+string(os.PathSeparator)) {
			continue
		}
		for absolute != threadDir {
			keep[absolute] = true
			absolute = filepath.Dir(absolute)
		}
	}
	if len(keep) == 0 {
		return os.RemoveAll(threadDir)
	}
	return filepath.WalkDir(threadDir, func(path string, entry os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if path == threadDir || keep[path] {
			return nil
		}
		if entry.IsDir() {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			return filepath.SkipDir
		}
		return os.Remove(path)
	})
}

// Delete removes the row and the backing file — for a `file`, its whole
// `<id>` directory, which is what that attachment owns on disk. Missing
// files are treated as success because the thing we were asked to delete is
// already gone.
//
// Ownership is resolved the same way the read accessors resolve it, so a
// stale or foreign id destroys nothing: deleting is at least as privileged
// as reading, and this package has exactly one answer to "does this
// attachment belong to this thread".
func (s *Store) Delete(threadID, attachmentID string) error {
	record, absolutePath, err := s.resolveThreadAttachment(threadID, attachmentID)
	if err != nil {
		return err
	}
	return s.meta.ReleaseAttachment(threadID, attachmentID, func() error {
		return s.removeAttachmentFiles(record.ID, absolutePath)
	})
}

// removeAttachmentFiles deletes the backing files of one attachment strictly
// inside s.root via os.OpenRoot so symlinks at `<thread>`, `<thread>/<id>`,
// or any sibling entry can never be descended into or delete external targets.
//
// For per-attachment directories (`<thread>/<id>/<payload>`), sibling entries
// (e.g., stray `.DS_Store`) are removed BEFORE unlinking the payload file: if
// removing a sibling fails, this returns before touching the payload so
// ReleaseAttachment rolls back with intact bytes. Once the payload is unlinked,
// removing the empty `<thread>/<id>` directory is best-effort (logged on error)
// so a concurrent metadata write can never leave a live DB row pointing at
// missing bytes.
func (s *Store) removeAttachmentFiles(recordID, absolutePath string) error {
	relPath, err := filepath.Rel(s.root, absolutePath)
	if err != nil || relPath == "" || relPath == ".." || strings.HasPrefix(relPath, ".."+string(os.PathSeparator)) || filepath.IsAbs(relPath) {
		return fmt.Errorf("attachment: path %q is outside root", absolutePath)
	}
	root, err := os.OpenRoot(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("attachment: open root: %w", err)
	}
	defer func() { _ = root.Close() }()

	relDir := filepath.Dir(relPath)
	payloadBase := filepath.Base(relPath)
	if filepath.Base(relDir) == recordID {
		dirInfo, err := root.Lstat(relDir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("attachment: stat attachment dir: %w", err)
		}
		// Never follow a symlink planted at `<thread>/<id>`: unlink only the
		// symlink itself so external directories and their files survive.
		if dirInfo.Mode()&os.ModeSymlink != 0 {
			if err := root.Remove(relDir); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("attachment: remove attachment dir symlink: %w", err)
			}
			return nil
		}
		if !dirInfo.IsDir() {
			return fmt.Errorf("attachment: %s is not a directory", relDir)
		}
		if s.afterAttachmentDirLstat != nil {
			s.afterAttachmentDirLstat()
		}
		attRoot, err := root.OpenRoot(relDir)
		if err != nil {
			return fmt.Errorf("attachment: open attachment dir: %w", err)
		}
		openedInfo, err := attRoot.Stat(".")
		if err != nil {
			_ = attRoot.Close()
			return fmt.Errorf("attachment: stat opened attachment dir: %w", err)
		}
		if !os.SameFile(dirInfo, openedInfo) {
			_ = attRoot.Close()
			return fmt.Errorf("attachment: attachment dir %s changed during delete", relDir)
		}
		payloadInfo, statErr := attRoot.Lstat(payloadBase)
		if statErr == nil && payloadInfo.IsDir() {
			// Unexpected directory planted at the payload path: fail via
			// non-recursive Remove without deleting anything.
			remErr := attRoot.Remove(payloadBase)
			_ = attRoot.Close()
			if remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
				return fmt.Errorf("attachment: remove file: %w", remErr)
			}
			return nil
		}
		if err := removeAttachmentDirSiblingsInRoot(attRoot, payloadBase); err != nil {
			_ = attRoot.Close()
			return fmt.Errorf("attachment: remove attachment dir siblings: %w", err)
		}
		if err := attRoot.Remove(payloadBase); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = attRoot.Close()
			return fmt.Errorf("attachment: remove file: %w", err)
		}
		// Close attRoot before removing relDir so Windows releases the dir handle.
		_ = attRoot.Close()
		if err := root.Remove(relDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("attachment: remove empty attachment dir %s: %v", filepath.Join(s.root, relDir), err)
		}
		return nil
	}
	if err := root.Remove(relPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("attachment: remove file: %w", err)
	}
	return nil
}

// removeAttachmentDirSiblingsInRoot deletes every entry in an opened
// per-attachment *os.Root except keepBase (the payload file), failing before
// the caller touches the payload if any sibling cannot be removed. Because
// RemoveAll on *os.Root never follows symlinks, a symlinked sibling is
// unlinked without descending into its target.
func removeAttachmentDirSiblingsInRoot(attRoot *os.Root, keepBase string) error {
	d, err := attRoot.Open(".")
	if err != nil {
		return err
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == keepBase {
			continue
		}
		if err := attRoot.RemoveAll(entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) resolveAbsolute(relativePath string) (string, error) {
	if relativePath == "" {
		return "", errors.New("attachment: relative path is empty")
	}
	clean := filepath.Clean(relativePath)
	if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return "", fmt.Errorf("attachment: unsafe relative path %q", relativePath)
	}
	absolutePath := filepath.Join(s.root, clean)
	absRoot, err := filepath.Abs(s.root)
	if err != nil {
		return "", fmt.Errorf("attachment: absolute root: %w", err)
	}
	absFile, err := filepath.Abs(absolutePath)
	if err != nil {
		return "", fmt.Errorf("attachment: absolute file: %w", err)
	}
	if !strings.HasPrefix(absFile, absRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("attachment: resolved path escapes root")
	}
	return absolutePath, nil
}

// signatureBytes is how much of a payload decides its image type — the
// longest signature DetectImageMIME reads is WEBP's twelve. It is the
// whole header the streaming write peeks at, which is what keeps "is this
// really a PNG" from costing a full-payload buffer.
const signatureBytes = 12

// uploadType is what classifyUpload decided about an upload before a byte
// of the payload has been looked at: which kind it is, the MIME the row
// will carry, and how it will be named on disk.
type uploadType struct {
	kind string
	mime string
	// name is the file's sanitized on-disk name (`file` kind) or the
	// canonical extension the id is suffixed with (`image` kind).
	name string
}

// relativePath places every attachment in its own `<thread>/<id>/` directory so
// pointer-fork `--add-dir` grants can expose an inherited attachment without
// granting the ancestor's whole thread directory (and any post-cut siblings).
// An image is named `<id><ext>`; a file keeps its sanitized filename.
func (u uploadType) relativePath(threadID, id string) string {
	if u.kind == store.AttachmentKindFile {
		return filepath.Join(sanitizeThreadID(threadID), id, u.name)
	}
	return filepath.Join(sanitizeThreadID(threadID), id, id+u.name)
}

// classifyUpload decides the kind from the declared MIME and the filename,
// without looking at the payload.
//
// A declared image MIME, or an image extension, means IMAGE — and an image
// then has to prove itself against its signature or the upload is refused.
// That asymmetry is the whole rule: an image can only ever be something the
// providers ingest as an image, so nothing is reclassified INTO the image
// kind, and image formats no provider ingests (heic, bmp, svg) are files.
//
// Everything else is a file at face value: the declared MIME is kept
// (bounded, `application/octet-stream` when absent) and no signature is
// checked, because there is no signature that would mean anything for an
// arbitrary file.
func classifyUpload(mimeType, filename string) (uploadType, error) {
	mime := strings.ToLower(strings.TrimSpace(mimeType))
	if ext, ok := allowedMIMEs[mime]; ok {
		return uploadType{kind: store.AttachmentKindImage, mime: mime, name: ext}, nil
	}
	if ext := strings.ToLower(filepath.Ext(filename)); ext != "" {
		if mimeFromExt, ok := allowedExtensions[ext]; ok {
			return uploadType{kind: store.AttachmentKindImage, mime: mimeFromExt, name: ext}, nil
		}
	}
	if mime == "" {
		mime = fallbackFileMIME
	}
	if len(mime) > MaxDeclaredMIMEBytes {
		return uploadType{}, fmt.Errorf("attachment: declared mime type is %d bytes, max %d", len(mime), MaxDeclaredMIMEBytes)
	}
	return uploadType{kind: store.AttachmentKindFile, mime: mime, name: sanitizeFilename(filename)}, nil
}

// sanitizeFilename turns a caller-supplied filename into one path segment
// that is safe to join under the attachment root on every platform we ship.
//
// It is a FILTER, not an allowlist, because the point of the file layout is
// that the agent-facing path carries the user's real filename. What it
// removes is what could make the name mean something other than "one leaf
// under this directory":
//
//   - path separators (both spellings) and `:`, which on Windows opens an
//     alternate data stream or a drive-relative path;
//   - control bytes and invalid UTF-8, which no filesystem should be asked
//     to hold and which mangle every log line the path appears in;
//   - leading dots, so `..` cannot survive as a name and no attachment
//     lands hidden;
//   - trailing dots and spaces, which Windows silently strips — a name that
//     changes on the way to disk is a path the metadata row is wrong about.
//
// The result is capped in BYTES on a rune boundary (filesystem limits are
// byte limits) and falls back to "file" when nothing survives. The join is
// re-verified afterwards by resolveWritePath regardless.
func sanitizeFilename(filename string) string {
	var b strings.Builder
	b.Grow(len(filename))
	for _, r := range strings.TrimSpace(filename) {
		switch {
		case r == '/' || r == '\\' || r == ':' || r == os.PathSeparator:
			continue
		case r < 0x20 || r == 0x7f:
			continue
		case r == utf8.RuneError:
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxFilenameBytes {
			break
		}
		b.WriteRune(r)
	}
	clean := strings.TrimRight(strings.TrimLeft(b.String(), "."), ". ")
	if clean == "" {
		return "file"
	}
	return clean
}

// DetectImageMIME identifies the image formats Agent Overflow can render.
// It reads signatures rather than trusting a filename or caller-provided
// content type, so filesystem-backed markdown images and uploaded
// attachments share one byte-level allowlist.
func DetectImageMIME(data []byte) (string, error) {
	if len(data) < 4 {
		return "", fmt.Errorf("attachment: image payload is too short")
	}
	if len(data) >= 8 &&
		data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' &&
		data[4] == 0x0D && data[5] == 0x0A && data[6] == 0x1A && data[7] == 0x0A {
		return "image/png", nil
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "image/jpeg", nil
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return "image/gif", nil
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp", nil
	}
	return "", fmt.Errorf("attachment: payload is not a supported image")
}

func validateImagePayload(mimeType string, data []byte) error {
	detected, err := DetectImageMIME(data)
	if err != nil {
		return err
	}
	want := mimeType
	if want == "image/jpg" {
		want = "image/jpeg"
	}
	if detected == want {
		return nil
	}
	return fmt.Errorf("attachment: payload does not match %s (detected %s)", mimeType, detected)
}

// sanitizeThreadID strips path separators from the thread id so it can be
// used as a directory segment. Thread ids in our system are UUIDs so this is
// defence in depth.
func sanitizeThreadID(threadID string) string {
	replacer := strings.NewReplacer(
		string(os.PathSeparator), "-",
		"/", "-",
		"\\", "-",
		"..", "-",
	)
	clean := replacer.Replace(strings.TrimSpace(threadID))
	if clean == "" {
		clean = "unknown"
	}
	return clean
}

func ensurePrivateTree(root string) error {
	if err := ensurePrivateDir(root); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return os.Chmod(path, privateDirPerm)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			return os.Chmod(path, sensitiveFilePerm)
		}
		return nil
	})
}

func ensurePrivateDir(path string) error {
	if err := os.MkdirAll(path, privateDirPerm); err != nil {
		return err
	}
	return os.Chmod(path, privateDirPerm)
}
