package store

import (
	"strings"
	"testing"
)

// A closed session's ref stays its thread's: the import scan skips it, and
// no import may claim it for another thread, on insert or on update.
func TestClosedSessionRefsStayClaimed(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "T")
	refs, err := s.ListImportedSessionRefs()
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []ProviderSessionRef{{Provider: "claude", SessionID: "claude-ref"}, {Provider: "codex", SessionID: "codex-ref"}} {
		if refs[ref] != "T" {
			t.Errorf("the scan's claim on %+v = %q, want T", ref, refs[ref])
		}
	}

	if err := s.CreateThread(importedThread("I", "codex")); err != nil {
		t.Fatal(err)
	}
	err = s.SetThreadImportState(ThreadImportState{ThreadID: "I", Provider: "codex", SourceSessionID: "codex-ref", ImportedAt: 1})
	if err == nil || !strings.Contains(err.Error(), "provider session is already claimed") {
		t.Fatalf("import of a closed session's ref: %v", err)
	}
	if err := s.SetThreadImportState(ThreadImportState{ThreadID: "I", Provider: "codex", SourceSessionID: "free-ref", ImportedAt: 1}); err != nil {
		t.Fatalf("import of a free ref: %v", err)
	}
	_, err = s.db.Exec(`UPDATE thread_import_state SET source_session_id = 'codex-ref' WHERE thread_id = 'I'`)
	if err == nil || !strings.Contains(err.Error(), "provider session is already claimed") {
		t.Fatalf("a claim moved onto a closed session's ref: %v", err)
	}
}

// An imported fork whose provider parent is a closed session is linked to
// the thread that ran it, not to the pointer fork that holds a copy of the
// session, and not reported ambiguous.
func TestImportedForkLinksToTheThreadThatRanAClosedSession(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "T")
	mustPointerFork(t, s, "T", "F", throughTurn(7))
	seedImportedSession(t, s, "I", "codex", "child-ref", "codex-ref")

	result, err := s.ReconcileImportedForkLineage("codex", "child-ref")
	if err != nil || len(result.Warnings) != 0 {
		t.Fatalf("reconcile = %+v, %v", result, err)
	}
	requireForkParent(t, s, "I", "T")
}
