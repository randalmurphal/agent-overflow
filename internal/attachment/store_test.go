package attachment

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/store"
	"agent-overflow/internal/store/storetest"
	"agent-overflow/internal/testutil"
)

func newTestStores(t *testing.T) (*Store, *store.Store) {
	t.Helper()
	meta := storetest.Clone(t)

	tmpDir := t.TempDir()
	attStore, err := NewStore(Config{RootDir: tmpDir}, meta)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return attStore, meta
}

func seedThread(t *testing.T, meta *store.Store, id string) {
	t.Helper()
	project := testutil.EnsureProject(t, meta, "/tmp")
	now := time.Now().UnixMilli()
	thread := store.Thread{
		ID:            id,
		ProjectID:     project.ID,
		Title:         "Thread",
		Provider:      "claude",
		WorkspacePath: "/tmp",
		Model:         "claude-sonnet",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := meta.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
}

func pngData(t *testing.T) []byte {
	t.Helper()
	// 1x1 PNG (real header).
	return []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89,
	}
}

func jpegData(t *testing.T) []byte {
	t.Helper()
	return []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}
}

// uploadBytes is the tests' spelling of the streaming Upload for a payload
// they already hold in memory. Every test that is not ABOUT the streaming
// contract goes through it, so the length agreement — Upload's whole
// premise — is stated once rather than at forty call sites.
func uploadBytes(s *Store, threadID, filename, mimeType string, data []byte, createdAt int64) (store.Attachment, error) {
	return s.Upload(threadID, filename, mimeType, int64(len(data)), bytes.NewReader(data), createdAt)
}

func gifData(t *testing.T) []byte {
	t.Helper()
	return []byte("GIF89a\x01\x00\x01\x00")
}

// textData is a `file`-kind payload: bytes that are not any image the
// signature detector knows, so an upload accepting them proves the file
// path skipped the signature check entirely.
func textData(t *testing.T, s string) []byte {
	t.Helper()
	return []byte(s)
}

