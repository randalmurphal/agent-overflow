package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"agent-overflow/internal/attachment"
	"agent-overflow/internal/store"
	"agent-overflow/internal/transport"
)

// Attachment BYTES do not ride the RPC wire (wave 6b). They used to: an
// upload arrived base64-encoded inside one WS frame and a full-size read
// went back the same way, so a 10 MiB image became a ~13.4 MB frame on the
// socket that also carries the live event stream.
//
// What crosses the RPC wire now is a TICKET. A client asks one of the two
// Mint methods below — scope-gated like every other bound method, and
// re-checking its own arguments rather than trusting the route to — and
// gets back a relative URL good for exactly one transfer of exactly one
// attachment. The bytes then stream over plain HTTP
// (internal/transport/attachmentroutes.go).
//
// This is not the static file server the old GetAttachmentData comment
// said we were avoiding, and the difference is worth naming: nothing under
// /attachments/ is reachable by path. A URL without a live, unspent,
// subject-matching ticket is a 404, so the thing an operator would worry
// about a file server for — a guessable path serving somebody's screenshot
// — has no way to happen.

// MintAttachmentUploadTicket authorizes ONE attachment upload and returns
// the relative URL its bytes go to.
//
// The three metadata arguments are fixed HERE, travel inside the ticket,
// and are what the stored row will say. The upload request contributes the
// bytes and nothing else, so a client cannot describe its payload as one
// thing while minting and another thing while sending.
//
// Both checks are deliberately duplicated with the attachment store's own.
// Refusing an oversize payload BEFORE it is sent turns "50 MiB of upload,
// then a rejection" into one failed round trip, which on a phone is the
// whole difference; the store still checks again, and for an image its
// signature check is the one a content type cannot talk its way past.
//
// The cap is the KIND's (docs/specs/file-attachments.md): the kind is
// decided here from the declared type and filename, exactly as the store
// decides it, so a 30 MiB PNG is refused at the image cap rather than
// sliding under the file one.
//
//ao:scope attachments:write
func (a *App) MintAttachmentUploadTicket(threadID, filename, mimeType string, sizeBytes int64) (string, error) {
	if a.attachments == nil {
		return "", fmt.Errorf("attachment store not initialized")
	}
	server := a.transportServer.Load()
	if server == nil {
		return "", fmt.Errorf("attachment: transport is not serving")
	}
	// Classified rather than echoed: the store persists the kind and the
	// canonical type it derives, so minting with the raw type would put a
	// value in the ticket that disagrees with the row the transfer creates.
	kind, normalizedMIME, err := attachment.ClassifyUpload(mimeType, filename)
	if err != nil {
		return "", err
	}
	if limit := a.attachments.MaxSizeFor(kind); sizeBytes > limit {
		return "", fmt.Errorf("attachment: payload %d bytes exceeds limit %d", sizeBytes, limit)
	}
	return server.MintAttachmentUploadTicket(threadID, filename, normalizedMIME, sizeBytes)
}

// MintAttachmentDownloadTicket authorizes ONE read of one thread-owned
// attachment and returns the relative URL its bytes come from.
//
// The thread-ownership check runs here, on metadata, before any ticket
// exists — the same check ReadThreadBytes made and for the same reason: a
// stale cross-thread id must not resolve to another thread's file. The
// route cannot make this check itself (it has no idea what an attachment
// row is), which is exactly why it has to happen at the mint. The kind
// check is the same story: only an image is ever served, so a ticket for
// a `file` would be a round trip spent on a refusal.
//
//ao:scope threads:read
func (a *App) MintAttachmentDownloadTicket(threadID, attachmentID string) (string, error) {
	if a.attachments == nil {
		return "", fmt.Errorf("attachment store not initialized")
	}
	server := a.transportServer.Load()
	if server == nil {
		return "", fmt.Errorf("attachment: transport is not serving")
	}
	// Metadata only. PathForThread resolves and verifies without reading a
	// byte, so an id that names nothing — or names another thread's file —
	// costs a row lookup rather than a ticket and a wasted transfer.
	record, _, err := a.attachments.PathForThread(threadID, attachmentID)
	if err != nil {
		return "", err
	}
	if record.Kind != store.AttachmentKindImage {
		return "", fmt.Errorf("%w: %q is a %s attachment", attachment.ErrNotAnImage, attachmentID, record.Kind)
	}
	return server.MintAttachmentDownloadTicket(threadID, attachmentID)
}

