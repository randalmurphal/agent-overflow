package triage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

// proseLines renders rows as "post|text" and "note|text", with any status
// other than completed.
func proseLines(rows []store.Item) []string {
	var lines []string
	for _, row := range rows {
		class := map[int]string{store.PostsNone: "plain", store.PostsTurn: "note", store.PostsPost: "post"}[row.Posts]
		line := class + "|" + row.Summary
		if row.Status != statusCompleted {
			line += "|" + row.Status
		}
		lines = append(lines, line)
	}
	return lines
}

func wantProse(t *testing.T, rows []store.Item, want ...string) {
	t.Helper()
	if got := proseLines(rows); fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
		t.Fatalf("prose rows = %q, want %q", got, want)
	}
}

// wireText replays the item stream as a client does and returns the text it
// holds for each prose row, in the order the rows arrived.
func wireText(t *testing.T, emissions *emissionLog) (ids []string, text map[string]string, posts map[string]int) {
	t.Helper()
	text, posts = map[string]string{}, map[string]int{}
	for _, event := range filterItemStreamEvents(emissions.snapshot()) {
		switch {
		case event.Action == itemStreamActionUpsert && event.Item != nil && event.Item.Kind == itemKindAssistantText:
			if _, seen := text[event.Item.ID]; !seen {
				ids = append(ids, event.Item.ID)
			}
			text[event.Item.ID], posts[event.Item.ID] = event.Item.Summary, event.Item.Posts
		case event.Action == itemStreamActionDelta && event.Kind == itemKindAssistantText:
			if held := text[event.ItemID]; event.Offset == nil || int64(len(held)) != *event.Offset {
				t.Fatalf("delta %q of %s does not follow the %d bytes held", event.Delta, event.ItemID, len(held))
			}
			text[event.ItemID] += event.Delta
		case event.Action == itemStreamActionPatch && event.Patch != nil && event.Patch.Summary != nil:
			if _, held := text[event.ItemID]; held {
				text[event.ItemID] = *event.Patch.Summary
			}
		case event.Action == itemStreamActionRemove:
			delete(text, event.ItemID)
		}
	}
	return ids, text, posts
}

// A block's scratch and posts stream as rows of their own, whatever the
// chunks: the post's text reaches the client before its closing line
// arrives, no control reaches it at any time, and the client ends with the
// text the store holds.
func TestAPostsTurnsProseStreamsAsItsSegments(t *testing.T) {
	const block = "thinking aloud\n<ao:post>\nFirst **post**\n\n  indented\n</ao:post>\nmore notes\n<ao:post needs=\"review\">\nSecond\n</ao:post>\n"
	for _, size := range []int{1, 3, 7, len(block)} {
		t.Run(fmt.Sprintf("chunks of %d", size), func(t *testing.T) {
			r, st, emissions := postsDeferralThread(t, "s", true)
			for at := 0; at < len(block); at += size {
				handleAll(t, r, proseDelta("s", "b1", block[at:min(at+size, len(block))]))
				_, text, _ := wireText(t, emissions)
				for id, held := range text {
					if strings.Contains(held, "ao:") {
						t.Fatalf("after %d bytes the client holds a control in %s: %q", at+size, id, held)
					}
				}
			}
			for _, row := range proseRowsOf(t, r, st) {
				if row.Status != statusStreaming {
					t.Fatalf("row %s settled before its block ended", row.ID)
				}
			}
			handleAll(t, r, proseStop("s", "b1"))
			rows := proseRowsOf(t, r, st)
			wantProse(t, rows, "note|thinking aloud", "post|First **post**\n\n  indented", "note|more notes", "post|Second")

			ids, text, posts := wireText(t, emissions)
			if len(ids) != len(rows) {
				t.Fatalf("the client has rows %v, the store %d", ids, len(rows))
			}
			for i, row := range rows {
				if ids[i] != row.ID || text[row.ID] != row.Summary || posts[row.ID] != row.Posts {
					t.Errorf("client row %s %q (posts %d), stored %s %q (posts %d)", ids[i], text[ids[i]], posts[ids[i]], row.ID, row.Summary, row.Posts)
				}
				if data, err := st.GetPayloadData("t1", row.PayloadID); err != nil || string(data) != row.Summary {
					t.Errorf("payload of %s = %q, %v; want its text", row.ID, data, err)
				}
				if !strings.Contains(row.Meta, `"provider_item_id":"b1"`) {
					t.Errorf("row %s lost its block's id: %s", row.ID, row.Meta)
				}
			}
			if r.hasActiveStreamingItem("t1") {
				t.Error("the ended block still holds the thread's streaming count")
			}
		})
	}
}

// The post's body is on the wire before its closing line.
func TestAPostIsVisibleBeforeItCloses(t *testing.T) {
	r, st, emissions := postsDeferralThread(t, "s", true)
	handleAll(t, r, proseDelta("s", "b1", "<ao:post>\n"))
	if ids, _, _ := wireText(t, emissions); len(ids) != 0 {
		t.Fatalf("an opening line alone made rows %v", ids)
	}
	handleAll(t, r, proseDelta("s", "b1", "Deploy is"))
	ids, text, posts := wireText(t, emissions)
	if len(ids) != 1 || text[ids[0]] != "Deploy is" || posts[ids[0]] != store.PostsPost {
		t.Fatalf("client rows %v, text %q, posts %v; want the open post's text", ids, text, posts)
	}
	wantProse(t, proseRowsOf(t, r, st), "post|Deploy is|streaming")
}

