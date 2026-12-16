// Package usermessage owns the JSON wire shape persisted in
// store.Item.Meta for user-authored timeline items, plus the
// marshal / unmarshal helpers that every entry point (send, steer,
// flush, fork, revert-to-draft) routes through.
//
// The shape is what the frontend reads back when rendering the user
// row's attachments, source-plan badge, and revision-context badges;
// changes here change what the UI sees, so the JSON tags are part of
// the contract. The attribution of a message an agent or the app wrote,
// and the one reading of such a row, are internal/agentmeta's, which the
// store also reads (Meta.Agent).
package usermessage

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"unicode/utf8"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/store"
)

// Meta is the JSON shape stored in store.Item.Meta for user_text rows.
// All fields are `omitempty` so a meta row with no attachments and no
// plan / diff revision context serialises to an empty string — the
// caller can then store SQL NULL or skip the Meta write entirely.
type Meta struct {
	Attachments                  []AttachmentMeta             `json:"attachments,omitempty"`
	SourceProposedPlan           *store.ProposedPlanSourceRef `json:"sourceProposedPlan,omitempty"`
	RevisionSourceProposedPlan   *store.ProposedPlanSourceRef `json:"revisionSourceProposedPlan,omitempty"`
	RevisionSourceCommentIDs     []string                     `json:"revisionSourceCommentIds,omitempty"`
	RevisionSourceDiffReview     *store.DiffReviewSourceRef   `json:"revisionSourceDiffReview,omitempty"`
	RevisionSourceDiffCommentIDs []string                     `json:"revisionSourceDiffCommentIds,omitempty"`
	// Command names the composer slash command that was recognised on
	// this message and expanded into the provider-bound payload (D31),
	// without the leading slash: "workflow" for a message naming
	// `/workflow` at any word position. The stored Summary keeps exactly
	// what the user typed, so this marker is the only record that an
	// expansion happened — chat history colours every occurrence of the
	// word from THIS field rather than from a live registry match, so a
	// row stays truthful about what actually expanded when the registry
	// later changes. One marker per row: naming a command twice expands
	// it once.
	Command string `json:"command,omitempty"`
	// ExpandComposerCommands records that this row came through the public
	// composer path. A flush item can be rebuilt from this durable row after a
	// crash; without the bit that rebuild would treat the user's leading slash
	// as app-injected prose and guard it away from Claude's command router.
	ExpandComposerCommands bool `json:"expandComposerCommands,omitempty"`
	// SendID is the client-minted idempotency id of the composer send this
	// row came from, or "" for every app-internal injector and every client
	// bundle too old to mint one.
	//
	// THE ROW IS THE RECORD. A client whose socket died after its send frame
	// reached the backend cannot tell a lost answer from a lost request, so
	// it re-sends the same frame with the same id; the backend recognises the
	// second one by finding this field on a row it already wrote. Keeping the
	// id on the message itself rather than in a side table of spent ids gives
	// three properties for free: one source of truth (the row and its
	// idempotency record cannot disagree), survival across a backend restart
	// (a side table would be process memory or a second write), and nothing
	// to expire (the record ages out exactly as the message does, and the
	// lookup that reads it is bounded to the newest rows and matches the id
	// in SQL — store.FindUserTextItemBySendID).
	//
	// Empty is legal and simply disables the check for that call.
	SendID string `json:"sendId,omitempty"`
	// JoinedSendIDs lists EVERY composer send id this row answers for,
	// in queue order, when a flush drain folded several queued messages
	// into one outbound Claude message (app_flush_queue.go). Absent for
	// the ordinary one-message row, where SendID alone is the record.
	//
	// SendID stays set to the first member so the indexed fast path keeps
	// answering the common retry; the array is what a retry of any LATER
	// member resolves through (store.FindUserTextItemBySendID). Both are
	// written together — a joined row with a SendID outside its array
	// would answer one member and duplicate the rest.
	JoinedSendIDs []string `json:"joinedSendIds,omitempty"`
	// Origin, OriginThread and OriginWake attribute the row to the agent
	// or the app that wrote it (agentmeta.Meta, which documents them).
	Origin       string                  `json:"origin,omitempty"`
	OriginThread *agentmeta.OriginThread `json:"originThread,omitempty"`
	OriginWake   *agentmeta.OriginWake   `json:"originWake,omitempty"`
	// JoinedParts are a joined row's members as they appear in its text,
	// each with its attribution (agentmeta.JoinedPart), written when the
	// row is joined. Origin above is the first attributed member's; these
	// say which words are whose, so a restore that takes the row back gives
	// the person back their own text and an agent's member back to its
	// owner. Absent on a row of one message, on rows joined before it
	// existed, and on a join of a member whose own parts are unknown (Join).
	JoinedParts []agentmeta.JoinedPart `json:"joinedParts,omitempty"`
	// TextBeforeReviewComments is the message as it read before the diff
	// review comments it carries were rendered into it, set when it
	// rendered any; the row's summary is the rendered whole. The comments
	// belong to the message's claim, not to its text: a message taken back
	// undelivered returns this text to the composer while its comments
	// return to drafts (store.RetireUndeliveredUserRow). A resend rebuilt
	// from the row sends the summary and claims the comments again.
	TextBeforeReviewComments *string `json:"textBeforeReviewComments,omitempty"`
	// HandOffBlock is the block that tells an assistant it moved to this
	// thread (agenthome.HandOffMessage), on the person's first message
	// there (MergeHandOffBlock).
	// The provider's copy of the message starts with it, marked as Agent
	// Overflow's (App.wireText); the row's text is the person's alone, so
	// no view of the row shows it.
	HandOffBlock string `json:"handOffBlock,omitempty"`
	// OpensSession is set when HandOffBlock is the opening of the session
	// a switch started: the turn where the closed session ends, which is
	// that session's first (SessionOpening). Its send's registration
	// carries it, and the provider's acceptance of the message records the
	// opening as taken. 0 for every other message.
	OpensSession int `json:"opensSession,omitempty"`
}