func TestNewStoreRejectsAnInvalidConfig(t *testing.T) {
	meta := storetest.Clone(t)
	for _, tc := range []struct {
		name    string
		cfg     Config
		meta    *store.Store
		wantErr string
	}{
		{"missing root", Config{}, meta, "root directory"},
		{"missing meta", Config{RootDir: t.TempDir()}, nil, ""},
		{"negative max size", Config{RootDir: t.TempDir(), MaxSize: -1}, meta, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewStore(tc.cfg, tc.meta); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("NewStore = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestNewStoreRepairsPrivatePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not stable on Windows")
	}
	meta := storetest.Clone(t)

	root := filepath.Join(t.TempDir(), "attachments")
	threadDir := filepath.Join(root, "thread-a")
	filePath := filepath.Join(threadDir, "image.png")
	if err := os.MkdirAll(threadDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filePath, []byte("png"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if _, err := NewStore(Config{RootDir: root}, meta); err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	assertMode(t, root, 0o700)
	assertMode(t, threadDir, 0o700)
	assertMode(t, filePath, 0o600)
}

func TestUploadAndReadRoundTrip(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	record, err := uploadBytes(attStore, "t1", "pic.png", "image/png", pngData(t), 1000)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if record.ID == "" {
		t.Fatal("expected generated id")
	}
	if record.ThreadID != "t1" {
		t.Fatalf("ThreadID: got %q", record.ThreadID)
	}
	if record.Filename != "pic.png" {
		t.Fatalf("Filename: got %q", record.Filename)
	}
	if record.MimeType != "image/png" {
		t.Fatalf("MimeType: got %q", record.MimeType)
	}
	if !strings.HasSuffix(record.RelativePath, ".png") {
		t.Fatalf("RelativePath should end .png, got %q", record.RelativePath)
	}
	if !strings.HasPrefix(record.RelativePath, "t1/") {
		t.Fatalf("RelativePath should be per-thread, got %q", record.RelativePath)
	}
	if record.Size <= 0 {
		t.Fatalf("Size should be >0, got %d", record.Size)
	}

	readBack, bytes, err := attStore.ReadBytes(record.ID)
	if err != nil {
		t.Fatalf("ReadBytes: %v", err)
	}
	if readBack.ID != record.ID {
		t.Fatalf("ID mismatch: got %q want %q", readBack.ID, record.ID)
	}
	if len(bytes) != int(record.Size) {
		t.Fatalf("size mismatch: got %d want %d", len(bytes), record.Size)
	}
	if runtime.GOOS != "windows" {
		_, path, ok, err := attStore.Get(record.ID)
		if err != nil || !ok {
			t.Fatalf("Get: ok=%v err=%v", ok, err)
		}
		assertMode(t, filepath.Dir(path), 0o700)
		assertMode(t, path, 0o600)
	}
}

// A non-image MIME is no longer a rejection: it is the `file` kind, kept
// at face value with no signature check. The bytes here ARE a PNG and the
// row still says application/x-msdownload — declaring an image is what
// makes an image, and this upload declared none.
func TestUploadNonImageMimeBecomesFile(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	record, err := uploadBytes(attStore, "t1", "evil.exe", "application/x-msdownload", pngData(t), 0)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if record.Kind != store.AttachmentKindFile {
		t.Fatalf("Kind: got %q want %q", record.Kind, store.AttachmentKindFile)
	}
	if record.MimeType != "application/x-msdownload" {
		t.Fatalf("MimeType: got %q, declared type should survive verbatim", record.MimeType)
	}
	if want := "t1/" + record.ID + "/evil.exe"; record.RelativePath != want {
		t.Fatalf("RelativePath: got %q want %q", record.RelativePath, want)
	}
}

// The kind rule in one table. The asymmetry is the point: declaring (or
// naming) an image is a PROMISE the bytes must keep, and everything else
// is a file with no promise to keep.
func TestUploadKindRule(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	cases := []struct {
		name     string
		filename string
		mime     string
		data     []byte
		wantKind string
		wantMIME string
		wantErr  string
	}{
		{"declared-image-mime", "a.png", "image/png", pngData(t), store.AttachmentKindImage, "image/png", ""},
		{"image-extension-no-mime", "a.jpg", "", jpegData(t), store.AttachmentKindImage, "image/jpeg", ""},
		{"image-extension-wrong-mime", "a.gif", "text/plain", gifData(t), store.AttachmentKindImage, "image/gif", ""},
		{"declared-image-mime-lying", "a.png", "image/png", jpegData(t), "", "", "payload does not match image/png"},
		{"image-extension-lying", "a.png", "", jpegData(t), "", "", "does not match image/png"},
		// An image format no provider ingests is a FILE, and is never
		// asked to prove itself — these bytes are a PNG, not a heic.
		{"unignested-image-format", "shot.heic", "image/heic", pngData(t), store.AttachmentKindFile, "image/heic", ""},
		{"svg", "logo.svg", "image/svg+xml", pngData(t), store.AttachmentKindFile, "image/svg+xml", ""},
		{"pdf", "report.pdf", "application/pdf", textData(t, "%PDF-1.7"), store.AttachmentKindFile, "application/pdf", ""},
		{"no-mime-no-extension", "LICENSE", "", textData(t, "MIT"), store.AttachmentKindFile, fallbackFileMIME, ""},
		{"mime-is-normalised", "a.PNG", "  IMAGE/PNG  ", pngData(t), store.AttachmentKindImage, "image/png", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record, err := uploadBytes(attStore, "t1", tc.filename, tc.mime, tc.data, 0)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err: got %v want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Upload: %v", err)
			}
			if record.Kind != tc.wantKind {
				t.Errorf("Kind: got %q want %q", record.Kind, tc.wantKind)
			}
			if record.MimeType != tc.wantMIME {
				t.Errorf("MimeType: got %q want %q", record.MimeType, tc.wantMIME)
			}
		})
	}
}

// A declared MIME is the only unbounded caller-controlled string a `file`
// row stores, so it is the only one that needs a bound.
func TestUploadRejectsOversizedDeclaredMIME(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	_, err := uploadBytes(attStore, "t1", "blob.bin", strings.Repeat("x", MaxDeclaredMIMEBytes+1), textData(t, "hi"), 0)
	if err == nil || !strings.Contains(err.Error(), "declared mime type") {
		t.Fatalf("expected declared-mime bound error, got %v", err)
	}
}

// The kind decides the cap, and the kind is decided first — so a PNG over
// the image cap is refused at 10 MiB instead of sliding under the 50 MiB
// file one.
func TestUploadEnforcesCapPerKind(t *testing.T) {
	meta := storetest.Clone(t)
	attStore, err := NewStore(Config{RootDir: t.TempDir(), MaxSize: 64, MaxFileSize: 4096}, meta)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	seedThread(t, meta, "t1")

	oversizeImage := append(pngData(t), make([]byte, 128)...)
	if _, err := uploadBytes(attStore, "t1", "big.png", "image/png", oversizeImage, 0); err == nil ||
		!strings.Contains(err.Error(), "exceeds limit 64") {
		t.Fatalf("image over the image cap: got %v, want limit 64", err)
	}
	// The same byte count as a file: under the file cap, accepted.
	if _, err := uploadBytes(attStore, "t1", "big.bin", "application/octet-stream", oversizeImage, 0); err != nil {
		t.Fatalf("file under the file cap: %v", err)
	}
	big := make([]byte, 8192)
	if _, err := uploadBytes(attStore, "t1", "huge.bin", "application/octet-stream", big, 0); err == nil ||
		!strings.Contains(err.Error(), "exceeds limit 4096") {
		t.Fatalf("file over the file cap: got %v, want limit 4096", err)
	}
}

// The kind, not the MIME, is what makes bytes servable. A `file` never
// leaves this package as bytes or as a thumbnail.
func TestFileKindRefusesByteAccessors(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	record, err := uploadBytes(attStore, "t1", "report.pdf", "application/pdf", textData(t, "%PDF-1.7"), 0)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, _, err := attStore.ReadThreadBytes("t1", record.ID); !errors.Is(err, ErrNotAnImage) {
		t.Errorf("ReadThreadBytes: got %v want ErrNotAnImage", err)
	}
	if _, _, err := attStore.OriginalSize("t1", record.ID); !errors.Is(err, ErrNotAnImage) {
		t.Errorf("OriginalSize: got %v want ErrNotAnImage", err)
	}
	if _, _, err := attStore.Thumbnail("t1", record.ID); !errors.Is(err, ErrNotAnImage) {
		t.Errorf("Thumbnail: got %v want ErrNotAnImage", err)
	}
	// The path accessor is the file's delivery route and stays open.
	if _, path, err := attStore.PathForThread("t1", record.ID); err != nil || filepath.Base(path) != "report.pdf" {
		t.Errorf("PathForThread: path=%q err=%v", path, err)
	}
}

// A file owns its `<id>` directory, so that is what Delete takes — an
// empty directory per deleted attachment would otherwise accumulate under
// every thread forever.
func TestDeleteRemovesFileDirectory(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	record, err := uploadBytes(attStore, "t1", "report.pdf", "application/pdf", textData(t, "%PDF-1.7"), 0)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	dir := filepath.Join(attStore.root, "t1", record.ID)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("expected file dir: %v", err)
	}
	if err := attStore.Delete("t1", record.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("file dir survived Delete: %v", err)
	}
}

