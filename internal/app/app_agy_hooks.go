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
// sessions", "Memory", and "Stop hook"). agy runs the hooks of a process
// for every session on it, so the hooks a process runs are decided when it
// is dialed and are part of its pool key: every process runs the memory
// hook, a read-only process the read-only gate too, and every process the
// turn-end check while posts sessions can be admitted (postsOn). Each
// process starts in a hook folder of its own, which registers the handlers
// before any thread uses the process. Only the gate is required: a process
// whose memory hook or turn-end check cannot be set up runs without it, and
// its sessions that need it are told.

// agyHookRegisterTimeout bounds the session that registers a new process's
// hooks.
const agyHookRegisterTimeout = 30 * time.Second

// agyProcess is what a live agy process's hooks deliver: the index folder
// its memory hook reads, or why it runs without the hook, and the grant its
// turn-end check sends under, or why it runs without the check.
type agyProcess struct {
	index     string
	memoryErr error
	// turnEnd is nil when the process runs no turn-end check; turnEndErr
	// says why when posts sessions can be admitted.
	turnEnd    *turnEndGrant
	turnEndErr error
	// mcp is AO's MCP servers as the process has them.
	mcp *agyMCPProcess
}

// agyProcessHooks returns the handlers a new agy process runs, and what
// they deliver: the memory hook, which sends each session its process's
// index routes to its thread's memory (agy.RunMemoryContext), with that
// index folder; the read-only gate when the process hosts read-only
// sessions; and the turn-end check, with its grant, which any session the
// process hosts may need: a pooled process outlives the admission of each.
// A memory hook or turn-end check that cannot be set up is recorded in
// process, and the process runs without it; a gate that cannot be built is
// err, and the read-only process does not start.
func (a *App) agyProcessHooks(readOnly bool) (handlers []agy.HookHandler, process agyProcess, err error) {
	exe, err := os.Executable()
	if err != nil {
		err = fmt.Errorf("locate this executable for the agy hooks: %w", err)
		if readOnly {
			return nil, agyProcess{}, err
		}
		process.memoryErr = err
		process.turnEndErr = err
		return nil, process, nil
	}
	if process.index, process.memoryErr = agy.CreateMemorySessions(agy.MemorySessionsRoot(a.configDir)); process.memoryErr == nil {
		memoryHook, err := agy.MemoryContextHook(exe, a.configDir, process.index)
		if err != nil {
			process.memoryErr = errors.Join(err, agy.RemoveMemorySessions(process.index))
			process.index = ""
		} else {
			handlers = append(handlers, memoryHook)
		}
	}
	if readOnly {
		gate, err := agy.ReadOnlyGateHook(exe)
		if err != nil {
			return nil, agyProcess{}, errors.Join(err, removeAgyIndex(process.index))
		}
		handlers = append(handlers, gate)
	}
	grant, turnEndHook, err := a.agyTurnEndGrant(exe)
	if err != nil {
		process.turnEndErr = err
	} else {
		process.turnEnd = grant
		handlers = append(handlers, turnEndHook)
	}
	return handlers, process, nil
}

// removeAgyIndex deletes a process's index folder, "" for none.
func removeAgyIndex(index string) error {
	if index == "" {
		return nil
	}
	return agy.RemoveMemorySessions(index)
}

// discardAgyProcess undoes what a process that did not start, or started
// without its hooks, was given.
func (a *App) discardAgyProcess(process agyProcess) error {
	a.revokeAgyTurnEnd(process.turnEnd)
	return removeAgyIndex(process.index)
}

