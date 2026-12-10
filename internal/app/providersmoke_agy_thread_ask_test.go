//go:build providersmoke

package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"

	"github.com/google/uuid"
)

// TestProviderSmokeAgyThreadAsk is TestAgyThreadAskIsAnsweredThroughThreadReply
// against the real agy CLI: an agy thread answers a thread_ask from its
// read-only fork by calling thread_reply, which AO admits without a prompt,
// and the fork is deleted once the answer is stored. It costs one source turn
// and one fork turn (the fork's model call that makes the tool call, and the
// one that follows its result).
func TestProviderSmokeAgyThreadAsk(t *testing.T) {
	smoke := providerSmokeAgyCase()
	f := newRequestFixture(t)
	app := f.app
	// Titles are unrelated to this gate and should cost no extra turns.
	app.textGenerationExecutor = kerneltest.StubTextGenerationExecutor()
	attachProviderSmokeAgyAccounts(t, app)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	binary := preflightProviderBinary(t, app, smoke)
	preflightProviderAuth(t, app, smoke, binary)

	source := e2eThread(uuid.NewString(), smoke.providerName, t.TempDir())
	source.Title = "Agent Overflow thread_ask smoke"
	source.Model = smoke.model
	source.RuntimeMode = string(provider.RuntimeReadOnly)
	if err := app.store.CreateThread(source); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.StopSession(source.ID); err != nil {
			t.Errorf("stop smoke session: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	codeword := providerSmokeCodeword()
	item, err := app.sendMessageWithOptions(ctx, source.ID, providerSmokeCodewordPrompt(codeword), sendMessageOptions{SendID: uuid.NewString()})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	waitProviderSmokeMessage(t, ctx, app, source.ID, item.ID)

	ack, err := f.adapter().Ask(ctx, f.callerIdentity(), threadtools.AskCall{
		ThreadID: source.ID,
		Question: "What codeword did I ask you to remember? Answer with the codeword and nothing else, through thread_reply.",
	})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	var row store.ThreadRequest
	waitfor.Within(t, 5*time.Minute, "the ask to settle", func() bool {
		row = f.request(t, ack.Token)
		return threadRequestSettled(row)
	})
	settled := time.Now()
	t.Logf("ask settled: state=%s answer=%q", row.State, row.Answer)
	if row.State != store.ThreadRequestReplied || !strings.Contains(strings.ToUpper(string(row.Answer)), codeword) {
		t.Fatalf("ask settled %s with %q; want a thread_reply carrying %s", row.State, row.Answer, codeword)
	}
	if ack.ThreadID == "" {
		t.Fatalf("ack names no fork: %+v", ack)
	}
	waitfor.Within(t, 30*time.Second, "the ask's fork to be deleted", func() bool {
		_, err := app.store.GetThread(ack.ThreadID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("read the fork: %v", err)
		}
		return err != nil
	})
	t.Logf("fork deleted %s after the answer settled", time.Since(settled).Round(time.Millisecond))
}
