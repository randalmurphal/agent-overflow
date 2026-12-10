# Review diff streaming and patch memory

How the review surfaces read a diff of any size and hold its text within a
memory budget. Covers the review pane (every scope) and the workflow gate
diff.

## Reading a diff

An `Open*Diff` call (`internal/reviewdiffapp/handles.go`) returns the
first chunk of the patch and, when the patch continues, a handle. The handle
belongs to the connection that opened it and records the scope its `Open*`
method required; `ReadReviewDiff(id, offset, maxBytes)` requires that scope
again on every read. The backend holds no copy of the patch. A read at the
offset where the previous read ended continues one git process; a read
anywhere else runs git again and skips to the offset, verifying the skipped
bytes against the hash recorded when they were first read
(`internal/gitdiff/stream.go`). A read can start only at 0 or at an offset
an earlier read ended at. Edits diffs join persisted payloads instead of
running git and follow the same contract (`app_edit_diffs.go`).

Chunks end after their last newline; a line longer than the read splits at
a UTF-8 boundary (`gitdiff.ChunkCut`). Reading the same offset with a window
no larger than the first read's returns the same chunk, which is how evicted
text is read again.

Every chunk, the open's included, carries `key`: `{hash, units}`, the
32-bit FNV-1a hash of the patch text from offset 0 to the chunk's end over
its UTF-16 code units, and how many units that is (`internal/jstext`). The
text is what a JSON client receives for the bytes, each invalid UTF-8 byte
one U+FFFD; since no cut falls inside a valid UTF-8 sequence, the text of
the chunks in order is the whole patch's. The reader owns the key: it
records the key at each boundary beside what verifies the bytes before
it, and extends the start boundary's key with the chunk's text
(`gitdiff.Diff.Read`, `editsDiff.Read`), so a re-read answers the key it
answered first. An edits diff that reaches a boundary again with another
key has changed since it was opened.

A chunk is at most six JSON bytes per raw byte, which keeps an 8 MiB
chunk under the transport's read limit (`gitdiff.MaxChunkBytes`).

There is no size limit on any diff source.