// TextWithoutReviewComments is the text of the row whose summary is
// summary, without the diff review comments rendered into it.
func (m Meta) TextWithoutReviewComments(summary string) string {
	if m.TextBeforeReviewComments != nil {
		return *m.TextBeforeReviewComments
	}
	return summary
}

// Agent is the part of m its attribution is read from (agentmeta.Meta):
// what agentmeta.Describe, agentmeta.WireText and agentmeta.IsAgentMessage
// read of the row.
func (m Meta) Agent() agentmeta.Meta {
	return agentmeta.Meta{
		ExpandComposerCommands: m.ExpandComposerCommands, SendID: m.SendID, Origin: m.Origin,
		OriginThread: m.OriginThread, OriginWake: m.OriginWake, JoinedParts: m.JoinedParts,
	}
}

// TickSendIDRoot opens the send id of every loop or watch wake.
const TickSendIDRoot = "agent-wake:"

// IsWakeSendID reports whether id is a loop's or a watch's wake.
func IsWakeSendID(id string) bool { return strings.HasPrefix(id, TickSendIDRoot) }

// ReminderTokenRoot opens the token of every one-shot reminder
// (thread_remind without every_seconds), so the send id of the wake that
// delivers it names it: ReminderWakeSendIDRoot, store.ThreadWakeSendID of
// the reminder's token. A reminder armed before the root existed has a
// bare token, and its wake counts as a request's answer.
const ReminderTokenRoot = "remind-"

// ReminderWakeSendIDRoot opens the send id of a one-shot reminder's wake.
var ReminderWakeSendIDRoot = store.ThreadWakeSendID(ReminderTokenRoot, false)

// IsScheduledSendID reports whether id is a message the agent scheduled
// for itself: a loop's or a watch's wake, or a one-shot reminder's. A
// reminder's wake carries reminders only: a wake folds only requests of
// one kind (threadWakeMessages in internal/app).
func IsScheduledSendID(id string) bool {
	return IsWakeSendID(id) || strings.HasPrefix(id, ReminderWakeSendIDRoot)
}

// AllScheduled reports whether members, one send id per message, "" for
// one without, are all messages the agent scheduled for itself
// (IsScheduledSendID), and there is at least one. A turn only they
// started withdraws no notification at its start, and their rows do not
// move the thread.
func AllScheduled(members []string) bool {
	for _, id := range members {
		if !IsScheduledSendID(id) {
			return false
		}
	}
	return len(members) > 0
}

// MemberSendIDs is the send id of every message a user row holds, in order,
// "" for one without: a joined row's recorded parts, which name a member a
// person sent with no id, else its joined ids, else its own.
func MemberSendIDs(meta Meta) []string {
	if len(meta.JoinedParts) > 0 {
		ids := make([]string, len(meta.JoinedParts))
		for i, part := range meta.JoinedParts {
			ids[i] = part.SendID
		}
		return ids
	}
	if len(meta.JoinedSendIDs) > 0 {
		return meta.JoinedSendIDs
	}
	return []string{meta.SendID}
}

