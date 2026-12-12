package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/providertest"
)

// TestDecodeProbeResponseKnownStatuses covers the four known
// ThreadStatus.type values from the Codex schema. A regression here
// would flip the reconciler's strategy silently; pinning the mapping
// keeps the wire contract load-bearing.
func TestDecodeProbeResponseKnownStatuses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		payload    string
		wantStatus ThreadStatusKind
		wantFlags  int
	}{
		{
			name:       "idle",
			payload:    `{"thread":{"status":{"type":"idle"}}}`,
			wantStatus: ThreadStatusIdle,
			wantFlags:  0,
		},
		{
			name:       "notLoaded",
			payload:    `{"thread":{"status":{"type":"notLoaded"}}}`,
			wantStatus: ThreadStatusNotLoaded,
			wantFlags:  0,
		},
		{
			name:       "systemError",
			payload:    `{"thread":{"status":{"type":"systemError"}}}`,
			wantStatus: ThreadStatusSystemError,
			wantFlags:  0,
		},
		{
			name:       "active_with_flags",
			payload:    `{"thread":{"status":{"type":"active","activeFlags":["runningBackground","waitingForUser"]}}}`,
			wantStatus: ThreadStatusActive,
			wantFlags:  2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := decodeProbeResponse(json.RawMessage(tc.payload))
			if err != nil {
				t.Fatalf("decodeProbeResponse: %v", err)
			}
			if result.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", result.Status, tc.wantStatus)
			}
			if len(result.ActiveFlags) != tc.wantFlags {
				t.Fatalf("activeFlags len = %d, want %d", len(result.ActiveFlags), tc.wantFlags)
			}
		})
	}
}

// TestDecodeProbeResponseUnknownStatusPreservesLiteral verifies that a
// wire value outside the known set is returned verbatim. The caller's
// reconciler falls back to "treat as systemError" rather than letting
// a typo silently match an enum variant. Returning the literal keeps
// diagnostics possible.
func TestDecodeProbeResponseUnknownStatusPreservesLiteral(t *testing.T) {
	t.Parallel()
	payload := []byte(`{"thread":{"status":{"type":"completelyNewShape"}}}`)
	result, err := decodeProbeResponse(payload)
	if err != nil {
		t.Fatalf("decodeProbeResponse: %v", err)
	}
	if string(result.Status) != "completelyNewShape" {
		t.Fatalf("unknown status = %q, want literal passthrough", result.Status)
	}
	if result.Status == ThreadStatusIdle || result.Status == ThreadStatusActive {
		t.Fatalf("unknown status should not match a known kind, got %q", result.Status)
	}
}

// TestResumeRejectsEmptyThreadID guards the precondition: a Session
// without a codexThreadID has nothing to resume. We surface this as an
// explicit error (not a silent no-op) so a buggy caller — e.g. a
// reconciler firing before the initial thread/start handshake landed —
// surfaces loudly instead of sending a malformed request to the wire.
func TestResumeRejectsEmptyThreadID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	err := s.Resume(context.Background())
	if err == nil {
		t.Fatal("Resume on session with empty codexThreadID should error")
	}
	if !strings.Contains(err.Error(), "no thread id") {
		t.Fatalf("Resume error = %v, want 'no thread id'", err)
	}
}

func TestEveryResumeExcludesTranscriptTurns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	requestLog := filepath.Join(dir, "requests.jsonl")
	binary := codexReviewerEchoScript(
		t,
		requestLog,
		`{\"thread\":{\"id\":\"root-thread\",\"turns\":[]},\"approvalsReviewer\":\"user\"}`,
	)
	sess, err := NewSession(context.Background(), "ao-thread", Config{
		Home:           providertest.Home(),
		Reaper:         procutiltest.Reaper(),
		Binary:         binary,
		ResumeThreadID: "root-thread",
	}, func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	sess.mu.Lock()
	recoveryGeneration := sess.collabHistory.generation
	sess.mu.Unlock()
	if err := sess.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	sess.mu.Lock()
	if sess.collabHistory.generation != recoveryGeneration {
		t.Errorf("mid-life resume replaced in-flight collaboration recovery generation %d with %d",
			recoveryGeneration, sess.collabHistory.generation)
	}
	sess.mu.Unlock()

	captured, err := os.ReadFile(requestLog)
	if err != nil {
		t.Fatalf("read request log: %v", err)
	}
	resumeCount := 0
	for _, line := range strings.Split(string(captured), "\n") {
		if !strings.Contains(line, `"method":"thread/resume"`) {
			continue
		}
		resumeCount++
		var request struct {
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &request); err != nil {
			t.Fatalf("decode resume request: %v", err)
		}
		if got := request.Params["excludeTurns"]; got != true {
			t.Errorf("resume %d excludeTurns = %v, want true", resumeCount, got)
		}
		if _, present := request.Params["initialTurnsPage"]; present {
			t.Errorf("resume %d unexpectedly requested an initial turns page", resumeCount)
		}
	}
	if resumeCount != 2 {
		t.Fatalf("resume requests = %d, want cold and mid-life requests", resumeCount)
	}
}

// TestDecodeProbeResponseMissingStatusErrors guards against silent
// success when the response is missing the `thread.status.type` field
// — the reconciler would otherwise treat an empty status as "idle" by
// default, which is the opposite of safe.
func TestDecodeProbeResponseMissingStatusErrors(t *testing.T) {
	t.Parallel()
	cases := [][]byte{
		[]byte(`{}`),
		[]byte(`{"thread":{}}`),
		[]byte(`{"thread":{"status":{}}}`),
	}
	for i, payload := range cases {
		_, err := decodeProbeResponse(payload)
		if err == nil {
			t.Fatalf("case %d: expected error for missing status.type; got nil", i)
		}
	}
}