// Deleting is at least as privileged as reading: a foreign thread id is
// refused before anything is removed, so a stale id from a closed composer
// or one sent by any client leaves both the row and the bytes
// intact. Covers both kinds because a file's delete takes a whole
// directory, which is the more destructive of the two.
func TestDeleteRefusesForeignThread(t *testing.T) {
	for _, tc := range []struct {
		name     string
		filename string
		mime     string
		data     []byte
	}{
		{"image", "pic.png", "image/png", pngData(t)},
		{"file", "report.pdf", "application/pdf", textData(t, "%PDF-1.7")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attStore, meta := newTestStores(t)
			seedThread(t, meta, "owner")
			seedThread(t, meta, "intruder")

			record, err := uploadBytes(attStore, "owner", tc.filename, tc.mime, tc.data, 0)
			if err != nil {
				t.Fatalf("Upload: %v", err)
			}
			diskPath := filepath.Join(attStore.root, record.RelativePath)

			err = attStore.Delete("intruder", record.ID)
			if err == nil {
				t.Fatal("expected a foreign-thread delete to be refused")
			}
			if !strings.Contains(err.Error(), "belongs to thread") {
				t.Fatalf("expected an ownership error, got %v", err)
			}

			if _, _, ok, err := attStore.Get(record.ID); err != nil || !ok {
				t.Fatalf("row destroyed by a refused delete: ok=%v err=%v", ok, err)
			}
			if _, err := os.Stat(diskPath); err != nil {
				t.Fatalf("bytes destroyed by a refused delete: %v", err)
			}

			// The owner can still delete it, so the refusal is the check
			// and not a wedge.
			if err := attStore.Delete("owner", record.ID); err != nil {
				t.Fatalf("owner Delete: %v", err)
			}
		})
	}
}