A diff's two sides are resolved once, by `gitdiff.Sides`, for the patch and
for every file read from the same diff. A PR's commit run
(`OpenPRCommitDiff(first, last)`) is the two-tree diff from `first`'s first
parent (the empty tree for a root commit) to `last`, both in the commit
list `ListPRCommits` answers at the same revision, `first` no newer than
`last`; one commit is that commit's own change, and a run of several
covering the whole list is refused in favor of `OpenPRDiff`
(`gitdiff.CommitRangeSides`). The list (`ListPRCommits`, and the branch
scope's `ListBranchCommits`) answers `{commits, total}`: the newest 300
commits and the range's real count, from `git rev-list --count` within 5
seconds only when the list is cut short, or `null` when that count fails.
The list is complete exactly when `total` equals the number of commits. A
run may start at the oldest listed commit of a cut list and is then read
(it is not the whole PR), and a commit past the list is refused. A run is
a two-tree diff, so one holding a merge of the base branch shows what
that merge brought in.

## Reading a diff's files

Every git-backed open pins its two sides and keeps the pin on the server:

| Scope | Old side | New side |
|---|---|---|
| commit, PR, PR run | commit or empty tree | commit |
| workspace, commit dialog | `HEAD` commit at the open, or the empty tree | working tree |
| branch | merge-base commit | working tree |

Both are object IDs the open already had; pinning writes nothing to the
user's object database. A working-tree side is pinned by the open's
snapshot: each path it changes, with its mode and, for a regular file, the
blob ID and size the snapshot recorded. The snapshot hashes a changed
file's bytes as they are on disk, without filters, so a read proves a
file by hashing its bytes the same way.

The open reserves a record and answers its `filesHandle` with the first
chunk at once; pinning settles the record in the background under its own
5 second bound, parses git's raw output as it arrives and stops git after
5000 paths. The pin holds the snapshot until it exits, so a diff that
closes first does not remove it; the last holder does. A record is as
strict as a diff id: it belongs to the connection that opened it, a read
rechecks the scope the open required, and the owner's teardown, the
record's eviction, the harness reset and shutdown cancel and join its
pin, which then publishes nothing. The store holds at most 64 records,
least recently used first out, counted from reservation, and at most
20000 paths and 8 MiB of names across all records: a settling pin that
needs room evicts least recently used records, never itself, until it
fits. Only a pin past 5000 paths or 8 MiB of names on its own fails with a
sentence (`internal/reviewdiffapp/records.go`); an evicted record's reads answer
`review_diff_files_gone`.

`GetReviewDiffFileSizes` (up to 100 files) and `GetReviewDiffImage` (one
file, both sides) take the workspace, the handle and each file's `path`
(and a rename's `oldPath`). A read of a pending record waits for its pin,
within the caller's context. A handle the caller's connection does not
hold, in that workspace, answers `review_diff_files_gone` ("This diff's
files are no longer held; reload the diff."), whoever else holds it; a
record whose pin failed answers `review_diff_files_unreadable` ("This
diff's files cannot be read: <why>."), which reopening would not change. Each path is one literal name: no empty, `.` or
`..` segment, no backslash, no NUL; spaces at either end and pathspec
magic are part of the name. Each side it exists on must be a regular file
the other side holds differently; a directory, a symlink, a submodule or
a path the diff does not change is refused with
`review_diff_file_refused` (the reason), which neither a retry nor a
reload changes. A committed side is read as
its blob, its size from the tree entry first. A working-tree side is read
through the workspace as a root, so a symlink swapped in cannot lead
outside it, its type and size taken from the opened file; bytes that are
not the recorded blob answer `review_diff_files_changed` ("This file
changed since the diff was read; reload the diff."). Sizes of a
working-tree side are the recorded ones, so only an image read answers
it. Each file of a size batch fails alone, with its `error` and `code`.
Every origin, a connected browser included, gets the code and sentence;
the client branches on the code (`reviewDiffFiles.ts`).

A side over 25 MiB answers its size and `overCap` and none of it is read;
bytes that are not an image a browser displays answer `notImage`. A side
whose bytes are a Git LFS pointer, a committed blob or a working-tree file
alike, shows its object when the repository's local LFS store holds it
(`gitops.Core.LFSPointerImage`, the lookup prose images use, decided by
one lstat on every read): the object's bytes, verified against the
pointer's sha256, held under `lfs\x00<sha256>` as `GetGitBlobImage` holds
them, so prose and diff share one copy, with the object's size. An object
not local, not an image, over 25 MiB or failing verification answers
`unavailable` ("Stored with Git LFS; the image is not in the repository.")
and nothing is held. A working-tree file whose `filter` attribute is
`lfs` is classified by its bytes on disk like any other side: a smudged
image shows, a pointer shows its local object as above. A working-tree
file with any other `filter` attribute answers `unavailable` ("This file
passes through a git filter, so its image is not shown.") before any
read. Nothing is downloaded or smudged. Other image bytes are held in
`reviewimage.Store`, keyed by the blob the record names: one 50 MiB
budget, two sides at the 25 MiB cap, covers held entries, loads in flight and entries a response is
still sending. A load reserves its size before it reads, concurrent loads
of one key share one read, an entry being sent is freed only when its last
reader closes, and a load that finds no room waits up to 30 seconds, then
refuses with a sentence. A panicking load releases what it holds, and a
load that finishes after a reset publishes nothing. Entries expire after
10 minutes. They are served once per ticket from the local-image route,
where an SVG gets an attachment disposition and a policy that allows no
script.

The edits scope has no handle: `GetEditDiffImage` takes the path and an
edit's payload ID, or the turn index for the turn's last edit of the path
(found by scanning the turn's patches from the end), and serves only that
edit's recorded snapshot. Every read reads the snapshot row; the image is
held under the SHA-256 of its compressed bytes, so a hit skips only the
decompression and a replaced or cleared snapshot is never served from
the cache. A load reserves the snapshot capture limit (4 MiB, enforced by
`PutEditFileSnapshot`) first, decompresses into a buffer of the recorded
size and shrinks the reservation to it. The old side is
always `unavailable` ("An edit does not record the file before it."), as
is the new side of an edit that recorded nothing ("This edit's file
content was not recorded.") or a path the turn does not edit ("This turn
does not edit this file."); the file on disk is never read.

## Holding the patch

`ReviewDiffSource` (`frontend/src/lib/stores/reviewDiffStream.ts`) reads the
whole patch into a `PatchParser`. The store (`utils/patchStore.ts`) keeps
typed-array indexes over the chunks: line starts, one kind byte per line
and the hunk table. The chunks, their residency and their reads again are
`utils/patchChunks.ts`'s, addressed by chunk number. Files are published as
they complete, so a pane with nothing on screen shows the diff as it
arrives.

The store holds each chunk's text as its UTF-8 bytes in a `Uint8Array`,
encoded once as the chunk arrives; nothing keeps the text the chunk
arrived as. An engine holds a string at one or two bytes per character as
it chooses (WebKitGTK holds text parsed from a frame with any character
past ASCII at two), so bytes are the one form whose size the page knows. Every
position and size the store keeps is in those bytes: line starts,
`PatchBody.textSize` and `lineSize`. Text is decoded only where it is
read: a row's line, a range a reader asks for, a block find searches. A
chunk must start and end between characters, as the backend cuts it; one
cut inside a surrogate pair fails the read. The comment source key is the
backend's: each chunk carries `key`, the FNV-1a hash and UTF-16 length of
the patch text through its end, and the parser takes it without reading
the text. A chunk without a key (a backend older than it) is hashed as it
arrives, continuing from the key before it; a key that is not an unsigned
32-bit hash with the count so far plus the chunk's length fails the read.
The highlight key hashes one file's decoded text. Neither depends on how
the chunks arrived.

Patch text read from a diff counts against one budget shared by every
surface (`utils/patchMemory.svelte.ts`): 48 MiB, or 32 MiB in compact
layout. The budget counts the `byteLength` of every chunk held. Past it,
chunk text is evicted; line indexes, kinds and hunks stay, so file lists,
row counts, line numbers and anchors never wait for text.
Eviction takes text nobody has read first, the latest to arrive first, so a
large diff keeps its beginning. Read text goes after, least recently read
first. Pinned text (a line still arriving, a range a reader holds) is not
evicted and does not count while it is held; a chunk pinned twice counts
once, and pinned text that is evicted, waiting to be read again, or that
the budget never counted (a store built in memory), counts nothing. The
trim when the page hides evicts every evictable chunk not pinned, except
those of a diff still streaming (`stores/idleCacheTrim.ts`).

The store releases the handle when the patch ends with all of its text
held. A read that
evicted anything keeps the handle, and the store reads evicted chunks
through it, one at a time in the order asked; a chunk read again in
another length in bytes is lost. The owner of the read (the
pane, the gate diff) disposes it when its files go, which releases the
handle and the budget. When evicted text can no longer be read (the handle
closed with its connection, or the diff changed), the store reports it lost
once and the owner reads the diff again.

## Reading text that may be evicted

- Render paths show placeholders. `BlockRowsCache` builds a block over
  evicted lines with empty `pending` rows, reads the lines again and builds
  the block with them pinned, so a block completes even when the text on
  screen passes the budget. A row holds the string its line decodes to, so
  a kept block holds no chunk.
- Exact readers (highlight requests, edit verification, merged edit files,
  PR comment excerpts, the blocks of an expanded gate diff file) read
  inside `whenResident`, which reads evicted text again and pins it while
  the reader runs.
- Find (`utils/reviewFindScan.ts`) decodes and filters blocks of at most
  512 lines and 16 KiB, and reads evicted lines back in ranges bounded by
  size, an eighth of the budget (`patchTextReadAheadBytes`) or one line
  when that is longer, and holds each range until its walk leaves it.
- A synchronous derivation must not read text that can be evicted: it would
  request the text and run again whenever the text returns. Read what it
  needs beforehand, as context expansion records hunk headings in its state
  (`readHunkHeadings`).

## Diffs taller than the browser

A browser caps an element's height (Chromium and WebKit near 33.5M px,
Firefox near 17.9M px), which a diff passes near 900K lines. The review
diff body and an expanded gate diff file render through
`LongListVirtualizer` (`frontend/src/lib/components/virtual/`), which holds
a range of rows short of every cap and moves it as the reader scrolls
toward its ends or jumps elsewhere. Scrolling across a move keeps the line
being read in place, and the file tree, comment jumps and reading-position
restores reach any row. The gate diff renders a file in blocks read from
compact storage (`PatchLines`), never the whole file at once.
