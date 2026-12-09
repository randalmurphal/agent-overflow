package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/stringsx"
)

const (
	defaultSubagentPollInterval     = 200 * time.Millisecond
	defaultSubagentDiscoveryTimeout = 10 * time.Second
	maxSubagentMetaFileBytes        = 1 << 20 // 1 MiB cap per JSON metadata/message file
	maxTranscriptReadChunkBytes     = 1 << 20 // 1 MiB per poll chunk
	maxTranscriptLineBytes          = 2 << 20 // 2 MiB max single JSONL line
	maxSubagentCacheEntries         = 256
)

type subagentParentSource struct {
	ownerConvID      string
	launchToolCallID string
}

type subagentDescriptorInfo struct {
	TypeName string
	Role     string
}

type subagentWatchState struct {
	active              bool
	settling            bool
	claimID             uint64
	queuedClaimID       uint64
	ownerSessionID      string
	activeCallID        string
	nudgeCh             chan struct{}
	doneCh              chan struct{}
	since               time.Time
	requireAfterSince   bool
	consumedSignals     map[string]struct{}
	hasCursor           bool
	transcriptPath      string
	transcriptOffset    int64
	transcriptRemainder string
	lastBilledStepIdx   int
	seenInboxFiles      map[string]struct{}
	resolvedModel       string
	resolvedEffort      string
	subagentType        string
	role                string
	lastActivityAt      time.Time
}

type spontaneousWakeUsageCursor struct {
	path        string
	offset      int64
	remainder   string
	lastStepIdx int
}

// readRegularFileBounded reads at most maxBytes from a regular file (refusing
// FIFOs, devices, and directories).
func readRegularFileBounded(path string, maxBytes int64) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

// isSafeConversationID ensures a conversation ID is a single safe path token
// that cannot escape `<appDataDir>/brain/`.
func isSafeConversationID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// CanTrackSubagent reports whether this flavor can correlate Antigravity
// subagent launch records, inbox receipts, and child transcript logs under
// AppDataDir.
func (f *Flavor) CanTrackSubagent(sessionID string) bool {
	return strings.TrimSpace(f.AppDataDir) != "" && isSafeConversationID(sessionID)
}

// ParseAgyTranscriptModel splits an Antigravity model identifier
// (for example, "gemini-4-hydrogen-tiered-high" or "claude-sonnet-4-6-medium")
// into its base model slug and resolved reasoning effort.
func ParseAgyTranscriptModel(raw string) (model, effort string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	s = strings.ReplaceAll(s, "-tiered", "")
	// "gpt-oss-120b-medium" is a literal catalog model slug whose "-medium"
	// suffix is part of the model name, not a thought_level tier.
	if strings.EqualFold(s, "gpt-oss-120b-medium") {
		return s, ""
	}
	for _, suffix := range []string{"-minimal", "-low", "-medium", "-high", "-xhigh", "-max", "-none"} {
		if len(s) > len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix) {
			base := strings.TrimRight(s[:len(s)-len(suffix)], "-")
			if base != "" {
				return base, strings.TrimPrefix(suffix, "-")
			}
		}
	}
	return s, ""
}

type subagentRecord struct {
	ConversationID     string `json:"conversationId"`
	State              string `json:"state"`
	SubagentDescriptor *struct {
		TypeName string `json:"typeName"`
		Role     string `json:"role"`
	} `json:"subagentDescriptor"`
}