// A block of controls and blank text writes no row, and its quiet line
// still ends the turn quiet.
func TestAQuietBlockWritesNoRow(t *testing.T) {
	r, st, emissions := postsDeferralThread(t, "s", true)
	proseAs(t, r, "b1", "\n<ao:post>\n  \n</ao:post>\n<ao:quiet/>")
	endTurnOf(t, r, "t1", "s", ordinaryEnd())
	if rows := proseRowsOf(t, r, st); len(rows) != 0 {
		t.Fatalf("rows %q, want none", proseLines(rows))
	}
	if completion := lastCompletion(t, emissions); !completion.Quiet || completion.Flagged {
		t.Fatalf("completion quiet %v flagged %v, want a quiet end", completion.Quiet, completion.Flagged)
	}
}

// Tags are read only in the main agent's own text of a posts session: a
// plain session's text, a subagent's text and a parent id that is only
// space stay whole, make no output and raise nothing. That holds for text
// that streamed and for text that arrived whole.
func TestTagsAreReadOnlyInThePostsMainAgentsProse(t *testing.T) {
	const block = "<ao:post needs=\"decision\">\nPick one\n</ao:post>\n<ao:quiet/>\n"
	for name, tc := range map[string]struct {
		posts  bool
		parent string
		whole  bool
	}{
		"a plain session":              {},
		"a plain session, whole":       {whole: true},
		"a subagent":                   {posts: true, parent: "toolu_agent"},
		"a subagent, whole":            {posts: true, parent: "toolu_agent", whole: true},
		"a blank parent":               {posts: true, parent: " "},
		"a blank parent, whole":        {posts: true, parent: " ", whole: true},
		"a subagent lowering the flag": {posts: true, parent: "toolu_agent"},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, _ := postsDeferralThread(t, "s", tc.posts)
			text := block
			if strings.Contains(name, "lowering") {
				text = strings.Replace(block, "decision", "none", 1)
				if _, _, err := st.SetThreadAttentionIfNonePending("t1", store.AttentionReview, "Look", time.Now().UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			before := attentionOf(t, st)
			if tc.parent == "toolu_agent" {
				handleAll(t, r, provider.ProviderEvent{Kind: provider.EventToolStart, ThreadID: "t1", SessionToken: "s", ItemID: "toolu_agent",
					ItemType: "Agent", Meta: json.RawMessage(`{"toolName":"Agent","input":{"prompt":"look"},"subagent_launch":true}`), Timestamp: time.Now()})
			}
			events := []provider.ProviderEvent{proseDelta("s", "b1", text), proseFinal("s", "b1", text)}
			if tc.whole {
				events = events[1:]
			}
			for i := range events {
				events[i].ParentToolUseID = tc.parent
			}
			handleAll(t, r, events...)
			rows := proseRowsOf(t, r, st)
			if len(rows) != 1 || rows[0].Summary != text || rows[0].Posts == store.PostsPost {
				t.Fatalf("rows %q, want the text whole and no post", proseLines(rows))
			}
			if tc.posts && !r.DecideTurnEnd("t1", "s", nil, NoPause) {
				t.Error("the text counted as the main agent's output")
			}
			if after := attentionOf(t, st); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Errorf("attention %+v, was %+v", after, before)
			}
		})
	}
}

// A block's final text decides its rows, in place, while they stream. What
// a client is told leaves it with exactly the stored rows.
func TestTheFinalTextDecidesTheRows(t *testing.T) {
	for name, tc := range map[string]struct {
		streamed, final string
		want            []string
	}{
		"the same":              {"note\n<ao:post>\nHi\n</ao:post>\n", "note\n<ao:post>\nHi\n</ao:post>\n", []string{"note|note", "post|Hi"}},
		"more text":             {"<ao:post>\nHi", "<ao:post>\nHi there\n</ao:post>\n", []string{"post|Hi there"}},
		"another class":         {"<ao:post>\nHi\n", "Hi\n", []string{"note|Hi\n"}},
		"one row fewer":         {"note\n<ao:post>\nHi\n</ao:post>\n", "<ao:post>\nHi\n</ao:post>\n", []string{"post|Hi"}},
		"one row more":          {"note\n", "note\n<ao:post>\nHi\n</ao:post>\n", []string{"note|note", "post|Hi"}},
		"nothing":               {"note\n<ao:post>\nHi\n", "", nil},
		"never streamed a row":  {"<ao:post>\n", "<ao:post>\nHi\n</ao:post>\n", []string{"post|Hi"}},
		"a held line was text":  {"<ao:po", "<ao:po", []string{"note|<ao:po"}},
		"only its final text":   {"", "a\n<ao:post>\nHi\n</ao:post>\n", []string{"note|a", "post|Hi"}},
		"a closing line at end": {"<ao:post>\nHi\n</ao:post>", "<ao:post>\nHi\n</ao:post>", []string{"post|Hi"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, emissions := postsDeferralThread(t, "s", true)
			if tc.streamed != "" {
				handleAll(t, r, proseDelta("s", "b1", tc.streamed))
			}
			handleAll(t, r, proseFinal("s", "b1", tc.final))
			rows := proseRowsOf(t, r, st)
			wantProse(t, rows, tc.want...)
			_, text, posts := wireText(t, emissions)
			if len(text) != len(rows) {
				t.Fatalf("the client holds %q, the store %q", text, proseLines(rows))
			}
			for _, row := range rows {
				if text[row.ID] != row.Summary || posts[row.ID] != row.Posts {
					t.Errorf("client row %s %q (posts %d), stored %q (posts %d)", row.ID, text[row.ID], posts[row.ID], row.Summary, row.Posts)
				}
				if data, err := st.GetPayloadData("t1", row.PayloadID); err != nil || string(data) != row.Summary {
					t.Errorf("payload of %s = %q, %v; want %q", row.ID, data, err, row.Summary)
				}
			}
			if r.hasActiveStreamingItem("t1") {
				t.Error("the ended block still holds the thread's streaming count")
			}
		})
	}
}

