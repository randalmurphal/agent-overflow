// Package worktreesetupapp owns the asynchronous chat-worktree setup runtime.
package worktreesetupapp

import (
	"context"
	"errors"
	"sync"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workgroup"
	"agent-overflow/internal/worktreesetup"
)

// Store is the durable slice required by setup coordination.
type Store interface {
	GetThread(string) (store.Thread, error)
	ProjectWorktreeSetup(string) (worktreesetup.Config, bool, error)
	SetThreadWorktreeSetupState(string, string) error
	SweepRunningThreadWorktreeSetups() (int64, error)
}

// Events receives committed setup projections, and the id of a thread whose
// row a committed write changed, for the host to announce.
type Events interface {
	Setup(Event)
	ThreadUpdated(threadID string)
}

type Config struct {
	Store  Store
	Events Events
	// Reaper ends a setup command's group when the app dies without stopping
	// it. Required.
	Reaper procutil.Reaper
	// Context is the host's lifetime, from which every run's context
	// derives. Required.
	Context       func() context.Context
	BeginWork     func(context.Context) (func(), error)
	ShutdownError error
}

// Service owns every setup run and every ward protecting run lifecycle.
type Service struct {
	store         Store
	events        Events
	reaper        procutil.Reaper
	context       func() context.Context
	beginWork     func(context.Context) (func(), error)
	shutdownError error

	mu   sync.Mutex
	runs map[string]*worktreeSetupRun
	// work joins every run's goroutine; Stop stops it under mu.
	work workgroup.Group
}

func New(config Config) *Service {
	if config.BeginWork == nil {
		config.BeginWork = func(ctx context.Context) (func(), error) { return func() {}, ctx.Err() }
	}
	shutdownError := config.ShutdownError
	if shutdownError == nil {
		shutdownError = errors.New("worktree setup service stopped")
	}
	return &Service{
		store:         config.Store,
		events:        config.Events,
		reaper:        config.Reaper,
		context:       config.Context,
		beginWork:     config.BeginWork,
		shutdownError: shutdownError,
		runs:          make(map[string]*worktreeSetupRun),
	}
}

func (s *Service) emitSetup(event Event) {
	if s.events != nil {
		s.events.Setup(event)
	}
}

func (s *Service) emitThreadUpdated(threadID string) {
	if s.events != nil {
		s.events.ThreadUpdated(threadID)
	}
}
