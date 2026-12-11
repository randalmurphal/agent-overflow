package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/agy"
)

// Agent Overflow's agy hooks (docs/references/agy-wire.md, "Read-only
// sessions", and "Memory"). agy runs the hooks of a process for every
// session on it, so the hooks a process runs are decided when it is dialed
// and are part of its pool key: every process runs the memory hook, and a
// read-only process the read-only gate too. Each process starts in a hook
// folder of its own, which registers the handlers before any thread uses
// the process.

// agyHookRegisterTimeout bounds the session that registers a new process's
// hooks.
const agyHookRegisterTimeout = 30 * time.Second

// agyProcessHooks returns the handlers a new agy process runs: the memory
// hook, which sends each session the index routes to its thread's memory
// (agy.RunMemoryContext), and the read-only gate when the process hosts
// read-only sessions.
func (a *App) agyProcessHooks(readOnly bool) ([]agy.HookHandler, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate this executable for the agy hooks: %w", err)
	}
	memoryHook, err := agy.MemoryContextHook(exe, a.configDir)
	if err != nil {
		return nil, err
	}
	handlers := []agy.HookHandler{memoryHook}
	if readOnly {
		gate, err := agy.ReadOnlyGateHook(exe)
		if err != nil {
			return nil, err
		}
		handlers = append(handlers, gate)
	}
	return handlers, nil
}

// prepareAgyHookFolder makes the hook folder a new agy process starts in.
func (a *App) prepareAgyHookFolder(readOnly bool) (string, error) {
	handlers, err := a.agyProcessHooks(readOnly)
	if err != nil {
		return "", err
	}
	return agy.CreateHookFolder(agy.HookFoldersRoot(a.configDir), handlers)
}

// registerAgyHookFolder registers the hook folder's hooks on a new process
// before any thread uses it: agy registers the hooks of a session's working
// directory when it opens the session, for every session the process opens
// after, and keeps them when the session closes. It then removes the folder
// once the process exits.
func (a *App) registerAgyHookFolder(ctx context.Context, conn *acp.Conn, folder string) error {
	ctx, cancel := context.WithTimeout(ctx, agyHookRegisterTimeout)
	defer cancel()
	opened, err := conn.NewRawSession(ctx, acp.SessionNewParams{CWD: folder})
	if err != nil {
		return fmt.Errorf("register Agent Overflow's hooks with agy: %w", err)
	}
	if strings.TrimSpace(opened.SessionID) == "" {
		return errors.New("register Agent Overflow's hooks with agy: agy opened the hooks' session without an id")
	}
	if err := conn.CloseRawSession(ctx, opened.SessionID); err != nil {
		return fmt.Errorf("register Agent Overflow's hooks with agy: close its session: %w", err)
	}
	life := a.lifeCtx()
	if !a.agyProcesses.work.Go(func() {
		select {
		case <-conn.Done():
			if err := agy.RemoveHookFolder(folder); err != nil {
				log.Printf("agy: %v", err)
			}
		case <-life.Done():
			// The next boot sweeps the folder (agy.SweepHookFolders).
		}
	}) {
		return errors.New("register Agent Overflow's hooks with agy: the app is shutting down")
	}
	return nil
}

// stopAgyProcessWork joins the watches that remove hook folders and the
// session stops after a read-only breach.
func (a *App) stopAgyProcessWork() {
	a.agyProcesses.work.Close()
}

// indexAgyMemorySession routes the memory hook to threadID's memory for
// the agy session sessionID, which agy has opened and which takes no send
// yet. A session without memory gets no entry.
func (a *App) indexAgyMemorySession(threadID, sessionID string, mem sessionMemory) error {
	if mem.Plan == nil || mem.Hook == nil {
		return nil
	}
	return agy.WriteMemorySession(agy.MemorySessionsRoot(a.configDir), agy.MemorySession{ThreadID: threadID, SessionID: sessionID})
}

// unindexAgyMemorySession removes sessionID's entry once its session has
// closed; a failure is logged, and the next boot sweeps the entry.
func (a *App) unindexAgyMemorySession(sessionID string) {
	if err := agy.RemoveMemorySession(agy.MemorySessionsRoot(a.configDir), sessionID); err != nil {
		log.Printf("agy: %v", err)
	}
}
