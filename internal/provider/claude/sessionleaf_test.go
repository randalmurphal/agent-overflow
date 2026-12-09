package claude

import (
	"fmt"
	"strings"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
)

func TestSessionLeafScannerIgnoresOrphanAdvisorAndDuplicateReplay(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"message":{"role":"user","content":"start"}}`,
		`{"type":"assistant","uuid":"a-tools","parentUuid":"u1","message":{"id":"msg-tools","role":"assistant","content":[{"type":"tool_use","id":"tool-1","name":"Agent","input":{}},{"type":"tool_use","id":"tool-2","name":"Agent","input":{}}]}}`,
		`{"type":"assistant","uuid":"a-advisor","parentUuid":"a-tools","message":{"id":"msg-advisor","role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"advisor","input":{}}]}}`,
		`{"type":"user","uuid":"u-tool-1","parentUuid":"a-tools","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool-1","content":"done"}]}}`,
		`{"type":"user","uuid":"u-tool-2","parentUuid":"u-tool-1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool-2","content":"done"}]}}`,
		`{"type":"assistant","uuid":"a-final","parentUuid":"u-tool-2","message":{"id":"msg-final","role":"assistant","content":[{"type":"text","text":"final"}]}}`,
		`{"type":"result","subtype":"success"}`,
		`{"type":"assistant","uuid":"a-advisor","parentUuid":"a-tools","message":{"id":"msg-advisor","role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"advisor","input":{}}]}}`,
	}, "\n")

	state, err := scanSessionLeafReader(strings.NewReader(transcript))
	if err != nil {
		t.Fatalf("scanSessionLeafReader: %v", err)
	}
	if state.CanonicalLeafUUID != "a-final" {
		t.Fatalf("CanonicalLeafUUID = %q, want a-final", state.CanonicalLeafUUID)
	}
	if got, want := strings.Join(state.UnresolvedServerToolUUIDs, ","), "a-advisor"; got != want {
		t.Fatalf("UnresolvedServerToolUUIDs = %q, want %q", got, want)
	}
}

// A provider killed while appending leaves its last row cut mid-JSON with no
// newline. Cold resume must still find the last complete row.
func TestSessionLeafScannerResumesPastARowCutMidWrite(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"start"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","message":{"id":"msg-1","role":"assistant","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","message":{"role":"user","con`,
	}, "\n")

	state, err := scanSessionLeafReader(strings.NewReader(transcript))
	if err != nil {
		t.Fatalf("scanSessionLeafReader over a cut last row: %v", err)
	}
	if state.CanonicalLeafUUID != "a1" {
		t.Fatalf("CanonicalLeafUUID = %q, want a1", state.CanonicalLeafUUID)
	}
}

func TestSessionLeafScannerHealthyAdvisorResolves(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"advise"}}`,
		`{"type":"assistant","uuid":"a-advisor","parentUuid":"u1","message":{"id":"msg-advisor","role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"advisor","input":{}}]}}`,
		`{"type":"assistant","uuid":"a-advisor-result","parentUuid":"a-advisor","message":{"id":"msg-advisor-result","role":"assistant","content":[{"type":"advisor_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"advisor_result","text":"ok"}}]}}`,
		`{"type":"assistant","uuid":"a-final","parentUuid":"a-advisor-result","message":{"id":"msg-final","role":"assistant","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"result","subtype":"success"}`,
	}, "\n")

	state, err := scanSessionLeafReader(strings.NewReader(transcript))
	if err != nil {
		t.Fatalf("scanSessionLeafReader: %v", err)
	}
	if state.CanonicalLeafUUID != "a-final" {
		t.Fatalf("CanonicalLeafUUID = %q, want a-final", state.CanonicalLeafUUID)
	}
	if len(state.UnresolvedServerToolUUIDs) != 0 {
		t.Fatalf("UnresolvedServerToolUUIDs = %v, want empty", state.UnresolvedServerToolUUIDs)
	}
}

