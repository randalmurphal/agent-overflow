package codex

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"agent-overflow/internal/workgroup"
)

const settingsPushTimeout = 5 * time.Second

type settingsSyncState struct {
	mu      sync.Mutex
	work    workgroup.Group
	running bool
	pending ThreadSettingsPush
}

// QueueThreadSettings coalesces optional between-turn synchronization. Requested
// settings are already installed by ApplyLiveUpdate; callers never wait for IPC.
// One worker belongs to this session and Close cancels and joins it.
func (s *Session) QueueThreadSettings(push ThreadSettingsPush) {
	if push.Empty() {
		return
	}
	s.settingsSync.mu.Lock()
	defer s.settingsSync.mu.Unlock()
	if s.closing.Load() {
		return
	}
	pending := &s.settingsSync.pending
	pending.Model = pending.Model || push.Model
	pending.Effort = pending.Effort || push.Effort
	pending.ServiceTier = pending.ServiceTier || push.ServiceTier
	if s.settingsSync.running {
		return
	}
	s.settingsSync.running = s.settingsSync.work.Go(s.syncThreadSettings)
}

func (s *Session) syncThreadSettings() {
	for {
		s.settingsSync.mu.Lock()
		push := s.settingsSync.pending
		s.settingsSync.pending = ThreadSettingsPush{}
		if push.Empty() || s.closing.Load() {
			s.settingsSync.running = false
			s.settingsSync.mu.Unlock()
			return
		}
		s.settingsSync.mu.Unlock()

		ctx, cancel := context.WithTimeout(s.ctx, settingsPushTimeout)
		err := s.PushThreadSettings(ctx, push)
		cancel()

		if err != nil && !s.closing.Load() {
			var rejection *RPCError
			if errors.As(err, &rejection) {
				s.emitNonFatalError(err.Error())
			} else {
				log.Printf("codex: settings sync failed; next turn will reassert the selection: %v", err)
			}
		}
	}
}
