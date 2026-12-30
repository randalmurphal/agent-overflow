package app

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"

	"agent-overflow/internal/diagenv"
	"agent-overflow/internal/harnessrpc"
	"agent-overflow/internal/push"
)

// harnessPushSender records what would have been sent to the push relay, in
// order. Everything above it (mapping, preference gate, monotonic revision,
// AES-256-GCM encryption) runs production code.
type harnessPushSender struct {
	mu   sync.Mutex
	sent []harnessrpc.PushMessage
}

func (s *harnessPushSender) Send(_ context.Context, message push.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	env := message.Envelope
	data := map[string]string{
		"id":      env.ID,
		"backend": env.Backend,
		"kind":    string(env.Kind),
		"rev":     strconv.FormatInt(env.Rev, 10),
		"exp":     strconv.FormatInt(env.ExpiresAt, 10),
	}
	if env.Retract {
		data["retract"] = "1"
	} else {
		if env.Computer != "" {
			data["computer"] = env.Computer
		}
		if env.Title != "" {
			data["title"] = env.Title
		}
		if env.Body != "" {
			data["body"] = env.Body
		}
		if env.Target != "" {
			data["target"] = env.Target
		}
	}
	s.sent = append(s.sent, harnessrpc.PushMessage{
		GrantID:    message.GrantID,
		Tag:        message.Tag,
		Priority:   message.Priority,
		TTLSeconds: message.TTLSeconds,
		Payload:    message.Payload,
		Data:       data,
	})
	return nil
}

func (s *harnessPushSender) snapshot() []harnessrpc.PushMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]harnessrpc.PushMessage, len(s.sent))
	copy(out, s.sent)
	return out
}

func (s *harnessPushSender) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = nil
}

// InstallHarnessPushSender gives a harness boot a sender that records
// instead of contacting the push relay, so Playwright specs can verify the
// full push fan-out and E2EE encryption end to end. Setting
// AO_LIVE_PUSH_RELAY_URL explicitly opts a live-push smoke run into the real
// RelaySender instead of the recorder.
func InstallHarnessPushSender(a *App) {
	if a == nil || a.store == nil {
		return
	}
	if liveURL := strings.TrimSpace(diagenv.Value(diagenv.LivePushRelayURL)); liveURL != "" {
		sender, err := push.NewRelaySender(liveURL)
		if err != nil {
			log.Printf("harness: AO_LIVE_PUSH_RELAY_URL invalid (%v); falling back to recorder", err)
		} else {
			a.installPushSender(sender, sender.Host())
			return
		}
	}
	recorder := &harnessPushSender{}
	a.harnessPush.Store(recorder)
	a.installPushSender(recorder, "harness.invalid")
}

func (a *App) harnessPushMessages() []harnessrpc.PushMessage {
	recorder := a.harnessPush.Load()
	if recorder == nil {
		return nil
	}
	return recorder.snapshot()
}

func (a *App) harnessPushForget() {
	if recorder := a.harnessPush.Load(); recorder != nil {
		recorder.clear()
	}
}