// SaveAttachment writes one of the thread's image attachments into the
// Downloads folder of the computer that owns the thread (downloadsDir)
// and returns the path it wrote. An existing file is never replaced; a
// repeated save gets the " (2)" suffix.
//
// It exists for a client that cannot run a browser download of the bytes
// itself: the embedded webview and the phone shell, which write the file
// on the owning computer and say where. Ownership and kind are checked by
// the same read the download route relies on (ReadThreadBytes): a stale
// cross-thread id is refused, and so is a `file`, whose bytes are never
// handed back through this surface (docs/specs/file-attachments.md).
//
// attachments:write rather than threads:read because it creates a file on
// the host; an observe-tier session may read an image but not write files
// to the owner's disk.
//
//ao:scope attachments:write
func (a *App) SaveAttachment(threadID, attachmentID string) (string, error) {
	if a.attachments == nil {
		return "", fmt.Errorf("attachment store not initialized")
	}
	record, data, err := a.attachments.ReadThreadBytes(threadID, attachmentID)
	if err != nil {
		return "", err
	}
	return a.saveDownload(record.Filename, record.MimeType, data)
}

// claudeAdditionalDirs is what every Claude spawn (headless and
// claude-tui) passes as `--add-dir`: the thread's own attachments directory
// (created if absent so the CLI accepts the path) plus the existing parent
// directories of any owned or pointer-fork-inherited attachments, so a session
// can Read files attached to its own history without raising a permission
// prompt or gaining ambient access to unrelated threads' attachments
// (docs/specs/file-attachments.md).
//
// The paths come from the store rather than being re-derived from the
// config dir, so there is one answer to "where do attachments live". A
// boot with no attachment store adds no directory rather than guessing
// one — and then no file could have been attached either.
func (a *App) claudeAdditionalDirs(threadID string) ([]string, error) {
	if a.attachments == nil {
		return nil, nil
	}
	return a.attachments.ReadableDirsForThread(threadID)
}

// ListAttachments returns every attachment metadata row for a thread.
//
//ao:scope threads:read
func (a *App) ListAttachments(threadID string) ([]store.Attachment, error) {
	if a.attachments == nil {
		return nil, fmt.Errorf("attachment store not initialized")
	}
	list, err := a.attachments.List(threadID)
	if err != nil {
		return nil, err
	}
	if list == nil {
		return []store.Attachment{}, nil
	}
	return list, nil
}

// DeleteAttachment removes both the metadata row and the disk file.
//
// The thread id is not decoration: it is the ownership boundary, checked
// against the row before anything is removed, so a stale id from a closed
// composer or a foreign one from any client cannot delete another thread's
// attachment. Every other thread-scoped accessor takes it for the same
// reason.
//
//ao:scope attachments:write
func (a *App) DeleteAttachment(threadID, attachmentID string) error {
	if a.attachments == nil {
		return fmt.Errorf("attachment store not initialized")
	}
	unlock, err := a.threadApplication().LockMutable(context.Background(), threadID)
	if err != nil {
		return err
	}
	defer unlock()
	return a.attachments.Delete(threadID, attachmentID)
}

// AttachmentThumbnail is the wire shape returned by GetAttachmentThumbnail.
// Carries the encoded thumbnail bytes (base64) plus the actual output mime
// type so the frontend can build a Blob without trusting the original
// attachment's mime — the thumbnailer may downconvert (e.g. WEBP source →
// JPEG output) and the consumer needs to know.
type AttachmentThumbnail struct {
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	// Width and Height are the ORIGINAL image's pixel size, read from its
	// header, so the full-size view opens at its final box; 0 when the
	// header does not read.
	Width  int `json:"width"`
	Height int `json:"height"`
}

