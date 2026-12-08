package browser

import (
	"context"
	"fmt"
	"log"
	"sync"
	"sync/atomic"

	"agent-overflow/internal/browser/ids"
)

// headlessRetryEngine is the engine of a serve boot that asked for headless
// Chromium and found none. It refuses exactly as unavailableEngine does until
// a person asks this computer to refresh its installed tools and Chromium is
// found then (Manager.RetryUnavailableEngine); from that point it hands every
// call to the headless engine made by that retry.
//
// Nothing moves across the swap. While no engine was found, every Start and
// NewProfile refused, so no profile, page or process exists to carry over.
// The headless engine implements none of the optional engine capabilities
// (paneHost, engineFileURL and the rest), so forwarding the base interface
// loses nothing; TestHeadlessEngineHasNoOptionalCapabilities holds that.
type headlessRetryEngine struct {
	ctx       context.Context
	configDir string
	events    engineEvents
	// mu serializes retries, so two refreshes cannot both build an engine.
	mu   sync.Mutex
	live atomic.Pointer[headlessEngine]
}

func (e *headlessRetryEngine) current() browserEngine {
	if live := e.live.Load(); live != nil {
		return live
	}
	return unavailableEngine{}
}

func (e *headlessRetryEngine) available() bool { return e.live.Load() != nil }

// retry looks for Chromium again with opts unless an earlier retry found it.
// It reports whether it looked; the error is why the browser is still
// unavailable. It starts no process.
func (e *headlessRetryEngine) retry(opts HeadlessChromiumOptions) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.live.Load() != nil {
		return false, nil
	}
	engine, err := newHeadlessChromiumEngine(e.ctx, e.configDir, opts, e.events)
	if err != nil {
		return true, err
	}
	e.live.Store(engine)
	log.Printf("browser tools on: found Chromium at %s", engine.binary)
	return true, nil
}

func (e *headlessRetryEngine) Start(ctx context.Context) error { return e.current().Start(ctx) }
func (e *headlessRetryEngine) Running() bool                   { return e.current().Running() }
func (e *headlessRetryEngine) Interrupt()                      { e.current().Interrupt() }
func (e *headlessRetryEngine) Stop()                           { e.current().Stop() }
func (e *headlessRetryEngine) DiscardPage(ctx context.Context, handle ids.PageHandle) error {
	return e.current().DiscardPage(ctx, handle)
}
func (e *headlessRetryEngine) DownloadSaving() downloadSaving { return e.current().DownloadSaving() }
func (e *headlessRetryEngine) NewProfile(ctx context.Context, opts profileOptions) (engineProfile, error) {
	return e.current().NewProfile(ctx, opts)
}

// RetryUnavailableEngine looks for Chromium again on a serve host whose boot
// found none, so a browser installed after boot can serve browser tools
// without a restart. opts carries the current browserChromiumPath and the
// reaper. It reports whether it looked: a desktop, a remote client, a test
// fake and a serve host whose engine already exists answer false and change
// nothing. The error says why the browser is still unavailable.
func (m *Manager) RetryUnavailableEngine(opts HeadlessChromiumOptions) (bool, error) {
	waiting, ok := m.engine.(*headlessRetryEngine)
	if !ok {
		return false, nil
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return false, fmt.Errorf("browser: manager closed")
	}
	return waiting.retry(opts)
}

var _ browserEngine = (*headlessRetryEngine)(nil)
