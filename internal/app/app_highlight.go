package app

import (
	"context"
	"encoding/json"
	"fmt"

	"agent-overflow/internal/highlight"
	"agent-overflow/internal/highlightapp"
)

// Syntax-highlight span RPCs. The backend parses whole documents with
// tree-sitter and returns theme-independent class ids over byte ranges
// (internal/highlight); the frontend maps ids to CSS classes and owns
// all DOM. Highlighting never errors on content: unknown languages,
// over-cap inputs, and parse timeouts all degrade to plain spans, so a
// rejection here means a real failure the frontend must not cache.

func (a *App) highlightService() *highlightapp.Service {
	a.highlightAppOnce.Do(func() {
		a.highlightApp = highlightapp.New(highlightapp.Config{
			Store:          a.store,
			IsShuttingDown: a.shuttingDown.Load,
			ShutdownError:  ErrShuttingDown,
			// The workspace arrives resolved: the two highlight RPCs each
			// answer "which checkout" for their own subject before calling
			// in, exactly as GetDiffContextLines and GetEditDiffContextLines
			// do. This closure is only the content read they share.
			ResolveContext: func(ctx context.Context, workspace, threadID string, req highlightapp.ContextRequest, maxBytes int64) (string, error) {
				content, _, err := a.diffContextContent(
					ctx, highlightContextAction, workspace, threadID, DiffContextRequest{
						Scope: req.Scope, CommitSHA: req.CommitSHA, HeadSHA: req.HeadSHA,
						Path: req.Path, VerifyPatch: req.Patch, EditPayloadID: req.EditPayloadID,
						EditTurnIndex: req.EditTurnIndex,
					}, maxBytes)
				return content, err
			},
			ReadWorkspaceFile: readWorkspaceFile,
			EmitLiveCode: func(event highlightapp.LiveCodeEvent) {
				a.emit(highlightLiveChannel.With(wireHighlightLiveCode(event)))
			},
			EmitDiffSeed: func(event highlightapp.DiffSeedEvent) {
				a.emit(highlightDiffSeedChannel.With(HighlightDiffSeedEvent{ThreadID: event.ThreadID, Files: wirePatchSpanSeeds(event.Files)}))
			},
		})
	})
	return a.highlightApp
}

// HighlightCodeRequest carries raw text (markdown code blocks, any
// free-standing source) plus its language name (markdown fence info
// string or canonical name; unknown names render plain).
type HighlightCodeRequest = highlightapp.CodeRequest

// HighlightPatchRequest carries one file's unified diff exactly as the
// frontend's patch parser splits it; Path drives language detection.
type HighlightPatchRequest = highlightapp.PatchRequest

// HighlightPatchContextRequest is HighlightPatchRequest plus the
// review-pane scope fields (same shape as DiffContextRequest) that
// resolve the new-side file content used to prime parsing above each
// hunk.
type HighlightPatchContextRequest struct {
	Scope     string `json:"scope"`
	CommitSHA string `json:"commitSHA"`
	HeadSHA   string `json:"headSHA"`
	Path      string `json:"path"`
	Patch     string `json:"patch"`
	// Edit selection (edits scope only) — see DiffContextRequest.
	EditPayloadID string `json:"editPayloadId"`
	EditTurnIndex int    `json:"editTurnIndex"`
}

// HighlightResult is the span payload. Lines align 1:1 with the input
// text's newline-split lines (for patches: the patch text's own line
// sequence, meta lines plain). Each line's runs are flat
// [byteLen, classId, ...] pairs over the line's UTF-8 bytes; empty
// runs mean a plain line. Truncated flags inputs past the size cap
// (the overflow renders plain). Incomplete flags transient degradation
// (parse timeout, patch budget) — the backend cache skips these so a
// retry can succeed, and frontend caches must apply the same
// transient-vs-permanent distinction instead of memoizing the partial
// result for the session.
type HighlightResult = highlightapp.Result

// HighlightClassNames returns the classId → semantic-name table
// (index = class id, 0 = "none"). The frontend fetches it once at boot
// and renders class id N as CSS class `syntax-<name>`. A static table,
// so it answers any session granted `files:read`.
//
//ao:scope files:read
//ao:route home
func (a *App) HighlightClassNames() []string {
	return highlight.ClassNames()
}

// HighlightSchemaVersion returns the version stamp carried by persisted
// span blobs (items.meta codeSpans, payload preview/full spans). The
// frontend fetches it once at boot and ignores stored spans stamped
// with anything else — those fall back to the RPC path, which
// recomputes under the current schema. A constant, so it answers any
// session granted `files:read`.
//
//ao:scope files:read
//ao:route home
func (a *App) HighlightSchemaVersion() string {
	return highlight.SchemaVersion()
}

