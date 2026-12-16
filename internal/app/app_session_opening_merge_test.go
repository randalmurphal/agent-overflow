package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"agent-overflow/internal/agentmeta"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/usermessage"
)

// envelopeBlocks is an outbound user envelope's uuid and the text of each
// of its content blocks.
func envelopeBlocks(t *testing.T, envelope map[string]any) (uuid string, blocks []string) {
	t.Helper()
	uuid, _ = envelope["uuid"].(string)
	message, _ := envelope["message"].(map[string]any)
	content, ok := message["content"].([]any)
	if uuid == "" || !ok {
		t.Fatalf("envelope %+v has no uuid or no content blocks", envelope)
	}
	for _, block := range content {
		text, _ := block.(map[string]any)["text"].(string)
		blocks = append(blocks, text)
	}
	return uuid, blocks
}

// mergeOpening switches the fixture's thread to a Claude that records
// what it is written and answers nothing, queues "batch a", which opens
// the session and carries its opening, and "batch b" behind it, each at
// its own drain, then feeds the router what the CLI writes when it merges
// them into one transcript entry under b's uuid. With ownEchoFirst, a's
// own echo comes first and takes the opening in a's turn before the fold;
// otherwise the fold comes first, with the opening not yet taken. Returns
// the row the fold left, whose session file holds that one entry.
func (f *switchFixture) mergeOpening(t *testing.T, ownEchoFirst bool) store.Item {
	t.Helper()
	f.send(t, "first")
	if _, err := f.app.settings.Update(map[string]any{"claudeBinaryPath": writeClaudeStdinRecorderBinary(t, f.claudeLog)}); err != nil {
		t.Fatal(err)
	}
	f.switchTo(t, string(provider.Claude), "claude-sonnet-4-6")
	dispatchThroughWorker(t, f.app, f.caller.ID, []triage.QueuedFlushItem{{ID: "queue:a", Message: "batch a"}})
	dispatchThroughWorker(t, f.app, f.caller.ID, []triage.QueuedFlushItem{{ID: "queue:b", Message: "batch b"}})
	envelopes := waitForRecordedUserEnvelopes(t, f.claudeLog, 3)
	uuidA, blocksA := envelopeBlocks(t, envelopes[1])
	uuidB, blocksB := envelopeBlocks(t, envelopes[2])
	if !opens(strings.Join(blocksA, "")) || strings.Join(blocksB, "") != "batch b" {
		t.Fatalf("claude was written %q, then %q; want the first opened by the block, the second as typed", blocksA, blocksB)
	}
	router := f.app.triageRouter()
	if ownEchoFirst {
		if err := router.Handle(claudeMergeEchoEvent(t, f.caller.ID, uuidA, blocksA, false)); err != nil {
			t.Fatal(err)
		}
		if !openingTaken(t, f.app, f.caller.ID) {
			t.Fatal("the echo of the message that carried the opening did not take it")
		}
	} else if openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("the opening was taken before any echo")
	}
	merged := append(append([]string{}, blocksA...), blocksB...)
	if err := router.Handle(claudeMergeEchoEvent(t, f.caller.ID, uuidB, merged, true)); err != nil {
		t.Fatal(err)
	}
	if !openingTaken(t, f.app, f.caller.ID) {
		t.Fatal("the merge's echo did not take the opening")
	}

	var survivor store.Item
	items, err := f.app.store.ListItems(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Kind == "user_text" && strings.Contains(item.Summary, "batch") {
			if survivor.ID != "" {
				t.Fatalf("user rows %q and %q after the fold; want one", survivor.Summary, item.Summary)
			}
			survivor = item
		}
	}
	meta, err := usermessage.FromItem(survivor)
	if err != nil {
		t.Fatal(err)
	}
	live := mustLiveSession(t, f.app.store, f.caller.ID)
	if survivor.Summary != "batch a"+agentmeta.JoinSeparator+"batch b" || !strings.HasPrefix(meta.HandOffBlock, switchBlockOpening) ||
		meta.OpensSession != live.FirstTurn() {
		t.Fatalf("the fold's row %q carries %+v; want both batches, the block and the session it opens", survivor.Summary, meta)
	}

	sessionID := f.caller.ID + "-merged"
	entries := []map[string]any{
		{"type": "user", "uuid": uuidB, "parentUuid": nil, "sessionId": sessionID, "message": map[string]any{"role": "user", "content": textBlocks(merged)}},
		{"type": "assistant", "uuid": "a1", "parentUuid": uuidB, "sessionId": sessionID, "message": map[string]any{"role": "assistant", "content": textBlocks([]string{"answer to both"})}},
	}
	var jsonl strings.Builder
	for _, entry := range entries {
		line, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		jsonl.Write(append(line, '\n'))
	}
	thread, err := f.app.store.GetThread(f.caller.ID)
	if err != nil {
		t.Fatal(err)
	}
	writeClaudeProjectSession(t, testProviderHome(t, f.app), thread.WorkspacePath, sessionID, jsonl.String())
	if _, err := f.app.store.UpdateSessionRef(f.caller.ID, sessionID); err != nil {
		t.Fatal(err)
	}
	return survivor
}

