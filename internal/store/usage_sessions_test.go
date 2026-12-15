package store

import (
	"strings"
	"testing"
)

func mustUsageSession(t *testing.T, s *Store, threadID string, turnIndex int) UsageSession {
	t.Helper()
	attribution, err := s.UsageAttributionForTurn(threadID, turnIndex)
	if err != nil {
		t.Fatal(err)
	}
	return attribution.Session
}

// A usage row is attributed in one read to its thread's project and to the
// session that holds its turn, from that session's first turn to its
// boundary turn, with that session's provider. A turn is named by its index
// or by the provider's turn id; a turn id no turn row holds, as after a
// revert, is the live session's. A thread deleted before its usage landed
// names no project and counts as its first session with no provider.
func TestAUsageRowIsAttributedToItsThreadsProjectAndItsTurnsSession(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "T")
	for turn, id := range map[int]string{0: "wire-0", 5: "wire-5", 7: "wire-7"} {
		if err := s.InsertTurn(Turn{TurnID: ScopedTurnID("T", id, turn), ThreadID: "T", TurnIndex: turn, StartedAt: 1, ProviderTurnID: id}); err != nil {
			t.Fatal(err)
		}
	}
	// Session 0 (Claude) holds turns 0 to 3, session 1 (Codex) turns 4 to
	// 6, and the live session 2 (Claude) starts at turn 7.
	attributed := func(seq int, providerName string) UsageAttribution {
		return UsageAttribution{ProjectID: defaultTestProjectID, Session: UsageSession{threadID: "T", seq: seq, provider: providerName}}
	}
	for turn, want := range map[int]UsageAttribution{
		0: attributed(0, "claude"), 3: attributed(0, "claude"), 4: attributed(1, "codex"), 6: attributed(1, "codex"),
		7: attributed(2, "claude"), 100: attributed(2, "claude"),
	} {
		if got, err := s.UsageAttributionForTurn("T", turn); err != nil || got != want {
			t.Errorf("attribution of turn %d = %+v, %v; want %+v", turn, got, err, want)
		}
	}
	for id, want := range map[string]UsageAttribution{
		"wire-0": attributed(0, "claude"), "wire-5": attributed(1, "codex"), "wire-7": attributed(2, "claude"),
		"reverted": attributed(2, "claude"),
	} {
		if got, err := s.UsageAttributionForTurnID("T", id); err != nil || got != want {
			t.Errorf("attribution of turn %s = %+v, %v; want %+v", id, got, err, want)
		}
	}
	gone := UsageAttribution{Session: UsageSession{threadID: "gone"}}
	if got, err := s.UsageAttributionForTurn("gone", 5); err != nil || got != gone {
		t.Errorf("attribution of a deleted thread's turn = %+v, %v; want %+v", got, err, gone)
	}
	if got, err := s.UsageAttributionForTurnID("gone", "wire-5"); err != nil || got != gone {
		t.Errorf("attribution of a deleted thread's turn id = %+v, %v; want %+v", got, err, gone)
	}
	for name, read := range map[string]func() (UsageAttribution, error){
		"no thread":     func() (UsageAttribution, error) { return s.UsageAttributionForTurn("", 0) },
		"negative turn": func() (UsageAttribution, error) { return s.UsageAttributionForTurn("T", -1) },
		"no turn id":    func() (UsageAttribution, error) { return s.UsageAttributionForTurnID("T", " ") },
	} {
		if _, err := read(); err == nil {
			t.Errorf("%s: attribution read without an error", name)
		}
	}
}

