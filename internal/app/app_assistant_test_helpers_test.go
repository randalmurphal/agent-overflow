package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agent-overflow/internal/store"

	"github.com/google/uuid"
)

// testAssistant records an assistant on an existing thread: its id is the
// thread's, its home is
// `<config>/agents/<id>`, made here, the thread moves into it, and it
// serves the thread's former project. A fixture with no config directory
// gets one.
func testAssistant(t *testing.T, a *App, threadID string) store.StandingAgent {
	t.Helper()
	if a.settings != nil && !a.currentSettings().AssistantsEnabled && !a.assistantsPaused() {
		if _, err := a.settings.Update(map[string]any{"assistantsEnabled": true}); err != nil {
			t.Fatalf("enable assistantsEnabled: %v", err)
		}
		// The change started a convergence on threadRequestsWG. Join it, so
		// it cannot read a pause the test sets next as one to resume.
		a.threadRequestsWG.Wait()
	}
	if a.configDir == "" {
		a.configDir = t.TempDir()
	}
	thread, err := a.store.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	agent := store.StandingAgent{ID: threadID, ThreadID: threadID, Home: filepath.Join(a.configDir, "agents", threadID), CreatedAt: time.Now().UnixMilli()}
	if err := os.MkdirAll(agent.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	var projects []string
	if thread.ProjectID != "" {
		projects = append(projects, thread.ProjectID)
	}
	if err := a.store.PlaceThreadInHome(threadID, agent.Home); err != nil {
		t.Fatalf("place %s in its home: %v", threadID, err)
	}
	if err := a.store.CreateStandingAgent(agent, projects...); err != nil {
		t.Fatalf("create assistant on %s: %v", threadID, err)
	}
	return agent
}

// placeInAssistantHome moves threadID into the home of the assistant whose
// current thread agentThreadID is, where a handoff's successor lives.
func placeInAssistantHome(t *testing.T, a *App, threadID, agentThreadID string) {
	t.Helper()
	agent, found, err := a.store.GetStandingAgent(agentThreadID)
	if err != nil || !found {
		t.Fatalf("the assistant of %s = %v %v", agentThreadID, found, err)
	}
	if err := a.store.PlaceThreadInHome(threadID, agent.Home); err != nil {
		t.Fatalf("place %s in %s: %v", threadID, agent.Home, err)
	}
}

// storeAgent is an assistant record on threadID with the given home, its id
// the thread's.
func storeAgent(threadID, home string) store.StandingAgent {
	return store.StandingAgent{ID: threadID, ThreadID: threadID, Home: home, CreatedAt: 1}
}

// handOffNowForTest runs New Thread, Same Assistant to its end at once: it
// opens the assistant's next thread and hands the assistant off to it as
// the person's first send there does, with no message.
func (a *App) handOffNowForTest(ctx context.Context, threadID string) (store.Thread, error) {
	next, err := a.StartNextAssistantThread(ctx, threadID)
	if err != nil {
		return store.Thread{}, err
	}
	handOff, err := a.handOffToNextThread(ctx, next.ID)
	if err != nil {
		return store.Thread{}, err
	}
	if handOff == nil {
		return store.Thread{}, fmt.Errorf("%s is no assistant's next thread", next.ID)
	}
	a.finishNextThreadHandOff(handOff)
	return a.store.GetThread(next.ID)
}

// firstSendForTest runs New Thread, Same Assistant as the person does: it
// opens the assistant's next thread and sends typed there, which moves the
// assistant and carries the handoff.
func firstSendForTest(t *testing.T, a *App, threadID, typed string) store.Thread {
	t.Helper()
	next, err := a.StartNextAssistantThread(t.Context(), threadID)
	if err != nil {
		t.Fatalf("StartNextAssistantThread: %v", err)
	}
	if _, err := a.SendMessageWithOptions(t.Context(), next.ID, typed, pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("first send in the next thread: %v", err)
	}
	moved, err := a.store.GetThread(next.ID)
	if err != nil {
		t.Fatal(err)
	}
	return moved
}
