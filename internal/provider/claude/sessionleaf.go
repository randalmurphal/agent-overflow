package claude

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	"agent-overflow/internal/boundedcache"
	"agent-overflow/internal/provider/claude/sessionfork"
)

const (
	maxClaudeSessionLeafLineBytes = 32 * 1024 * 1024
	maxClaudeSessionLeafFileBytes = 512 * 1024 * 1024
	maxClaudeSessionLeafRows      = 500_000

	// maxLiveLeafSeenUUIDs bounds the uuid dedup window of a live session's
	// tracker, which otherwise grows by one entry per stdout row for the
	// life of the process. A live duplicate is the replay echo of a row the
	// same turn just reported (claude-wire.md, "Outbound `user` message"), and
	// a resumed process does not re-emit earlier rows, so the window only
	// needs to span the rows between a row and its echo. A cold scan keeps
	// every uuid in a plain set, bounded by maxClaudeSessionLeafRows: a file
	// can re-persist an early uuid at its tail.
	maxLiveLeafSeenUUIDs = 4096
)

// SessionLeafState is the Claude transcript continuation state a cold
// scan reports: where a fork may cut the transcript, and whether it holds
// a resumable row at all. CanonicalLeafUUID is the latest settled
// top-level transcript row. UnresolvedServerToolUUIDs are assistant rows
// that contain server-side tool calls without a matching server-side
// result; they are transcript history, but not valid continuation leaves.
// They never block a live send: the CLI drops such blocks from every API
// request (ensureToolResultPairing), so a live process continues past them.
type SessionLeafState struct {
	CanonicalLeafUUID         string
	UnresolvedServerToolUUIDs []string
}

type claudeLeafTracker struct {
	mu sync.Mutex

	canonicalLeafUUID string
	// The uuid dedup is one of two: seenWindow, the newest first-seen
	// uuids of a live session, or seenUUIDs, every uuid of a cold scan
	// whose caller bounds the rows it reads.
	seenWindow       *boundedcache.LRU[string, struct{}]
	seenUUIDs        map[string]struct{}
	pendingByToolID  map[string]string
	unresolvedByUUID map[string]map[string]struct{}
}

// newClaudeLeafTracker makes a tracker whose uuid dedup remembers the
// newest maxSeen uuids (maxLiveLeafSeenUUIDs for a live session), or, with
// maxSeen 0, every uuid, for a cold scan that bounds its own rows.
func newClaudeLeafTracker(seedCanonicalLeaf string, maxSeen int) *claudeLeafTracker {
	t := &claudeLeafTracker{
		canonicalLeafUUID: strings.TrimSpace(seedCanonicalLeaf),
		pendingByToolID:   make(map[string]string),
		unresolvedByUUID:  make(map[string]map[string]struct{}),
	}
	if maxSeen > 0 {
		t.seenWindow = boundedcache.New(boundedcache.Config[string, struct{}]{MaxEntries: maxSeen})
	} else {
		t.seenUUIDs = make(map[string]struct{})
	}
	return t
}

// claudeSessionRow is the decoded superset envelope shared by the leaf
// tracker and the branch index: one json.Unmarshal per line serves both
// consumers on the cold-scan path (scanSessionLeafReader).
type claudeSessionRow struct {
	Type            string          `json:"type"`
	UUID            string          `json:"uuid"`
	ParentUUID      string          `json:"parentUuid"`
	ParentToolUseID string          `json:"parent_tool_use_id"`
	IsSidechain     bool            `json:"isSidechain"`
	IsMeta          bool            `json:"isMeta"`
	Message         json.RawMessage `json:"message"`
}

// ingestRaw is the live-wire twin of the cold-scan `ingestRow` path: it
// consumes the top-level map Parser.ParseLine already decoded so the hot
// read loop pays one json.Unmarshal per line instead of two. A field whose
// value fails its typed decode skips the whole row, mirroring the cold
// path's whole-struct unmarshal failure.
func (t *claudeLeafTracker) ingestRaw(msgType string, raw map[string]json.RawMessage) {
	if t == nil {
		return
	}
	row := claudeSessionRow{Type: msgType}
	if !decodeRawField(raw, "uuid", &row.UUID) ||
		!decodeRawField(raw, "parentUuid", &row.ParentUUID) ||
		!decodeRawField(raw, "parent_tool_use_id", &row.ParentToolUseID) ||
		!decodeRawField(raw, "isSidechain", &row.IsSidechain) {
		return
	}
	if message, ok := raw["message"]; ok {
		row.Message = message
	}
	t.ingestRow(row)
}