// CopyToThread is the clone primitive the cross-thread draft path uses. It
// copies bytes on disk under the same tmp-then-rename invariant, preserves
// the kind (rather than re-deriving one), and keeps the ownership boundary
// so a stale cross-thread id cannot pull another thread's file.
func TestCopyToThreadClonesBothKinds(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")
	seedThread(t, meta, "t2")

	image, err := uploadBytes(attStore, "t1", "pic.png", "image/png", pngData(t), 0)
	if err != nil {
		t.Fatalf("Upload image: %v", err)
	}
	file, err := uploadBytes(attStore, "t1", "report.pdf", "application/pdf", textData(t, "%PDF-1.7"), 0)
	if err != nil {
		t.Fatalf("Upload file: %v", err)
	}

	for _, source := range []store.Attachment{image, file} {
		clone, err := attStore.CopyToThread("t1", "t2", source.ID, 7)
		if err != nil {
			t.Fatalf("CopyToThread(%s): %v", source.Kind, err)
		}
		if clone.ID == source.ID {
			t.Fatalf("clone reused the source id")
		}
		if clone.ThreadID != "t2" || clone.Kind != source.Kind ||
			clone.Filename != source.Filename || clone.MimeType != source.MimeType || clone.Size != source.Size {
			t.Fatalf("clone did not preserve the row: %+v vs %+v", clone, source)
		}
		if clone.CreatedAt != 7 {
			t.Fatalf("CreatedAt: got %d want 7", clone.CreatedAt)
		}
		_, clonePath, ok, err := attStore.Get(clone.ID)
		if err != nil || !ok {
			t.Fatalf("Get clone: ok=%v err=%v", ok, err)
		}
		_, sourcePath, _, _ := attStore.Get(source.ID)
		got, err := os.ReadFile(clonePath)
		if err != nil {
			t.Fatalf("read clone: %v", err)
		}
		want, err := os.ReadFile(sourcePath)
		if err != nil {
			t.Fatalf("read source: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("clone bytes differ from source")
		}
		if filepath.Base(clonePath) != filepath.Base(sourcePath) && source.Kind == store.AttachmentKindFile {
			t.Fatalf("file clone lost its name: %q", clonePath)
		}
	}

	// Ownership: the source thread is a parameter precisely so this fails.
	if _, err := attStore.CopyToThread("t2", "t2", image.ID, 0); err == nil {
		t.Fatal("expected cross-thread clone of a t1 attachment to be refused")
	}
}

func TestPromptLineFormat(t *testing.T) {
	line := PromptLine(store.Attachment{
		Filename: "report.pdf",
		MimeType: "application/pdf",
		Size:     1258291,
	}, "/home/u/.config/agent-overflow/attachments/th/id/report.pdf")
	want := `[Attached file "report.pdf" (application/pdf, 1.2 MB) is saved at: /home/u/.config/agent-overflow/attachments/th/id/report.pdf]`
	if line != want {
		t.Fatalf("PromptLine:\n got %s\nwant %s", line, want)
	}
}

// Mirrors formatAttachmentSize in frontend/src/lib/types/attachment.ts.
func TestFormatSize(t *testing.T) {
	cases := []struct {
		bytes int64
		want  string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1024*1024 - 1, "1024.0 KB"},
		{1024 * 1024, "1.0 MB"},
		{52428800, "50.0 MB"},
	}
	for _, tc := range cases {
		if got := FormatSize(tc.bytes); got != tc.want {
			t.Errorf("FormatSize(%d): got %q want %q", tc.bytes, got, tc.want)
		}
	}
}

// TestUploadCapsABodyThatOverruns pins the bound INSIDE Upload rather than
// at its caller: a body that keeps going past the store's own limit is cut
// off and refused, so a caller that forgot its own cap still cannot make
// this store write past MaxSize.
func TestUploadCapsABodyThatOverruns(t *testing.T) {
	meta := storetest.Clone(t)
	root := t.TempDir()
	attStore, err := NewStore(Config{RootDir: root, MaxSize: 64}, meta)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	seedThread(t, meta, "t1")

	// Declares a size the store accepts, then hands over ten times that
	// many bytes.
	payload := append(pngData(t), make([]byte, 640)...)
	_, err = attStore.Upload("t1", "pic.png", "image/png", 32, bytes.NewReader(payload), 0)
	if err == nil || !strings.Contains(err.Error(), "declared") {
		t.Fatalf("expected a length disagreement, got %v", err)
	}
	assertNoStoredBytes(t, attStore, meta, "t1")
}

// TestUploadRejectsShortBody pins the length agreement in the direction a
// dropped connection produces: the declared size is what the metadata row
// records, so a body that stops early must fail rather than land a row
// whose Size is a lie about the file beside it.
func TestUploadRejectsShortBody(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	payload := pngData(t)
	_, err := attStore.Upload("t1", "pic.png", "image/png", int64(len(payload))+8, bytes.NewReader(payload), 0)
	if err == nil || !strings.Contains(err.Error(), "declared") {
		t.Fatalf("expected a length disagreement, got %v", err)
	}
	assertNoStoredBytes(t, attStore, meta, "t1")
}

// TestUploadRejectsMidStreamFailure covers the failure a network body has
// and an in-memory one does not: the reader errors part-way, after the
// signature already validated and bytes are already on disk.
func TestUploadRejectsMidStreamFailure(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	// Longer than the copy buffer, so the signature peek is satisfied from
	// bytes already read and the failure lands during the copy — after the
	// staging file exists and has content in it, which is the state the
	// deferred cleanup is for.
	prefix := append(pngData(t), make([]byte, 2*copyBufferSize)...)
	body := io.MultiReader(bytes.NewReader(prefix), errReader{})
	_, err := attStore.Upload("t1", "pic.png", "image/png", int64(len(prefix))+1024, body, 0)
	if err == nil || !strings.Contains(err.Error(), "write payload") {
		t.Fatalf("expected the read failure to surface, got %v", err)
	}
	assertNoStoredBytes(t, attStore, meta, "t1")
}

