package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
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
// the process. Only the gate is required: a process whose memory hook
// cannot be set up runs without it, and its sessions with memory are
// warned.

// agyHookRegisterTimeout bounds the session that registers a new process's
// hooks.
const agyHookRegisterTimeout = 30 * time.Second

// agyProcessHooks returns the handlers a new agy process runs: the memory
// hook, which sends each session the index routes to its thread's memory
// (agy.RunMemoryContext), and the read-only gate when the process hosts
// read-only sessions. A memory hook that cannot be built is memoryErr, and
// the process runs without it; a gate that cannot be built is err, and the
// read-only process does not start.
func (a *App) agyProcessHooks(readOnly bool) (handlers []agy.HookHandler, memoryErr, err error) {
	exe, err := os.Executable()
	if err != nil {
		err = fmt.Errorf("locate this executable for the agy hooks: %w", err)
		if readOnly {
			return nil, nil, err
		}
		return nil, err, nil
	}
	if memoryHook, err := agy.MemoryContextHook(exe, a.configDir); err != nil {
		memoryErr = err
	} else {
		handlers = append(handlers, memoryHook)
	}
	if readOnly {
		gate, err := agy.ReadOnlyGateHook(exe)
		if err != nil {
			return nil, nil, err
		}
		handlers = append(handlers, gate)
	}
	return handlers, memoryErr, nil
}

// dialAgyProcess starts a new agy process with its hooks, in a hook folder
// of its own that registers them (dialAgyHookFolder). When the memory hook
// cannot be set up, an unrestricted process starts without hooks in
// fallback, and the error (agyMemorySetupError) warns each session on the
// process that has memory. A read-only process does not start without its
// gate.
func (a *App) dialAgyProcess(ctx context.Context, readOnly bool, fallback string, dial func(dir string) (*acp.Conn, error)) (*acp.Conn, error) {
	handlers, memoryErr, err := a.agyProcessHooks(readOnly)
	if err != nil {
		return nil, err
	}
	if len(handlers) > 0 {
		conn, setupErr, err := a.dialAgyHookFolder(ctx, handlers, dial)
		switch {
		case err != nil:
			return nil, err
		case setupErr == nil:
			return conn, a.noteAgyMemorySetupError(conn, memoryErr)
		case readOnly || ctx.Err() != nil:
			return nil, setupErr
		}
		memoryErr = setupErr
	}
	conn, err := dial(fallback)
	if err != nil {
		return nil, err
	}
	return conn, a.noteAgyMemorySetupError(conn, memoryErr)
}

// dialAgyHookFolder starts a process in a new hook folder of handlers and
// registers them. A folder that cannot be made or registered is setupErr,
// with the process closed; a process that does not start is err.
func (a *App) dialAgyHookFolder(ctx context.Context, handlers []agy.HookHandler, dial func(dir string) (*acp.Conn, error)) (_ *acp.Conn, setupErr, err error) {
	folder, err := agy.CreateHookFolder(agy.HookFoldersRoot(a.configDir), handlers)
	if err != nil {
		return nil, err, nil
	}
	conn, err := dial(folder)
	if err != nil {
		return nil, nil, errors.Join(err, agy.RemoveHookFolder(folder))
	}
	if err := a.registerAgyHookFolder(ctx, conn, folder); err != nil {
		if cleanupErr := errors.Join(conn.Close(), agy.RemoveHookFolder(folder)); cleanupErr != nil {
			log.Printf("agy: clean up after a hook registration that failed: %v", cleanupErr)
		}
		return nil, err, nil
	}
	return conn, nil, nil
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

// noteAgyMemorySetupError keeps err, nil for none, as why conn runs
// without the memory hook, until the process exits. It closes conn and
// fails when the app is shutting down.
func (a *App) noteAgyMemorySetupError(conn *acp.Conn, err error) error {
	if err == nil {
		return nil
	}
	p := &a.agyProcesses
	p.mu.Lock()
	if p.unhooked == nil {
		p.unhooked = map[*acp.Conn]error{}
	}
	p.unhooked[conn] = err
	p.mu.Unlock()
	life := a.lifeCtx()
	if !p.work.Go(func() {
		select {
		case <-conn.Done():
		case <-life.Done():
		}
		p.mu.Lock()
		delete(p.unhooked, conn)
		p.mu.Unlock()
	}) {
		return errors.Join(errors.New("start agy: the app is shutting down"), conn.Close())
	}
	return nil
}

// agyMemorySetupError is why conn runs without the memory hook, nil when
// it runs it.
func (a *App) agyMemorySetupError(conn *acp.Conn) error {
	p := &a.agyProcesses
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.unhooked[conn]
}

// stopAgyProcessWork joins the watches that remove hook folders, forget a
// process's memory error, and the session stops after a read-only breach.
func (a *App) stopAgyProcessWork() {
	a.agyProcesses.work.Close()
}

// agyMemoryRoute is one app session's entry in the memory sessions index,
// which routes agy's memory hook to the thread's memory. The session's
// release closes the route and removes only the entry it published, and a
// route closed before it publishes never publishes, so neither the late
// release of an earlier session of the same conversation nor a release
// before publication leaves the index wrong.
type agyMemoryRoute struct {
	app *App
	mu  sync.Mutex
	// sessionID and owner name the published entry; owner is "" until it
	// is published.
	sessionID string
	owner     string
	closed    bool
}

// publish routes the memory hook to threadID's memory for sessionID, which
// agy has opened on conn and which takes no send yet, and returns why the
// session gets no memory: conn runs without the memory hook, or the entry
// cannot be written. A session without memory needs no route.
func (r *agyMemoryRoute) publish(conn *acp.Conn, threadID, sessionID string, mem sessionMemory) error {
	if mem.Plan == nil || mem.Hook == nil {
		return nil
	}
	if err := r.app.agyMemorySetupError(conn); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	owner, err := agy.WriteMemorySession(agy.MemorySessionsRoot(r.app.configDir), agy.MemorySession{ThreadID: threadID, SessionID: sessionID})
	if err != nil {
		return err
	}
	r.sessionID, r.owner = sessionID, owner
	return nil
}

// close removes the route's own entry once the session's release runs; a
// failure is logged, and the next boot sweeps the entry.
func (r *agyMemoryRoute) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.owner == "" {
		return
	}
	if hold := r.app.agyMemoryRouteRemovalForTest; hold != nil {
		hold(r.sessionID)
	}
	if err := agy.RemoveMemorySession(agy.MemorySessionsRoot(r.app.configDir), r.sessionID, r.owner); err != nil {
		log.Printf("agy: %v", err)
	}
}