// HighlightCode returns spans for raw source text. Pure
// text-in/metadata-out, no local state touched, so `files:read` is the
// whole gate.
//
//ao:scope files:read
//ao:route home
func (a *App) HighlightCode(req HighlightCodeRequest) (HighlightResult, error) {
	return a.highlightService().Code(req.Lang, req.Source)
}

// ResyncLiveCode answers a client that missed pushes on highlight:live for
// one streaming row: the row's next push of its open fence is a keyframe
// (From 0). It returns that fence's ordinal, or -1 when the row has no open
// fence, so the client can drop partial state for every other fence and
// fall back to HighlightCode for those. Only an index crosses the wire, so
// `files:read` is the gate, the same as the channel's.
//
//ao:scope files:read
func (a *App) ResyncLiveCode(threadID, itemID string) int {
	return a.highlightService().ResyncLiveCode(threadID, itemID)
}

// HighlightPatch returns patch-aligned spans for one file's unified
// diff: result line i corresponds to patch line i, add/del spans cover
// the prefix-stripped body, context spans include a 1-byte plain pad
// for the kept leading space. Text in, metadata out, same `files:read`
// reading as HighlightCode.
//
//ao:scope files:read
//ao:route home
func (a *App) HighlightPatch(req HighlightPatchRequest) (HighlightResult, error) {
	return a.highlightService().Patch(req.Path, req.Patch)
}

const highlightContextAction = "highlight patch with context"

// HighlightPatchWithContext is HighlightPatch primed with the file
// content above each hunk, for the LIVE scopes (workspace, branch, commit,
// pr) — a hunk that starts mid-docstring highlights correctly because the
// parser has seen the opening. Subject is the CHECKOUT, so it takes a
// WorkspaceRef and shares GetDiffContextLines' scope switch; the edits scope
// is a different subject with its own entry point below.
//
// Content resolution is best-effort: if the scope lookup fails (file gone at
// ref, unreadable path), the unprimed result is returned instead of an error.
// A cancelled request is an error, not a failed lookup.
// Resolving the WORKSPACE is not: an unresolvable ref is a caller error and
// is returned as one. It reads workspace/ref file content by path, so it
// rides `files:read`; a session without that grant uses HighlightPatch.
//
//ao:scope files:read
func (a *App) HighlightPatchWithContext(ctx context.Context, ws WorkspaceRef, req HighlightPatchContextRequest) (HighlightResult, error) {
	if a.shuttingDown.Load() {
		return HighlightResult{}, ErrShuttingDown
	}
	workspace, err := a.liveDiffWorkspace(highlightContextAction, ws, req.Scope)
	if err != nil {
		return HighlightResult{}, err
	}
	return a.highlightPatchWithContext(ctx, workspace, "", req)
}

// HighlightEditPatchWithContext serves the edits scope, whose new side is a
// historical file state belonging to ONE thread: the snapshot persisted with
// the edit, falling back to that thread's own checkout. Thread-keyed for the
// same reason GetEditDiffContextLines is, and it accepts no other scope.
//
//ao:scope files:read
func (a *App) HighlightEditPatchWithContext(ctx context.Context, threadID string, req HighlightPatchContextRequest) (HighlightResult, error) {
	if a.shuttingDown.Load() {
		return HighlightResult{}, ErrShuttingDown
	}
	if req.Scope != "edits" {
		return HighlightResult{}, fmt.Errorf("%s: scope %q is not an edits scope", highlightContextAction, req.Scope)
	}
	workspace, err := a.threadDiffWorkspace(highlightContextAction, threadID)
	if err != nil {
		return HighlightResult{}, err
	}
	return a.highlightPatchWithContext(ctx, workspace, threadID, req)
}

func (a *App) highlightPatchWithContext(ctx context.Context, workspace, threadID string, req HighlightPatchContextRequest) (HighlightResult, error) {
	res, err := a.highlightService().PatchWithContext(ctx, workspace, threadID, highlightapp.ContextRequest{
		Scope: req.Scope, CommitSHA: req.CommitSHA, HeadSHA: req.HeadSHA,
		Path: req.Path, Patch: req.Patch, EditPayloadID: req.EditPayloadID,
		EditTurnIndex: req.EditTurnIndex,
	})
	return res, err
}