// SendOfRow is what the send of a row with encoded meta registers: the
// send id of each message it carries (MemberSendIDs), and the session
// whose opening it carries (Meta.OpensSession). Meta that does not decode
// names one member with no id, a person's, and opens nothing.
func SendOfRow(meta string) (members []string, opensSession int) {
	decoded, err := FromItem(store.Item{Meta: meta})
	if err != nil {
		return []string{""}, 0
	}
	return MemberSendIDs(decoded), decoded.OpensSession
}

// Input is the per-entry-point projection Marshal encodes. A struct
// rather than a positional list because every field is optional and
// several are the same type — a caller that swapped two of the
// positional refs used to compile clean.
type Input struct {
	Attachments            []store.Attachment
	SourcePlan             *store.ProposedPlanSourceRef
	RevisionSourcePlan     *store.ProposedPlanSourceRef
	RevisionCommentIDs     []string
	RevisionSourceDiff     *store.DiffReviewSourceRef
	RevisionDiffCommentIDs []string
	Command                string
	ExpandComposerCommands bool
	SendID                 string
	JoinedSendIDs          []string
	Origin                 string
	OriginThread           *agentmeta.OriginThread
	OriginWake             *agentmeta.OriginWake
	// TextBeforeReviewComments is Meta.TextBeforeReviewComments.
	TextBeforeReviewComments *string
}

// AttachmentMeta is the per-attachment slice element. The Go side
// projects from store.Attachment into this minimal shape so the
// frontend doesn't see internal columns (storage paths, raw hashes,
// timestamps) that aren't relevant for rendering.
type AttachmentMeta struct {
	ID       string `json:"id"`
	ThreadID string `json:"threadId"`
	Filename string `json:"filename"`
	MimeType string `json:"mimeType"`
	Size     int64  `json:"size"`
	// Kind is store.AttachmentKindImage or store.AttachmentKindFile. It is
	// what the timeline row renders from — an image tile or a file chip —
	// and the MIME type cannot stand in for it: an `image/heic` attachment
	// is a file, because no provider ingests one.
	//
	// omitempty, and EMPTY MEANS IMAGE. Every row written before the kind
	// existed carried an image, so an absent value is the truth about that
	// row rather than a gap to repair.
	Kind string `json:"kind,omitempty"`
	// Shell is set when the file is the output of a command the person ran
	// from the composer. The row renders the command and its outcome from
	// here and reads the rest of the output on demand.
	Shell *ShellMeta `json:"shell,omitempty"`
}

// ShellCommandMetaBytes bounds the command a row's metadata carries. The
// attachment record keeps the whole command.
const ShellCommandMetaBytes = 512

// ShellMeta is what a shell output attachment's row shows without a read.
// Every string is bounded so the item wire never elides one.
type ShellMeta struct {
	Command string `json:"command"`
	// CommandLength is set when Command is only the start of a longer one:
	// the whole command's length in UTF-16 code units, which is how the
	// frontend measures the typed text it stands for.
	CommandLength int   `json:"commandLength,omitempty"`
	ExitCode      int   `json:"exitCode"`
	DurationMs    int64 `json:"durationMs"`
	// Truncated reports output past the capture cap; TimedOut that the
	// run's time limit ended the command.
	Truncated bool `json:"truncated,omitempty"`
	TimedOut  bool `json:"timedOut,omitempty"`
	// Preview is the first lines of the output; More reports that the file
	// holds output past it.
	Preview string `json:"preview,omitempty"`
	More    bool   `json:"more,omitempty"`
}

func shellMeta(attachment store.Attachment) *ShellMeta {
	shell := attachment.Shell
	if shell.IsZero() {
		return nil
	}
	command, length := shell.Command, 0
	if len(command) > ShellCommandMetaBytes {
		// The first excluded byte starts a rune exactly when the prefix
		// ends on one.
		cut := ShellCommandMetaBytes
		for cut > 0 && !utf8.RuneStart(command[cut]) {
			cut--
		}
		command, length = command[:cut], utf16Length(command)
	}
	return &ShellMeta{
		Command: command, CommandLength: length, ExitCode: shell.ExitCode,
		DurationMs: shell.DurationMs, Truncated: shell.Truncated, TimedOut: shell.TimedOut,
		Preview: shell.Preview, More: attachment.Size > int64(len(shell.Preview)),
	}
}