// dialAgyProcess starts a new agy process with its hooks, in a hook folder
// of its own that registers them (dialAgyHookFolder). When the hooks
// cannot be set up, an unrestricted process starts without hooks in
// fallback, and the error (agyProcess) tells each session on the process
// that needs a hook. A read-only process does not start without its gate.
func (a *App) dialAgyProcess(ctx context.Context, readOnly bool, fallback string, dial func(dir string) (*acp.Conn, error)) (*acp.Conn, error) {
	handlers, process, err := a.agyProcessHooks(readOnly)
	if err != nil {
		return nil, err
	}
	if len(handlers) > 0 {
		conn, setupErr, err := a.dialAgyHookFolder(ctx, handlers, dial)
		switch {
		case err != nil:
			return nil, errors.Join(err, a.discardAgyProcess(process))
		case setupErr == nil:
			return conn, a.trackAgyProcess(conn, readOnly, process)
		case readOnly || ctx.Err() != nil:
			return nil, errors.Join(setupErr, a.discardAgyProcess(process))
		}
		discardErr := a.discardAgyProcess(process)
		process = agyProcess{
			memoryErr:  errors.Join(process.memoryErr, setupErr, discardErr),
			turnEndErr: errors.Join(process.turnEndErr, setupErr),
		}
	}
	conn, err := dial(fallback)
	if err != nil {
		return nil, err
	}
	return conn, a.trackAgyProcess(conn, readOnly, process)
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

// trackAgyProcess keeps what conn's hooks and MCP servers need until the
// process exits, and then deletes its index folder, retires its turn-end
// grant, and closes its MCP endpoints. It closes conn and fails when the
// app is shutting down.
func (a *App) trackAgyProcess(conn *acp.Conn, readOnly bool, process agyProcess) error {
	process.mcp = newAgyMCPProcess(readOnly)
	p := &a.agyProcesses
	p.mu.Lock()
	if p.processes == nil {
		p.processes = map[*acp.Conn]agyProcess{}
	}
	p.processes[conn] = process
	p.mu.Unlock()
	life := a.lifeCtx()
	if !p.work.Go(func() {
		select {
		case <-conn.Done():
			if err := a.discardAgyProcess(process); err != nil {
				log.Printf("agy: %v", err)
			}
		case <-life.Done():
			// The next boot sweeps the index folder
			// (agy.SweepMemorySessions) and empties the grant folder
			// (postshook.EmptyGrants).
		}
		p.mu.Lock()
		delete(p.processes, conn)
		p.mu.Unlock()
		// The connection can end while the process still runs, writing under
		// its servers' names.
		select {
		case <-conn.Exited():
			a.closeAgyMCP(process.mcp)
		case <-life.Done():
		}
	}) {
		return errors.Join(errors.New("start agy: the app is shutting down"), conn.Close(), a.discardAgyProcess(process))
	}
	return nil
}

// agyProcessOf is what conn's hooks deliver.
func (a *App) agyProcessOf(conn *acp.Conn) agyProcess {
	p := &a.agyProcesses
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.processes[conn]
}

// routeAgyTurnEndOf routes the turn ends of conversation, a posts session
// agy opened on conn, to session's registration, and returns why it has no
// turn-end check: conn runs without it.
func (a *App) routeAgyTurnEndOf(conn *acp.Conn, conversation string, session turnEndSession) error {
	process := a.agyProcessOf(conn)
	if process.turnEnd == nil {
		if process.turnEndErr == nil {
			return errors.New("the agy process runs without the turn-end check")
		}
		return process.turnEndErr
	}
	a.routeAgyTurnEnd(process.turnEnd, conversation, session)
	return nil
}

// stopAgyProcessWork joins the watches that remove hook folders, forget
// what a process's hooks deliver, and the session stops after a read-only breach.
func (a *App) stopAgyProcessWork() {
	a.agyProcesses.work.Close()
}

// agyMemoryRoute is one app session's entry in the index of the process it
// runs on, which routes agy's memory hook to the thread's memory. The
// session's release closes it, and a route closed before it is published
// never publishes.
type agyMemoryRoute struct {
	app *App
	mu  sync.Mutex
	// index and sessionID name the published entry; index is "" until it
	// is published.
	index     string
	sessionID string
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
	process := r.app.agyProcessOf(conn)
	if process.index == "" {
		if process.memoryErr == nil {
			return errors.New("the agy process runs without the memory hook")
		}
		return process.memoryErr
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	if err := agy.WriteMemorySession(process.index, agy.MemorySession{ThreadID: threadID, SessionID: sessionID}); err != nil {
		return err
	}
	r.index, r.sessionID = process.index, sessionID
	return nil
}

// close removes the route's entry once the session's release runs; a
// failure is logged, and the folder goes with the process.
func (r *agyMemoryRoute) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.index == "" {
		return
	}
	if hold := r.app.agyMemoryRouteRemovalForTest; hold != nil {
		hold(r.sessionID)
	}
	if err := agy.RemoveMemorySession(r.index, r.sessionID); err != nil {
		log.Printf("agy: %v", err)
	}
}