// A repeat of a settled block changes nothing and counts nothing, and
// different text for it is refused: its rows are history.
func TestASettledBlockIsNotRewritten(t *testing.T) {
	r, st, _ := postsDeferralThread(t, "s", true)
	const block = "note\n<ao:post needs=\"review\">\nHi\n</ao:post>\n"
	handleAll(t, r, proseDelta("s", "b1", block), proseFinal("s", "b1", block))
	rows := proseRowsOf(t, r, st)
	if _, _, err := st.SetPostAttention("t1", store.PostAttention{Lower: true}); err != nil {
		t.Fatal(err)
	}
	handleAll(t, r, proseFinal("s", "b1", block), proseFinal("s", "b1", "<ao:post>\nOther\n</ao:post>\n"))
	after := proseRowsOf(t, r, st)
	if fmt.Sprint(proseLines(after)) != fmt.Sprint(proseLines(rows)) || after[0].Rev != rows[0].Rev || after[1].Rev != rows[1].Rev {
		t.Fatalf("settled rows changed: %q, were %q", proseLines(after), proseLines(rows))
	}
	if got := attentionOf(t, st); got != nil {
		t.Errorf("a repeated block raised its flag again: %+v", got)
	}
	r.mu.Lock()
	committed := r.state("t1").postsTurns[0].committed
	r.mu.Unlock()
	if committed != 1 {
		t.Errorf("counted %d posts, want 1", committed)
	}
}

// Closed posts move the flag with their rows, in order; a post left open
// moves it only at the turn's clean end.
func TestNeedsMovesTheFlag(t *testing.T) {
	post := func(needs, text string) string {
		return fmt.Sprintf("<ao:post needs=%q>\n%s\n</ao:post>\n", needs, text)
	}
	open := func(needs, text string) string { return strings.TrimSuffix(post(needs, text), "</ao:post>\n") }
	raised := func(kind, reason string) string { return kind + ": " + reason }
	for name, tc := range map[string]struct {
		pending     bool
		blocks      []string
		atStop, end string // after the blocks settle, after the turn's end
	}{
		"raise":                       {blocks: []string{post("decision", "**Pick**\nmore")}, atStop: raised("decision", "**Pick**"), end: raised("decision", "**Pick**")},
		"no needs leaves it":          {pending: true, blocks: []string{postText("Hi")}, atStop: raised("review", "Look"), end: raised("review", "Look")},
		"none lowers it":              {pending: true, blocks: []string{post("none", "Hi")}},
		"the last one in a block":     {blocks: []string{post("decision", "A") + post("problem", "B") + postText("C")}, atStop: raised("problem", "B"), end: raised("problem", "B")},
		"the last block":              {blocks: []string{post("decision", "A"), post("none", "B")}},
		"an unclosed post waits":      {blocks: []string{open("review", "A")}, end: raised("review", "A")},
		"unclosed after a closed one": {blocks: []string{post("decision", "A") + open("problem", "B")}, atStop: raised("decision", "A"), end: raised("problem", "B")},
		"a later block beats it":      {blocks: []string{open("review", "A"), post("decision", "B")}, atStop: raised("decision", "B"), end: raised("decision", "B")},
		"an empty post":               {pending: true, blocks: []string{post("none", "  ")}, atStop: raised("review", "Look"), end: raised("review", "Look")},
		"an invalid needs":            {pending: true, blocks: []string{post("urgent", "Hi") + quietText}, atStop: raised("review", "Look"), end: raised("review", "Look")},
		"a reason with no plain text": {blocks: []string{post("review", "\u200b")}, atStop: raised("review", "review"), end: raised("review", "review")},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, _ := postsDeferralThread(t, "s", true)
			if tc.pending {
				if _, _, err := st.SetThreadAttentionIfNonePending("t1", store.AttentionReview, "Look", time.Now().UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			flag := func() string {
				if got := attentionOf(t, st); got != nil {
					return raised(got.Kind, got.Reason)
				}
				return ""
			}
			for i, block := range tc.blocks {
				proseAs(t, r, fmt.Sprintf("b%d", i), block)
			}
			r.waitThreadSettles("t1")
			if got := flag(); got != tc.atStop {
				t.Fatalf("flag after the blocks %q, want %q", got, tc.atStop)
			}
			endTurnOf(t, r, "t1", "s", ordinaryEnd())
			if got := flag(); got != tc.end {
				t.Fatalf("flag after the turn %q, want %q", got, tc.end)
			}
		})
	}
}