func TestSessionLeafScannerIgnoresSidechainRows(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"start"}}`,
		`{"type":"assistant","uuid":"a-final","parentUuid":"u1","message":{"id":"msg-final","role":"assistant","content":[{"type":"text","text":"final"}]}}`,
		`{"type":"user","uuid":"side-u","parentUuid":"a-final","isSidechain":true,"message":{"role":"user","content":"side"}}`,
		`{"type":"assistant","uuid":"side-a","parentUuid":"side-u","isSidechain":true,"message":{"id":"side-msg","role":"assistant","content":[{"type":"text","text":"side answer"}]}}`,
		`{"type":"result","subtype":"success"}`,
	}, "\n")

	state, err := scanSessionLeafReader(strings.NewReader(transcript))
	if err != nil {
		t.Fatalf("scanSessionLeafReader: %v", err)
	}
	if state.CanonicalLeafUUID != "a-final" {
		t.Fatalf("CanonicalLeafUUID = %q, want a-final", state.CanonicalLeafUUID)
	}
}

// The live stdout wire never sets isSidechain — it discriminates a
// subagent's rows with a top-level parent_tool_use_id, on `user`
// envelopes (its tool_results) exactly as on `assistant` ones. A
// sidechain uuid must not become the canonical leaf: every consumer
// resolves that leaf against the FILE, which filters sidechains out
// before searching, so the lookup could only ever miss.
func TestLiveLeafTrackerIgnoresSidechainUserRowsByParentToolUseID(t *testing.T) {
	tracker := newClaudeLeafTracker("", maxLiveLeafSeenUUIDs)
	ingestTrackerLine(tracker, []byte(`{"type":"user","uuid":"u1","message":{"role":"user","content":"run the agent"}}`))
	ingestTrackerLine(tracker, []byte(`{"type":"assistant","uuid":"a-launch","parentUuid":"u1","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"toolu_task","name":"Agent","input":{}}]}}`))
	if got := tracker.canonicalLeaf(); got != "a-launch" {
		t.Fatalf("canonicalLeaf after launch = %q, want a-launch", got)
	}

	// The subagent's own prompt and tool_result envelopes. Both are
	// `user` rows on the parent's stream, both carry parent_tool_use_id,
	// neither carries isSidechain.
	ingestTrackerLine(tracker, []byte(`{"type":"user","uuid":"side-u","parentUuid":"a-launch","parent_tool_use_id":"toolu_task","message":{"role":"user","content":"subagent prompt"}}`))
	ingestTrackerLine(tracker, []byte(`{"type":"user","uuid":"side-result","parentUuid":"side-u","parent_tool_use_id":"toolu_task","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_inner","content":"done"}]}}`))
	if got := tracker.canonicalLeaf(); got != "a-launch" {
		t.Fatalf("canonicalLeaf after sidechain user rows = %q, want a-launch", got)
	}

	// The main chain's own tool_result for the Agent launch still moves it.
	ingestTrackerLine(tracker, []byte(`{"type":"user","uuid":"u-result","parentUuid":"a-launch","parent_tool_use_id":null,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_task","content":"391"}]}}`))
	if got := tracker.canonicalLeaf(); got != "u-result" {
		t.Fatalf("canonicalLeaf after main-chain tool_result = %q, want u-result", got)
	}
}

func TestSessionLeafScannerKeepsAssistantUnresolvedUntilAllServerToolsResolve(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"advise"}}`,
		`{"type":"assistant","uuid":"a-advisor","parentUuid":"u1","message":{"id":"msg-advisor","role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"advisor","input":{}},{"type":"server_tool_use","id":"srvtoolu_2","name":"advisor","input":{}}]}}`,
		`{"type":"assistant","uuid":"a-advisor-result","parentUuid":"a-advisor","message":{"id":"msg-advisor-result","role":"assistant","content":[{"type":"advisor_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"advisor_result","text":"ok"}}]}}`,
		`{"type":"assistant","uuid":"a-final","parentUuid":"a-advisor-result","message":{"id":"msg-final","role":"assistant","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"result","subtype":"success"}`,
	}, "\n")

	state, err := scanSessionLeafReader(strings.NewReader(transcript))
	if err != nil {
		t.Fatalf("scanSessionLeafReader: %v", err)
	}
	if state.CanonicalLeafUUID != "a-final" {
		t.Fatalf("CanonicalLeafUUID = %q, want a-final", state.CanonicalLeafUUID)
	}
	if got, want := strings.Join(state.UnresolvedServerToolUUIDs, ","), "a-advisor"; got != want {
		t.Fatalf("UnresolvedServerToolUUIDs = %q, want %q", got, want)
	}
}

