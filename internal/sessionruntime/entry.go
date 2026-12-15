package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"agent-overflow/internal/memory"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/claudetui"
	"agent-overflow/internal/provider/codex"
)

// Entry is one live provider session. It is process-local runtime state and is
// never exposed on the wire.
type Entry struct {
	Provider             string
	Token                string
	DedicatedAccount     bool
	CredentialGeneration uint64
	CredentialAccountID  string
	CredentialAccount    provider.AccountInfo
	Claude               *claude.Session
	Codex                *codex.Session
	ClaudeTUI            *claudetui.Session
	ACP                  *acp.Session
	// Session holds the provider-agnostic handle for providers whose
	// app-layer interactions stay on provider.Session (such as ACP / agy).
	Session       provider.Session
	Conn          provider.Connection
	PoolKey       string
	LaunchOptions provider.SessionOptions
	Liveness      *Liveness
	// MemoryPlan is the memory the session's SessionStart hook delivers,
	// which a compaction delivers again; nil for none.
	MemoryPlan *memory.Plan
	// MemoryUndelivered is why the session started without its memory, as
	// its provider found it while starting; nil when nothing stopped it.
	MemoryUndelivered error
	// TurnEndUnavailable is why a posts session started without its
	// turn-end check; nil when it has it or is not a posts session.
	TurnEndUnavailable error
	// ToolCaller reads who made one of the session's MCP tool calls from
	// its params._meta, as the session's provider writes it; nil for a
	// provider that serves no app MCP tools.
	ToolCaller func(meta json.RawMessage) (provider.ToolCaller, error)
}

// ProviderSession returns the provider-agnostic live handle.
func (e Entry) ProviderSession() provider.Session {
	switch {
	case e.Session != nil:
		return e.Session
	case e.ACP != nil:
		return e.ACP
	case e.Claude != nil:
		return e.Claude
	case e.Codex != nil:
		return e.Codex
	case e.ClaudeTUI != nil:
		return e.ClaudeTUI
	default:
		return nil
	}
}

// AwaitStart waits for the provider to report how this session's start
// ended (claude.Session.AwaitStart). A Codex session registers only after
// its synchronous thread/start or thread/resume handshake answered, so its
// start is already proven. claude-tui reports no start outcome.
func (e Entry) AwaitStart(ctx context.Context) error {
	switch {
	case e.Claude != nil:
		return e.Claude.AwaitStart(ctx)
	case e.Codex != nil:
		return nil
	case e.ClaudeTUI != nil:
		return errors.New("a claude-tui session reports no start outcome")
	default:
		return errors.New("the start registered no provider session")
	}
}

// Liveness contains the atomic activity counters shared by event handlers and
// the idle reaper.
type Liveness struct {
	LastActivityUnixNano atomic.Int64
	ActiveTurns          atomic.Int32
}

func NewLiveness(now time.Time) *Liveness {
	liveness := &Liveness{}
	liveness.LastActivityUnixNano.Store(now.UnixNano())
	return liveness
}

// BumpActivity advances the activity stamp monotonically.
func (l *Liveness) BumpActivity(now time.Time) {
	if l == nil {
		return
	}
	next := now.UnixNano()
	for {
		previous := l.LastActivityUnixNano.Load()
		if next <= previous {
			next = previous + 1
		}
		if l.LastActivityUnixNano.CompareAndSwap(previous, next) {
			return
		}
	}
}

func decrementActiveTurnsClamped(counter *atomic.Int32) {
	for {
		current := counter.Load()
		if current <= 0 {
			return
		}
		if counter.CompareAndSwap(current, current-1) {
			return
		}
	}
}