// The app hears of each committed change of the flag once, in order, and of
// none that did not change it.
func TestAFlagChangeIsAnnouncedOnceItIsWritten(t *testing.T) {
	r, st, _ := postsDeferralThread(t, "s", true)
	var heard []string
	r.postFlagChanged = func(threadID string, thread store.Thread) {
		stored, err := st.GetThread(threadID)
		if err != nil {
			t.Error(err)
		}
		if fmt.Sprint(stored.Attention) != fmt.Sprint(thread.Attention) {
			t.Errorf("announced %+v before the store held it: %+v", thread.Attention, stored.Attention)
		}
		if thread.Attention == nil {
			heard = append(heard, "lowered")
			return
		}
		heard = append(heard, thread.Attention.Kind)
	}
	for i, needs := range []string{"none", "decision", "none"} {
		proseAs(t, r, fmt.Sprintf("b%d", i), fmt.Sprintf("<ao:post needs=%q>\nHi\n</ao:post>\n", needs))
		r.waitThreadSettles("t1")
	}
	proseAs(t, r, "b9", postText("Hi")+"<ao:post needs=\"review\">\nLast\n")
	endTurnOf(t, r, "t1", "s", ordinaryEnd())
	if got := strings.Join(heard, ","); got != "decision,lowered,review" {
		t.Fatalf("heard %q", got)
	}
}

// A post left open is the turn's output to the turn-end check, and counts
// only at a clean end: a pause, a cut turn or a stopped one never closes it,
// and its flag is not moved.
func TestAnUnclosedPostCountsOnlyAtACleanEnd(t *testing.T) {
	const open = "<ao:post needs=\"decision\">\nPick one"
	for name, tc := range map[string]struct {
		before  func(r *Router)
		end     provider.TurnCompleteMeta
		counted bool
	}{
		"an ordinary end":     {end: ordinaryEnd(), counted: true},
		"cut":                 {end: &provider.WireTurnCompleteMeta{StopReason: "interrupted", OrdinaryModelEnd: true}},
		"not an ordinary end": {end: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}},
		"stopped":             {before: func(r *Router) { r.MarkPostsTurnStopped("t1", 0) }, end: ordinaryEnd()},
		"paused":              {before: func(r *Router) { r.DecideTurnEnd("t1", "s", nil, PauseEndsTurn) }, end: ordinaryEnd()},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, emissions := postsDeferralThread(t, "s", true)
			proseAs(t, r, "b1", open)
			if r.DecideTurnEnd("t1", "s", nil, NoPause) {
				t.Fatal("the check reminded a turn whose post was only unclosed")
			}
			if tc.before != nil {
				tc.before(r)
			}
			if got := frame(t, r, softCloseOf("s", "msg_1")); !got.TurnEndDeferred {
				t.Fatal("a soft close ended the turn before its post was complete")
			}
			endTurnOf(t, r, "t1", "s", tc.end)
			wantProse(t, proseRowsOf(t, r, st), "post|Pick one")
			attention := attentionOf(t, st)
			if raised := attention != nil && attention.Kind == store.AttentionDecision; raised != tc.counted {
				t.Fatalf("attention %+v, want the post's flag %v", attention, tc.counted)
			}
			r.mu.Lock()
			committed := r.state("t1").postsTurns[0].committed
			r.mu.Unlock()
			if (committed == 1) != tc.counted {
				t.Fatalf("counted %d posts", committed)
			}
			if lastCompletion(t, emissions).Flagged {
				t.Error("the turn was flagged as unposted")
			}
		})
	}
}

// A turn cut while a block streamed keeps the text it had, with the status
// any streamed text of that end takes, and the block moves no flag.
func TestACutBlockKeepsItsTextAndMovesNoFlag(t *testing.T) {
	for name, tc := range map[string]struct {
		end    provider.TurnCompleteMeta
		status string
	}{
		"the provider's interrupted result": {&provider.WireTurnCompleteMeta{StopReason: "interrupted"}, statusCompleted},
		"a session that died":               {&provider.TruncatedTurnCompleteMeta{Synthetic: true}, statusErrored},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, _ := postsDeferralThread(t, "s", true)
			handleAll(t, r, proseDelta("s", "b1", "note\n<ao:post needs=\"decision\">\nPick one\n</ao:post>\n<ao:post>\nAnd"))
			endTurnOf(t, r, "t1", "s", tc.end)
			rows := proseRowsOf(t, r, st)
			if len(rows) != 3 {
				t.Fatalf("rows %q, want the three that streamed", proseLines(rows))
			}
			for _, row := range rows {
				if row.Status != tc.status {
					t.Errorf("row %q is %s, want %s", row.Summary, row.Status, tc.status)
				}
			}
			if got := attentionOf(t, st); got != nil {
				t.Errorf("a cut block moved the flag: %+v", got)
			}
			if r.hasActiveStreamingItem("t1") {
				t.Error("the cut block still holds the thread's streaming count")
			}
		})
	}
}

// claudeBlock is one block of a Claude response as its stream has it.
func claudeBlock(response string, index int, text string, accepted bool) []provider.ProviderEvent {
	id := fmt.Sprintf("%s-%d", response, index)
	start := provider.ProviderEvent{Kind: provider.EventContentBlockStart, ThreadID: "t1", SessionToken: "s", ItemID: id,
		Meta: json.RawMessage(fmt.Sprintf(`{"index":%d,"apiMessageId":%q,"blockType":"text"}`, index, response)), Timestamp: time.Now()}
	stop := proseStop("s", id)
	if accepted {
		stop.Meta = json.RawMessage(`{"accepted":true}`)
	}
	return []provider.ProviderEvent{start, proseDelta("s", id, text), stop}
}