func TestSessionLeafScannerResolvesNonAdvisorServerToolResults(t *testing.T) {
	transcript := strings.Join([]string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"search"}}`,
		`{"type":"assistant","uuid":"a-search","parentUuid":"u1","message":{"id":"msg-search","role":"assistant","content":[{"type":"web_search_tool_result","tool_use_id":"srvtoolu_search","content":[{"title":"result"}]},{"type":"server_tool_use","id":"srvtoolu_search","name":"web_search","input":{}}]}}`,
		`{"type":"result","subtype":"success"}`,
	}, "\n")

	state, err := scanSessionLeafReader(strings.NewReader(transcript))
	if err != nil {
		t.Fatalf("scanSessionLeafReader: %v", err)
	}
	if state.CanonicalLeafUUID != "a-search" {
		t.Fatalf("CanonicalLeafUUID = %q, want a-search", state.CanonicalLeafUUID)
	}
	if len(state.UnresolvedServerToolUUIDs) != 0 {
		t.Fatalf("UnresolvedServerToolUUIDs = %v, want empty", state.UnresolvedServerToolUUIDs)
	}
}

// TestLiveLeafTrackerAdvancesPastOrphanedAdvisor is the production shape
// from a Bash call and an advisor call emitted in one response: the API
// never runs the advisor, the CLI chains the tool_result onto the tool_use
// row and the turn continues. The orphan stays out of the leaf (a cursor
// must never land on it) but nothing else about the session changes.
func TestLiveLeafTrackerAdvancesPastOrphanedAdvisor(t *testing.T) {
	tracker := newClaudeLeafTracker("", maxLiveLeafSeenUUIDs)
	ingestTrackerLine(tracker, []byte(`{"type":"user","uuid":"u1","message":{"role":"user","content":"start"}}`))
	ingestTrackerLine(tracker, []byte(`{"type":"assistant","uuid":"a-bash","parentUuid":"u1","message":{"id":"msg-1","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]}}`))
	ingestTrackerLine(tracker, []byte(`{"type":"assistant","uuid":"a-advisor","parentUuid":"a-bash","message":{"id":"msg-1","role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"advisor","input":{}}]}}`))
	if got := tracker.canonicalLeaf(); got != "a-bash" {
		t.Fatalf("canonicalLeaf on the orphaned advisor row = %q, want a-bash", got)
	}
	ingestTrackerLine(tracker, []byte(`{"type":"user","uuid":"u-result","parentUuid":"a-bash","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"hi"}]}}`))
	ingestTrackerLine(tracker, []byte(`{"type":"assistant","uuid":"a-final","parentUuid":"u-result","message":{"id":"msg-2","role":"assistant","content":[{"type":"text","text":"final"}]}}`))

	state := tracker.stateForColdResume()
	if state.CanonicalLeafUUID != "a-final" {
		t.Fatalf("CanonicalLeafUUID = %q, want a-final", state.CanonicalLeafUUID)
	}
	if got, want := strings.Join(state.UnresolvedServerToolUUIDs, ","), "a-advisor"; got != want {
		t.Fatalf("UnresolvedServerToolUUIDs = %q, want %q", got, want)
	}
}

// A live session's uuid dedup holds only the newest maxLiveLeafSeenUUIDs
// uuids, and a replay echo of a row inside that window still cannot move
// the leaf back.
func TestLiveLeafTrackerSeenUUIDsAreBounded(t *testing.T) {
	s, _ := liveUpdateTestSession(t, Config{Reaper: procutiltest.Reaper(), BasePermissionMode: "default"})
	tracker := s.leafTracker
	if tracker.seenWindow == nil {
		t.Fatal("live session tracker has no bounded seen window")
	}
	rows := maxLiveLeafSeenUUIDs + 100
	for i := range rows {
		ingestTrackerLine(tracker, fmt.Appendf(nil, `{"type":"user","uuid":"u-%d","message":{"role":"user","content":"x"}}`, i))
	}
	if got := tracker.seenWindow.Len(); got != maxLiveLeafSeenUUIDs {
		t.Fatalf("seen uuids = %d, want the window of %d", got, maxLiveLeafSeenUUIDs)
	}
	if _, ok := tracker.seenWindow.Peek("u-99"); ok {
		t.Fatal("u-99 is still in the window; the oldest uuids must be evicted")
	}
	if _, ok := tracker.seenWindow.Peek(fmt.Sprintf("u-%d", rows-maxLiveLeafSeenUUIDs)); !ok {
		t.Fatal("the oldest uuid inside the window was evicted")
	}

	ingestTrackerLine(tracker, []byte(`{"type":"user","uuid":"u-recent","message":{"role":"user","content":"go"}}`))
	ingestTrackerLine(tracker, []byte(`{"type":"assistant","uuid":"a-last","parentUuid":"u-recent","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"done"}]}}`))
	ingestTrackerLine(tracker, []byte(`{"type":"user","uuid":"u-recent","isReplay":true,"message":{"role":"user","content":"go"}}`))
	if got := tracker.canonicalLeaf(); got != "a-last" {
		t.Fatalf("canonicalLeaf after replay echo = %q, want a-last", got)
	}
}

// A cold scan keeps every uuid it read, so a row the file re-persists at
// its tail is a duplicate however far back its first sighting is.
func TestSessionLeafScannerDedupsTailReplayBeyondLiveWindow(t *testing.T) {
	var b strings.Builder
	parent := ""
	for i := range maxLiveLeafSeenUUIDs + 10 {
		uuid := fmt.Sprintf("u-%d", i)
		fmt.Fprintf(&b, `{"type":"user","uuid":%q,"parentUuid":%q,"message":{"role":"user","content":"x"}}`+"\n", uuid, parent)
		parent = uuid
	}
	b.WriteString(`{"type":"user","uuid":"u-0","isReplay":true,"message":{"role":"user","content":"x"}}` + "\n")

	tracker, _, err := scanSessionTrackerAndBranch(strings.NewReader(b.String()))
	if err != nil {
		t.Fatalf("scanSessionTrackerAndBranch: %v", err)
	}
	if tracker.seenWindow != nil || len(tracker.seenUUIDs) != maxLiveLeafSeenUUIDs+10 {
		t.Fatalf("cold scan dedup: window %v, set of %d uuids, want only a set of %d", tracker.seenWindow != nil, len(tracker.seenUUIDs), maxLiveLeafSeenUUIDs+10)
	}
	if got, want := tracker.canonicalLeaf(), parent; got != want {
		t.Fatalf("canonicalLeaf = %q, want %q", got, want)
	}
}

// A row longer than the scanner's initial buffer still scans.
func TestSessionLeafScannerReadsARowPastTheInitialBuffer(t *testing.T) {
	big := strings.Repeat("x", 1<<20)
	transcript := `{"type":"user","uuid":"u-0","parentUuid":"","message":{"role":"user","content":"` + big + `"}}` + "\n" +
		`{"type":"user","uuid":"u-1","parentUuid":"u-0","message":{"role":"user","content":"x"}}` + "\n"
	tracker, _, err := scanSessionTrackerAndBranch(strings.NewReader(transcript))
	if err != nil {
		t.Fatalf("scanSessionTrackerAndBranch: %v", err)
	}
	if got := tracker.canonicalLeaf(); got != "u-1" {
		t.Fatalf("canonicalLeaf = %q, want u-1", got)
	}
}