func textBlocks(texts []string) []map[string]any {
	blocks := make([]map[string]any, 0, len(texts))
	for _, text := range texts {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	return blocks
}

// mergeOrders names the two orders of a merge's fold and the acceptance of
// the message that carried the opening.
var mergeOrders = []struct {
	name         string
	ownEchoFirst bool
}{{"acceptance-then-fold", true}, {"fold-then-acceptance", false}}

// Claude can merge the message that carried the opening with the one
// queued behind it into one transcript entry under the later message's
// turn. The opening is taken in that turn, so a revert to the merged
// message removes it from the provider's history and forgets it: the next
// message carries the block.
func TestARevertToAMergedOpeningCarriesTheBlockAgain(t *testing.T) {
	t.Parallel()
	for _, order := range mergeOrders {
		t.Run(order.name, func(t *testing.T) {
			t.Parallel()
			f := newSwitchFixture(t)
			survivor := f.mergeOpening(t, order.ownEchoFirst)
			if err := rollbackToMessage(f.app, f.caller.ID, survivor.ID); err != nil {
				t.Fatalf("revert to the merged message: %v", err)
			}
			if openingTaken(t, f.app, f.caller.ID) {
				t.Fatal("a revert to the merged message that carried the opening kept it taken")
			}
			f.claudeScript(t, []string{mockClaudeInitLine, testutil.MockReplayUserMessage(), mockClaudeResultLine})
			f.send(t, "after the revert")
			sent := f.claudeSent(t)
			if last := sent[len(sent)-1]; !opens(last) || !strings.HasSuffix(last, "after the revert") {
				t.Fatalf("the message after the revert went as %q; want it opened by the block", last)
			}
		})
	}
}

// A fork keeps a merged opening only when it keeps the merged message's
// turn whole: a fork through that turn has it taken, and a fork before the
// merged message, or through the turn the merge emptied, does not.
func TestAForkKeepsAMergedOpeningOnlyWithTheTurnThatHoldsIt(t *testing.T) {
	t.Parallel()
	for _, order := range mergeOrders {
		t.Run(order.name, func(t *testing.T) {
			t.Parallel()
			f := newSwitchFixture(t)
			survivor := f.mergeOpening(t, order.ownEchoFirst)
			ctx := context.Background()
			through, emptied := survivor.TurnIndex, survivor.TurnIndex-1
			above, err := f.app.ForkThread(ctx, f.caller.ID, &through)
			if err != nil {
				t.Fatalf("fork through the merged message's turn: %v", err)
			}
			if !openingTaken(t, f.app, above.ID) {
				t.Fatal("a fork through the merged message's turn has the opening not taken")
			}
			below, err := f.app.ForkThreadFromMessage(ctx, f.caller.ID, survivor.ID)
			if err != nil {
				t.Fatalf("fork from the merged message: %v", err)
			}
			if openingTaken(t, f.app, below.ID) {
				t.Fatal("a fork before the merged message has the opening taken")
			}
			before, err := f.app.ForkThread(ctx, f.caller.ID, &emptied)
			if err != nil {
				t.Fatalf("fork through the turn the merge emptied: %v", err)
			}
			if openingTaken(t, f.app, before.ID) {
				t.Fatal("a fork through the turn the merge emptied has the opening taken")
			}
		})
	}
}
