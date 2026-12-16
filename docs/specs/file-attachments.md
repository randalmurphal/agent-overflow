# File attachments

Status: design signed off 2026-09-02, implementation in progress on
`main`. The transfer carrier on `main` is transitional; see
[Transfer carrier](#transfer-carrier).

## Goal

Drop any file onto the composer and the agent can read it. Today the
composer accepts images only (png/jpeg/webp/gif, 10 MiB, 8 per turn)
and refuses everything else with "Unsupported file type". After this
change every file type is accepted; images keep their native delivery
(Claude base64 block, Codex `localImage`) and everything else is copied
to the attachments root and referenced by path in the prompt.

## Decisions

- **Always copy, never reference the original.** A browser drop carries
  bytes and a name, never a source path, and a path would be meaningless
  from a remote client anyway. The agent gets a snapshot under the
  attachments root on every platform and every client, one code path.
  Files already inside the workspace are referenced with `@` mentions,
  which is a different gesture. (t3-code made the same call; its
  Electron desktop never reads the native path either.)
- **Two kinds: `image` and `file`.** The server decides the kind. A
  declared image MIME or image extension must validate as an image
  (signature, dimensions) exactly as today, or the upload is rejected;
  nothing else is ever reclassified as an image. Everything else is a
  `file`, including image formats no provider ingests (heic, bmp, svg).
- **Files never enter the provider attachment slice.** Images are bound
  positionally to `[Image #N]` markers on both sides of the wire; files
  have no marker and no slot. They reach the agent as one line each,
  appended to the provider content after a blank line:

  ```
  [Attached file "report.pdf" (application/pdf, 1.2 MB) is saved at: /home/u/.config/agent-overflow/attachments/<thread>/<id>/report.pdf]
  ```

  The line is provider-agnostic and goes through the one envelope
  (`resolveUserMessageEnvelope`), so send, steer, queued flush, resend,
  and claude-tui all get it. It is on `providerContent` only; the
  persisted `content` and the timeline row carry the attachment in
  `meta`, not as text.
- **Images do not get a path line.** Existing image turns keep their
  exact wire shape.
- **Claude gets `--add-dir <attachmentsRoot>` on every spawn** (headless
  and claude-tui), so Read on an attachment never prompts. The root is a
  process-constant path, so the flag rides `claude.Config` the way
  `ProjectsDir` does and never participates in restart diffing. Codex's
  sandbox reads anywhere and needs nothing.
- **Limits.** Images 10 MiB (unchanged), files 50 MiB, 8 attachments per
  turn total (unchanged). Both caps are backend constants mirrored in
  the frontend.
- **Paste stays image-only.** Copying a file in a file manager and
  pasting is not supported; the clipboard `File` path is per-platform
  and was ruled not worth it.
- **Drop only, no picker button.** Same as today.

## Non-goals

- Native path drop through Wails `EnableFileDrop` (desktop-only, needs
  Windows launcher path translation, gives the same gesture two
  meanings). Do not re-propose.
- Clipboard paste of non-image files.
- Native document blocks (PDF) on either provider. Claude Code's stream
  input has none that the CLI is known to honor; Codex has none.
- Reading files in the file chip (preview, open). A chip shows name,
  size, and a type glyph; that is all.

## Design

### Store

- `attachments.kind TEXT NOT NULL DEFAULT 'image'`, new migration.
  `store.Attachment.Kind` (`json:"kind"`), both positional scans and the
  INSERT updated.
- Disk layout. Images stay `<root>/<thread>/<id><ext>`. Files are
  `<root>/<thread>/<id>/<name>` where `<name>` is the sanitized original
  filename (separators, control bytes, leading dots stripped; bounded
  length; `file` when nothing survives). The agent-facing path then
  carries the real filename, and `cp` keeps it. `Delete` removes the
  `<id>` directory for a file.
- `Upload` derives the kind with the rule above. File uploads store the
  declared MIME or `application/octet-stream` when empty; no signature
  check beyond the image rule.
- The download route and `GetAttachmentThumbnail` refuse `file` kind.
  The images-only allowlist existed so the directory was safe to serve;
  that guarantee now lives on the kind, not the directory.
- Cross-thread draft clone (`cloneUserMessageAttachmentsForDraft`)
  copies the file on disk instead of round-tripping the bytes back
  through `Upload`; a new store method does the copy plus INSERT with the
  same tmp-then-rename invariant. Applies to images too.
- Thumbnail generation is never attempted for files.

### Send path

- `resolveSendMessageAttachments` returns images (provider slice, in
  order) and the full persisted list. Files are excluded from the
  provider slice and collected separately.
- `resolveUserMessageEnvelope` appends the file lines to
  `providerContent`. The count cap applies to the union.
- `usermessage.AttachmentMeta` gains `kind`. Old rows without it are
  images.
- A `file` whose row carries `store.AttachmentShell` is the output of a
  composer shell command. Its prompt text is the provider's command block
  instead of a path line, and it replaces the typed `!command` in the
  text. See [composer shell commands](composer-shell-commands.md).
- `provider.ImageAttachment` is unchanged; only images are built into
  it. `SplitContentByImageMarkers(content, imageCount)` keeps its
  contract because the frontend numbers markers over images only.
- Thread-title context lists every attachment by name; the image path
  list already filters by MIME.

### Provider

- `claude.Config.AdditionalDirs []string` → `--add-dir <dir>` per entry
  in `buildArgs`; stamped by the app at spawn beside `ProjectsDir` with
  the attachments root. Same flag on the claude-tui launcher.
- Codex: no change. `buildTurnInput` only ever sees images.

### Frontend

- `Attachment.kind: 'image' | 'file'` on the TS type and on the meta
  parse. `attachmentFromMeta` accepts files (any MIME, size ≤ file cap);
  a row missing `kind` is an image.
- Composer accepts any dropped file. Images take the existing path
  (compress, placeholder, tile). Files get a chip in the attachment row
  (type glyph, name, size, remove) and no textarea placeholder.
- Placeholder numbering, reconciliation, renumbering, and
  `ensureImagePlaceholders` operate on the image subset of
  `draft.attachments`; deleting `[Image #2]` deletes the second image,
  never a file. A file is removed only through its chip.
- Timeline user row renders file chips below the image grid, same
  glyph/name/size, no click action.
- A send waits for in-flight uploads before dispatch; nothing visible
  changes on the send control.
- Copy: "Drop files to attach"; count/overflow toasts say "attachments".
- `PendingAttachment` (dead type) is deleted.
- Every attachment image (timeline grid, composer and editor thumbs, a
  generated image, the lightbox) has a context menu, a long press on the
  phone: Copy Image and Save Image
  (`components/chat/ImageMenuHost.svelte`). Both act on the
  original bytes from the download route, never the thumbnail. Copy writes
  `image/png`, the one image type every engine can put on the clipboard; any
  other image is re-encoded through a canvas first. Save writes to the
  viewing device. A local desktop uses
  `SaveAttachment`. A paired desktop streams the original to its own
  Downloads folder, a browser downloads it, and Android uses the
  system document picker. The menu sits in the
  transient layer above the lightbox, and closing it leaves the lightbox
  open. File chips have no menu. The same menu serves forge images in PR
  and MR content and images an agent wrote as a local path
  (`docs/specs/remote-access-boundaries.md`).

### Transfer carrier

Bytes ride a ticketed, streamed `PUT /attachments/upload`
(`internal/transport/attachmentroutes.go`), never a WS frame. The client
mints a single-use ticket naming the thread, filename, MIME and byte
count, then PUTs exactly that many bytes; the request body is bounded by
the ticket's own size (`http.MaxBytesReader`), so nothing depends on
`Content-Length` being honest and no base64 copy of the payload exists on
either side.

The kind rides that route with no design change. It is decided twice from
the same declaration: once at mint time, which is what picks the cap the
ticket may carry (10 MiB for an `image`, 50 MiB for a `file`), and again
in the store, which enforces it against the bytes actually written. For
an `image` the store judges the signature off the streamed prefix; a
`file` streams verbatim, because no signature would mean anything for it.

Reads are the mirror, and there is no `GetAttachmentData` RPC: a client
mints a download ticket and fetches
`GET /attachments/{threadID}/{attachmentID}`, which serves `image` rows
only. A `file`'s bytes are never handed to a client at all; the agent
reaches them by path.

`SaveAttachment` (`attachments:write`) writes an `image` row's bytes into
the owning computer's Downloads folder under its filename, adding ` (2)`
and so on rather than overwriting, and answers the path. Under WSL that
folder is the Windows user's Downloads, which the Windows launcher exports
as `AGENT_OVERFLOW_WIN_DOWNLOADS`; otherwise it is `~/Downloads`, or
`downloads` in the data directory when there is none. An isolated boot
(harness, tests) always uses the data directory. A name with no extension
gets the one its classified type calls for, so a GitHub asset saved under
its opaque id still opens. `SaveForgeAttachment` shares this folder and
naming (`internal/downloads/save.go`).

## Verification

- Store: kind derivation, file layout, delete of a file directory, data
  and thumbnail refusal for files, clone-by-copy.
- Send: a mixed turn (image, file, image) produces `[Image #1]`,
  `[Image #2]` bound to the two images and one file line; persisted
  meta has three entries with kinds; queued flush and resend carry the
  same line.
- Claude args include `--add-dir <root>`; Codex turn input has no file.
- Frontend: drop of a `.pdf` uploads with the right MIME, shows a chip,
  no placeholder; deleting an image placeholder in a mixed draft leaves
  the file; timeline renders the file chip; send waits for an upload in
  flight.
- Live: drop a PDF on a Claude thread and a Codex thread, the agent
  reads it without a permission prompt.