// Marshal returns the JSON-encoded user-message meta for the given
// attachments + plan/diff revision context + recognised command. When
// every input is zero-valued the function returns ("", nil) so callers
// can persist an empty Meta column and the frontend's omit-empty
// branches continue to work.
func Marshal(in Input) (string, error) {
	return MarshalMeta(in.Projection())
}

// FromItem decodes the user_text Meta column back into a Meta. An
// empty / whitespace-only Meta returns the zero Meta with no error
// so callers can treat "row was written before meta existed" the
// same as "row deliberately has no meta".
func FromItem(item store.Item) (Meta, error) {
	var meta Meta
	if strings.TrimSpace(item.Meta) == "" {
		return meta, nil
	}
	if err := json.Unmarshal([]byte(item.Meta), &meta); err != nil {
		return Meta{}, fmt.Errorf("decode user message meta: %w", err)
	}
	return meta, nil
}

// ProjectRowMeta is a user row's encoded meta as a client receives it
// (agentmeta.ProjectMeta), every key the typed Meta does not own kept. A row
// that is not an agent's, or whose meta does not decode, is returned as
// stored.
func ProjectRowMeta(text, meta string) string {
	if !strings.Contains(meta, agentmeta.OriginAgentThread) && !strings.Contains(meta, agentmeta.OriginAgentWake) {
		return meta
	}
	decoded, err := FromItem(store.Item{Meta: meta})
	if err != nil {
		return meta
	}
	stored := decoded.Agent()
	served, ok := agentmeta.ProjectMeta(text, stored)
	if !ok || reflect.DeepEqual(served, stored) {
		return meta
	}
	projected := decoded
	projected.OriginThread, projected.OriginWake, projected.JoinedParts = served.OriginThread, served.OriginWake, served.JoinedParts
	encoded, err := MergeJoinedMeta(meta, projected)
	if err != nil {
		return meta
	}
	return encoded
}

// EncodeDraftSource returns the JSON encoding of a source-proposed-plan
// ref suitable for ThreadDraft.PendingPlanImplementation. A nil ref or
// a ref with an empty ItemID returns ("", nil) so the draft stores SQL
// NULL — keeping the partial index idx_thread_drafts_pending_plan_impl
// selective.
func EncodeDraftSource(ref *store.ProposedPlanSourceRef) (string, error) {
	if ref == nil || ref.ItemID == "" {
		return "", nil
	}
	b, err := json.Marshal(ref)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ReadProviderItemID returns the wire-correlation id stamped onto the
// user_text item's Meta by triage's handle_user_text path
// (`provider_item_id` for Claude is the replay envelope's top-level
// `uuid`; for Codex it is the userMessage item's wire id). Empty when
// the row predates the field, the meta is malformed, or the value
// isn't a string. The field rides as a top-level JSON key on the
// item meta blob alongside the typed Meta fields — it isn't part of
// the Meta struct because it's internal correlation, not UI-facing
// content the frontend should ever read.
//
// The matching writer is MergeProviderItemID below; triage's
// handle_user_text path and the send path both call it directly to set
// the key. All readers and writers agree on the name `provider_item_id`.
func ReadProviderItemID(metaJSON string) string {
	trimmed := strings.TrimSpace(metaJSON)
	if trimmed == "" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(trimmed), &m) != nil {
		return ""
	}
	id, _ := m["provider_item_id"].(string)
	return id
}

// ReadProviderParentUUID returns the transcript parent uuid stamped
// onto the user_text item's Meta alongside `provider_item_id` (the
// parentUuid the Claude echo reported for the consumed message). Empty
// when the row predates the field, the meta is malformed, or the value
// isn't a string. Like the item id, it rides as a top-level JSON key —
// internal correlation, not UI-facing content.
//
// The durable parent uuid also lives on the message anchor row
// (`provider_parent_uuid`), but that copy is written by a separate
// follow-up UPDATE that can fail after the item-meta stamp committed;
// this copy is stamped in the SAME transaction as `provider_item_id`
// (round-5, R5-8) so the already-cut revert retry — which slices
// through the parent — has a fallback the anchor write can't lose.
func ReadProviderParentUUID(metaJSON string) string {
	trimmed := strings.TrimSpace(metaJSON)
	if trimmed == "" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(trimmed), &m) != nil {
		return ""
	}
	id, _ := m["provider_parent_uuid"].(string)
	return id
}