// decodeRawField unmarshals raw[key] into dst when the key is present.
// Absent keys succeed (dst keeps its zero value, like struct decoding);
// present-but-mistyped values fail.
func decodeRawField[T any](raw map[string]json.RawMessage, key string, dst *T) bool {
	value, ok := raw[key]
	if !ok {
		return true
	}
	return json.Unmarshal(value, dst) == nil
}

func (t *claudeLeafTracker) ingestRow(row claudeSessionRow) {
	if t == nil {
		return
	}
	if row.IsSidechain {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	switch row.Type {
	case "assistant":
		t.ingestAssistantLocked(row.UUID, row.ParentUUID, row.ParentToolUseID, row.Message)
	case "user":
		t.ingestUserLocked(row.UUID, row.ParentToolUseID)
	}
}

// ingestUserLocked advances the canonical leaf onto a top-level user
// row. `parentToolUseID` gates it exactly as it gates the assistant path:
// a non-empty value means the row belongs to a Task subagent's sidechain,
// not to the main conversation.
//
// The gate is load-bearing on the LIVE wire, which is where the two
// discriminators disagree. A transcript row on disk carries
// `isSidechain: true` and never reaches here; stdout carries
// `parent_tool_use_id` and never `isSidechain` (claude-wire.md
// §`parent_tool_use_id` — subagent streams: "This applies to `user`
// (subagent tool_results) ... as well"; the
// subagent_usage_inclusion_20260703 fixture shows every MAIN-chain user
// envelope with `parent_tool_use_id: null`). Without the gate a
// subagent's tool_result envelope became the canonical leaf for the
// whole duration of a Task, and every consumer that resolves that leaf
// against the FILE (the fork pin repair and the fork's
// `--resume-session-at`, both of which filter sidechains before
// searching) was looking for a uuid that provably is not there.
func (t *claudeLeafTracker) ingestUserLocked(uuid, parentToolUseID string) {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" || strings.TrimSpace(parentToolUseID) != "" || t.alreadySeenLocked(uuid) {
		return
	}
	t.markSeenLocked(uuid)
	t.canonicalLeafUUID = uuid
}

func (t *claudeLeafTracker) ingestAssistantLocked(uuid, parentUUID, parentToolUseID string, message json.RawMessage) {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" || strings.TrimSpace(parentToolUseID) != "" || t.alreadySeenLocked(uuid) {
		return
	}
	t.markSeenLocked(uuid)

	var msg struct {
		Content []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			Name      string `json:"name"`
			ToolUseID string `json:"tool_use_id"`
		} `json:"content"`
	}
	if len(message) > 0 {
		if err := json.Unmarshal(message, &msg); err != nil {
			return
		}
	}

	serverResultIDs := make(map[string]struct{})
	for _, block := range msg.Content {
		toolUseID := strings.TrimSpace(block.ToolUseID)
		if toolUseID != "" {
			serverResultIDs[toolUseID] = struct{}{}
		}
	}
	for _, block := range msg.Content {
		switch block.Type {
		case "server_tool_use", "mcp_tool_use":
			toolUseID := strings.TrimSpace(block.ID)
			if toolUseID == "" {
				continue
			}
			if _, hasResultInSameMessage := serverResultIDs[toolUseID]; hasResultInSameMessage {
				continue
			}
			t.pendingByToolID[toolUseID] = uuid
			if t.unresolvedByUUID[uuid] == nil {
				t.unresolvedByUUID[uuid] = make(map[string]struct{})
			}
			t.unresolvedByUUID[uuid][toolUseID] = struct{}{}
		}
	}

	// Claude treats any assistant content block with tool_use_id as a
	// server-side tool result, including advisor_tool_result,
	// web_search_tool_result, and MCP result variants.
	for toolUseID := range serverResultIDs {
		t.resolveServerToolUseLocked(toolUseID)
	}

	if len(t.unresolvedByUUID[uuid]) > 0 {
		return
	}
	t.canonicalLeafUUID = uuid
}

func (t *claudeLeafTracker) resolveServerToolUseLocked(toolUseID string) {
	toolUseID = strings.TrimSpace(toolUseID)
	if toolUseID == "" {
		return
	}
	assistantUUID, ok := t.pendingByToolID[toolUseID]
	if !ok {
		return
	}
	delete(t.pendingByToolID, toolUseID)
	delete(t.unresolvedByUUID[assistantUUID], toolUseID)
	if len(t.unresolvedByUUID[assistantUUID]) == 0 {
		delete(t.unresolvedByUUID, assistantUUID)
	}
}

