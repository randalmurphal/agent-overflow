package store

import (
	"errors"
	"testing"
)

// v181 adds agents.next_thread_id, empty on every assistant it finds, and
// lets one thread be the next thread of one assistant at most.
func TestMigrationV181AddsTheAssistantNextThread(t *testing.T) {
	t.Parallel()
	db := migrateThrough(t, 180)
	hasColumn := func() bool {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('agents') WHERE name = 'next_thread_id'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	if hasColumn() {
		t.Fatal("v180 already has agents.next_thread_id")
	}
	migrateFromThrough(t, db, 180, 181)
	if !hasColumn() {
		t.Fatal("v181 has no agents.next_thread_id")
	}
	var unique int
	if err := db.QueryRow(`SELECT "unique" FROM pragma_index_list('agents') WHERE name = 'idx_agents_next_thread'`).Scan(&unique); err != nil || unique != 1 {
		t.Fatalf("idx_agents_next_thread unique = %d, %v", unique, err)
	}
}

// New Thread, Same Assistant records one next thread: a second record
// returns the first, an archived assistant and a thread that is no
// assistant's current thread are refused, and a thread outside the home or
// the next thread of another assistant cannot be recorded.
func TestSetAssistantNextThreadRecordsOne(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	homeThread(t, s, "old", "")
	mustRetitle(t, s, "old", "Ops")
	agent := mustCreateAssistant(t, s, "old", "/h/old")
	for _, id := range []string{"next", "second"} {
		homeThread(t, s, id, "")
		mustPlaceInHome(t, s, id, agent.Home)
	}
	homeThread(t, s, "elsewhere", "")

	if _, _, err := s.SetAssistantNextThread("next", "second"); !errors.Is(err, ErrNotAssistantCurrentThread) {
		t.Fatalf("a record on no assistant's current thread = %v", err)
	}
	if _, _, err := s.SetAssistantNextThread("old", "elsewhere"); !errors.Is(err, ErrAssistantThreadNotInHome) {
		t.Fatalf("a next thread outside the home = %v", err)
	}
	if next, set, err := s.SetAssistantNextThread("old", "next"); err != nil || !set || next != "next" {
		t.Fatalf("record = %q %v %v", next, set, err)
	}
	if next, set, err := s.SetAssistantNextThread("old", "second"); err != nil || set || next != "next" {
		t.Fatalf("a second record = %q %v %v, want the first kept", next, set, err)
	}
	if got, err := s.AssistantNextThread("old"); err != nil || got != "next" {
		t.Fatalf("AssistantNextThread = %q %v", got, err)
	}
	if owner, found, err := s.AssistantOfNextThread("next"); err != nil || !found || owner.ID != agent.ID {
		t.Fatalf("AssistantOfNextThread = %+v %v %v", owner, found, err)
	}
	if _, found, err := s.AssistantOfNextThread("old"); err != nil || found {
		t.Fatalf("the current thread read as a next thread: %v %v", found, err)
	}
	thread, err := s.GetThread("next")
	if err != nil || thread.NextOfAgentID != agent.ID || thread.AgentID != "" {
		t.Fatalf("next thread row = next of %q agent %q, %v", thread.NextOfAgentID, thread.AgentID, err)
	}
	if listed, err := s.ThreadListed("next"); err != nil || !listed {
		t.Fatalf("the next thread listed = %v %v", listed, err)
	}
	if err := s.CheckUnsentDraft("next"); !errors.Is(err, ErrAssistantNextThread) {
		t.Fatalf("CheckUnsentDraft of the next thread = %v, want ErrAssistantNextThread", err)
	}

	homeThread(t, s, "rival", "")
	mustCreateAssistant(t, s, "rival", "/h/rival")
	if _, err := s.db.Exec(`UPDATE agents SET next_thread_id = 'next' WHERE thread_id = 'rival'`); err == nil {
		t.Fatal("two assistants recorded the same next thread")
	}

	// A deleted next thread leaves the assistant without one.
	if err := s.DeleteThread("next"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.AssistantNextThread("old"); err != nil || got != "" {
		t.Fatalf("after its delete the next thread = %q %v", got, err)
	}
	if _, _, err := s.ArchiveThread("old"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SetAssistantNextThread("old", "second"); !errors.Is(err, ErrAssistantArchived) {
		t.Fatalf("a record on an archived assistant = %v", err)
	}
}

// A handoff to the next thread keeps the settings the person picked there
// and clears the record; a handoff to another successor (a session loss)
// copies the old thread's settings and keeps the next thread waiting.
func TestHandOffToTheNextThreadKeepsItsSettings(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	homeThread(t, s, "old", "")
	mustRetitle(t, s, "old", "Ops")
	agent := mustCreateAssistant(t, s, "old", "/h/old")
	for _, id := range []string{"next", "lost"} {
		homeThread(t, s, id, "")
		mustPlaceInHome(t, s, id, agent.Home)
	}
	if _, err := s.db.Exec(`UPDATE threads SET model = 'old-model', reasoning_effort = 'low' WHERE id = 'old'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE threads SET model = 'picked-model', reasoning_effort = 'high' WHERE id IN ('next', 'lost')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SetAssistantNextThread("old", "next"); err != nil {
		t.Fatal(err)
	}

	handOff, err := s.HandOffAssistant("old", "lost", 10)
	if err != nil || handOff.ToNextThread {
		t.Fatalf("the session loss's handoff = %+v %v", handOff, err)
	}
	if lost, _ := s.GetThread("lost"); lost.Model != "old-model" || lost.ReasoningEffort != "low" {
		t.Fatalf("the session loss's successor = %q %q, want the old thread's settings", lost.Model, lost.ReasoningEffort)
	}
	if next, err := s.AssistantNextThread("lost"); err != nil || next != "next" {
		t.Fatalf("the next thread after the session loss = %q %v, want it kept", next, err)
	}

	handOff, err = s.HandOffAssistant("lost", "next", 20)
	if err != nil || !handOff.ToNextThread {
		t.Fatalf("the handoff to the next thread = %+v %v", handOff, err)
	}
	next, err := s.GetThread("next")
	if err != nil {
		t.Fatal(err)
	}
	if next.Model != "picked-model" || next.ReasoningEffort != "high" || next.AgentID != agent.ID || next.NextOfAgentID != "" || next.Title != "Ops" {
		t.Fatalf("next thread = model %q effort %q agent %q next of %q title %q", next.Model, next.ReasoningEffort, next.AgentID, next.NextOfAgentID, next.Title)
	}
	if got, err := s.AssistantNextThread("next"); err != nil || got != "" {
		t.Fatalf("the record after the handoff = %q %v, want none", got, err)
	}
}

// The next thread is in its assistant's delete family, under the current
// thread, and is not counted as something that holds the assistant.
func TestTheNextThreadIsDeletedWithItsAssistant(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	homeThread(t, s, "old", "")
	mustRetitle(t, s, "old", "Ops")
	agent := mustCreateAssistant(t, s, "old", "/h/old")
	homeThread(t, s, "next", "")
	mustPlaceInHome(t, s, "next", agent.Home)
	if _, _, err := s.SetAssistantNextThread("old", "next"); err != nil {
		t.Fatal(err)
	}
	family, err := s.ListDeleteFamily([]string{"old"})
	if err != nil {
		t.Fatal(err)
	}
	var member *DeleteMember
	for i := range family {
		if family[i].ThreadID == "next" {
			member = &family[i]
		}
	}
	if member == nil || member.Kind != DeleteNextThread || member.Under != "old" {
		t.Fatalf("the next thread in the family = %+v", member)
	}
	if ids := assistantDependents(t, s, "old"); len(ids) != 0 {
		t.Fatalf("the assistant's dependents = %q, want the next thread uncounted", ids)
	}
}

// nextThreadFixture is an assistant on "old" titled Ops, in /h/old, with
// "next" in its home recorded as its next thread.
func nextThreadFixture(t *testing.T) *Store {
	t.Helper()
	s := newTestStore(t)
	homeThread(t, s, "old", "")
	mustRetitle(t, s, "old", "Ops")
	agent := mustCreateAssistant(t, s, "old", "/h/old")
	homeThread(t, s, "next", "")
	mustPlaceInHome(t, s, "next", agent.Home)
	if _, _, err := s.SetAssistantNextThread("old", "next"); err != nil {
		t.Fatal(err)
	}
	return s
}

// A next thread is the assistant's: what the app writes for it goes to the
// current thread, it hides with the assistant's threads, it stays the next
// thread when the person archives it, and a delete of either thread stops
// what would outlive the delete's read of the family.
func TestANextThreadIsTheAssistants(t *testing.T) {
	t.Parallel()
	s := nextThreadFixture(t)
	if current, found, err := s.AssistantCurrentThreadOf("next"); err != nil || !found || current != "old" {
		t.Fatalf("AssistantCurrentThreadOf(next) = %q %v %v, want the current thread", current, found, err)
	}
	if under, err := s.ThreadUnderAssistant("next"); err != nil || !under {
		t.Fatalf("ThreadUnderAssistant(next) = %v %v", under, err)
	}

	// Archived, it is still the next thread, and takes no assistant.
	if _, _, err := s.ArchiveThread("next"); err != nil {
		t.Fatal(err)
	}
	if next, err := s.AssistantNextThread("old"); err != nil || next != "next" {
		t.Fatalf("an archived next thread = %q %v, want it kept", next, err)
	}
	homeThread(t, s, "again", "")
	mustPlaceInHome(t, s, "again", "/h/old")
	if next, set, err := s.SetAssistantNextThread("old", "again"); err != nil || set || next != "next" {
		t.Fatalf("a record over an archived next thread = %q %v %v, want the archived one", next, set, err)
	}
	if _, err := s.HandOffAssistant("old", "next", 10); !errors.Is(err, ErrAssistantThreadArchived) {
		t.Fatalf("a handoff to an archived thread = %v, want ErrAssistantThreadArchived", err)
	}
	if _, _, err := s.UnarchiveThread("next"); err != nil {
		t.Fatal(err)
	}

	// One a delete claimed takes no assistant.
	if err := s.BeginThreadDelete("next"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HandOffAssistant("old", "next", 20); !errors.Is(err, ErrThreadDeleting) {
		t.Fatalf("a handoff to a thread being deleted = %v, want ErrThreadDeleting", err)
	}
	if agent, found, err := s.GetStandingAgent("old"); err != nil || !found || agent.ThreadID != "old" {
		t.Fatalf("after the refused handoffs the record = %+v %v %v", agent, found, err)
	}
}

// A current thread a delete claimed records no next thread: the delete
// read the family already.
func TestADeletingAssistantRecordsNoNextThread(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	homeThread(t, s, "old", "")
	mustRetitle(t, s, "old", "Ops")
	agent := mustCreateAssistant(t, s, "old", "/h/old")
	homeThread(t, s, "next", "")
	mustPlaceInHome(t, s, "next", agent.Home)
	if err := s.BeginThreadDelete("old"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SetAssistantNextThread("old", "next"); !errors.Is(err, ErrThreadDeleting) {
		t.Fatalf("a next thread for a deleting assistant = %v, want ErrThreadDeleting", err)
	}
	if next, err := s.AssistantNextThread("old"); err != nil || next != "" {
		t.Fatalf("the deleting assistant's next thread = %q %v", next, err)
	}
}