// A Claude response it can still discard makes no change to the flag until
// Claude accepts it or the turn ends. Discarded, all its rows are named by
// the record, and its posts and quiet line count for nothing; the blocks
// before the cut keep theirs.
func TestADiscardedResponseTakesItsPostsBack(t *testing.T) {
	r, st, _ := postsDeferralThread(t, "s", true)
	handleAll(t, r, claudeBlock("msg_1", 0, postText("Kept"), true)...)
	handleAll(t, r, claudeBlock("msg_1", 1, "note\n<ao:post needs=\"decision\">\nGone\n</ao:post>\n<ao:quiet/>\n", false)...)
	r.waitThreadSettles("t1")
	if got := attentionOf(t, st); got != nil {
		t.Fatalf("a response Claude had not accepted moved the flag: %+v", got)
	}
	if got := frame(t, r, softCloseOf("s", "msg_1")); !got.TurnEndDeferred {
		t.Fatal("a soft close ended the turn with a flag change still waiting")
	}
	meta, err := json.Marshal(provider.BlocksAbandonedMeta{APIMessageID: "msg_1", FromBlockIndex: 1})
	if err != nil {
		t.Fatal(err)
	}
	handleAll(t, r, provider.ProviderEvent{Kind: provider.EventBlocksAbandoned, ThreadID: "t1", SessionToken: "s", Meta: meta, Timestamp: time.Now()})
	rows := proseRowsOf(t, r, st)
	wantProse(t, rows, "post|Kept", "note|note", "post|Gone")
	var record abandonedBlocksRowMeta
	if err := json.Unmarshal([]byte(storedRow(t, st, "t1", store.AbandonedBlocksRecordID(0, "", "msg_1")).Meta), &record); err != nil {
		t.Fatal(err)
	}
	if want := []string{rows[1].ID, rows[2].ID}; fmt.Sprint(record.ItemIDs) != fmt.Sprint(want) {
		t.Errorf("the record names %v, want %v", record.ItemIDs, want)
	}
	r.mu.Lock()
	pt := r.state("t1").postsTurns[0]
	committed, quiet := pt.committed, pt.quiet
	r.mu.Unlock()
	if committed != 1 || quiet {
		t.Fatalf("counted %d posts, quiet %v; want the kept post only", committed, quiet)
	}
	endTurnOf(t, r, "t1", "s", ordinaryEnd())
	if got := attentionOf(t, st); got != nil {
		t.Fatalf("a discarded post moved the flag: %+v", got)
	}
}

// A discarded block that wrote no row is taken back too.
func TestADiscardedQuietLineDoesNotEndTheTurn(t *testing.T) {
	r, _, _ := postsDeferralThread(t, "s", true)
	handleAll(t, r, claudeBlock("msg_1", 0, quietText, false)...)
	meta, err := json.Marshal(provider.BlocksAbandonedMeta{APIMessageID: "msg_1"})
	if err != nil {
		t.Fatal(err)
	}
	handleAll(t, r, provider.ProviderEvent{Kind: provider.EventBlocksAbandoned, ThreadID: "t1", SessionToken: "s", Meta: meta, Timestamp: time.Now()})
	if !r.DecideTurnEnd("t1", "s", nil, NoPause) {
		t.Fatal("the discarded quiet line ended the turn")
	}
}

// An accepted Claude block moves the flag as it settles, and one Claude
// never said it accepted moves it at the turn's clean end.
func TestAClaudeBlocksFlagWaitsForItsAcceptance(t *testing.T) {
	for _, accepted := range []bool{true, false} {
		t.Run(fmt.Sprintf("accepted %v", accepted), func(t *testing.T) {
			r, st, _ := postsDeferralThread(t, "s", true)
			handleAll(t, r, claudeBlock("msg_1", 0, "<ao:post needs=\"decision\">\nPick\n</ao:post>\n", accepted)...)
			r.waitThreadSettles("t1")
			if raised := attentionOf(t, st) != nil; raised != accepted {
				t.Fatalf("flag raised as the block settled: %v", raised)
			}
			endTurnOf(t, r, "t1", "s", ordinaryEnd())
			if attentionOf(t, st) == nil {
				t.Fatal("the turn's end left the flag down")
			}
		})
	}
}

// Tags never join text across a tool call or a new block: an opening line
// ends with its block, and the text after it is scratch.
func TestAnOpenerDoesNotReachTheNextBlock(t *testing.T) {
	tool := provider.ProviderEvent{Kind: provider.EventToolStart, ThreadID: "t1", SessionToken: "s", ItemID: "toolu_1", ItemType: "Bash",
		Meta: json.RawMessage(`{"toolName":"Bash","input":{"command":"ls"}}`), Timestamp: time.Now()}
	for name, between := range map[string][]provider.ProviderEvent{
		"a block end":                   {proseStop("s", "b1")},
		"a block end and a tool call":   {proseStop("s", "b1"), tool},
		"a tool call with no block end": {tool},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, _ := postsDeferralThread(t, "s", true)
			handleAll(t, r, proseDelta("s", "b1", "<ao:post>\nFirst"))
			handleAll(t, r, between...)
			handleAll(t, r, proseEvents("s", "b2", "second\n</ao:post>\n")...)
			wantProse(t, proseRowsOf(t, r, st), "post|First", "note|second\n</ao:post>\n")
		})
	}
}

// refuseSettles makes the store refuse to complete any prose row until the
// returned func runs.
func refuseSettles(t *testing.T, raw *sql.DB) (allow func()) {
	t.Helper()
	return refuseWrites(t, raw, "refuse_settle", `UPDATE OF status ON items WHEN NEW.status = 'completed' AND NEW.kind = 'assistant_text'`, "refused")
}

// refuseFlag makes the store refuse to raise a thread's flag until the
// returned func runs.
func refuseFlag(t *testing.T, raw *sql.DB) (allow func()) {
	t.Helper()
	return refuseWrites(t, raw, "refuse_flag", `UPDATE OF attention_kind ON threads WHEN NEW.attention_kind <> ''`, "no flag")
}