// Each usage row, settled or pending, counts with the session it names, a
// row keeps it when a revert deletes its turn, and the sessions' usage
// together is the thread's.
func TestSessionUsageIsTheRowsOfItsSession(t *testing.T) {
	s := newTestStore(t)
	twoClosedSessions(t, s, "T")

	usage := func(turnIndex int, providerName string, usd float64) UsageLedgerRow {
		return UsageLedgerRow{CreatedAt: 1, ThreadID: "T", TurnID: "T-turn", Session: mustUsageSession(t, s, "T", turnIndex), Provider: providerName,
			Model: "m", OutputTokens: 1, CostUSD: usd, CostSource: "wire"}
	}
	// No turns row backs these rows, as after a revert.
	if err := s.AppendUsage([]UsageLedgerRow{
		usage(0, "claude", 1), usage(2, "codex", 2), usage(4, "codex", 4),
		usage(7, "claude", 8), usage(9, "codex", 16),
	}); err != nil {
		t.Fatal(err)
	}
	pending := func(turnIndex, tokens int) UsageLedgerRow {
		row := usage(turnIndex, "codex", 0)
		row.Model, row.OutputTokens, row.CostSource = "pending-model", tokens, ""
		return row
	}
	if _, err := s.PutUsageProgress("scope", "segment-5", []UsageLedgerRow{pending(5, 32)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutUsageProgress("scope", "segment-7", []UsageLedgerRow{pending(7, 64)}); err != nil {
		t.Fatal(err)
	}
	bySession := func(providerName string) (map[int]float64, map[int]int64) {
		t.Helper()
		tx, err := s.reader().Begin()
		if err != nil {
			t.Fatal(err)
		}
		groups, err := sessionUsageQ(tx, "T", providerName)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		usd, tokens := map[int]float64{}, map[int]int64{}
		for _, g := range groups {
			usd[g.Seq] += g.CostUSD
			tokens[g.Seq] += g.OutputTokens
		}
		return usd, tokens
	}
	usd, tokens := bySession("")
	if usd[0] != 3 || tokens[0] != 2 || usd[1] != 4 || tokens[1] != 33 || usd[2] != 24 || tokens[2] != 66 || len(usd) != 3 {
		t.Errorf("usage by session = $%v, tokens %v; want $3/2, $4/33 and $24/66 for sessions 0, 1 and 2", usd, tokens)
	}
	if usd, _ := bySession("codex"); usd[0] != 2 || usd[1] != 4 || usd[2] != 16 {
		t.Errorf("Codex usage by session = $%v, want $2, $4 and $16", usd)
	}
	all, err := s.QueryUsageDetail(UsageQuery{ThreadID: "T"})
	if err != nil {
		t.Fatal(err)
	}
	var total float64
	for _, g := range all {
		total += g.CostUSD
	}
	if total != 31 {
		t.Errorf("thread usage = $%v, want the sessions' $31 together", total)
	}
}

// A usage row of a thread names a session of that thread, and a row of no
// thread names none: the zero session is not the first session.
func TestAUsageRowNamesTheSessionOfItsThread(t *testing.T) {
	s := newTestStore(t)
	mustCreateThread(t, s, "T")
	mustCreateThread(t, s, "U")
	row := func(threadID string, session UsageSession) UsageLedgerRow {
		return UsageLedgerRow{CreatedAt: 1, ThreadID: threadID, TurnID: "turn", Session: session, Provider: "claude", Model: "m", OutputTokens: 1}
	}
	for name, r := range map[string]UsageLedgerRow{
		"a row of a thread with no session":     row("T", UsageSession{}),
		"a row naming another thread's session": row("T", mustUsageSession(t, s, "U", 0)),
		"a row of no thread with a session":     row("", mustUsageSession(t, s, "T", 0)),
	} {
		if err := s.AppendUsage([]UsageLedgerRow{r}); err == nil || !strings.Contains(err.Error(), "names a session") {
			t.Errorf("%s: settled insert = %v, want it refused", name, err)
		}
		if r.ThreadID == "" {
			continue
		}
		if _, err := s.PutUsageProgress("scope", "segment", []UsageLedgerRow{r}); err == nil || !strings.Contains(err.Error(), "names a session") {
			t.Errorf("%s: pending insert = %v, want it refused", name, err)
		}
	}
	if err := s.AppendUsage([]UsageLedgerRow{row("T", mustUsageSession(t, s, "T", 0)), row("", UsageSession{})}); err != nil {
		t.Fatalf("rows that name their sessions: %v", err)
	}
}

// testUsageSession is the first session of threadID, for a usage row of a
// thread that has not closed a session.
func testUsageSession(threadID string) UsageSession { return UsageSession{threadID: threadID} }