type inboxMessageRecord struct {
	Sender         string `json:"sender"`
	Timestamp      string `json:"timestamp"`
	Content        string `json:"content"`
	SourceMetadata *struct {
		Tool *struct {
			ConversationID string `json:"conversationId"`
			ToolCall       *struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"toolCall"`
		} `json:"tool"`
	} `json:"sourceMetadata"`
}

type transcriptStep struct {
	StepIndex       int                  `json:"step_index"`
	Source          string               `json:"source"`
	Type            string               `json:"type"`
	Status          string               `json:"status"`
	CreatedAt       string               `json:"created_at"`
	Model           string               `json:"model"`
	InputTokens     int                  `json:"input_tokens"`
	CacheReadTokens int                  `json:"cache_read_tokens"`
	OutputTokens    int                  `json:"output_tokens"`
	Thinking        string               `json:"thinking"`
	Content         string               `json:"content"`
	Error           string               `json:"error"`
	ToolCalls       []transcriptToolCall `json:"tool_calls"`
}

type transcriptToolCall struct {
	Name string                     `json:"name"`
	Args map[string]json.RawMessage `json:"args"`
}

type pendingChildTool struct {
	id         string
	name       string
	rawInput   json.RawMessage
	started    acp.NormalizedToolStart
	suppressed bool
}

// ResolveSubagentLaunch maps a child conversation ID (from a live forwarded ACP
// `<childConversationId>:<callId>` tool call) back to its launching parent
// `invoke_subagent` toolCallId using the child's inbox launch record. Results
// are cached in memory so repeated child wire events avoid disk I/O.
func (f *Flavor) ResolveSubagentLaunch(_ context.Context, sessionID, childConversationID string) (string, bool) {
	if !f.CanTrackSubagent(sessionID) || !isSafeConversationID(childConversationID) {
		return "", false
	}
	cacheKey := sessionID + ":" + childConversationID
	f.subagentMu.Lock()
	if cached, ok := f.subagentLaunchByChild[cacheKey]; ok && cached != "" {
		f.subagentMu.Unlock()
		return cached, true
	}
	f.subagentMu.Unlock()

	launchID, ok := f.findLaunchToolCallIDForChild(sessionID, childConversationID)
	if !ok || launchID == "" {
		return "", false
	}
	f.rememberChildLaunch(sessionID, childConversationID, launchID)
	return launchID, true
}

// LookupSubagentParent reads childConversationID's inbox ONCE to discover its
// launching owner conversation ID and invoke_subagent toolCallId, avoiding an
// O(total_subagents) disk scan when correlating nested or foreign child frames.
// Always returns handled=true when AppDataDir is configured so acp.Session does
// not fall back to O(N) owner probing.
func (f *Flavor) LookupSubagentParent(ctx context.Context, childConversationID string) (ownerConvID, launchToolCallID string, handled bool) {
	if strings.TrimSpace(f.AppDataDir) == "" || !isSafeConversationID(childConversationID) {
		return "", "", false
	}
	f.subagentMu.Lock()
	if src, ok := f.subagentParentByChild[childConversationID]; ok {
		f.subagentMu.Unlock()
		return src.ownerConvID, src.launchToolCallID, true
	}
	f.subagentMu.Unlock()

	ownerID, launchID, ok := f.findLaunchSourceForChild(ctx, childConversationID)
	if !ok || ownerID == "" || launchID == "" {
		return "", "", true
	}
	f.rememberChildLaunch(ownerID, childConversationID, launchID)
	return ownerID, launchID, true
}

func (f *Flavor) rememberChildLaunch(sessionID, childID, launchToolCallID string) {
	if sessionID == "" || childID == "" || launchToolCallID == "" {
		return
	}
	f.subagentMu.Lock()
	if f.subagentLaunchByChild == nil || len(f.subagentLaunchByChild) >= maxSubagentCacheEntries {
		f.subagentLaunchByChild = make(map[string]string)
	}
	if f.subagentChildByLaunch == nil || len(f.subagentChildByLaunch) >= maxSubagentCacheEntries {
		f.subagentChildByLaunch = make(map[string]string)
	}
	if f.subagentParentByChild == nil || len(f.subagentParentByChild) >= maxSubagentCacheEntries {
		f.subagentParentByChild = make(map[string]subagentParentSource)
	}
	f.subagentLaunchByChild[sessionID+":"+childID] = launchToolCallID
	f.subagentChildByLaunch[sessionID+":"+launchToolCallID] = childID
	f.subagentParentByChild[childID] = subagentParentSource{
		ownerConvID:      sessionID,
		launchToolCallID: launchToolCallID,
	}
	f.subagentMu.Unlock()
}

func (f *Flavor) rememberSubagentDescriptor(childID, typeName, role string) {
	childID = strings.TrimSpace(childID)
	typeName = strings.TrimSpace(typeName)
	role = strings.TrimSpace(role)
	if childID == "" || (typeName == "" && role == "") {
		return
	}
	f.subagentMu.Lock()
	if f.subagentDescByChild == nil || len(f.subagentDescByChild) >= maxSubagentCacheEntries {
		f.subagentDescByChild = make(map[string]subagentDescriptorInfo)
	}
	cur := f.subagentDescByChild[childID]
	if typeName != "" {
		cur.TypeName = typeName
	}
	if role != "" {
		cur.Role = role
	}
	f.subagentDescByChild[childID] = cur
	f.subagentMu.Unlock()
}

func (f *Flavor) lookupSubagentDescriptor(ownerSessionID, childID string) subagentDescriptorInfo {
	childID = strings.TrimSpace(childID)
	if !isSafeConversationID(childID) {
		return subagentDescriptorInfo{}
	}
	f.subagentMu.Lock()
	cached := f.subagentDescByChild[childID]
	if st := f.subagentWatchStates[ownerSessionID+":"+childID]; st != nil {
		if cached.Role == "" && st.role != "" {
			cached.Role = st.role
		}
		if cached.TypeName == "" && st.subagentType != "" {
			cached.TypeName = st.subagentType
		}
	}
	f.subagentMu.Unlock()
	if cached.Role != "" {
		return cached
	}
	if f.CanTrackSubagent(ownerSessionID) {
		if rec, ok := f.readSubagentRecord(ownerSessionID, childID); ok && rec.SubagentDescriptor != nil {
			role := strings.TrimSpace(rec.SubagentDescriptor.Role)
			typeName := strings.TrimSpace(rec.SubagentDescriptor.TypeName)
			if role != "" || typeName != "" {
				f.rememberSubagentDescriptor(childID, typeName, role)
				if role != "" {
					cached.Role = role
				}
				if typeName != "" {
					cached.TypeName = typeName
				}
			}
		}
	}
	return cached
}

func (f *Flavor) resolveSubagentDisplayLabel(ctx context.Context, ownerSessionID, parentToolUseID, targetID string) string {
	targetID = strings.TrimSpace(targetID)
	if !isSafeConversationID(targetID) {
		return ""
	}
	if desc := f.lookupSubagentDescriptor(ownerSessionID, targetID); desc.Role != "" || desc.TypeName != "" {
		return stringsx.FirstNonBlank(desc.Role, desc.TypeName)
	}
	if parentToolUseID != "" && isSafeConversationID(ownerSessionID) {
		if parentConvID, _, handled := f.LookupSubagentParent(ctx, ownerSessionID); handled && parentConvID != "" {
			if targetID == parentConvID {
				if desc := f.lookupSubagentDescriptor("", parentConvID); desc.Role != "" {
					return desc.Role
				}
				return "Parent Agent"
			}
			if desc := f.lookupSubagentDescriptor(parentConvID, targetID); desc.Role != "" || desc.TypeName != "" {
				return stringsx.FirstNonBlank(desc.Role, desc.TypeName)
			}
		}
	}
	return ""
}

func looksLikeConvUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func formatManageSubagentsDescription(action string, targets []string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "list":
		return "List subagents"
	case "kill_all":
		return "Kill all subagents"
	case "kill":
		if len(targets) > 0 {
			return "Kill " + strings.Join(targets, ", ")
		}
		return "Kill subagents"
	default:
		if len(targets) > 0 {
			return strings.TrimSpace(action + " " + strings.Join(targets, ", "))
		}
		return strings.TrimSpace(action)
	}
}

func formatManageTaskDescription(action, taskID, ownerLabel string) string {
	action = strings.TrimSpace(action)
	taskID = strings.TrimSpace(taskID)
	if strings.EqualFold(action, "list") && taskID == "" {
		return "List tasks"
	}
	if taskID == "" {
		return action
	}
	displayID := taskID
	if slash := strings.IndexByte(taskID, '/'); slash > 0 && slash+1 < len(taskID) {
		prefix := taskID[:slash]
		slug := taskID[slash+1:]
		if ownerLabel != "" {
			displayID = ownerLabel + " / " + slug
		} else if looksLikeConvUUID(prefix) {
			displayID = slug
		}
	}
	return strings.TrimSpace(action + " " + displayID)
}

// EnrichToolStart translates session-scoped subagent and task conversation UUIDs
// in send_message, manage_subagents, and manage_task into human-readable display
// labels.
func (f *Flavor) EnrichToolStart(ctx context.Context, ownerSessionID, parentToolUseID string, u *acp.ToolCallUpdate, norm *acp.NormalizedToolStart) {
	if u == nil || norm == nil {
		return
	}
	rawName := strings.ToLower(strings.TrimSpace(u.Name))
	rawIn := u.EffectiveInput()
	switch rawName {
	case "send_message":
		var params struct {
			Recipient string `json:"Recipient"`
		}
		if len(rawIn) == 0 || json.Unmarshal(rawIn, &params) != nil {
			return
		}
		recipient := strings.TrimSpace(params.Recipient)
		if recipient == "" {
			return
		}
		if label := f.resolveSubagentDisplayLabel(ctx, ownerSessionID, parentToolUseID, recipient); label != "" {
			if norm.ExtraMeta == nil {
				norm.ExtraMeta = map[string]any{}
			}
			norm.ExtraMeta["recipient_description"] = label
			norm.ExtraMeta["recipient_task_id"] = recipient
		}

	case "manage_subagents":
		var params struct {
			Action          string   `json:"Action"`
			ConversationIds []string `json:"ConversationIds"`
		}
		if len(rawIn) == 0 || json.Unmarshal(rawIn, &params) != nil {
			return
		}
		action := strings.TrimSpace(params.Action)
		if action == "" {
			return
		}
		var resolved []string
		for _, id := range params.ConversationIds {
			trimmed := strings.TrimSpace(id)
			if trimmed == "" {
				continue
			}
			if label := f.resolveSubagentDisplayLabel(ctx, ownerSessionID, parentToolUseID, trimmed); label != "" {
				resolved = append(resolved, label)
			} else {
				resolved = append(resolved, trimmed)
			}
		}
		fields := map[string]any{
			"description": formatManageSubagentsDescription(action, resolved),
			"action":      action,
		}
		if len(params.ConversationIds) > 0 {
			fields["conversation_ids"] = params.ConversationIds
		}
		if len(resolved) > 0 {
			fields["targets"] = resolved
		}
		if reshaped, err := json.Marshal(fields); err == nil {
			norm.Input = reshaped
		}

	case "manage_task":
		var params struct {
			Action string `json:"Action"`
			TaskID string `json:"TaskId"`
		}
		if len(rawIn) == 0 || json.Unmarshal(rawIn, &params) != nil {
			return
		}
		action := strings.TrimSpace(params.Action)
		taskID := strings.TrimSpace(params.TaskID)
		if action == "" && taskID == "" {
			return
		}
		var ownerLabel string
		if slash := strings.IndexByte(taskID, '/'); slash > 0 && slash+1 < len(taskID) {
			prefix := taskID[:slash]
			if prefix != ownerSessionID {
				ownerLabel = f.resolveSubagentDisplayLabel(ctx, ownerSessionID, parentToolUseID, prefix)
			}
		}
		fields := map[string]any{
			"description": formatManageTaskDescription(action, taskID, ownerLabel),
			"action":      action,
		}
		if taskID != "" {
			fields["task_id"] = taskID
		}
		if reshaped, err := json.Marshal(fields); err == nil {
			norm.Input = reshaped
		}
	}
}

func (f *Flavor) snapshotInboxFiles(parentSessionID string) map[string]struct{} {
	if !f.CanTrackSubagent(parentSessionID) {
		return nil
	}
	msgDir := filepath.Join(f.AppDataDir, "brain", parentSessionID, ".system_generated", "messages")
	entries, err := os.ReadDir(msgDir)
	if err != nil || len(entries) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == "read.json" || !strings.HasSuffix(name, ".json") {
			continue
		}
		out[name] = struct{}{}
	}
	return out
}

func (f *Flavor) statChildTranscriptSize(childID string) int64 {
	if strings.TrimSpace(f.AppDataDir) == "" || !isSafeConversationID(childID) {
		return 0
	}
	brainDir := filepath.Join(f.AppDataDir, "brain")
	fullPath := filepath.Join(brainDir, childID, ".system_generated", "logs", "transcript_full.jsonl")
	if st, err := os.Stat(fullPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		return st.Size()
	}
	compactPath := filepath.Join(brainDir, childID, ".system_generated", "logs", "transcript.jsonl")
	if st, err := os.Stat(compactPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
		return st.Size()
	}
	return 0
}

type agyResumeHandle struct {
	flavor           *Flavor
	ownerSessionID   string
	ctx              context.Context
	info             acp.SubagentResumeInfo
	hasColdSnapshot  bool
	initialOffset    int64
	initialSeenInbox map[string]struct{}
	wakeTime         time.Time

	mu           sync.Mutex
	claimed      bool
	claimID      uint64
	queued       bool
	watched      bool
	released     bool
	doneCh       chan struct{}
	priorDoneCh  chan struct{}
	priorNudgeCh chan struct{}
}

func (h *agyResumeHandle) Info() acp.SubagentResumeInfo {
	if h == nil {
		return acp.SubagentResumeInfo{}
	}
	return h.info
}

// Claim atomically reserves or queues watcher ownership for the resumed round
// without sleeping on the caller's goroutine (Conn.readLoop). When a prior
// round's watcher is still draining an already-written settlement signal on
// disk, Claim queues this handle behind that watcher's doneCh so Watch hands
// off cleanly on its own goroutine; if no unseen settlement exists on disk,
// the child is still running and Claim rejects the mid-flight steer immediately.
func (h *agyResumeHandle) Claim(carrierToolCallID string) bool {
	if h == nil || h.flavor == nil || strings.TrimSpace(carrierToolCallID) == "" {
		return false
	}
	childID := h.info.ChildID
	if !h.flavor.CanTrackSubagent(h.ownerSessionID) || !isSafeConversationID(childID) {
		return false
	}

	h.mu.Lock()
	if h.claimed || h.released {
		h.mu.Unlock()
		return false
	}
	h.mu.Unlock()

	key := h.ownerSessionID + ":" + childID
	f := h.flavor

	f.subagentMu.Lock()
	st := f.subagentWatchStates[key]
	if st != nil && st.active {
		if st.queuedClaimID != 0 {
			f.subagentMu.Unlock()
			return false
		}
		alreadySettling := st.settling
		consumedCopy := copyStringSet(st.consumedSignals)
		since := st.since
		requireAfterSince := st.requireAfterSince
		nudgeCh := st.nudgeCh
		f.subagentMu.Unlock()

		// Non-blockingly nudge the active watcher while checking whether the
		// active round has already entered settlement or has an unseen terminal
		// signal on disk.
		nonBlockingSignal(nudgeCh)
		if !alreadySettling && !f.hasPendingChildSettlementOnDisk(h.ctx, h.ownerSessionID, childID, consumedCopy, since, requireAfterSince) {
			return false
		}

		f.subagentMu.Lock()
		st = f.subagentWatchStates[key]
		if st != nil && st.active {
			if st.queuedClaimID != 0 {
				f.subagentMu.Unlock()
				return false
			}
			f.subagentNextClaimID++
			claimID := f.subagentNextClaimID
			st.queuedClaimID = claimID
			priorDone := st.doneCh
			priorNudge := st.nudgeCh
			f.subagentMu.Unlock()

			nonBlockingSignal(priorNudge)

			h.mu.Lock()
			if h.released {
				h.mu.Unlock()
				f.releaseQueuedSubagentWatch(h.ownerSessionID, childID, claimID)
				return false
			}
			h.claimed = true
			h.queued = true
			h.claimID = claimID
			h.priorDoneCh = priorDone
			h.priorNudgeCh = priorNudge
			h.mu.Unlock()
			return true
		}
	}

	claimedState, claimID, ok := f.claimWatchSlotLocked(key, h.ownerSessionID, carrierToolCallID, h.info.SubagentType, h.info.Description, h.wakeTime, h.hasColdSnapshot)
	if !ok {
		f.subagentMu.Unlock()
		return false
	}
	if !claimedState.hasCursor && len(h.initialSeenInbox) > 0 {
		if claimedState.consumedSignals == nil {
			claimedState.consumedSignals = make(map[string]struct{}, len(h.initialSeenInbox))
		}
		for name := range h.initialSeenInbox {
			claimedState.consumedSignals[name] = struct{}{}
		}
	}
	doneCh := claimedState.doneCh
	f.subagentMu.Unlock()

	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		f.releaseSubagentWatch(h.ownerSessionID, childID, claimID, doneCh, nil)
		return false
	}
	h.claimed = true
	h.queued = false
	h.claimID = claimID
	h.doneCh = doneCh
	h.mu.Unlock()
	return true
}

func (h *agyResumeHandle) Watch(ctx context.Context, launch acp.SubagentLaunchContext) {
	if h == nil || h.flavor == nil {
		return
	}
	h.mu.Lock()
	if !h.claimed || h.watched || h.released {
		h.mu.Unlock()
		return
	}
	h.watched = true
	h.mu.Unlock()

	h.flavor.watchSubagentInternal(ctx, launch, h)
}

func (h *agyResumeHandle) Release() {
	if h == nil || h.flavor == nil {
		return
	}
	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		return
	}
	h.released = true
	claimed := h.claimed
	watched := h.watched
	queued := h.queued
	claimID := h.claimID
	doneCh := h.doneCh
	h.mu.Unlock()

	if !claimed || watched {
		return
	}
	if queued {
		h.flavor.releaseQueuedSubagentWatch(h.ownerSessionID, h.info.ChildID, claimID)
		return
	}
	h.flavor.releaseSubagentWatch(h.ownerSessionID, h.info.ChildID, claimID, doneCh, nil)
}

func nonBlockingSignal(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func copyStringSet(src map[string]struct{}) map[string]struct{} {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(src))
	for k := range src {
		out[k] = struct{}{}
	}
	return out
}

// NudgeSubagentWatchers non-blockingly wakes all active subagent watchers
// belonging to sessionID so settled children flush before the parent issues a
// follow-up send_message.
func (f *Flavor) NudgeSubagentWatchers(sessionID string) {
	if !f.CanTrackSubagent(sessionID) {
		return
	}
	f.subagentMu.Lock()
	for _, st := range f.subagentWatchStates {
		if st != nil && st.active && st.ownerSessionID == sessionID {
			nonBlockingSignal(st.nudgeCh)
		}
	}
	f.subagentMu.Unlock()
}

// PrepareSubagentResume checks whether a send_message tool call targets a live
// subagent of ownerSessionID and captures provider-internal resume metadata and
// cursors before the message wakes the child.
func (f *Flavor) PrepareSubagentResume(ctx context.Context, ownerSessionID string, u *acp.ToolCallUpdate) acp.SubagentResumeHandle {
	if u == nil || !strings.EqualFold(strings.TrimSpace(u.Name), "send_message") || !f.CanTrackSubagent(ownerSessionID) {
		return nil
	}
	rawIn := u.EffectiveInput()
	if len(rawIn) == 0 {
		return nil
	}
	var params struct {
		Recipient string `json:"Recipient"`
		Message   string `json:"Message"`
	}
	if json.Unmarshal(rawIn, &params) != nil {
		return nil
	}
	childID := strings.TrimSpace(params.Recipient)
	if !isSafeConversationID(childID) || childID == ownerSessionID {
		return nil
	}

	rec, hasRec := f.readSubagentRecord(ownerSessionID, childID)
	if hasRec && rec.State == "SUBAGENT_STATE_KILLED" {
		return nil
	}
	transcriptRootID, hasLaunch := f.ResolveSubagentLaunch(ctx, ownerSessionID, childID)
	if !hasRec && !hasLaunch {
		return nil
	}

	var subagentType, role, resolvedModel, resolvedEffort string
	var hasState bool
	var hasCursor bool
	var activeNudge chan struct{}
	f.subagentMu.Lock()
	if st := f.subagentWatchStates[ownerSessionID+":"+childID]; st != nil {
		hasState = true
		hasCursor = st.hasCursor
		resolvedModel = st.resolvedModel
		resolvedEffort = st.resolvedEffort
		subagentType = st.subagentType
		role = st.role
		if st.active {
			activeNudge = st.nudgeCh
		}
	}
	if desc, ok := f.subagentDescByChild[childID]; ok {
		if subagentType == "" {
			subagentType = desc.TypeName
		}
		if role == "" {
			role = desc.Role
		}
	}
	f.subagentMu.Unlock()

	// Non-blockingly nudge an active prior-round watcher so a child that just
	// reported back finishes draining while send_message executes.
	nonBlockingSignal(activeNudge)

	if hasRec && rec.SubagentDescriptor != nil {
		if subagentType == "" {
			subagentType = strings.TrimSpace(rec.SubagentDescriptor.TypeName)
		}
		if role == "" {
			role = strings.TrimSpace(rec.SubagentDescriptor.Role)
		}
		f.rememberSubagentDescriptor(childID, subagentType, role)
	}

	var initialOffset int64
	var initialSeenInbox map[string]struct{}
	hasColdSnapshot := !hasState && !hasCursor
	if hasColdSnapshot {
		// On a cold restart with no in-memory watch state, require positive
		// provider evidence on disk that the child settled its previous round
		// so a send_message to a still-working child is not mistaken for a wake.
		if !f.childSettledOnDisk(ownerSessionID, childID) {
			return nil
		}
		initialOffset = f.statChildTranscriptSize(childID)
		initialSeenInbox = f.snapshotInboxFiles(ownerSessionID)
	} else if !hasCursor {
		// An active initial watcher exists in memory (no saved cursor yet).
		// Snapshot pre-wake state as a fallback only if needed; handoff waits
		// for the active watcher to save its exact post-Round-1 cursor.
		initialOffset = f.statChildTranscriptSize(childID)
		initialSeenInbox = f.snapshotInboxFiles(ownerSessionID)
	}

	return &agyResumeHandle{
		flavor:         f,
		ownerSessionID: ownerSessionID,
		ctx:            ctx,
		info: acp.SubagentResumeInfo{
			ChildID:          childID,
			TranscriptRootID: transcriptRootID,
			SubagentType:     subagentType,
			Description:      role,
			Model:            resolvedModel,
			Effort:           resolvedEffort,
			Prompt:           params.Message,
		},
		hasColdSnapshot:  hasColdSnapshot,
		initialOffset:    initialOffset,
		initialSeenInbox: initialSeenInbox,
		wakeTime:         time.Now(),
	}
}

// evictInactiveWatchStatesLocked evicts oldest inactive watch entries when the
// cache reaches maxSubagentCacheEntries. Active or queued entries are never
// evicted so live watchers and their cursors cannot be wiped.
func (f *Flavor) evictInactiveWatchStatesLocked(protectKey string) {
	if len(f.subagentWatchStates) < maxSubagentCacheEntries {
		return
	}
	type candidate struct {
		key string
		ts  time.Time
	}
	var inactive []candidate
	for k, st := range f.subagentWatchStates {
		if k == protectKey || st == nil || st.active || st.queuedClaimID != 0 {
			continue
		}
		inactive = append(inactive, candidate{key: k, ts: st.lastActivityAt})
	}
	if len(inactive) == 0 {
		return
	}
	sort.Slice(inactive, func(i, j int) bool {
		if !inactive[i].ts.Equal(inactive[j].ts) {
			return inactive[i].ts.Before(inactive[j].ts)
		}
		return inactive[i].key < inactive[j].key
	})
	// Evict enough oldest inactive entries to bring the map below capacity.
	need := len(f.subagentWatchStates) - maxSubagentCacheEntries + 1
	if need > len(inactive) {
		need = len(inactive)
	}
	for i := 0; i < need; i++ {
		delete(f.subagentWatchStates, inactive[i].key)
	}
}

func (f *Flavor) claimWatchSlotLocked(key, ownerSessionID, callID, subagentType, role string, since time.Time, requireAfterSince bool) (*subagentWatchState, uint64, bool) {
	if st := f.subagentWatchStates[key]; st != nil && (st.active || st.queuedClaimID != 0) {
		return nil, 0, false
	}
	if f.subagentWatchStates == nil {
		f.subagentWatchStates = make(map[string]*subagentWatchState)
	}
	st := f.subagentWatchStates[key]
	if st == nil {
		f.evictInactiveWatchStatesLocked(key)
		st = &subagentWatchState{lastBilledStepIdx: -1}
		f.subagentWatchStates[key] = st
	}
	f.subagentNextClaimID++
	claimID := f.subagentNextClaimID
	st.active = true
	st.settling = false
	st.claimID = claimID
	st.ownerSessionID = ownerSessionID
	st.activeCallID = callID
	st.nudgeCh = make(chan struct{}, 1)
	st.doneCh = make(chan struct{})
	st.since = since
	st.requireAfterSince = requireAfterSince
	st.lastActivityAt = time.Now()
	if subagentType != "" {
		st.subagentType = subagentType
	}
	if role != "" {
		st.role = role
	}
	return st, claimID, true
}

func (f *Flavor) promoteQueuedSubagentWatch(ownerSessionID, childID string, claimID uint64, callID, subagentType, role string, since time.Time, requireAfterSince bool) (nudgeCh, doneCh chan struct{}, saved *subagentWatchState, ok bool) {
	key := ownerSessionID + ":" + childID
	f.subagentMu.Lock()
	defer f.subagentMu.Unlock()
	st := f.subagentWatchStates[key]
	if st == nil || st.active || st.queuedClaimID != claimID {
		return nil, nil, nil, false
	}
	st.active = true
	st.settling = false
	st.claimID = claimID
	st.queuedClaimID = 0
	st.ownerSessionID = ownerSessionID
	st.activeCallID = callID
	st.nudgeCh = make(chan struct{}, 1)
	st.doneCh = make(chan struct{})
	st.since = since
	st.requireAfterSince = requireAfterSince
	st.lastActivityAt = time.Now()
	if subagentType != "" {
		st.subagentType = subagentType
	}
	if role != "" {
		st.role = role
	}
	cp := copyWatchCursorLocked(st)
	return st.nudgeCh, st.doneCh, cp, true
}

func (f *Flavor) claimInitialSubagentWatch(ownerSessionID, childID, launchToolCallID, subagentType, role string, since time.Time) (claimID uint64, nudgeCh, doneCh chan struct{}, ok bool) {
	key := ownerSessionID + ":" + childID
	f.subagentMu.Lock()
	defer f.subagentMu.Unlock()
	st, id, claimed := f.claimWatchSlotLocked(key, ownerSessionID, launchToolCallID, subagentType, role, since, false)
	if !claimed {
		return 0, nil, nil, false
	}
	return id, st.nudgeCh, st.doneCh, true
}

func (f *Flavor) loadClaimedSubagentWatch(ownerSessionID, childID string, claimID uint64) (nudgeCh, doneCh chan struct{}, saved *subagentWatchState, ok bool) {
	key := ownerSessionID + ":" + childID
	f.subagentMu.Lock()
	defer f.subagentMu.Unlock()
	st := f.subagentWatchStates[key]
	if st == nil || !st.active || st.claimID != claimID {
		return nil, nil, nil, false
	}
	return st.nudgeCh, st.doneCh, copyWatchCursorLocked(st), true
}

func copyWatchCursorLocked(st *subagentWatchState) *subagentWatchState {
	cp := *st
	cp.seenInboxFiles = copyStringSet(st.seenInboxFiles)
	cp.consumedSignals = copyStringSet(st.consumedSignals)
	return &cp
}

func (f *Flavor) markSubagentSettling(ownerSessionID, childID string, claimID uint64, fileName string) {
	key := ownerSessionID + ":" + childID
	f.subagentMu.Lock()
	if st := f.subagentWatchStates[key]; st != nil && st.claimID == claimID {
		st.settling = true
		if fileName != "" {
			if st.consumedSignals == nil {
				st.consumedSignals = make(map[string]struct{}, 4)
			}
			st.consumedSignals[fileName] = struct{}{}
		}
	}
	f.subagentMu.Unlock()
}

func (f *Flavor) releaseQueuedSubagentWatch(ownerSessionID, childID string, claimID uint64) {
	key := ownerSessionID + ":" + childID
	f.subagentMu.Lock()
	if st := f.subagentWatchStates[key]; st != nil && st.queuedClaimID == claimID {
		st.queuedClaimID = 0
		st.lastActivityAt = time.Now()
	}
	f.subagentMu.Unlock()
}

func (f *Flavor) releaseSubagentWatch(ownerSessionID, childID string, claimID uint64, doneCh chan struct{}, cursor *subagentWatchState) {
	key := ownerSessionID + ":" + childID
	shouldClose := false
	f.subagentMu.Lock()
	if st := f.subagentWatchStates[key]; st != nil && st.claimID == claimID {
		st.active = false
		st.settling = false
		st.activeCallID = ""
		st.lastActivityAt = time.Now()
		if st.doneCh == doneCh {
			shouldClose = doneCh != nil
			st.doneCh = nil
		}
		if cursor != nil && cursor.hasCursor {
			st.hasCursor = true
			st.transcriptPath = cursor.transcriptPath
			st.transcriptOffset = cursor.transcriptOffset
			st.transcriptRemainder = cursor.transcriptRemainder
			st.lastBilledStepIdx = cursor.lastBilledStepIdx
			if len(cursor.seenInboxFiles) > 0 {
				if st.seenInboxFiles == nil {
					st.seenInboxFiles = make(map[string]struct{}, len(cursor.seenInboxFiles))
				}
				for k := range cursor.seenInboxFiles {
					st.seenInboxFiles[k] = struct{}{}
				}
			}
			if len(cursor.consumedSignals) > 0 {
				if st.consumedSignals == nil {
					st.consumedSignals = make(map[string]struct{}, len(cursor.consumedSignals))
				}
				for k := range cursor.consumedSignals {
					st.consumedSignals[k] = struct{}{}
				}
			}
			if cursor.resolvedModel != "" {
				st.resolvedModel = cursor.resolvedModel
			}
			if cursor.resolvedEffort != "" {
				st.resolvedEffort = cursor.resolvedEffort
			}
			if cursor.subagentType != "" {
				st.subagentType = cursor.subagentType
			}
			if cursor.role != "" {
				st.role = cursor.role
			}
		}
	}
	f.subagentMu.Unlock()
	if shouldClose {
		close(doneCh)
	}
}

// WatchSubagent correlates an invoke_subagent launch to its child conversation
// ID via agy's `.system_generated/subagents/` + child inbox launch record,
// tails the child's `transcript_full.jsonl` (falling back to `transcript.jsonl`)
// forward-only with an os.Stat size gate to populate the agent pane, stamp
// resolved model/effort, and report settled per-model subagent usage, and
// settles strictly from agy's parent-inbox signals or SUBAGENT_STATE_KILLED.
func (f *Flavor) WatchSubagent(ctx context.Context, launch acp.SubagentLaunchContext) {
	f.watchSubagentInternal(ctx, launch, nil)
}

func (f *Flavor) watchSubagentInternal(ctx context.Context, launch acp.SubagentLaunchContext, resume *agyResumeHandle) {
	isResume := resume != nil
	scopeRootID := strings.TrimSpace(launch.TranscriptRootID)
	if scopeRootID == "" {
		scopeRootID = launch.ToolCallID
	}

	var (
		childID              string
		claimID              uint64
		nudgeCh              chan struct{}
		doneCh               chan struct{}
		watchAttached        bool
		activeTranscriptPath string
		transcriptOffset     int64
		transcriptRemainder  string
		lastBilledStepIdx    = -1
		seenInboxFiles       = make(map[string]struct{})
		consumedSignals      = make(map[string]struct{})
		resolvedModel        string
		resolvedEffort       string
		requireAfterSince    bool
	)

	if isResume && isSafeConversationID(resume.info.ChildID) {
		childID = resume.info.ChildID
	} else if wireID, _ := launch.Started.ExtraMeta["agent_id"].(string); isSafeConversationID(wireID) {
		childID = wireID
	}

	launchTime := time.Now()
	if isResume && !resume.wakeTime.IsZero() {
		launchTime = resume.wakeTime
	}

	if isResume && childID != "" {
		resume.mu.Lock()
		claimID = resume.claimID
		queued := resume.queued
		priorDone := resume.priorDoneCh
		priorNudge := resume.priorNudgeCh
		resume.mu.Unlock()

		var saved *subagentWatchState
		var ok bool
		if queued {
			nonBlockingSignal(priorNudge)
			if priorDone != nil {
				select {
				case <-priorDone:
				case <-ctx.Done():
					f.releaseQueuedSubagentWatch(launch.SessionID, childID, claimID)
					return
				}
			}
			nudgeCh, doneCh, saved, ok = f.promoteQueuedSubagentWatch(
				launch.SessionID, childID, claimID, launch.ToolCallID,
				launch.Started.SubagentType, launch.Started.Description,
				launchTime, resume.hasColdSnapshot,
			)
			if !ok {
				f.releaseQueuedSubagentWatch(launch.SessionID, childID, claimID)
				return
			}
		} else {
			nudgeCh, doneCh, saved, ok = f.loadClaimedSubagentWatch(launch.SessionID, childID, claimID)
			if !ok {
				return
			}
		}
		watchAttached = true
		if saved != nil && saved.hasCursor {
			activeTranscriptPath = saved.transcriptPath
			transcriptOffset = saved.transcriptOffset
			transcriptRemainder = saved.transcriptRemainder
			lastBilledStepIdx = saved.lastBilledStepIdx
			if len(saved.seenInboxFiles) > 0 {
				seenInboxFiles = saved.seenInboxFiles
			}
			if len(saved.consumedSignals) > 0 {
				consumedSignals = saved.consumedSignals
			}
			resolvedModel = saved.resolvedModel
			resolvedEffort = saved.resolvedEffort
		} else {
			transcriptOffset = resume.initialOffset
			for k := range resume.initialSeenInbox {
				seenInboxFiles[k] = struct{}{}
				consumedSignals[k] = struct{}{}
			}
			requireAfterSince = true
		}
		defer func() {
			f.releaseSubagentWatch(launch.SessionID, childID, claimID, doneCh, &subagentWatchState{
				hasCursor:           true,
				transcriptPath:      activeTranscriptPath,
				transcriptOffset:    transcriptOffset,
				transcriptRemainder: transcriptRemainder,
				lastBilledStepIdx:   lastBilledStepIdx,
				seenInboxFiles:      seenInboxFiles,
				consumedSignals:     consumedSignals,
				resolvedModel:       resolvedModel,
				resolvedEffort:      resolvedEffort,
				subagentType:        launch.Started.SubagentType,
				role:                launch.Started.Description,
			})
		}()
	}

	if launch.Emit == nil || !f.CanTrackSubagent(launch.SessionID) || strings.TrimSpace(launch.ToolCallID) == "" || ctx.Err() != nil {
		return
	}
	pollInterval := f.subagentPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultSubagentPollInterval
	}
	discoveryTimeout := f.subagentDiscoveryTimeout
	if discoveryTimeout <= 0 {
		discoveryTimeout = defaultSubagentDiscoveryTimeout
	}

	fallbackModel, fallbackEffort, isTierAlias := resolveSubagentModelAndEffort(launch.RawInput, launch.ParentModel, launch.ParentEffort)
	if isResume && resolvedModel != "" {
		fallbackModel = resolvedModel
		fallbackEffort = resolvedEffort
		isTierAlias = false
	}
	discoveryDeadline := launchTime.Add(discoveryTimeout)

	matchCallID := strings.TrimSpace(launch.RawLaunchToolCallID)
	if matchCallID == "" {
		matchCallID = launch.ToolCallID
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	checkedChildren := make(map[string]struct{})
	for childID == "" {
		if id, ok := f.findChildIDForLaunch(ctx, launch.SessionID, matchCallID, checkedChildren); ok {
			childID = id
			break
		}
		if time.Now().After(discoveryDeadline) {
			// Do not invent fake "Agent failed" errors when a server/mock does
			// not write detached subagent metadata; leave no phantom error.
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}

	if !watchAttached {
		var claimed bool
		claimID, nudgeCh, doneCh, claimed = f.claimInitialSubagentWatch(
			launch.SessionID, childID, launch.ToolCallID,
			launch.Started.SubagentType, launch.Started.Description, launchTime,
		)
		if !claimed {
			// Another watcher (such as a resume carrier after a fast round 1
			// settlement) already owns this child; do not overwrite its claim.
			return
		}
		defer func() {
			f.releaseSubagentWatch(launch.SessionID, childID, claimID, doneCh, &subagentWatchState{
				hasCursor:           true,
				transcriptPath:      activeTranscriptPath,
				transcriptOffset:    transcriptOffset,
				transcriptRemainder: transcriptRemainder,
				lastBilledStepIdx:   lastBilledStepIdx,
				seenInboxFiles:      seenInboxFiles,
				consumedSignals:     consumedSignals,
				resolvedModel:       resolvedModel,
				resolvedEffort:      resolvedEffort,
				subagentType:        launch.Started.SubagentType,
				role:                launch.Started.Description,
			})
		}()
	}

	if !isResume {
		f.rememberChildLaunch(launch.SessionID, childID, matchCallID)
	}
	f.rememberSubagentDescriptor(childID, launch.Started.SubagentType, launch.Started.Description)
	if launch.OnChildDiscovered != nil {
		launch.OnChildDiscovered(childID)
	}

	// Stamp child task_id/agent_id immediately. For tier aliases ("flash",
	// "flash_lite", "pro"), defer stamping subagent_model/run_effort until the
	// first PLANNER_RESPONSE reveals the actual resolved model and effort so
	// keepFirstLaunchStamps preserves the real values instead of an empty tier.
	var modelStamped bool
	if !isResume {
		if isTierAlias {
			f.emitSubagentIdentityMeta(launch, childID, "", "")
		} else {
			f.emitSubagentIdentityMeta(launch, childID, fallbackModel, fallbackEffort)
			if fallbackModel != "" && fallbackEffort != "" {
				modelStamped = true
				resolvedModel = fallbackModel
				resolvedEffort = fallbackEffort
			}
		}
	} else if resolvedModel != "" && resolvedEffort != "" {
		modelStamped = true
	}

	brainDir := filepath.Join(f.AppDataDir, "brain")
	fullPath := filepath.Join(brainDir, childID, ".system_generated", "logs", "transcript_full.jsonl")
	compactPath := filepath.Join(brainDir, childID, ".system_generated", "logs", "transcript.jsonl")

	startedAt := launchTime
	haveStepStart := false
	var toolUses int
	var totalTokens int64
	var lastToolName, lastActivity, lastAssistantText string
	var pendingTools []pendingChildTool

	buildProgress := func(now time.Time) provider.SubagentProgressMeta {
		dur := now.Sub(startedAt).Milliseconds()
		if dur < 1 {
			dur = 1
		}
		return provider.SubagentProgressMeta{
			TaskID:       childID,
			ToolUses:     toolUses,
			TotalTokens:  totalTokens,
			DurationMs:   dur,
			Activity:     lastActivity,
			LastToolName: lastToolName,
			AgentType:    launch.Started.SubagentType,
		}
	}

	drainTranscriptChunk := func(maxOffset int64, maxStepTime time.Time) (progressed bool, reachedCutoff bool) {
		if ctx.Err() != nil {
			return false, false
		}
		if activeTranscriptPath == "" {
			if st, err := os.Stat(fullPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
				activeTranscriptPath = fullPath
			} else if st, err := os.Stat(compactPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
				activeTranscriptPath = compactPath
			} else {
				return false, false
			}
		}
		isCompactTranscript := activeTranscriptPath == compactPath
		lines, readProgressed := f.readNewJSONLLinesContained(brainDir, childID, activeTranscriptPath, &transcriptOffset, &transcriptRemainder, maxOffset)
		if !readProgressed {
			return false, false
		}
		if len(lines) == 0 {
			return true, false
		}
		progressDirty := false
		var batchUsage map[string]provider.TokenUsage
		var batchUsageTS time.Time
		var batchMinStep, batchMaxStep int
		var batchStartOffset, batchEndOffset int64
		for _, rl := range lines {
			if ctx.Err() != nil {
				return false, false
			}
			var step transcriptStep
			if json.Unmarshal([]byte(rl.text), &step) != nil {
				continue
			}
			stepTime := parseStepTime(step.CreatedAt)
			if !maxStepTime.IsZero() && !stepTime.IsZero() && stepTime.After(maxStepTime.Add(1*time.Second)) {
				// Step belongs to a subsequent round; rewind the transcript
				// cursor to the exact start of this line so the next round's
				// watcher consumes and bills it cleanly.
				transcriptOffset = rl.startOffset
				transcriptRemainder = ""
				reachedCutoff = true
				break
			}
			if !haveStepStart && !stepTime.IsZero() {
				startedAt = stepTime
				haveStepStart = true
			}
			if stepTime.IsZero() {
				stepTime = time.Now()
			}

			switch strings.ToUpper(strings.TrimSpace(step.Type)) {
			case "PLANNER_RESPONSE":
				stepBaseModel, stepEffort := ParseAgyTranscriptModel(step.Model)
				if stepBaseModel != "" {
					resolvedModel = stepBaseModel
				}
				if stepEffort != "" {
					resolvedEffort = stepEffort
				}
				if !modelStamped && stepBaseModel != "" {
					f.emitSubagentIdentityMeta(launch, childID, stepBaseModel, stepEffort)
					modelStamped = true
				}
				inTok := max(step.InputTokens, 0)
				outTok := max(step.OutputTokens, 0)
				stepSpend := int64(inTok + outTok)
				if stepSpend > 0 {
					totalTokens += stepSpend
					progressDirty = true
				}
				if batchUsage == nil {
					batchUsage = make(map[string]provider.TokenUsage, 1)
				}
				if _, _, billed := accumulatePlannerStepUsage(step, &lastBilledStepIdx, []string{resolvedModel, fallbackModel, launch.ParentModel}, batchUsage); billed {
					batchUsageTS = stepTime
					if step.StepIndex > 0 {
						if batchMinStep == 0 || step.StepIndex < batchMinStep {
							batchMinStep = step.StepIndex
						}
						if step.StepIndex > batchMaxStep {
							batchMaxStep = step.StepIndex
						}
					}
					if batchStartOffset == 0 || rl.startOffset < batchStartOffset {
						batchStartOffset = rl.startOffset
					}
					if rl.endOffset > batchEndOffset {
						batchEndOffset = rl.endOffset
					}
				}
				if thinking := strings.TrimSpace(step.Thinking); thinking != "" {
					thinkMeta, _ := json.Marshal(map[string]any{
						provider.MetaTranscriptSnapshotKey: true,
					})
					launch.Emit(provider.ProviderEvent{
						Kind:            provider.EventThinking,
						ThreadID:        launch.ThreadID,
						TurnID:          launch.TurnID,
						ItemID:          fmt.Sprintf("agy-sub:%s:think:%d", childID, step.StepIndex),
						ParentToolUseID: scopeRootID,
						Content:         thinking,
						Meta:            thinkMeta,
						Timestamp:       stepTime,
					})
				}
				if text := strings.TrimSpace(step.Content); text != "" {
					emitChildAssistantText(launch, scopeRootID, fmt.Sprintf("agy-sub:%s:text:%d", childID, step.StepIndex), text, stepTime)
					lastAssistantText = text
				}
				for idx, tc := range step.ToolCalls {
					rawArgs := decodeTranscriptToolArgs(tc.Args, isCompactTranscript)
					tcID := fmt.Sprintf("agy-sub:%s:tool:%d:%d", childID, step.StepIndex, idx)
					u := acp.ToolCallUpdate{
						ToolCallID: tcID,
						Name:       tc.Name,
						Status:     "in_progress",
						RawInput:   rawArgs,
					}
					if _, isTodo := f.ExtractTodoUpdate(&u); isTodo {
						// Suppress subagent update_steps rows so they neither
						// clutter the agent pane nor overwrite parent live_todo,
						// while still matching the upcoming GENERIC result step.
						pendingTools = append(pendingTools, pendingChildTool{
							id:         tcID,
							name:       tc.Name,
							suppressed: true,
						})
						continue
					}
					norm := f.NormalizeToolStart(&u)
					f.EnrichToolStart(ctx, childID, scopeRootID, &u, &norm)
					launch.Emit(provider.ProviderEvent{
						Kind:            provider.EventToolStart,
						ThreadID:        launch.ThreadID,
						TurnID:          launch.TurnID,
						ItemID:          tcID,
						ItemType:        norm.ItemType,
						ParentToolUseID: scopeRootID,
						Meta:            acp.BuildToolStartMeta(norm),
						Timestamp:       stepTime,
					})
					pendingTools = append(pendingTools, pendingChildTool{
						id:       tcID,
						name:     tc.Name,
						rawInput: rawArgs,
						started:  norm,
					})
					toolUses++
					lastToolName = norm.ToolName
					if act := formatChildToolActivity(norm); act != "" {
						lastActivity = act
					}
					progressDirty = true
				}

			case "GENERIC":
				if len(pendingTools) > 0 {
					pt := pendingTools[0]
					pendingTools[0] = pendingChildTool{}
					pendingTools = pendingTools[1:]
					if len(pendingTools) == 0 {
						pendingTools = nil
					}
					if pt.suppressed {
						continue
					}
					status := "completed"
					content := step.Content
					switch strings.ToUpper(strings.TrimSpace(step.Status)) {
					case "ERROR", "FAILED":
						status = "failed"
					case "CANCELLED", "CANCELED", "KILLED", "ABORTED":
						status = "cancelled"
					case "DECLINED", "REJECTED", "DENIED":
						status = "declined"
					default:
						if strings.TrimSpace(step.Error) != "" {
							status = "failed"
						}
					}
					if status != "completed" && strings.TrimSpace(content) == "" {
						content = step.Error
					}
					acpUpdate := acp.ToolCallUpdate{
						ToolCallID: pt.id,
						Name:       pt.name,
						Status:     status,
						RawInput:   pt.rawInput,
					}
					if content != "" {
						acpUpdate.Content = []acp.ToolContentItem{{
							Type:    "content",
							Content: &acp.ContentBlock{Type: "text", Text: content},
						}}
					}
					doneNorm := f.NormalizeToolComplete(&acpUpdate, pt.started)
					for _, evt := range acp.BuildToolCompleteEvents(launch.ThreadID, launch.TurnID, pt.id, doneNorm, stepTime) {
						evt.ParentToolUseID = scopeRootID
						launch.Emit(evt)
					}
					progressDirty = true
				}
			}
		}
		if len(batchUsage) > 0 {
			var batchKey string
			if batchMinStep > 0 {
				batchKey = fmt.Sprintf("agy-sub:%s:%s:steps:%d-%d", childID, launch.ToolCallID, batchMinStep, batchMaxStep)
			} else {
				batchKey = fmt.Sprintf("agy-sub:%s:%s:bytes:%d-%d", childID, launch.ToolCallID, batchStartOffset, batchEndOffset)
			}
			f.emitSubagentUsage(launch, batchKey, batchUsage, batchUsageTS)
		}
		if progressDirty {
			f.emitSubagentProgress(launch, buildProgress(time.Now()))
		}
		return true, reachedCutoff
	}

	settle := func(status, report string, signalTime time.Time, signalFile string) {
		if signalFile != "" {
			consumedSignals[signalFile] = struct{}{}
		}
		f.markSubagentSettling(launch.SessionID, childID, claimID, signalFile)
		if ctx.Err() != nil {
			return
		}
		// Snapshot current file size so final drain cannot spin indefinitely if
		// a subsequent round appends concurrently, while still draining any
		// multi-chunk lines up to signalTime + 1s.
		var targetSize int64
		if activeTranscriptPath != "" {
			if st, err := os.Stat(activeTranscriptPath); err == nil && st.Mode().IsRegular() {
				targetSize = st.Size()
			}
		} else if st, err := os.Stat(fullPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			activeTranscriptPath = fullPath
			targetSize = st.Size()
		} else if st, err := os.Stat(compactPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			activeTranscriptPath = compactPath
			targetSize = st.Size()
		}
		for ctx.Err() == nil {
			progressed, reachedCutoff := drainTranscriptChunk(targetSize, signalTime)
			if !progressed || reachedCutoff {
				break
			}
			if targetSize > 0 && transcriptOffset >= targetSize {
				break
			}
		}
		if ctx.Err() != nil {
			return
		}
		if !modelStamped && (fallbackModel != "" || fallbackEffort != "") {
			f.emitSubagentIdentityMeta(launch, childID, fallbackModel, fallbackEffort)
			modelStamped = true
		}
		// Close any in-flight child tool call rows if the subagent ended abruptly.
		now := time.Now()
		for _, pt := range pendingTools {
			if pt.suppressed {
				continue
			}
			termStatus := "failed"
			if status == "killed" {
				termStatus = "cancelled"
			}
			acpUpdate := acp.ToolCallUpdate{
				ToolCallID: pt.id,
				Name:       pt.name,
				Status:     termStatus,
				RawInput:   pt.rawInput,
			}
			doneNorm := f.NormalizeToolComplete(&acpUpdate, pt.started)
			for _, evt := range acp.BuildToolCompleteEvents(launch.ThreadID, launch.TurnID, pt.id, doneNorm, now) {
				evt.ParentToolUseID = scopeRootID
				launch.Emit(evt)
			}
		}
		pendingTools = nil

		// If the subagent reported back without writing assistant text into its
		// transcript, surface the returned report inside the agent pane so the
		// pane never appears blank with only the opening prompt.
		if status == "completed" && strings.TrimSpace(report) != "" && strings.TrimSpace(lastAssistantText) == "" {
			reportItemID := fmt.Sprintf("agy-sub:%s:report", childID)
			if isResume {
				reportItemID = fmt.Sprintf("agy-sub:%s:report:%s", childID, launch.ToolCallID)
			}
			emitChildAssistantText(launch, scopeRootID, reportItemID, strings.TrimSpace(report), now)
		}

		finalProgress := buildProgress(now)
		f.emitSubagentProgress(launch, finalProgress)
		f.emitSubagentSettlement(launch, childID, status, report, finalProgress)
	}

	idleTicks := 0
	for {
		if ctx.Err() != nil {
			return
		}
		// Check parent inbox BEFORE draining the transcript so if this round's
		// terminal signal (and potentially a subsequent round's steps) are
		// already on disk, settle bounds its drain to this round's signalTime.
		if sig, ok := f.scanParentInbox(ctx, launch.SessionID, childID, launchTime, seenInboxFiles, requireAfterSince); ok {
			settle(sig.status, sig.report, sig.timestamp, sig.fileName)
			return
		}
		if rec, ok := f.readSubagentRecord(launch.SessionID, childID); ok && rec.State == "SUBAGENT_STATE_KILLED" {
			settle("killed", "", time.Time{}, "")
			return
		}
		if progressed, _ := drainTranscriptChunk(0, time.Time{}); progressed {
			if idleTicks > 0 {
				idleTicks = 0
				ticker.Reset(pollInterval)
			}
		}

		idleTicks++
		if idleTicks == 5 {
			ticker.Reset(pollInterval * 2)
		} else if idleTicks == 15 {
			ticker.Reset(pollInterval * 4)
		}

		select {
		case <-ctx.Done():
			return
		case <-nudgeCh:
			if idleTicks > 0 {
				idleTicks = 0
				ticker.Reset(pollInterval)
			}
		case <-ticker.C:
		}
	}
}

func emitChildAssistantText(launch acp.SubagentLaunchContext, scopeRootID, itemID, text string, ts time.Time) {
	launch.Emit(provider.ProviderEvent{
		Kind:            provider.EventTextDelta,
		ThreadID:        launch.ThreadID,
		TurnID:          launch.TurnID,
		ItemID:          itemID,
		ParentToolUseID: scopeRootID,
		Content:         text,
		Timestamp:       ts,
	})
	stopMeta, _ := json.Marshal(map[string]any{"blockType": "text"})
	launch.Emit(provider.ProviderEvent{
		Kind:            provider.EventContentBlockStop,
		ThreadID:        launch.ThreadID,
		TurnID:          launch.TurnID,
		ItemID:          itemID,
		ParentToolUseID: scopeRootID,
		Meta:            stopMeta,
		Timestamp:       ts,
	})
}

func accumulatePlannerStepUsage(step transcriptStep, lastStepIdx *int, fallbackModels []string, byModel map[string]provider.TokenUsage) (provider.TokenUsage, string, bool) {
	if !strings.EqualFold(strings.TrimSpace(step.Type), "PLANNER_RESPONSE") {
		return provider.TokenUsage{}, "", false
	}
	if step.StepIndex > 0 && lastStepIdx != nil && step.StepIndex <= *lastStepIdx {
		return provider.TokenUsage{}, "", false
	}
	if lastStepIdx != nil && step.StepIndex > *lastStepIdx {
		*lastStepIdx = step.StepIndex
	}
	inTok := max(step.InputTokens, 0)
	cacheTok := max(step.CacheReadTokens, 0)
	outTok := max(step.OutputTokens, 0)
	if inTok == 0 && cacheTok == 0 && outTok == 0 {
		return provider.TokenUsage{}, "", false
	}
	billModel, _ := ParseAgyTranscriptModel(step.Model)
	if billModel == "" {
		for _, fb := range fallbackModels {
			if parsed, _ := ParseAgyTranscriptModel(fb); parsed != "" {
				billModel = parsed
				break
			}
		}
	}
	if billModel == "" {
		billModel = "unknown"
	}
	delta := provider.TokenUsage{
		InputTokens:          inTok,
		CacheReadInputTokens: cacheTok,
		OutputTokens:         outTok,
	}
	if byModel != nil {
		u := byModel[billModel]
		u.Add(delta)
		byModel[billModel] = u
	}
	return delta, billModel, true
}

func sortedModelTokenUsage(byModel map[string]provider.TokenUsage) []provider.ModelTokenUsage {
	if len(byModel) == 0 {
		return nil
	}
	names := make([]string, 0, len(byModel))
	for name := range byModel {
		names = append(names, name)
	}
	sort.Strings(names)
	models := make([]provider.ModelTokenUsage, 0, len(names))
	for _, name := range names {
		u := byModel[name]
		if u.IsZero() {
			continue
		}
		models = append(models, provider.ModelTokenUsage{
			Model:      name,
			TokenUsage: u,
		})
	}
	return models
}

func (f *Flavor) emitSubagentUsage(launch acp.SubagentLaunchContext, batchKey string, byModel map[string]provider.TokenUsage, ts time.Time) {
	models := sortedModelTokenUsage(byModel)
	if len(models) == 0 {
		return
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	launch.Emit(provider.ProviderEvent{
		Kind:     provider.EventSubagentUsage,
		ThreadID: launch.ThreadID,
		TurnID:   launch.TurnID,
		ItemID:   launch.ToolCallID,
		SubagentUsage: &provider.SubagentUsageBatch{
			BatchKey: batchKey,
			Models:   models,
		},
		Timestamp: ts,
	})
}

func isAgyModelTierAlias(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "flash", "flash_lite", "flash-lite", "pro":
		return true
	default:
		return false
	}
}

func resolveSubagentModelAndEffort(rawInput json.RawMessage, parentModel, parentEffort string) (model, effort string, isTierAlias bool) {
	var requested string
	if len(rawInput) > 0 {
		var params struct {
			Model string `json:"Model"`
		}
		if json.Unmarshal(rawInput, &params) == nil {
			requested = strings.TrimSpace(params.Model)
		}
	}
	if requested == "" || strings.EqualFold(requested, "inherit") {
		base, parsedEffort := ParseAgyTranscriptModel(parentModel)
		if parsedEffort == "" {
			parsedEffort = strings.TrimSpace(parentEffort)
		}
		return base, parsedEffort, false
	}
	base, parsedEffort := ParseAgyTranscriptModel(requested)
	return base, parsedEffort, isAgyModelTierAlias(requested)
}

func (f *Flavor) findChildIDForLaunch(ctx context.Context, parentSessionID, launchToolCallID string, checkedChildren map[string]struct{}) (string, bool) {
	f.subagentMu.Lock()
	if cached, ok := f.subagentChildByLaunch[parentSessionID+":"+launchToolCallID]; ok && cached != "" {
		f.subagentMu.Unlock()
		return cached, true
	}
	f.subagentMu.Unlock()

	brainDir := filepath.Join(f.AppDataDir, "brain")
	subDir := filepath.Join(brainDir, parentSessionID, ".system_generated", "subagents")
	entries, err := os.ReadDir(subDir)
	if err != nil || len(entries) == 0 {
		return "", false
	}
	for _, entry := range entries {
		if ctx != nil && ctx.Err() != nil {
			return "", false
		}
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		childID := strings.TrimSuffix(name, ".json")
		if !isSafeConversationID(childID) {
			continue
		}
		if checkedChildren != nil {
			if _, seen := checkedChildren[childID]; seen {
				continue
			}
		}
		f.subagentMu.Lock()
		cachedLaunch := f.subagentLaunchByChild[parentSessionID+":"+childID]
		f.subagentMu.Unlock()
		if cachedLaunch != "" {
			if cachedLaunch == launchToolCallID {
				return childID, true
			}
			if checkedChildren != nil {
				checkedChildren[childID] = struct{}{}
			}
			continue
		}
		if foundLaunchID, ok := f.findLaunchToolCallIDForChild(parentSessionID, childID); ok {
			f.rememberChildLaunch(parentSessionID, childID, foundLaunchID)
			if foundLaunchID == launchToolCallID {
				return childID, true
			}
			if checkedChildren != nil {
				checkedChildren[childID] = struct{}{}
			}
		}
	}
	return "", false
}

func (f *Flavor) findLaunchSourceForChild(ctx context.Context, childID string) (ownerConvID, launchToolCallID string, ok bool) {
	brainDir := filepath.Join(f.AppDataDir, "brain")
	msgDir := filepath.Join(brainDir, childID, ".system_generated", "messages")
	entries, err := os.ReadDir(msgDir)
	if err != nil || len(entries) == 0 {
		return "", "", false
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if ctx != nil && ctx.Err() != nil {
			return "", "", false
		}
		entry := entries[i]
		name := entry.Name()
		if entry.IsDir() || name == "read.json" || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, readOK := readContainedSmallFile(brainDir, childID, filepath.Join(msgDir, name))
		if !readOK {
			continue
		}
		var msg inboxMessageRecord
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.Sender == "" || msg.SourceMetadata == nil || msg.SourceMetadata.Tool == nil || msg.SourceMetadata.Tool.ToolCall == nil {
			continue
		}
		tool := msg.SourceMetadata.Tool
		if tool.ConversationID != "" && tool.ConversationID != msg.Sender {
			continue
		}
		if tool.ToolCall.Name == "invoke_subagent" && strings.TrimSpace(tool.ToolCall.ID) != "" {
			return msg.Sender, strings.TrimSpace(tool.ToolCall.ID), true
		}
	}
	return "", "", false
}

func (f *Flavor) findLaunchToolCallIDForChild(parentSessionID, childID string) (string, bool) {
	brainDir := filepath.Join(f.AppDataDir, "brain")
	msgDir := filepath.Join(brainDir, childID, ".system_generated", "messages")
	entries, err := os.ReadDir(msgDir)
	if err != nil || len(entries) == 0 {
		return "", false
	}
	// Scan in reverse so newly written messages are inspected first in long sessions.
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		name := entry.Name()
		if entry.IsDir() || name == "read.json" || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, ok := readContainedSmallFile(brainDir, childID, filepath.Join(msgDir, name))
		if !ok {
			continue
		}
		var msg inboxMessageRecord
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.Sender != parentSessionID || msg.SourceMetadata == nil || msg.SourceMetadata.Tool == nil || msg.SourceMetadata.Tool.ToolCall == nil {
			continue
		}
		tool := msg.SourceMetadata.Tool
		if tool.ConversationID != "" && tool.ConversationID != parentSessionID {
			continue
		}
		if tool.ToolCall.Name == "invoke_subagent" && strings.TrimSpace(tool.ToolCall.ID) != "" {
			return strings.TrimSpace(tool.ToolCall.ID), true
		}
	}
	return "", false
}

func (f *Flavor) readSubagentRecord(parentSessionID, childID string) (subagentRecord, bool) {
	brainDir := filepath.Join(f.AppDataDir, "brain")
	path := filepath.Join(brainDir, parentSessionID, ".system_generated", "subagents", childID+".json")
	data, ok := readContainedSmallFile(brainDir, parentSessionID, path)
	if !ok {
		return subagentRecord{}, false
	}
	var rec subagentRecord
	if json.Unmarshal(data, &rec) != nil {
		return subagentRecord{}, false
	}
	return rec, true
}

type parentInboxSignal struct {
	fileName  string
	status    string
	report    string
	timestamp time.Time
	isStopAll bool
}

func classifyParentInboxSignal(msg inboxMessageRecord, childID string, since time.Time, requireAfterSince bool) (status, report string, ts time.Time, isStopAll, isPreWake, matched bool) {
	ts = parseStepTime(msg.Timestamp)
	checkPreWake := func() bool {
		if !requireAfterSince || since.IsZero() {
			return false
		}
		return !ts.IsZero() && ts.Before(since.Add(-1*time.Second))
	}
	if msg.Sender == childID {
		return "completed", strings.TrimSpace(msg.Content), ts, false, checkPreWake(), true
	}
	if msg.Sender == "system" {
		content := strings.TrimSpace(msg.Content)
		childErrNeedle := `with id "` + childID + `" encountered an error`
		childIdleNeedle1 := "Subagent " + childID + " has gone idle"
		childIdleNeedle2 := "Subagent " + childID + " went idle without reporting"
		if strings.Contains(content, childErrNeedle) {
			return "failed", content, ts, false, checkPreWake(), true
		}
		if strings.Contains(content, childIdleNeedle1) || strings.Contains(content, childIdleNeedle2) {
			return "completed", content, ts, false, checkPreWake(), true
		}
		if strings.Contains(content, "All your subagents and background tasks have been stopped") {
			if !ts.IsZero() && (since.IsZero() || !ts.Before(since.Add(-1*time.Second))) {
				return "killed", "", ts, true, false, true
			}
		}
	}
	return "", "", time.Time{}, false, false, false
}

// childSettledOnDisk checks provider inbox records on disk for positive
// evidence that childID finished its most recent parent-delivered message
// before a cold-restart send_message is treated as waking an idle child.
func (f *Flavor) childSettledOnDisk(ownerSessionID, childID string) bool {
	brainDir := filepath.Join(f.AppDataDir, "brain")

	// Find the latest timestamp of any parent->child message delivered to childID.
	var latestParentMsgTS time.Time
	childMsgDir := filepath.Join(brainDir, childID, ".system_generated", "messages")
	if entries, err := os.ReadDir(childMsgDir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || name == "read.json" || !strings.HasSuffix(name, ".json") {
				continue
			}
			data, ok := readContainedSmallFile(brainDir, childID, filepath.Join(childMsgDir, name))
			if !ok {
				continue
			}
			var msg inboxMessageRecord
			if json.Unmarshal(data, &msg) != nil || msg.Sender != ownerSessionID {
				continue
			}
			if ts := parseStepTime(msg.Timestamp); ts.After(latestParentMsgTS) {
				latestParentMsgTS = ts
			}
		}
	}

	// Find the latest terminal signal for childID in the parent's inbox.
	var hasSignal bool
	var latestSignalTS time.Time
	parentMsgDir := filepath.Join(brainDir, ownerSessionID, ".system_generated", "messages")
	entries, err := os.ReadDir(parentMsgDir)
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == "read.json" || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, ok := readContainedSmallFile(brainDir, ownerSessionID, filepath.Join(parentMsgDir, name))
		if !ok {
			continue
		}
		var msg inboxMessageRecord
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		_, _, ts, _, _, matched := classifyParentInboxSignal(msg, childID, time.Time{}, false)
		if !matched {
			continue
		}
		hasSignal = true
		if ts.After(latestSignalTS) {
			latestSignalTS = ts
		}
	}
	if !hasSignal {
		return false
	}
	if !latestParentMsgTS.IsZero() {
		return !latestSignalTS.IsZero() && !latestSignalTS.Before(latestParentMsgTS.Add(-1*time.Second))
	}
	return true
}

func (f *Flavor) hasPendingChildSettlementOnDisk(ctx context.Context, ownerSessionID, childID string, consumedSignals map[string]struct{}, since time.Time, requireAfterSince bool) bool {
	if rec, ok := f.readSubagentRecord(ownerSessionID, childID); ok && rec.State == "SUBAGENT_STATE_KILLED" {
		return true
	}
	_, ok := f.scanParentInbox(ctx, ownerSessionID, childID, since, copyStringSet(consumedSignals), requireAfterSince)
	return ok
}

// scanParentInbox inspects `<parent>/.system_generated/messages/` in a single
// pass for agy's own parent-inbox signals for childID, sorts all unseen
// matching signals by (timestamp ASC, filename ASC), and consumes only the
// earliest signal so a subsequent round's report is never eaten out of order.
func (f *Flavor) scanParentInbox(ctx context.Context, parentSessionID, childID string, since time.Time, seenFiles map[string]struct{}, requireAfterSince bool) (parentInboxSignal, bool) {
	brainDir := filepath.Join(f.AppDataDir, "brain")
	msgDir := filepath.Join(brainDir, parentSessionID, ".system_generated", "messages")
	entries, err := os.ReadDir(msgDir)
	if err != nil || len(entries) == 0 {
		return parentInboxSignal{}, false
	}

	var candidates []parentInboxSignal
	for _, entry := range entries {
		if ctx != nil && ctx.Err() != nil {
			return parentInboxSignal{}, false
		}
		name := entry.Name()
		if entry.IsDir() || name == "read.json" || !strings.HasSuffix(name, ".json") {
			continue
		}
		if seenFiles != nil {
			if _, already := seenFiles[name]; already {
				continue
			}
		}
		data, ok := readContainedSmallFile(brainDir, parentSessionID, filepath.Join(msgDir, name))
		if !ok {
			continue
		}
		var msg inboxMessageRecord
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		status, report, ts, isStopAll, isPreWake, matched := classifyParentInboxSignal(msg, childID, since, requireAfterSince)
		if matched {
			if isPreWake {
				if seenFiles != nil {
					seenFiles[name] = struct{}{}
				}
				continue
			}
			candidates = append(candidates, parentInboxSignal{
				fileName:  name,
				status:    status,
				report:    report,
				timestamp: ts,
				isStopAll: isStopAll,
			})
			continue
		}
		// Inbox message files are write-once; record non-matching files so long
		// sessions never reopen unrelated inbox messages on every poll tick.
		if seenFiles != nil {
			seenFiles[name] = struct{}{}
		}
	}
	if len(candidates) == 0 {
		return parentInboxSignal{}, false
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.isStopAll != b.isStopAll {
			return !a.isStopAll
		}
		if !a.timestamp.Equal(b.timestamp) {
			if a.timestamp.IsZero() {
				return false
			}
			if b.timestamp.IsZero() {
				return true
			}
			return a.timestamp.Before(b.timestamp)
		}
		return a.fileName < b.fileName
	})
	best := candidates[0]
	if seenFiles != nil && best.fileName != "" {
		seenFiles[best.fileName] = struct{}{}
	}
	return best, true
}

// AdvanceSpontaneousWakeUsageCursor advances the parent session's transcript
// usage cursor to the current EOF without emitting usage. Called at session
// open and when explicit session/prompt turns complete so steps already billed
// by ACP result.usage are never double-counted by spontaneous wake turns.
func (f *Flavor) AdvanceSpontaneousWakeUsageCursor(ctx context.Context, sessionID string) {
	if !f.CanTrackSubagent(sessionID) {
		return
	}
	_, _ = f.drainSessionTranscriptUsage(ctx, sessionID, "", false)
}

// CollectSpontaneousWakeUsage reads any newly appended PLANNER_RESPONSE steps
// from the parent session's transcript since the last accounted step and
// returns their aggregate and per-model token deltas for a spontaneous wake
// turn (which receives no ACP session/prompt result.usage).
func (f *Flavor) CollectSpontaneousWakeUsage(ctx context.Context, sessionID, fallbackModel string) (*provider.TokenUsage, []provider.ModelTokenUsage) {
	if !f.CanTrackSubagent(sessionID) {
		return nil, nil
	}
	return f.drainSessionTranscriptUsage(ctx, sessionID, fallbackModel, true)
}

func (f *Flavor) drainSessionTranscriptUsage(ctx context.Context, sessionID, fallbackModel string, collect bool) (*provider.TokenUsage, []provider.ModelTokenUsage) {
	brainDir := filepath.Join(f.AppDataDir, "brain")
	fullPath := filepath.Join(brainDir, sessionID, ".system_generated", "logs", "transcript_full.jsonl")
	compactPath := filepath.Join(brainDir, sessionID, ".system_generated", "logs", "transcript.jsonl")

	f.wakeUsageMu.Lock()
	defer f.wakeUsageMu.Unlock()
	if f.wakeUsageCursors == nil {
		f.wakeUsageCursors = make(map[string]*spontaneousWakeUsageCursor)
	}
	cur := f.wakeUsageCursors[sessionID]
	if cur == nil {
		if len(f.wakeUsageCursors) >= maxSubagentCacheEntries {
			for k := range f.wakeUsageCursors {
				if k != sessionID {
					delete(f.wakeUsageCursors, k)
					break
				}
			}
		}
		cur = &spontaneousWakeUsageCursor{lastStepIdx: -1}
		f.wakeUsageCursors[sessionID] = cur
	}
	if cur.path == "" {
		if st, err := os.Stat(fullPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			cur.path = fullPath
		} else if st, err := os.Stat(compactPath); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			cur.path = compactPath
		} else {
			return nil, nil
		}
	}

	st, err := os.Stat(cur.path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, nil
	}
	targetSize := st.Size()
	if !collect {
		// Fast-forward to the snapshotted EOF without parsing historical lines.
		if targetSize != cur.offset {
			cur.offset = targetSize
			cur.remainder = ""
		}
		return nil, nil
	}
	if targetSize < cur.offset {
		cur.offset = 0
		cur.remainder = ""
	}
	if targetSize == cur.offset {
		return nil, nil
	}

	var total provider.TokenUsage
	byModel := make(map[string]provider.TokenUsage)
	fallbacks := []string{fallbackModel}
	for cur.offset < targetSize {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		lines, progressed := f.readNewJSONLLinesContained(brainDir, sessionID, cur.path, &cur.offset, &cur.remainder, targetSize)
		if !progressed {
			break
		}
		for _, rl := range lines {
			var step transcriptStep
			if json.Unmarshal([]byte(rl.text), &step) != nil {
				continue
			}
			if delta, _, billed := accumulatePlannerStepUsage(step, &cur.lastStepIdx, fallbacks, byModel); billed {
				total.Add(delta)
			}
		}
	}
	if total.IsZero() {
		return nil, nil
	}
	return &total, sortedModelTokenUsage(byModel)
}

func (f *Flavor) emitSubagentIdentityMeta(launch acp.SubagentLaunchContext, childID, baseModel, effort string) {
	fields := map[string]any{
		"task_id":  childID,
		"agent_id": childID,
	}
	if baseModel != "" {
		fields["subagent_model"] = baseModel
	}
	if effort != "" {
		fields["run_effort"] = effort
	}
	meta, err := json.Marshal(fields)
	if err != nil {
		return
	}
	launch.Emit(provider.ProviderEvent{
		Kind:            provider.EventToolStart,
		ThreadID:        launch.ThreadID,
		TurnID:          launch.TurnID,
		ItemID:          launch.ToolCallID,
		ParentToolUseID: launch.ParentToolUseID,
		Meta:            meta,
		Timestamp:       time.Now(),
	})
}

func (f *Flavor) emitSubagentProgress(launch acp.SubagentLaunchContext, progress provider.SubagentProgressMeta) {
	meta, err := json.Marshal(progress)
	if err != nil {
		return
	}
	launch.Emit(provider.ProviderEvent{
		Kind:            provider.EventSubagentProgress,
		ThreadID:        launch.ThreadID,
		TurnID:          launch.TurnID,
		ItemID:          launch.ToolCallID,
		ParentToolUseID: launch.ParentToolUseID,
		Meta:            meta,
		Timestamp:       time.Now(),
	})
}

func (f *Flavor) emitSubagentSettlement(launch acp.SubagentLaunchContext, taskID, status, report string, usage provider.SubagentProgressMeta) {
	metaFields := map[string]any{
		"task_id":     taskID,
		"tool_use_id": launch.ToolCallID,
		"status":      status,
		"source":      "agy_inbox",
		"usage":       usage,
	}
	if launch.ParentToolUseID != "" {
		metaFields["parent_tool_use_id"] = launch.ParentToolUseID
	}
	meta, err := json.Marshal(metaFields)
	if err != nil {
		return
	}
	launch.Emit(provider.ProviderEvent{
		Kind:            provider.EventBackgroundTaskNotification,
		ThreadID:        launch.ThreadID,
		TurnID:          launch.TurnID,
		ItemID:          launch.ToolCallID,
		ParentToolUseID: launch.ParentToolUseID,
		Content:         report,
		Meta:            meta,
		Timestamp:       time.Now(),
	})
}

// decodeTranscriptToolArgs decodes agy's transcript tool_calls[*].args map into
// a standard JSON object. transcript_full.jsonl writes native JSON values
// (numbers, booleans, strings, arrays, objects) that are kept verbatim, whereas
// compact transcript.jsonl string-encodes each value (e.g.
// `{"Path":"\"/a/b.go\"","StartLine":"1"}`) and needs one JSON unwrap pass.
func decodeTranscriptToolArgs(args map[string]json.RawMessage, unwrapStringValues bool) json.RawMessage {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, rawVal := range args {
		trimmed := bytes.TrimSpace(rawVal)
		if len(trimmed) == 0 {
			continue
		}
		var parsed any
		if json.Unmarshal(trimmed, &parsed) != nil {
			out[k] = string(trimmed)
			continue
		}
		if unwrapStringValues {
			if s, ok := parsed.(string); ok {
				var unwrapped any
				if json.Unmarshal([]byte(s), &unwrapped) == nil {
					out[k] = unwrapped
					continue
				}
			}
		}
		out[k] = parsed
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return encoded
}

func formatChildToolActivity(norm acp.NormalizedToolStart) string {
	name := strings.TrimSpace(norm.ToolName)
	if name == "" {
		return ""
	}
	if len(norm.Input) == 0 {
		return name
	}
	var obj map[string]any
	if json.Unmarshal(norm.Input, &obj) != nil {
		return name
	}
	for _, key := range []string{"description", "command", "file_path", "pattern", "query", "url", "message"} {
		if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
			val := strings.TrimSpace(v)
			if key == "file_path" {
				val = filepath.Base(val)
			}
			if len(val) > 64 {
				val = val[:64] + "..."
			}
			return name + ": " + val
		}
	}
	return name
}

func parseStepTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

// openContainedTranscript traverses brainDir -> sessionID -> relFile strictly
// through nested os.OpenRoot handles (kernel-enforced symlink containment with
// no directory-replacement TOCTOU) and calls Lstat before Open so a Unix FIFO
// or device node can never block open(2) during session cancellation.
func openContainedTranscript(brainDir, sessionID, path string) (*os.File, error) {
	if strings.TrimSpace(brainDir) == "" || !isSafeConversationID(sessionID) || strings.TrimSpace(path) == "" {
		return nil, os.ErrNotExist
	}
	brainReal, err := filepath.EvalSymlinks(brainDir)
	if err != nil {
		return nil, err
	}
	brainRoot, err := os.OpenRoot(brainReal)
	if err != nil {
		return nil, err
	}
	defer func() { _ = brainRoot.Close() }()

	dirInfo, err := brainRoot.Lstat(sessionID)
	if err != nil {
		return nil, err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return nil, os.ErrPermission
	}
	sessionRoot, err := brainRoot.OpenRoot(sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sessionRoot.Close() }()
	openedDirInfo, err := sessionRoot.Stat(".")
	if err != nil || !openedDirInfo.IsDir() || !os.SameFile(dirInfo, openedDirInfo) {
		if err != nil {
			return nil, err
		}
		return nil, os.ErrPermission
	}

	expectedSessionDir := filepath.Join(brainDir, sessionID)
	relFile, err := filepath.Rel(expectedSessionDir, path)
	if err != nil || relFile == "" || relFile == "." || relFile == ".." || strings.HasPrefix(relFile, ".."+string(os.PathSeparator)) {
		if relReal, relErr := filepath.Rel(filepath.Join(brainReal, sessionID), path); relErr == nil &&
			relReal != "" && relReal != "." && relReal != ".." && !strings.HasPrefix(relReal, ".."+string(os.PathSeparator)) {
			relFile = relReal
		} else {
			return nil, os.ErrPermission
		}
	}
	linfo, err := sessionRoot.Lstat(relFile)
	if err != nil {
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, os.ErrPermission
	}
	f, err := sessionRoot.OpenFile(relFile, os.O_RDONLY|openNonBlockFlag(), 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, os.ErrPermission
	}
	return f, nil
}

type jsonlReadLine struct {
	text        string
	startOffset int64
	endOffset   int64
}

// readNewJSONLLinesContained checks the file size with os.Stat first so idle
// ticks at EOF avoid opening any file descriptors, then reads up to
// maxTranscriptReadChunkBytes of newly appended JSONL bytes (bounded by
// maxOffset when > 0) through openContainedTranscript. It returns progressed=true
// whenever bytes were consumed (even when a 1-2 MiB line spans multiple chunks
// and no newline was reached yet) so drain loops continue to the boundary.
func (f *Flavor) readNewJSONLLinesContained(brainDir, sessionID, path string, offset *int64, remainder *string, maxOffset int64) ([]jsonlReadLine, bool) {
	prevOffset := *offset
	if maxOffset > 0 && prevOffset >= maxOffset {
		return nil, false
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, false
	}
	statSize := st.Size()
	if statSize == prevOffset {
		return nil, false
	}
	if f.subagentTranscriptOpenHook != nil {
		f.subagentTranscriptOpenHook()
	}
	file, err := openContainedTranscript(brainDir, sessionID, path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return nil, false
	}
	size := info.Size()
	remLen := int64(len(*remainder))
	if size < prevOffset {
		*offset = 0
		*remainder = ""
		prevOffset = 0
		remLen = 0
	}
	limitSize := size
	if maxOffset > 0 && maxOffset < limitSize {
		limitSize = maxOffset
	}
	if limitSize <= prevOffset {
		return nil, false
	}
	if prevOffset > 0 {
		if _, err := file.Seek(prevOffset, io.SeekStart); err != nil {
			return nil, false
		}
	}
	toRead := limitSize - prevOffset
	if toRead > maxTranscriptReadChunkBytes {
		toRead = maxTranscriptReadChunkBytes
	}
	buf := make([]byte, toRead)
	n, err := file.Read(buf)
	if n <= 0 || (err != nil && err != io.EOF) {
		return nil, false
	}
	*offset = prevOffset + int64(n)

	chunkBaseOffset := prevOffset - remLen
	chunk := *remainder + string(buf[:n])
	var lines []jsonlReadLine
	pos := 0
	for {
		nl := strings.IndexByte(chunk[pos:], '\n')
		if nl < 0 {
			break
		}
		lineStart := chunkBaseOffset + int64(pos)
		lineEnd := chunkBaseOffset + int64(pos+nl+1)
		rawLine := strings.TrimSpace(chunk[pos : pos+nl])
		pos += nl + 1
		if rawLine != "" && len(rawLine) <= maxTranscriptLineBytes && rawLine[0] == '{' {
			lines = append(lines, jsonlReadLine{
				text:        rawLine,
				startOffset: lineStart,
				endOffset:   lineEnd,
			})
		}
	}
	tail := chunk[pos:]
	if len(tail) > maxTranscriptLineBytes {
		tail = ""
	}
	*remainder = tail
	return lines, true
}

func readContainedSmallFile(brainDir, convID, path string) ([]byte, bool) {
	if !isSafeConversationID(convID) {
		return nil, false
	}
	resolvedBrain, err := filepath.EvalSymlinks(brainDir)
	if err != nil {
		return nil, false
	}
	expectedDir := filepath.Join(resolvedBrain, convID)
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, false
	}
	rel, err := filepath.Rel(expectedDir, resolvedPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, false
	}
	f, err := os.OpenFile(resolvedPath, os.O_RDONLY|openNonBlockFlag(), 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSubagentMetaFileBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSubagentMetaFileBytes+1))
	if err != nil || len(data) > maxSubagentMetaFileBytes {
		return nil, false
	}
	return data, true
}

func resolveTranscriptURI(uri, fallback string) string {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return fallback
	}
	if !strings.HasPrefix(uri, "file://") {
		if filepath.IsAbs(uri) {
			return filepath.Clean(uri)
		}
		return fallback
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "file" {
		return fallback
	}
	if parsed.Host != "" && !strings.EqualFold(parsed.Host, "localhost") {
		return fallback
	}
	p := parsed.Path
	if len(p) >= 3 && p[0] == '/' && ((p[1] >= 'A' && p[1] <= 'Z') || (p[1] >= 'a' && p[1] <= 'z')) && p[2] == ':' {
		p = p[1:]
	}
	if p == "" {
		return fallback
	}
	return filepath.Clean(filepath.FromSlash(p))
}