func refuseWrites(t *testing.T, raw *sql.DB, trigger, when, reason string) (allow func()) {
	t.Helper()
	exec := func(statement string) {
		t.Helper()
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER ` + trigger + ` BEFORE ` + when + ` BEGIN SELECT RAISE(ABORT, '` + reason + `'); END`)
	return func() { t.Helper(); exec(`DROP TRIGGER ` + trigger) }
}

func refusedProseThread(t *testing.T) (*Router, *store.Store, *sql.DB) {
	t.Helper()
	r, st, raw, _, _ := newUnsavedRowRouter(t)
	r.MarkThreadActive("t1", "s")
	r.AdmitPostsSession("t1", "s")
	startTurnOf(t, r, "t1", "s", 0)
	return r, st, raw
}

func turnEnd(token string, meta provider.TurnCompleteMeta) provider.ProviderEvent {
	return provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: "t1", SessionToken: token, TurnComplete: meta, Timestamp: time.Now()}
}

func unsavedPostRows(t *testing.T, st *store.Store) int {
	t.Helper()
	n := 0
	for _, item := range mustListItems(t, st, "t1") {
		if item.Kind == ItemKindError && item.Summary == UnsavedPostSummary {
			n++
		}
	}
	return n
}

// A block whose rows the store refuses fails its turn, whatever the turn
// posted before it: the turn's settlement returns the failure and records it
// on the turn, the person gets an error row, no row is left streaming, and
// what the lost post asked of the flag is raised. A lost post lowers
// nothing. The turn's other cleanup still runs.
func TestAPostTheStoreRefusedIsReported(t *testing.T) {
	post := func(needs string) string { return fmt.Sprintf("<ao:post needs=%q>\nPick one\n</ao:post>\n", needs) }
	pending := func(kind string) string { return kind + ": Look" }
	for name, tc := range map[string]struct {
		first, second string
		// open leaves the second block for the turn's end to settle.
		open    bool
		pending bool
		end     provider.TurnCompleteMeta
		want    string // the flag
	}{
		"after a saved post":              {first: postText("Hi"), second: post("decision"), want: "decision: Pick one"},
		"left open by the provider":       {first: postText("Hi"), second: post("decision"), open: true, want: "decision: Pick one"},
		"an unclosed post":                {first: postText("Hi"), second: "<ao:post needs=\"decision\">\nPick one", want: "decision: Pick one"},
		"a post that lowers the flag":     {first: postText("Hi"), second: post("none"), pending: true, want: pending("review")},
		"a lost block, an unclosed none":  {first: "<ao:post needs=\"none\">\nHi", second: postText("Lost"), pending: true, want: pending("review")},
		"the turn's only post":            {second: postText("Hi"), want: "problem: " + UnpostedTurnReason},
		"a turn the provider interrupted": {first: postText("Hi"), second: postText("Lost"), end: &provider.WireTurnCompleteMeta{StopReason: "interrupted"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, raw := refusedProseThread(t)
			if tc.pending {
				if _, _, err := st.SetThreadAttentionIfNonePending("t1", store.AttentionReview, "Look", time.Now().UnixMilli()); err != nil {
					t.Fatal(err)
				}
			}
			handleAll(t, r, provider.ProviderEvent{Kind: provider.EventToolStart, ThreadID: "t1", SessionToken: "s", ItemID: "toolu_1", ItemType: "Bash",
				Meta: json.RawMessage(`{"toolName":"Bash","input":{"command":"ls"}}`), Timestamp: time.Now()})
			if tc.first != "" {
				proseAs(t, r, "b1", tc.first)
				r.waitThreadSettles("t1")
			}
			allow := refuseSettles(t, raw)
			handleAll(t, r, proseDelta("s", "b2", tc.second))
			if !tc.open {
				handleAll(t, r, proseStop("s", "b2"))
				r.waitThreadSettles("t1")
				allow()
			}
			end := tc.end
			if end == nil {
				end = ordinaryEnd()
			}
			if err := r.Handle(turnEnd("s", end)); err == nil || !strings.Contains(err.Error(), "refused") {
				t.Fatalf("the turn's end = %v, want the refused write", err)
			}
			if turn, found, err := st.GetTurnByThreadIndex("t1", 0); err != nil || !found || turn.CompletedAt == nil || !strings.Contains(turn.ErrorMessage, "refused") {
				t.Errorf("turn = %+v (%v), want it ended with the refused write", turn, err)
			}
			if got := unsavedPostRows(t, st); got != 1 {
				t.Errorf("%d error rows, want 1", got)
			}
			for _, item := range mustListItems(t, st, "t1") {
				if item.Status == statusStreaming || item.Status == statusRunning {
					t.Errorf("%s row %s is still %s", item.Kind, item.ID, item.Status)
				}
			}
			rows := proseRowsOf(t, r, st)
			if last := rows[len(rows)-1]; last.Status != statusErrored || last.Summary == "" {
				t.Errorf("the lost post's row = %s %q, want its streamed text errored", last.Status, last.Summary)
			}
			flag := ""
			if got := attentionOf(t, st); got != nil {
				flag = got.Kind + ": " + got.Reason
			}
			if flag != tc.want {
				t.Errorf("flag %q, want %q", flag, tc.want)
			}
		})
	}
}

// A flag change the store refuses fails the turn's settlement and waits for
// the turn's next one, whether its post's rows were saved or lost.
func TestARefusedFlagChangeWaitsForTheNextSettlement(t *testing.T) {
	for name, lost := range map[string]bool{"a saved unclosed post": false, "a lost post": true} {
		t.Run(name, func(t *testing.T) {
			r, st, raw := refusedProseThread(t)
			postAs(t, r, "b1", "Hi")
			r.waitThreadSettles("t1")
			if lost {
				allow := refuseSettles(t, raw)
				proseAs(t, r, "b2", "<ao:post needs=\"decision\">\nPick one\n</ao:post>\n")
				r.waitThreadSettles("t1")
				allow()
			} else {
				proseAs(t, r, "b2", "<ao:post needs=\"decision\">\nPick one")
			}
			allow := refuseFlag(t, raw)
			if err := r.Handle(turnEnd("s", ordinaryEnd())); err == nil || !strings.Contains(err.Error(), "no flag") {
				t.Fatalf("the turn's end = %v, want the refused flag", err)
			}
			allow()
			_ = r.Handle(turnEnd("s", ordinaryEnd()))
			if got := attentionOf(t, st); got == nil || got.Kind != store.AttentionDecision || got.Reason != "Pick one" {
				t.Fatalf("attention %+v, want the post's flag", got)
			}
			if got := unsavedPostRows(t, st); (got == 1) != lost {
				t.Errorf("%d error rows", got)
			}
		})
	}
}

// A queued message's split ends its predecessor cleanly, so a post left
// unclosed counts and moves the flag, unless a Stop covers the turn, one
// accepted and not yet sent included, the main agent paused it for its
// background agents, or a write of its settlement failed: then the pending
// flag stands.
func TestASplitClosesAnUnclosedPostOnlyWhenItsTurnEndsWhole(t *testing.T) {
	for name, tc := range map[string]struct {
		before  func(t *testing.T, r *Router, raw *sql.DB)
		cleared bool
	}{
		"clean": {cleared: true},
		"a stop accepted, not yet sent": {before: func(t *testing.T, r *Router, _ *sql.DB) {
			if r.AcceptStop("t1", "s", 0) == nil {
				t.Fatal("the stop was not accepted")
			}
		}},
		"a stop of the next turn": {cleared: true, before: func(t *testing.T, r *Router, _ *sql.DB) {
			if r.AcceptStop("t1", "s", 1) == nil {
				t.Fatal("the stop was not accepted")
			}
		}},
		"paused": {before: func(_ *testing.T, r *Router, _ *sql.DB) { r.DecideTurnEnd("t1", "s", nil, PauseEndsTurn) }},
		"the post was lost": {before: func(t *testing.T, r *Router, raw *sql.DB) {
			refuseSettles(t, raw)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, raw := refusedProseThread(t)
			if _, _, err := st.SetThreadAttentionIfNonePending("t1", store.AttentionDecision, "Pick", time.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
			handleAll(t, r, proseDelta("s", "b1", "<ao:post needs=\"none\">\nAll done"))
			if tc.before != nil {
				tc.before(t, r, raw)
			}
			handleAll(t, r, proseStop("s", "b1"))
			r.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "s")
			if got := attentionOf(t, st); (got == nil) != tc.cleared {
				t.Fatalf("attention %+v, want it cleared: %v", got, tc.cleared)
			}
			r.mu.Lock()
			committed := r.state("t1").postsTurns[0].committed
			r.mu.Unlock()
			if (committed == 1) != tc.cleared {
				t.Errorf("counted %d posts", committed)
			}
		})
	}
}

// A lost block the provider sends again whole is saved then, and the turn
// reports no loss: what the block asks of the flag is done as if it had been
// saved at once, a lower by a post it left unclosed included.
func TestALostBlockSentAgainIsSaved(t *testing.T) {
	for name, text := range map[string]string{
		"a post":                     postText("Hi"),
		"a post that lowers":         "<ao:post needs=\"none\">\nHi\n</ao:post>\n",
		"an unclosed post that does": "<ao:post needs=\"none\">\nHi",
	} {
		t.Run(name, func(t *testing.T) {
			r, st, raw := refusedProseThread(t)
			if _, _, err := st.SetThreadAttentionIfNonePending("t1", store.AttentionReview, "Look", time.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
			allow := refuseSettles(t, raw)
			handleAll(t, r, proseDelta("s", "b1", text), proseFinal("s", "b1", text))
			r.waitThreadSettles("t1")
			allow()
			handleAll(t, r, proseFinal("s", "b1", text))
			endTurnOf(t, r, "t1", "s", ordinaryEnd())
			wantProse(t, proseRowsOf(t, r, st), "post|Hi")
			if got := unsavedPostRows(t, st); got != 0 {
				t.Errorf("%d error rows, want none", got)
			}
			if got := attentionOf(t, st); (got == nil) != strings.Contains(text, "none") {
				t.Errorf("attention %+v", got)
			}
		})
	}
}

// A lost block the provider sends again keeps its place in the turn: a later
// block that was saved meanwhile still has the last word on the flag, whether
// the lost block's change waits for the turn's end or is made at once.
func TestALostBlockSentAgainKeepsItsPlace(t *testing.T) {
	for name, first := range map[string]string{
		"left unclosed": "<ao:post needs=\"none\">\nHi",
		"closed":        "<ao:post needs=\"none\">\nHi\n</ao:post>\n",
	} {
		for later, saveSecond := range map[string]func(t *testing.T, r *Router, text string){
			"made at once": func(t *testing.T, r *Router, text string) {
				handleAll(t, r, proseDelta("s", "b2", text), proseFinal("s", "b2", text))
			},
			"made at the end": func(t *testing.T, r *Router, text string) { proseAs(t, r, "b2", text) },
		} {
			t.Run(name+", later flag "+later, func(t *testing.T) {
				r, st, raw := refusedProseThread(t)
				allow := refuseSettles(t, raw)
				handleAll(t, r, proseDelta("s", "b1", first), proseFinal("s", "b1", first))
				r.waitThreadSettles("t1")
				allow()
				saveSecond(t, r, "<ao:post needs=\"decision\">\nPick one\n</ao:post>\n")
				r.waitThreadSettles("t1")
				handleAll(t, r, proseFinal("s", "b1", first))
				endTurnOf(t, r, "t1", "s", ordinaryEnd())
				wantProse(t, proseRowsOf(t, r, st), "post|Hi", "post|Pick one")
				if got := attentionOf(t, st); got == nil || got.Kind != store.AttentionDecision {
					t.Errorf("attention %+v, want the later post's decision", got)
				}
				if got := unsavedPostRows(t, st); got != 0 {
					t.Errorf("%d error rows, want none", got)
				}
			})
		}
	}
}

// A flag change the store refuses as a queued message's split ends the turn
// is on that turn: its row carries the failure, an error row tells the
// person, and the next turn's own end is clean.
func TestARefusedFlagChangeAtASplitIsReportedOnItsTurn(t *testing.T) {
	r, st, raw := refusedProseThread(t)
	proseAs(t, r, "b1", "<ao:post needs=\"decision\">\nPick one")
	refuseFlag(t, raw)
	r.openQueuedEchoTurn("t1", 1, time.Now().UnixMilli(), -1, "s")
	postAs(t, r, "b2", "Next")
	endTurnOf(t, r, "t1", "s", ordinaryEnd())
	for index, failed := range []bool{true, false} {
		turn, found, err := st.GetTurnByThreadIndex("t1", index)
		if err != nil || !found || turn.CompletedAt == nil || strings.Contains(turn.ErrorMessage, "no flag") != failed || (turn.ErrorMessage != "") != failed {
			t.Errorf("turn %d = %+v (%v), want its end to carry the refused flag: %v", index, turn, err, failed)
		}
	}
	var told []int
	for _, item := range mustListItems(t, st, "t1") {
		if item.Kind == ItemKindError && item.Summary == UnsavedPostFlagSummary {
			told = append(told, item.TurnIndex)
		}
	}
	if len(told) != 1 || told[0] != 0 {
		t.Errorf("error rows on turns %v, want one on turn 0", told)
	}
}

// Rows a block's final text adds take their places before the thread's next
// event: a block streamed right after it, and a tool that ended a block with
// no end of its own, come after them.
func TestAddedRowsComeBeforeTheNextBlock(t *testing.T) {
	tool := provider.ProviderEvent{Kind: provider.EventToolStart, ThreadID: "t1", SessionToken: "s", ItemID: "toolu_1", ItemType: "Bash",
		Meta: json.RawMessage(`{"toolName":"Bash","input":{"command":"ls"}}`), Timestamp: time.Now()}
	for name, tc := range map[string]struct {
		streamed string
		next     []provider.ProviderEvent
		want     []string
		answer   string
	}{
		"a block after a longer final text": {"note\n",
			append([]provider.ProviderEvent{proseFinal("s", "a", "note\n"+postText("A2"))}, proseEvents("s", "b", postText("B"))...),
			[]string{"assistant_text|note", "assistant_text|A2", "assistant_text|B"}, "B"},
		"a tool after a held line": {"note\n<ao:post>\nA2\n</ao:post>\n<ao:quie", []provider.ProviderEvent{tool},
			[]string{"assistant_text|note", "assistant_text|A2", "assistant_text|<ao:quie", "tool_call|"}, "A2"},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, _ := postsDeferralThread(t, "s", true)
			handleAll(t, r, proseDelta("s", "a", tc.streamed))
			handled := make(chan struct{})
			r.assistantTextEnd = func(threadID, _, _ string) {
				// A settle beside the event worker is held until the next
				// events were handled.
				if r.identity(threadID).settles.Members() > 0 {
					<-handled
				}
			}
			handleAll(t, r, tc.next...)
			close(handled)
			r.waitThreadSettles("t1")
			var got []string
			for _, item := range mustListItems(t, st, "t1") {
				text := item.Summary
				if item.Kind == itemKindToolCall {
					text = ""
				}
				got = append(got, item.Kind+"|"+text)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("rows %q, want %q", got, tc.want)
			}
			if answer, found, err := st.LastOutputItem("t1"); err != nil || !found || answer.Summary != tc.answer {
				t.Errorf("last answer = %q (%v), want %q", answer.Summary, err, tc.answer)
			}
		})
	}
}

// The text of a retired session writes nothing, and a cut's deleted turn
// takes its open block with it.
func TestARetiredSessionsProseWritesNothing(t *testing.T) {
	r, st, _ := postsDeferralThread(t, "old", true)
	r.MarkThreadActive("t1", "s")
	r.AdmitPostsSession("t1", "s")
	startTurnOf(t, r, "t1", "s", 0)
	handleAll(t, r, proseEvents("old", "b1", postText("Stale"))...)
	if rows := proseRowsOf(t, r, st); len(rows) != 0 {
		t.Fatalf("a retired session wrote %q", proseLines(rows))
	}
	postAs(t, r, "b1", "Live")
	wantProse(t, proseRowsOf(t, r, st), "post|Live")
}
