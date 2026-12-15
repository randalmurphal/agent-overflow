package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/testutil/waitfor"
)

func TestTransferHistoryMetadataTransformPreservesReverseIDTimelineAcrossPages(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	mustCreateThread(t, source, "source")
	thread, err := source.GetThread("source")
	if err != nil {
		t.Fatal(err)
	}
	const count = 260
	for i := range count {
		item := Item{ID: fmt.Sprintf("item-%03d", count-i), ThreadID: thread.ID,
			TurnIndex: 0, ItemIndex: i, Kind: "assistant_text", Role: "assistant",
			Summary: fmt.Sprintf("message %d", i), Status: "completed", Meta: `{"native":"original"}`}
		if err := insertCarded(source, item); err != nil {
			t.Fatal(err)
		}
	}
	var snapshot bytes.Buffer
	transformed := 0
	err = source.ExportThreadHistoryWith(context.Background(), thread.ID, &snapshot, ThreadHistoryExport{
		ItemMeta: func(meta string) (string, error) {
			if meta != `{"native":"original"}` {
				t.Fatalf("unexpected source metadata: %s", meta)
			}
			transformed++
			return `{"native":"copy"}`, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if transformed != count {
		t.Fatalf("transformed %d rows, want %d", transformed, count)
	}
	thread.ID = "destination"
	if err := destination.ImportThreadHistory(context.Background(), thread, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, storeAndMeta := range []struct {
		store    *Store
		id, meta string
	}{
		{source, "source", `{"native":"original"}`}, {destination, "destination", `{"native":"copy"}`},
	} {
		items, err := storeAndMeta.store.ListItems(storeAndMeta.id)
		if err != nil || len(items) != count {
			t.Fatalf("rows=%d, err=%v", len(items), err)
		}
		for i, item := range items {
			if item.ID != fmt.Sprintf("item-%03d", count-i) || item.ItemIndex != i || item.Summary != fmt.Sprintf("message %d", i) || item.Meta != storeAndMeta.meta {
				t.Fatalf("changed timeline row %d: %+v", i, item)
			}
		}
	}
}

func TestTransferHistoryChecksLiveIdentityConflictsBeforeActivation(t *testing.T) {
	live, candidate := newTestStore(t), newTestStore(t)
	mustCreateThread(t, live, "existing")
	mustCreateThread(t, candidate, "incoming")
	for _, pair := range []struct {
		s  *Store
		id string
	}{{live, "existing"}, {candidate, "incoming"}} {
		if err := pair.s.InsertTurn(Turn{ThreadID: pair.id, TurnID: "colliding-turn", TurnIndex: 0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := live.CheckTransferHistoryConflicts(context.Background(), candidate, "incoming"); err == nil {
		t.Fatal("accepted globally conflicting turn identity")
	}
	if _, err := candidate.db.Exec(`UPDATE turns SET turn_id = 'incoming:independent' WHERE thread_id = 'incoming'`); err != nil {
		t.Fatal(err)
	}
	if err := live.CheckTransferHistoryConflicts(context.Background(), candidate, "incoming"); err != nil {
		t.Fatal(err)
	}
}

// Transfer validation reads its scratch candidate, whose read pool is one
// connection a checkpoint can hold, under the caller's context through the
// last statement: cancelling ends a wait for that connection.
func TestTransferHistoryConflictCheckEndsAWaitForTheCandidateConnectionOnCancel(t *testing.T) {
	live := newTestStore(t)
	candidate, err := NewScratchFromTemplate(t.Context(), filepath.Join(t.TempDir(), "candidate.db"))
	if err != nil {
		t.Fatal(err)
	}
	closeTemplateStore(t, candidate)
	start := candidate.ReadCount()
	if err := live.CheckTransferHistoryConflicts(t.Context(), candidate, "incoming"); err != nil {
		t.Fatal(err)
	}
	reads := candidate.ReadCount() - start

	// Take the sole connection as the last read begins, as a checkpoint would.
	held := make(chan *sql.Conn, 1)
	start = candidate.ReadCount()
	stop := candidate.ObserveReads(func() {
		if candidate.ReadCount()-start != reads {
			return
		}
		conn, err := candidate.read.Conn(t.Context())
		if err != nil {
			t.Errorf("hold the read connection: %v", err)
		}
		held <- conn
	})
	defer stop()
	waits := candidate.read.Stats().WaitCount
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- live.CheckTransferHistoryConflicts(ctx, candidate, "incoming") }()
	conn := <-held
	if conn == nil {
		t.FailNow()
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close held read connection: %v", err)
		}
	}()
	waitfor.Until(t, "the last read to wait for the held connection", func() bool { return candidate.read.Stats().WaitCount > waits })
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled conflict check = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the conflict check kept waiting for the candidate connection after its context was cancelled")
	}
}

func TestTransferHistoryRoundTripWithLargePayloadAndSubagentRows(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	mustCreateThread(t, source, "thread-a")
	thread, err := source.GetThread("thread-a")
	if err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("long command output\n"), 50_000)
	parent := Item{ID: "parent", ThreadID: thread.ID, TurnIndex: 0, ItemIndex: 0, Kind: "tool_call", Role: "assistant", Status: "completed", Summary: "command", PayloadID: "output", Meta: `{}`}
	if err := insertWithPayloadCarded(source, parent, Payload{ID: "output", Kind: "tool_output", Meta: `{}`, Data: body[:100], CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := source.AppendPayloadData(thread.ID, "output", body[100:], `{}`, 1); err != nil {
		t.Fatal(err)
	}
	if err := insertCarded(source, Item{ID: "child", ThreadID: thread.ID, TurnIndex: 0, ItemIndex: 1, ParentID: "parent", Kind: "assistant_text", Role: "assistant", Summary: "nested", Status: "completed"}); err != nil {
		t.Fatal(err)
	}
	if err := source.InsertTurn(Turn{ThreadID: thread.ID, TurnID: "turn-1", TurnIndex: 0, StartedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.db.Exec(`UPDATE turns SET completed_at = 2, stop_reason = 'end_turn', token_usage_json = '{"input_tokens":1}' WHERE thread_id = ?`, thread.ID); err != nil {
		t.Fatal(err)
	}
	if err := source.InsertAttachment(Attachment{ID: "image-a", ThreadID: thread.ID, Kind: AttachmentKindImage, Filename: "photo.png", MimeType: "image/png", Size: 3, RelativePath: "thread-a/photo.png", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.UpsertThreadDraft(ThreadDraft{ThreadID: thread.ID, Content: "continue here", Attachments: `["image-a"]`, TerminalChips: `["source-terminal"]`}); err != nil {
		t.Fatal(err)
	}
	var snapshot bytes.Buffer
	if err := source.ExportThreadHistory(context.Background(), thread.ID, &snapshot); err != nil {
		t.Fatal(err)
	}
	target := thread
	target.ID = "thread-b"
	target.WorkspacePath = "/another/checkout"
	if err := destination.ImportThreadHistory(context.Background(), target, bytes.NewReader(snapshot.Bytes())); err != nil {
		t.Fatal(err)
	}
	got, err := destination.GetPayloadData(target.ID, "output")
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("lost payload bytes: %d %v", len(got), err)
	}
	items, err := destination.ListItems(target.ID)
	if err != nil || len(items) != 2 || items[1].ParentID != "parent" {
		t.Fatalf("lost nested history: %+v %v", items, err)
	}
	turn, found, err := destination.GetTurnByThreadIndex(target.ID, 0)
	if err != nil || !found || turn.CompletedAt == nil || turn.TokenUsageJSON == "" {
		t.Fatalf("lost turn: %+v %v", turn, err)
	}
	attachments, err := destination.ListAttachments(target.ID)
	if err != nil || len(attachments) != 1 {
		t.Fatalf("lost attachments: %+v %v", attachments, err)
	}
	draft, found, err := destination.GetThreadDraft(target.ID)
	if err != nil || !found || draft.Content != "continue here" || draft.TerminalChips != `["source-terminal"]` {
		t.Fatalf("draft: %+v %v", draft, err)
	}
	stored, err := destination.GetThread(target.ID)
	if err != nil || stored.WorkspacePath != target.WorkspacePath {
		t.Fatalf("archive changed execution target: %+v %v", stored, err)
	}
}

func TestTransferHistoryRefusesPartialOrForeignDataAtomically(t *testing.T) {
	source := newTestStore(t)
	mustCreateThread(t, source, "thread-a")
	thread, err := source.GetThread("thread-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := insertWithPayloadCarded(source, Item{ID: "item", ThreadID: thread.ID, Kind: "assistant_text", Role: "assistant", PayloadID: "payload"}, Payload{ID: "payload", Kind: "markdown", Data: []byte("answer"), Meta: `{}`}); err != nil {
		t.Fatal(err)
	}
	var original bytes.Buffer
	if err := source.ExportThreadHistory(context.Background(), thread.ID, &original); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"missing end", "missing chunk", "foreign item", "future version", "duplicate record", "canceled"} {
		t.Run(name, func(t *testing.T) {
			destination := newTestStore(t)
			target := thread
			target.ID = "thread-b"
			var edited bytes.Buffer
			for _, line := range bytes.Split(bytes.TrimSpace(original.Bytes()), []byte{'\n'}) {
				var record transferHistoryRecord
				if err := json.Unmarshal(line, &record); err != nil {
					t.Fatal(err)
				}
				if name == "missing end" && record.Kind == "end" || name == "missing chunk" && record.Kind == "payload_chunk" {
					continue
				}
				if name == "foreign item" && record.Kind == "item" {
					record.Data = bytes.ReplaceAll(record.Data, []byte("thread-a"), []byte("another"))
				}
				if name == "future version" {
					record.Version++
				}
				if err := json.NewEncoder(&edited).Encode(record); err != nil {
					t.Fatal(err)
				}
				if name == "duplicate record" && record.Kind == "item" {
					if err := json.NewEncoder(&edited).Encode(record); err != nil {
						t.Fatal(err)
					}
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if name == "canceled" {
				cancel()
			}
			if err := destination.ImportThreadHistory(ctx, target, bytes.NewReader(edited.Bytes())); err == nil {
				t.Fatal("accepted invalid history")
			}
			if exists, err := destination.ThreadExists(target.ID); err != nil || exists {
				t.Fatalf("partial destination is visible: %v %v", exists, err)
			}
		})
	}
	if strings.Contains(original.String(), "preview_spans") {
		t.Fatal("exported derived render caches")
	}
}

func TestTransferHistoryCarriesInheritedAttachmentsAndAllowsIndependentCopies(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	mustCreateThread(t, source, "parent")
	mustCreateThread(t, source, "fork")
	if err := source.InsertAttachment(Attachment{ID: "inherited", ThreadID: "parent", Kind: AttachmentKindFile, Filename: "notes.txt", RelativePath: "parent/inherited/notes.txt", MimeType: "text/plain", Size: 3}); err != nil {
		t.Fatal(err)
	}
	if err := insertCarded(source, Item{ID: "user", ThreadID: "fork", Kind: "user_text", Role: "user", Meta: `{"provider_item_id":"native-wire-id","attachments":[{"id":"inherited","threadId":"parent","filename":"notes.txt"}]}`}); err != nil {
		t.Fatal(err)
	}
	thread, err := source.GetThread("fork")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot bytes.Buffer
	if err := source.ExportThreadHistory(context.Background(), thread.ID, &snapshot); err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]bool)
	for _, id := range []string{"copy-one", "copy-two"} {
		target := thread
		target.ID = id
		if err := destination.ImportThreadHistory(context.Background(), target, bytes.NewReader(snapshot.Bytes())); err != nil {
			t.Fatal(err)
		}
		attachments, err := destination.ListAttachments(id)
		if err != nil || len(attachments) != 1 {
			t.Fatalf("inherited file missing: %+v %v", attachments, err)
		}
		a := attachments[0]
		if a.ID == "inherited" || ids[a.ID] || !strings.HasPrefix(a.RelativePath, id+"/") {
			t.Fatalf("copy aliases original or another copy: %+v", a)
		}
		ids[a.ID] = true
		items, err := destination.ListItems(id)
		if err != nil || len(items) != 1 {
			t.Fatalf("items: %+v %v", items, err)
		}
		if !strings.Contains(items[0].Meta, a.ID) || !strings.Contains(items[0].Meta, `"threadId":"`+id+`"`) || !strings.Contains(items[0].Meta, "native-wire-id") {
			t.Fatalf("wrong attachment owner: %s", items[0].Meta)
		}
	}
}

// A generated image is an assistant_text row carrying the same
// `meta.attachments` shape a user message carries, so the transfer rewrite
// must reach it too. A row left unrewritten names the source thread and
// renders as a broken tile in the moved copy.
func TestTransferHistoryRewritesAssistantRowAttachments(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	mustCreateThread(t, source, "origin")
	if err := source.InsertAttachment(Attachment{
		ID: "generated", ThreadID: "origin", Kind: AttachmentKindImage, Filename: "render.png",
		RelativePath: "origin/generated.png", MimeType: "image/png", Size: 33,
	}); err != nil {
		t.Fatal(err)
	}
	if err := insertCarded(source, Item{
		ID: "image:img-1", ThreadID: "origin", Kind: "assistant_text", Role: "assistant",
		Status: "completed", Summary: "A quiet dashboard",
		Meta: `{"generatedImage":{"sourceItemId":"img-1","provider":"codex","prompt":"A quiet dashboard"},` +
			`"attachments":[{"id":"generated","threadId":"origin","filename":"render.png","mimeType":"image/png","size":33,"kind":"image"}]}`,
	}); err != nil {
		t.Fatal(err)
	}
	thread, err := source.GetThread("origin")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot bytes.Buffer
	if err := source.ExportThreadHistory(context.Background(), thread.ID, &snapshot); err != nil {
		t.Fatal(err)
	}
	target := thread
	target.ID = "moved"
	if err := destination.ImportThreadHistory(context.Background(), target, bytes.NewReader(snapshot.Bytes())); err != nil {
		t.Fatal(err)
	}

	attachments, err := destination.ListAttachments("moved")
	if err != nil || len(attachments) != 1 {
		t.Fatalf("generated image did not travel: %+v %v", attachments, err)
	}
	copied := attachments[0]
	if copied.ID == "generated" || !strings.HasPrefix(copied.RelativePath, "moved/") {
		t.Fatalf("copy aliases the original: %+v", copied)
	}
	items, err := destination.ListItems("moved")
	if err != nil || len(items) != 1 {
		t.Fatalf("items: %+v %v", items, err)
	}
	meta := items[0].Meta
	if strings.Contains(meta, `"id":"generated"`) || !strings.Contains(meta, copied.ID) {
		t.Fatalf("attachment id not rewritten: %s", meta)
	}
	if !strings.Contains(meta, `"threadId":"moved"`) {
		t.Fatalf("attachment owner not rewritten: %s", meta)
	}
	// The provenance rides along untouched: it names the provider's item, not
	// an AO id, so nothing in it is remapped.
	if !strings.Contains(meta, `"sourceItemId":"img-1"`) {
		t.Fatalf("provenance lost: %s", meta)
	}
}

func TestTransferHistoryCopiesReviewNotesWithoutAliasingTheirIDs(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	mustCreateThread(t, source, "source")
	if err := source.InsertTurn(Turn{ThreadID: "source", TurnID: "source:wire-turn", TurnIndex: 0, ProviderTurnID: "wire-turn"}); err != nil {
		t.Fatal(err)
	}
	if err := source.UpdateTurnCompleted("source:wire-turn", 2, "end_turn", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := insertCarded(source, Item{ID: "plan", ThreadID: "source", Kind: "assistant_text", Role: "assistant", Summary: "plan"}); err != nil {
		t.Fatal(err)
	}
	if _, err := source.EnsureProposedPlanState("source", "plan", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := source.db.Exec(`INSERT INTO proposed_plan_comments (` + proposedPlanCommentColumns + `) VALUES ('note','source','plan','sent',1,1,'selected','keep this note',2,'source:wire-turn',1,2)`); err != nil {
		t.Fatal(err)
	}
	if err := insertCarded(source, Item{ID: "revision", ThreadID: "source", Kind: "user_text", Role: "user", ItemIndex: 1, Meta: `{"revisionSourceProposedPlan":{"threadId":"source","itemId":"plan"},"revisionSourceCommentIds":["note"]}`}); err != nil {
		t.Fatal(err)
	}
	thread, err := source.GetThread("source")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot bytes.Buffer
	if err := source.ExportThreadHistory(context.Background(), "source", &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"copy-a", "copy-b", "source"} {
		target := thread
		target.ID = id
		if err := destination.ImportThreadHistory(context.Background(), target, bytes.NewReader(snapshot.Bytes())); err != nil {
			t.Fatal(err)
		}
		comments, err := destination.ListProposedPlanComments(id, "plan")
		if err != nil || len(comments) != 1 || (comments[0].ID == "note") != (id == "source") || comments[0].Body != "keep this note" {
			t.Fatalf("comments: %+v %v", comments, err)
		}
		turn, found, err := destination.GetTurnByThreadIndex(id, 0)
		if err != nil || !found || turn.TurnID != id+":wire-turn" || turn.ProviderTurnID != "wire-turn" || comments[0].SentTurnID != turn.TurnID {
			t.Fatalf("copy/move lost independent turn identity or comment reference: %+v %+v %v", turn, comments, err)
		}
		items, err := destination.ListItems(id)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(items[1].Meta, comments[0].ID) || !strings.Contains(items[1].Meta, `"threadId":"`+id+`"`) {
			t.Fatalf("revision note link is stale: %s", items[1].Meta)
		}
	}
}

// An empty payload crosses a transfer as an empty blob, whether the exported
// thread owns it or reads it through a pointer fork.
func TestTransferHistoryCarriesEmptyPayloads(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	mustCreateThread(t, source, "src")
	item := emptyPayloadItem("src", "a", 0)
	item.PayloadID = "pe"
	if err := source.InsertItemWithPayload(item, Payload{ID: "pe", Kind: "command_output", Meta: "{}", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := source.CreatePointerFork(makeThread("fork", "claude"), mustLiveSession(t, source, "src"), ForkCut{}, testInterruptedSummary, 999); err != nil {
		t.Fatal(err)
	}
	for _, exported := range []string{"src", "fork"} {
		var snapshot bytes.Buffer
		if err := source.ExportThreadHistory(context.Background(), exported, &snapshot); err != nil {
			t.Fatalf("export %s: %v", exported, err)
		}
		target, err := source.GetThread(exported)
		if err != nil {
			t.Fatal(err)
		}
		target.ID = "copy-of-" + exported
		if err := destination.ImportThreadHistory(context.Background(), target, &snapshot); err != nil {
			t.Fatalf("import %s: %v", exported, err)
		}
		requireEmptyBlob(t, destination, "payloads", "thread_id = ? AND id = ?", target.ID, "pe")
		if data, err := destination.GetPayloadData(target.ID, "pe"); err != nil || len(data) != 0 {
			t.Fatalf("%s payload = %q, %v", target.ID, data, err)
		}
	}
}

// A copy and a move carry a review comment whose message was delivered as
// sent, and one whose claim no delivery settled as a draft: that message
// never reached the provider, and the copy has no row that could deliver
// it. The claim stays behind with the source's rows.
func TestTransferHistoryCarriesAnUnsettledReviewClaimAsADraft(t *testing.T) {
	source, destination := newTestStore(t), newTestStore(t)
	mustCreateThread(t, source, "source")
	owner := ThreadReviewOwner("source")
	scope, sourceKey := string(DiffReviewScopeWorkspace), "k"
	createReviewComments(t, source, owner, scope, sourceKey, "delivered", "queued", "lost")
	userRow := func(id string) {
		t.Helper()
		if _, err := source.UpsertItem(Item{ID: id, ThreadID: "source", TurnIndex: 0, ItemIndex: len(id), Kind: "user_text", Role: "user", Status: "completed", Summary: id, CreatedAt: 1, UpdatedAt: 1}, nil); err != nil {
			t.Fatal(err)
		}
	}
	claimFor(t, source, owner, scope, sourceKey, "delivered", "source", "user:1", "source:0", false)
	userRow("user:1")
	// A queued message whose quiet row landed and that no provider confirmed.
	claimFor(t, source, owner, scope, sourceKey, "queued", "source", "user:22", "source:0", true)
	userRow("user:22")
	// A message whose row never landed.
	claimFor(t, source, owner, scope, sourceKey, "lost", "source", "user:333", "source:0", false)

	thread, err := source.GetThread("source")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot bytes.Buffer
	if err := source.ExportThreadHistory(context.Background(), "source", &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"copy", "source"} {
		target := thread
		target.ID = id
		if err := destination.ImportThreadHistory(context.Background(), target, bytes.NewReader(snapshot.Bytes())); err != nil {
			t.Fatal(err)
		}
		comments, err := destination.ListDiffReviewComments(ThreadReviewOwner(id), scope, sourceKey)
		if err != nil || len(comments) != 3 {
			t.Fatalf("%s: comments = %+v (%v)", id, comments, err)
		}
		for _, comment := range comments {
			delivered := comment.Body == "delivered"
			if delivered && (comment.Status != "sent" || comment.SentTurnID != id+":0" || comment.SentAt == 0) {
				t.Errorf("%s: delivered = %+v, want sent in its turn", id, comment)
			}
			if !delivered && (comment.Status != "draft" || comment.SentTurnID != "" || comment.SentAt != 0) {
				t.Errorf("%s: %s = %+v, want a draft", id, comment.Body, comment)
			}
		}
		var linked int
		if err := destination.db.QueryRow(`SELECT COUNT(*) FROM diff_review_comments WHERE thread_id = ? AND (claim_item_id <> '' OR claim_settles <> '')`, id).Scan(&linked); err != nil || linked != 0 {
			t.Fatalf("%s: %d comments arrived with a claim (%v)", id, linked, err)
		}
	}
	if released, err := destination.ReleaseUnsettledDiffReviewClaims(); err != nil || released != 0 {
		t.Fatalf("destination ReleaseUnsettledDiffReviewClaims = %d, %v; want nothing", released, err)
	}
	// The source keeps its own claims for its own lifecycle.
	if got := reviewCommentStatus(t, source, owner, "queued"); got != "sent" {
		t.Fatalf("source queued = %s, want its claim untouched", got)
	}
}