// errReader fails every read, standing in for a connection that dropped
// mid-transfer.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("body went away") }

// assertNoStoredBytes checks that a refused upload left neither a metadata
// row nor a file — including the .tmp staging file, which is the one a
// streaming write can leave behind and a single os.WriteFile could not.
func assertNoStoredBytes(t *testing.T, attStore *Store, meta *store.Store, threadID string) {
	t.Helper()
	list, err := meta.ListAttachments(threadID)
	if err != nil {
		t.Fatalf("ListAttachments: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("expected no metadata rows after a refused upload, got %d", len(list))
	}
	entries, err := os.ReadDir(filepath.Join(attStore.root, threadID))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected no files after a refused upload, got %+v", entries)
	}
}

// TestOpenThreadStreamsStoredBytes is the read half: the handle hands back
// exactly what Upload stored, and refuses a cross-thread id on the same
// terms ReadThreadBytes does.
func TestOpenThreadStreamsStoredBytes(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")
	seedThread(t, meta, "t2")

	payload := pngData(t)
	record, err := uploadBytes(attStore, "t1", "pic.png", "image/png", payload, 0)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}

	content, err := attStore.OpenThread("t1", record.ID)
	if err != nil {
		t.Fatalf("OpenThread: %v", err)
	}
	defer func() {
		if err := content.File.Close(); err != nil {
			t.Errorf("close attachment: %v", err)
		}
	}()
	if content.Record.ID != record.ID {
		t.Fatalf("Record.ID = %q, want %q", content.Record.ID, record.ID)
	}
	if content.ModTime.IsZero() {
		t.Fatal("ModTime is zero; a conditional request would have nothing to compare")
	}
	got, err := io.ReadAll(content.File)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("streamed %d bytes, stored %d", len(got), len(payload))
	}

	if _, err := attStore.OpenThread("t2", record.ID); err == nil {
		t.Fatal("expected a cross-thread id to be refused")
	}
}

func TestUploadRequiresThreadID(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	_, err := uploadBytes(attStore, "   ", "pic.png", "image/png", pngData(t), 0)
	if err == nil {
		t.Fatal("expected thread id required")
	}
}