// MergeProviderItemID returns a JSON-encoded meta blob that preserves
// every key in `existing` and sets `provider_item_id` to
// providerItemID. Empty providerItemID returns the original meta
// unchanged. The send path uses it to pre-stamp the app-minted id before
// the provider echo; triage's echo stamp uses MergeProviderIDs to write
// the id and its parent together.
func MergeProviderItemID(existing, providerItemID string) (string, error) {
	return MergeProviderIDs(existing, providerItemID, "")
}

// SessionOpening is the opening block of the session a switch started, as
// a message carries it: the block, and the turn where the switch's closed
// session ends. MergeSessionOpening is the one way a message carries it.
type SessionOpening struct {
	Block   string
	EndTurn int
}

// MergeSessionOpening records that a message carries opening: its block
// (Meta.HandOffBlock) and the session it opens (Meta.OpensSession), in one
// write, so a message never carries the block without the mark its send
// registers. The zero SessionOpening returns existing.
func MergeSessionOpening(existing string, opening SessionOpening) (string, error) {
	if opening.Block == "" {
		return existing, nil
	}
	if opening.EndTurn <= 0 {
		return "", fmt.Errorf("a session opening with no session: end turn %d", opening.EndTurn)
	}
	return mergeHandOff(existing, map[string]any{"handOffBlock": opening.Block, "opensSession": opening.EndTurn})
}

// MergeHandOffBlock records the handoff block a message carries
// (Meta.HandOffBlock), keeping every other field of existing. A session's
// opening goes through MergeSessionOpening.
func MergeHandOffBlock(existing, block string) (string, error) {
	if block == "" {
		return existing, nil
	}
	return mergeHandOff(existing, map[string]any{"handOffBlock": block})
}

func mergeHandOff(existing string, fields map[string]any) (string, error) {
	merged := map[string]any{}
	if trimmed := strings.TrimSpace(existing); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &merged); err != nil {
			return "", fmt.Errorf("decode existing meta: %w", err)
		}
		if merged == nil {
			merged = map[string]any{}
		}
	}
	maps.Copy(merged, fields)
	encoded, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("encode handoff meta: %w", err)
	}
	return string(encoded), nil
}

// MergeCommand records a composer command handled as a provider turn while
// preserving attachments and every source-reference field already encoded in
// existing. It is used by built-in commands such as Codex /review whose
// literal text is the durable user row but whose provider input is a dedicated
// RPC rather than that text.
func MergeCommand(existing, command string) (string, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return existing, nil
	}
	merged := map[string]any{}
	if trimmed := strings.TrimSpace(existing); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &merged); err != nil {
			return "", fmt.Errorf("decode existing meta: %w", err)
		}
		if merged == nil {
			merged = map[string]any{}
		}
	}
	if current, _ := merged["command"].(string); current == command {
		return existing, nil
	}
	merged["command"] = command
	encoded, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("encode command meta: %w", err)
	}
	return string(encoded), nil
}

// MergeProviderIDs returns a JSON-encoded meta blob that preserves
// every key in `existing` and sets `provider_item_id` /
// `provider_parent_uuid` to the given values in ONE encode — the echo
// stamp writes both in the same store transaction so the parent uuid
// can never be lost to a failed follow-up write (round-5, R5-8). An
// empty value leaves the corresponding key untouched (never blanks a
// stored id); when neither value changes anything the original string
// is returned unchanged so callers can cheaply detect the no-op.
func MergeProviderIDs(existing, providerItemID, parentUUID string) (string, error) {
	if providerItemID == "" && parentUUID == "" {
		return existing, nil
	}
	merged := map[string]any{}
	trimmed := strings.TrimSpace(existing)
	if trimmed != "" {
		decoder := json.NewDecoder(strings.NewReader(trimmed))
		decoder.UseNumber()
		if err := decoder.Decode(&merged); err != nil {
			return "", fmt.Errorf("decode existing meta: %w", err)
		}
		if strings.TrimSpace(trimmed[decoder.InputOffset():]) != "" {
			return "", fmt.Errorf("decode existing meta: unexpected trailing JSON")
		}
		if merged == nil {
			merged = map[string]any{}
		}
	}
	changed := false
	if providerItemID != "" {
		if cur, ok := merged["provider_item_id"].(string); !ok || cur != providerItemID {
			merged["provider_item_id"] = providerItemID
			changed = true
		}
	}
	if parentUUID != "" {
		if cur, ok := merged["provider_parent_uuid"].(string); !ok || cur != parentUUID {
			merged["provider_parent_uuid"] = parentUUID
			changed = true
		}
	}
	if !changed {
		return existing, nil
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("encode merged meta: %w", err)
	}
	return string(encoded), nil
}