// GetAttachmentThumbnail returns a small, inline-grid-sized version of the
// attachment, generating it lazily on first call and caching the result on
// the attachments row. ~10–30 KB per thumb vs ~1–10 MB for the original;
// the savings matter even locally (base64 + JSON encode cost) and become
// the difference between "instant grid" and "watch them load" over the
// remote `--connect` transport.
//
// This one STAYS an RPC while the full-size paths moved to HTTP, and the
// size is the whole reason. A thumbnail is ~10-30 KB, so base64 inside a
// WS frame costs a frame the socket would not notice; the round trip a
// ticket adds is pure latency, and a grid opens many of them at once. The
// rule the move was about is large bodies, and a thumbnail is not one.
//
//ao:scope threads:read
func (a *App) GetAttachmentThumbnail(threadID, attachmentID string) (AttachmentThumbnail, error) {
	if a.attachments == nil {
		return AttachmentThumbnail{}, fmt.Errorf("attachment store not initialized")
	}
	data, mime, err := a.attachments.Thumbnail(threadID, attachmentID)
	if err != nil {
		return AttachmentThumbnail{}, err
	}
	width, height, err := a.attachments.OriginalSize(threadID, attachmentID)
	if err != nil {
		return AttachmentThumbnail{}, err
	}
	return AttachmentThumbnail{
		Data:     base64.StdEncoding.EncodeToString(data),
		MimeType: mime,
		Width:    width,
		Height:   height,
	}, nil
}

// AttachmentTransfer adapts the attachment store onto the transport's byte
// routes.
//
// A package function rather than a method, for the reason AuthEndpoints is
// one: an exported method on *App becomes a wire RPC by construction, and
// a seam whose entire purpose is to keep bytes OFF the RPC wire must not
// itself become one.
func AttachmentTransfer(a *App) transport.AttachmentTransfer { return attachmentTransfer{app: a} }

type attachmentTransfer struct{ app *App }

// OpenAttachment satisfies transport.AttachmentTransfer. The handle is the
// answer, not the bytes: the route streams it and closes it.
func (t attachmentTransfer) OpenAttachment(threadID, attachmentID string) (transport.AttachmentContent, error) {
	if t.app.attachments == nil {
		return transport.AttachmentContent{}, fmt.Errorf("attachment store not initialized")
	}
	// The ownership check runs AGAIN here, not only at the mint. A ticket
	// is evidence that it once passed, and the row could have moved or
	// gone since; OpenThread is where the file is actually chosen, so it
	// is where the check has to be true. It is also where a `file` row is
	// refused (attachment.ErrNotAnImage): this route serves images only,
	// and a document attached for the agent is never handed back to a
	// client, at any origin.
	content, err := t.app.attachments.OpenThread(threadID, attachmentID)
	if err != nil {
		return transport.AttachmentContent{}, err
	}
	return transport.AttachmentContent{
		MimeType: content.Record.MimeType,
		ModTime:  content.ModTime,
		Content:  content.File,
	}, nil
}

// StoreAttachment satisfies transport.AttachmentTransfer.
//
// The created row goes back as raw JSON because its shape belongs to
// internal/store; the transport marshals nothing of its own and learns
// nothing about what an attachment is.
func (t attachmentTransfer) StoreAttachment(req transport.AttachmentUpload) (json.RawMessage, error) {
	record, err := t.app.storeAttachment(req.Context, req.ThreadID, req.Filename, req.MimeType, req.Size, req.Body)
	if err != nil {
		return nil, err
	}
	return json.Marshal(record)
}

// storeAttachment persists one streamed attachment body.
//
// Unexported on purpose. This is the only write path attachments have, and
// making it a method the binding generator can see would put back the RPC
// wave 6b removed. The transfer adapter above and the package's own tests
// reach it here instead.
func (a *App) storeAttachment(ctx context.Context, threadID, filename, mimeType string, size int64, body io.Reader) (store.Attachment, error) {
	if a.attachments == nil {
		return store.Attachment{}, fmt.Errorf("attachment store not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := a.lockAttachmentUpload(ctx, threadID)
	if err != nil {
		return store.Attachment{}, err
	}
	unlock()
	staged, err := a.attachments.StageUpload(threadID, filename, mimeType, size, body, time.Now().UnixMilli())
	if err != nil {
		return store.Attachment{}, err
	}
	defer staged.Abort()
	unlock, err = a.lockAttachmentUpload(ctx, threadID)
	if err != nil {
		return store.Attachment{}, err
	}
	defer unlock()
	return staged.Commit()
}

func (a *App) lockAttachmentUpload(ctx context.Context, threadID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unlock, err := a.threadApplication().LockMutable(ctx, threadID)
	if err != nil {
		return nil, err
	}
	// LockMutable permits missing rows for cleanup operations. Uploads need
	// an existing owner both before receiving bytes and before publication.
	if _, err := a.store.GetThread(threadID); err != nil {
		unlock()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}