func TestUploadRollsBackOnMetaFailure(t *testing.T) {
	attStore, _ := newTestStores(t)
	// No thread seeded — insert will fail due to FK.
	_, err := uploadBytes(attStore, "missing-thread", "pic.png", "image/png", pngData(t), 0)
	if err == nil {
		t.Fatal("expected FK failure")
	}

	// After A9: no final file, no tmp file — the tmp was removed during
	// rollback so no .tmp orphan leaks either.
	threadDir := filepath.Join(attStore.root, "missing-thread")
	entries, err := os.ReadDir(threadDir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected no orphan files on rollback, got %+v", entries)
	}

	// The staging file lives at the attachment root, outside the thread
	// directory: walk the whole root for any .tmp file.
	err = filepath.Walk(attStore.root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, ".tmp") {
			t.Errorf("tmp file leaked: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
}

// TestUploadFilenameFuzz exercises the filename-validation surface with
// adversarial inputs: path traversal, embedded null bytes, newlines, and
// mixed-case extensions. Every case must either be rejected or produce
// a record whose final on-disk path stays under the root.
// TestUploadFilenameFuzz walks awkward filenames through BOTH kinds. The
// file kind is the one that matters most: an image's filename is discarded
// in favour of `<id><ext>`, while a file's is sanitized and written to disk
// verbatim, so it is the only path where a caller's string becomes a path
// segment.
func TestUploadFilenameFuzz(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")

	filenames := []string{
		"../etc/passwd.png",
		"../../../../../../etc/passwd",
		"..",
		"...",
		"pic\x00.png",
		"pic\n.png",
		"PIC.PNG",
		"..png",
		"pic",
		".",
		".ssh/authorized_keys",
		`C:\Windows\System32\drivers\etc\hosts`,
		"stream.txt:$DATA",
		"trailing. ",
		"  spaced  .pdf",
		strings.Repeat("é", 400) + ".pdf",
		"\xff\xfe broken utf8.bin",
	}
	kinds := []struct {
		name string
		mime string
		data []byte
	}{
		{"image", "image/png", pngData(t)},
		{"file", "application/octet-stream", textData(t, "payload")},
	}
	absRoot, err := filepath.Abs(attStore.root)
	if err != nil {
		t.Fatalf("abs root: %v", err)
	}
	for _, kind := range kinds {
		for _, filename := range filenames {
			t.Run(kind.name+"/"+strconv.Quote(filename), func(t *testing.T) {
				record, err := uploadBytes(attStore, "t1", filename, kind.mime, kind.data, 0)
				if err != nil {
					// Rejected — acceptable. No orphan files should exist.
					return
				}
				// Accepted — the final on-disk path MUST stay under root.
				absFile, _ := filepath.Abs(filepath.Join(attStore.root, record.RelativePath))
				if !strings.HasPrefix(absFile, absRoot+string(os.PathSeparator)) {
					t.Fatalf("accepted filename %q produced path escaping root: %q", filename, absFile)
				}
				// Every attachment lives under its own `<thread>/<id>/` directory:
				// containment alone would still pass for a name that walked
				// into a SIBLING thread's directory.
				want := "t1/" + record.ID + "/" + filepath.Base(record.RelativePath)
				if record.Kind == store.AttachmentKindImage {
					want = "t1/" + record.ID + "/" + record.ID + filepath.Ext(record.RelativePath)
				}
				if record.RelativePath != want {
					t.Fatalf("RelativePath %q is not the %s layout (%q)", record.RelativePath, record.Kind, want)
				}
				if strings.Contains(record.RelativePath, "..") {
					t.Fatalf("RelativePath kept a '..' segment: %q", record.RelativePath)
				}
				if base := filepath.Base(record.RelativePath); len(base) > maxFilenameBytes {
					t.Fatalf("on-disk name is %d bytes, over the %d cap: %q", len(base), maxFilenameBytes, base)
				}
				// The file must actually exist (not a phantom row).
				if _, err := os.Stat(absFile); err != nil {
					t.Fatalf("accepted record missing on disk: %v", err)
				}
			})
		}
	}
}

// TestPathForThreadReturnsOwnedPath proves the path-only accessor returns the
// resolved absolute path for an attachment owned by the thread, and refuses both
// a cross-thread id (the ownership boundary it shares with ReadThreadBytes) and
// a missing id — so a stale id can't reference another thread's file by path.
func TestPathForThreadReturnsOwnedPath(t *testing.T) {
	attStore, meta := newTestStores(t)
	seedThread(t, meta, "t1")
	seedThread(t, meta, "t2")

	record, err := uploadBytes(attStore, "t1", "pic.png", "image/png", pngData(t), 0)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}

	// Owner thread: returns the record and the resolved absolute path, which
	// must point at the real on-disk file.
	gotRecord, path, err := attStore.PathForThread("t1", record.ID)
	if err != nil {
		t.Fatalf("PathForThread(owner): %v", err)
	}
	if gotRecord.ID != record.ID {
		t.Errorf("record id = %q, want %q", gotRecord.ID, record.ID)
	}
	if want := filepath.Join(attStore.root, record.RelativePath); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}
	if !filepath.IsAbs(path) {
		t.Errorf("path %q is not absolute", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("returned path does not exist on disk: %v", err)
	}

	// Wrong thread: the ownership check refuses it and no path leaks.
	if _, p, err := attStore.PathForThread("t2", record.ID); err == nil {
		t.Errorf("PathForThread for a cross-thread id should error, got path %q", p)
	}

	// Missing id: not found, not a panic.
	if _, _, err := attStore.PathForThread("t1", "does-not-exist"); err == nil {
		t.Error("PathForThread for a missing id should error")
	}
}

func TestResolveAbsoluteRejectsTraversal(t *testing.T) {
	attStore, _ := newTestStores(t)
	if _, err := attStore.resolveAbsolute("../etc/passwd"); err == nil {
		t.Fatal("expected rejection of traversal path")
	}
	if _, err := attStore.resolveAbsolute("/etc/passwd"); err == nil {
		t.Fatal("expected rejection of absolute path")
	}
	if _, err := attStore.resolveAbsolute(""); err == nil {
		t.Fatal("expected rejection of empty path")
	}
}

func TestUploadSanitisesThreadIDToPreventEscape(t *testing.T) {
	attStore, meta := newTestStores(t)

	// Seed a thread whose literal id contains path separators — it can
	// exist in the DB, but on disk the id must be sanitised.
	threadID := "../../evil"
	seedThread(t, meta, threadID)

	record, err := uploadBytes(attStore, threadID, "evil.png", "image/png", pngData(t), 0)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if strings.Contains(record.RelativePath, "..") {
		t.Fatalf("relative path must not contain '..': %q", record.RelativePath)
	}
	// The file must live inside the configured root.
	absPath := filepath.Join(attStore.root, record.RelativePath)
	if !strings.HasPrefix(absPath, attStore.root) {
		t.Fatalf("path %q escaped root %q", absPath, attStore.root)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("mode %s = %o, want %o", path, got, want)
	}
}

func TestDeleteFailurePreservesOwnershipForRetry(t *testing.T) {
	attachments, metadata := newTestStores(t)
	seedThread(t, metadata, "draft")
	record, err := uploadBytes(attachments, "draft", "image.gif", "image/gif", gifData(t), 1)
	if err != nil {
		t.Fatal(err)
	}
	_, path, err := attachments.PathForThread("draft", record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// A nonempty directory makes removal fail on every platform, including root.
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "blocker"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := attachments.Delete("draft", record.ID); err == nil {
		t.Fatal("expected file removal failure")
	}
	if owned, err := metadata.OwnsAttachment("draft", record.ID); err != nil || !owned {
		t.Fatalf("lost cleanup ownership: %v %v", owned, err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := attachments.Delete("draft", record.ID); err != nil {
		t.Fatal(err)
	}
	if owned, err := metadata.OwnsAttachment("draft", record.ID); err != nil || owned {
		t.Fatalf("cleanup did not finish: %v %v", owned, err)
	}
}

func TestDeletePerAttachmentDirWithStraySiblingFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		file string
		mime string
		data []byte
	}{
		{"image", "shot.png", "image/png", pngData(t)},
		{"file", "notes.txt", "text/plain", textData(t, "hello")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attachments, metadata := newTestStores(t)
			seedThread(t, metadata, "t1")
			record, err := uploadBytes(attachments, "t1", tc.file, tc.mime, tc.data, 1)
			if err != nil {
				t.Fatal(err)
			}
			_, path, err := attachments.PathForThread("t1", record.ID)
			if err != nil {
				t.Fatal(err)
			}
			attDir := filepath.Dir(path)
			if err := os.WriteFile(filepath.Join(attDir, ".DS_Store"), []byte("finder"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := attachments.Delete("t1", record.ID); err != nil {
				t.Fatalf("Delete with .DS_Store sibling: %v", err)
			}
			if owned, err := metadata.OwnsAttachment("t1", record.ID); err != nil || owned {
				t.Fatalf("OwnsAttachment after Delete = (%v, %v), want (false, nil)", owned, err)
			}
			if _, err := os.Stat(attDir); !os.IsNotExist(err) {
				t.Fatalf("per-attachment dir %s still exists after Delete: %v", attDir, err)
			}
		})
	}
}

func TestDeleteSiblingRemovalFailurePreservesPayloadBytes(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod-protected sibling directory test requires non-root Unix semantics")
	}
	attachments, metadata := newTestStores(t)
	seedThread(t, metadata, "t1")
	want := pngData(t)
	record, err := uploadBytes(attachments, "t1", "shot.png", "image/png", want, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, path, err := attachments.PathForThread("t1", record.ID)
	if err != nil {
		t.Fatal(err)
	}
	attDir := filepath.Dir(path)
	lockedDir := filepath.Join(attDir, "locked-sidecar")
	if err := os.Mkdir(lockedDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockedDir, "blocker"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockedDir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0700) })

	if err := attachments.Delete("t1", record.ID); err == nil {
		t.Fatal("expected Delete to fail when a sibling dir cannot be removed")
	}
	// Ownership rolled back AND the payload bytes must still be intact and readable.
	if owned, err := metadata.OwnsAttachment("t1", record.ID); err != nil || !owned {
		t.Fatalf("OwnsAttachment after failed Delete = (%v, %v), want (true, nil)", owned, err)
	}
	_, got, err := attachments.ReadThreadBytes("t1", record.ID)
	if err != nil {
		t.Fatalf("ReadThreadBytes after failed Delete: %v (payload was unlinked before sibling failure)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("payload bytes changed after failed Delete")
	}

	// Once the blocker is cleared, retry succeeds cleanly.
	if err := os.Chmod(lockedDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := attachments.Delete("t1", record.ID); err != nil {
		t.Fatalf("retry Delete after unlocking sibling: %v", err)
	}
	if owned, err := metadata.OwnsAttachment("t1", record.ID); err != nil || owned {
		t.Fatalf("OwnsAttachment after retry Delete = (%v, %v), want (false, nil)", owned, err)
	}
}

func TestDeleteDoesNotFollowSymlinkedAttachmentDirOrSibling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink deletion boundary test requires Unix symlink permissions")
	}
	attachments, metadata := newTestStores(t)
	seedThread(t, metadata, "t1")

	// Case 1: `<thread>/<id>` itself replaced with a symlink to an external dir.
	rec1, err := uploadBytes(attachments, "t1", "shot.png", "image/png", pngData(t), 1)
	if err != nil {
		t.Fatal(err)
	}
	_, path1, err := attachments.PathForThread("t1", rec1.ID)
	if err != nil {
		t.Fatal(err)
	}
	attDir1 := filepath.Dir(path1)
	externalDir1 := t.TempDir()
	sentinel1 := filepath.Join(externalDir1, "keep-me.txt")
	if err := os.WriteFile(sentinel1, []byte("precious-1"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(attDir1); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir1, attDir1); err != nil {
		t.Fatal(err)
	}
	if err := attachments.Delete("t1", rec1.ID); err != nil {
		t.Fatalf("Delete on symlinked attachment dir: %v", err)
	}
	if data, err := os.ReadFile(sentinel1); err != nil || string(data) != "precious-1" {
		t.Fatalf("external sentinel1 damaged after Delete: data=%q err=%v", string(data), err)
	}
	if _, err := os.Lstat(attDir1); !os.IsNotExist(err) {
		t.Fatalf("symlink %s still exists after Delete: %v", attDir1, err)
	}

	// Case 2: real `<thread>/<id>` containing a symlinked sibling pointing to an external dir.
	rec2, err := uploadBytes(attachments, "t1", "doc.txt", "text/plain", textData(t, "hello"), 2)
	if err != nil {
		t.Fatal(err)
	}
	_, path2, err := attachments.PathForThread("t1", rec2.ID)
	if err != nil {
		t.Fatal(err)
	}
	attDir2 := filepath.Dir(path2)
	externalDir2 := t.TempDir()
	sentinel2 := filepath.Join(externalDir2, "keep-me.txt")
	if err := os.WriteFile(sentinel2, []byte("precious-2"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir2, filepath.Join(attDir2, "sidecar-link")); err != nil {
		t.Fatal(err)
	}
	if err := attachments.Delete("t1", rec2.ID); err != nil {
		t.Fatalf("Delete with symlinked sibling: %v", err)
	}
	if data, err := os.ReadFile(sentinel2); err != nil || string(data) != "precious-2" {
		t.Fatalf("external sentinel2 damaged after Delete: data=%q err=%v", string(data), err)
	}
}

func TestDeleteRejectsSymlinkSwapBetweenLstatAndOpenRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink swap test requires Unix symlink permissions")
	}
	attachments, metadata := newTestStores(t)
	seedThread(t, metadata, "t1")

	victim, err := uploadBytes(attachments, "t1", "victim.txt", "text/plain", textData(t, "victim-bytes"), 1)
	if err != nil {
		t.Fatal(err)
	}
	target, err := uploadBytes(attachments, "t1", "target.txt", "text/plain", textData(t, "target-bytes"), 2)
	if err != nil {
		t.Fatal(err)
	}
	_, victimPath, err := attachments.PathForThread("t1", victim.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, targetPath, err := attachments.PathForThread("t1", target.ID)
	if err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Dir(targetPath)

	// Deterministically swap targetDir for a relative symlink pointing at
	// victim's per-attachment directory between root.Lstat and root.OpenRoot.
	attachments.afterAttachmentDirLstat = func() {
		if err := os.RemoveAll(targetDir); err != nil {
			t.Errorf("remove targetDir in hook: %v", err)
			return
		}
		if err := os.Symlink(victim.ID, targetDir); err != nil {
			t.Errorf("symlink swap in hook: %v", err)
		}
	}

	if err := attachments.Delete("t1", target.ID); err == nil {
		t.Fatal("Delete succeeded across symlink swap between Lstat and OpenRoot, want error")
	}
	got, err := os.ReadFile(victimPath)
	if err != nil || string(got) != "victim-bytes" {
		t.Fatalf("victim attachment damaged after swapped Delete: data=%q err=%v", string(got), err)
	}
}

func TestCopySyncFailureKeepsSourceAndRemovesDestination(t *testing.T) {
	for _, kind := range []string{"image", "file"} {
		t.Run(kind, func(t *testing.T) {
			s, meta := newTestStores(t)
			seedThread(t, meta, "source")
			seedThread(t, meta, "target")
			name, mime, data := "picture.gif", "image/gif", gifData(t)
			if kind == "file" {
				name, mime, data = "notes.txt", "text/plain", []byte("file bytes")
			}
			record, err := uploadBytes(s, "source", name, mime, data, 1)
			if err != nil {
				t.Fatal(err)
			}
			failure := errors.New("disk sync failed")
			s.syncCopy = func(root, path string) error {
				if err := syncCopiedAttachment(root, path); err != nil {
					t.Fatal(err)
				}
				return failure
			}
			if _, err := s.CopyToThread("source", "target", record.ID, 2); !errors.Is(err, failure) {
				t.Fatalf("sync failure lost: %v", err)
			}
			if rows, err := s.List("target"); err != nil || len(rows) != 0 {
				t.Fatalf("failed copy published: %+v %v", rows, err)
			}
			if err := filepath.WalkDir(filepath.Join(s.root, "target"), func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !entry.IsDir() {
					t.Errorf("failed copy left file: %s", path)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			_, path, err := s.PathForThread("source", record.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("source lost: %q %v", got, err)
			}
		})
	}
}