// HighlightLiveCodeEvent is one push of a streaming code fence's spans
// (highlightapp.LiveCodeEvent). Fence is the fence's ordinal in the row,
// Seq numbers its pushes from 1, and Lines and LineHashes replace the
// fence's lines from From to the end; From 0 is a keyframe. A final push
// describes the finished fence and carries its ContentKey; a final push
// with neither is a stop: the fence is not followed any further.
type HighlightLiveCodeEvent struct {
	ThreadID string `json:"threadId"`
	ItemID   string `json:"itemId"`
	// ParentID is the row's transcript scope; the transport narrows the
	// channel by it as it does the row's own text.
	ParentID   string                  `json:"parentId,omitempty"`
	Fence      int                     `json:"fence"`
	Lang       string                  `json:"lang"`
	Seq        int                     `json:"seq"`
	From       int                     `json:"from"`
	LineHashes []uint32                `json:"lineHashes"`
	Lines      []highlight.EncodedLine `json:"lines"`
	Final      bool                    `json:"final"`
	ContentKey string                  `json:"contentKey,omitempty"`
	// Head is the fence's first line, on a push From 0.
	Head string `json:"head,omitempty"`
}

func (e HighlightLiveCodeEvent) EventThreadID() string    { return e.ThreadID }
func (e HighlightLiveCodeEvent) EventScopeRootID() string { return e.ParentID }

// PatchSpanSeed is one file's precomputed diff spans. ContentKey is the
// frontend `contentKey(patch text)` string; together with Path it is
// exactly the diffSpanCache base key, so the frontend can insert
// without recomputing or re-verifying anything (a stale/mismatched key
// simply never gets looked up).
type PatchSpanSeed struct {
	Path       string                  `json:"path"`
	ContentKey string                  `json:"contentKey"`
	Lines      []highlight.EncodedLine `json:"lines"`
	// Primed: computed with real file content above each hunk (see
	// HighlightResult.Primed). Persist-time seeds are primed when the
	// just-edited workspace file still matched the patch at compute
	// time — the only moment historical-diff spans can be primed
	// correctly, since the file drifts afterward.
	Primed bool `json:"primed,omitempty"`
}
type PersistedPatchSpans struct {
	Version string          `json:"hv"`
	Files   []PatchSpanSeed `json:"files"`
}
type HighlightDiffSeedEvent struct {
	ThreadID string          `json:"threadId"`
	Files    []PatchSpanSeed `json:"files"`
}

func (e HighlightDiffSeedEvent) EventThreadID() string { return e.ThreadID }

type PersistedCodeSpan struct {
	Lang       string                  `json:"lang"`
	ContentKey string                  `json:"contentKey"`
	Lines      []highlight.EncodedLine `json:"lines"`
}
type PersistedCodeSpans struct {
	Version string              `json:"hv"`
	Blocks  []PersistedCodeSpan `json:"blocks"`
}

func wireHighlightLiveCode(event highlightapp.LiveCodeEvent) HighlightLiveCodeEvent {
	return HighlightLiveCodeEvent{
		ThreadID: event.ThreadID, ItemID: event.ItemID, ParentID: event.ParentID, Fence: event.Fence, Lang: event.Lang,
		Seq: event.Seq, From: event.From, LineHashes: event.LineHashes, Lines: event.Lines,
		Final: event.Final, ContentKey: event.ContentKey, Head: event.Head,
	}
}
func wirePatchSpanSeeds(seeds []highlightapp.PatchSpanSeed) []PatchSpanSeed {
	if len(seeds) == 0 {
		return nil
	}
	out := make([]PatchSpanSeed, len(seeds))
	for i, seed := range seeds {
		out[i] = PatchSpanSeed{Path: seed.Path, ContentKey: seed.ContentKey, Lines: seed.Lines, Primed: seed.Primed}
	}
	return out
}

// observeDiffPayloadPersisted seeds spans for a thread's own persisted diff.
// The checkout is resolved here, not inside highlightapp: that package holds
// no thread-to-directory lookup. A thread whose workspace cannot be resolved
// simply seeds unprimed.
func (a *App) observeDiffPayloadPersisted(threadID, payloadID string, previews []string, patch string) {
	workspace, err := a.threadDiffWorkspace("seed diff spans", threadID)
	if err != nil {
		workspace = ""
	}
	a.highlightService().ObserveDiffPayload(threadID, workspace, payloadID, previews, patch)
}
func (a *App) buildPersistedCodeSpans(text string) json.RawMessage {
	return a.highlightService().BuildPersistedCodeSpans(text)
}
func (a *App) persistedPayloadPatchSpans(threadID, kind, payloadID string) []PatchSpanSeed {
	if !highlightapp.DiffPayloadKind(kind) {
		return nil
	}
	return wirePatchSpanSeeds(a.highlightService().LoadPatchSpans(threadID, payloadID))
}
