package app

import (
	"errors"
	"strings"
	"testing"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"

	"github.com/google/uuid"
)

func TestUserMessagePlacement(t *testing.T) {
	t.Parallel()
	for _, p := range []provider.ProviderKind{provider.Claude, provider.Codex} {
		for _, state := range []string{"empty", "rowless-completed", "active", "starting", "completed-late-echo"} {
			t.Run(string(p)+"/"+state, func(t *testing.T) {
				a := newTestAppWithStore(t)
				a.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: a.store, Emit: func(eventchan.Event) {}}))
				thread := testThread("placement")
				thread.Provider = string(p)
				if err := a.store.CreateThread(thread); err != nil {
					t.Fatal(err)
				}
				next := 0
				if state != "empty" {
					next = 8
					if state != "starting" {
						turn := store.Turn{TurnID: "known", ThreadID: thread.ID, TurnIndex: 7, StartedAt: 1}
						if err := a.store.InsertTurn(turn); err != nil {
							t.Fatal(err)
						}
						if state != "active" {
							if err := a.store.UpdateTurnCompleted("known", 2, "end_turn", "", "", ""); err != nil {
								t.Fatal(err)
							}
						}
					}
					if state == "starting" || state == "completed-late-echo" {
						a.triageRouter().RegisterPendingSendWithExpectation(thread.ID, "user:7", 7, triage.PendingSendExpectation{})
					}
				}
				for _, intent := range []userMessageIntent{messageDirect, messageComposer, messagePerson, messageAtRest, messageFlush, messageFlushFallback} {
					got, err := a.resolveUserMessagePlacement(thread, intent)
					if intent == messageAtRest && (state == "active" || state == "starting") {
						if !errors.Is(err, errThreadWorking) {
							t.Fatalf("at-rest admission: %+v, %v", got, err)
						}
						continue
					}
					if err != nil {
						t.Fatalf("intent %d: %v", intent, err)
					}
					want := userMessagePlacement{displayTurn: next, responseTurn: next}
					switch intent {
					case messageComposer, messagePerson:
						if state == "active" || state == "starting" {
							want = userMessagePlacement{queue: true}
						}
					case messageFlush, messageFlushFallback:
						want.persistence = messageDeferUntilEcho
						if intent == messageFlush && state == "active" {
							want.displayTurn = 7
							want.joinsActiveTurn = true
							if p == provider.Codex {
								want.responseTurn = 7
							} else {
								want.persistence = messagePersistQuiet
							}
						}
					case messageDirect, messageAtRest:
					}
					if got != want {
						t.Errorf("intent %d: got %+v, want %+v", intent, got, want)
					}
				}
			})
		}
	}
}

func TestUserMessageIdentityIndependentOfPlacement(t *testing.T) {
	t.Parallel()
	a := &App{}
	for _, sendID := range []string{"composer-identity", "user:999:flush:../:steer:", "☃"} {
		for _, intent := range []userMessageIntent{messageDirect, messageComposer, messageFlush} {
			first, err := a.userMessageItemID("thread", sendID, 3, intent)
			if err != nil {
				t.Fatal(err)
			}
			next, err := a.userMessageItemID("thread", sendID, 49, intent)
			if err != nil || first != next {
				t.Fatalf("placement changed identity: %q -> %q, %v", first, next, err)
			}
			if _, err := uuid.Parse(first[strings.LastIndex(first, ":")+1:]); err != nil {
				t.Fatalf("not an opaque UUID: %q", first)
			}
			if strings.Contains(first, ":flush:") != (intent == messageFlush) {
				t.Fatalf("client input changed flush grammar: %q", first)
			}
			if intent == messageFlush {
				fallback, _ := a.userMessageItemID("thread", sendID, 4, messageFlushFallback)
				if first != fallback {
					t.Fatalf("fallback changed correlation: %q -> %q", first, fallback)
				}
			}
		}
	}
}