func (t *claudeLeafTracker) canonicalLeaf() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.canonicalLeafUUID
}

func (t *claudeLeafTracker) stateForColdResume() SessionLeafState {
	if t == nil {
		return SessionLeafState{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	return SessionLeafState{
		CanonicalLeafUUID:         t.canonicalLeafUUID,
		UnresolvedServerToolUUIDs: slices.Sorted(maps.Keys(t.unresolvedByUUID)),
	}
}

func (t *claudeLeafTracker) alreadySeenLocked(uuid string) bool {
	if t.seenWindow != nil {
		_, ok := t.seenWindow.Peek(uuid)
		return ok
	}
	_, ok := t.seenUUIDs[uuid]
	return ok
}

func (t *claudeLeafTracker) markSeenLocked(uuid string) {
	if t.seenWindow != nil {
		t.seenWindow.Put(uuid, struct{}{})
		return
	}
	t.seenUUIDs[uuid] = struct{}{}
}

// ScanSessionLeaf reconstructs the canonical settled leaf for a Claude
// session JSONL from the file alone. A live session's leaf comes from the
// claudeLeafTracker fed from its stdout; a cold scan answers when there is
// no live session, or when a resumed session has not emitted a row yet.
func ScanSessionLeaf(projectsDir, sessionID, workspacePath string) (SessionLeafState, error) {
	path, err := sessionfork.LocateSessionFile(projectsDir, sessionID, workspacePath)
	if err != nil {
		return SessionLeafState{}, err
	}
	return scanSessionLeafFile(path)
}

func scanSessionLeafFile(path string) (_ SessionLeafState, err error) {
	st, err := os.Stat(path)
	if err != nil {
		return SessionLeafState{}, fmt.Errorf("claude: stat session leaf file: %w", err)
	}
	if st.Size() > maxClaudeSessionLeafFileBytes {
		return SessionLeafState{}, fmt.Errorf("claude: session leaf file too large: %d bytes", st.Size())
	}
	f, err := os.Open(path)
	if err != nil {
		return SessionLeafState{}, fmt.Errorf("claude: open session leaf file: %w", err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("claude: close session leaf file: %w", cerr))
		}
	}()

	return scanSessionLeafReader(f)
}

func scanSessionLeafReader(r io.Reader) (SessionLeafState, error) {
	tracker, branch, err := scanSessionTrackerAndBranch(r)
	if err != nil {
		return SessionLeafState{}, err
	}
	// The tracker's leaf is file-order based; claude validates resume-at
	// against the parentUuid branch from the file's last transcript row
	// AFTER running its resume deserialization filters over it. The two
	// disagree on files with late-written stale-parent rows (deferred
	// api_error tails) and on files whose tail rows the filters drop —
	// a crash mid-tool-execution leaves a dangling tool_use leaf, an
	// interrupted stream can leave orphaned thinking-only or
	// whitespace-only rows. Repair to the deepest surviving branch row
	// so a fork cut never targets a uuid claude is about to discard.
	return repairLeafForActiveBranch(tracker.stateForColdResume(), branch), nil
}

// scanSessionTrackerAndBranch is the shared single-pass scan feeding
// both transcript consumers: the file-order leaf tracker and the
// branch/filter index. One decode serves both: the superset envelope
// carries every field either ingest path reads. Callers own the
// interpretation (leaf repair for cold resume, pin repair for fork
// starts). The row cap bounds the tracker's uuid set.
func scanSessionTrackerAndBranch(r io.Reader) (*claudeLeafTracker, *claudeBranchIndex, error) {
	tracker := newClaudeLeafTracker("", 0)
	branch := newClaudeBranchIndex()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), maxClaudeSessionLeafLineBytes)
	rows := 0
	for scanner.Scan() {
		rows++
		if rows > maxClaudeSessionLeafRows {
			return nil, nil, fmt.Errorf("claude: session leaf file has more than %d rows", maxClaudeSessionLeafRows)
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var row claudeSessionRow
		if err := json.Unmarshal(line, &row); err != nil {
			continue
		}
		tracker.ingestRow(row)
		branch.ingestRow(row)
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("claude: scan session leaf: %w", err)
	}
	return tracker, branch, nil
}
