package browser

import (
	"context"
	"fmt"
	"slices"
	"time"

	"agent-overflow/internal/browser/cdporder"
	"agent-overflow/internal/browser/ids"
	"agent-overflow/internal/workgroup"

	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// ensureBrowser establishes (once) the CDP browser connection through the
// tunnel.
//
// Bounded on its own clock rather than the caller's: two tool calls can
// race here, and the first one's cancellation must not abort the
// connection the second is about to share. Interrupt cancels it for
// shutdown.
func (e *hostedEngine) ensureBrowser() (context.Context, error) {
	if browserCtx, ok := e.browser(); ok {
		return browserCtx, nil
	}
	e.attachMu.Lock()
	defer e.attachMu.Unlock()
	if browserCtx, ok := e.browser(); ok {
		return browserCtx, nil
	}
	// A connection browser() refused has ended. Its pages are claimed before
	// a replacement is published, whether or not its watcher has run; the
	// report runs on its own goroutine, as the Manager's teardown it starts
	// must not wait on this attach.
	e.mu.Lock()
	lost := e.browserCtx
	var pages []ids.PageHandle
	if lost != nil {
		pages = e.claimLostLocked(lost)
	}
	lostWork := e.work
	e.mu.Unlock()
	if len(pages) > 0 {
		lostWork.Go(func() { e.reportLost(pages) })
	}

	attachCtx, attachCancel := context.WithTimeout(e.ctx, e.attachTimeout)
	e.mu.Lock()
	e.attachCancel = attachCancel
	e.mu.Unlock()
	defer func() {
		attachCancel()
		e.mu.Lock()
		e.attachCancel = nil
		e.mu.Unlock()
	}()

	wsURL, err := e.relay.BrowserWebSocketURL(attachCtx)
	if err != nil {
		return nil, fmt.Errorf("browser: reach the pane CDP endpoint: %w", err)
	}
	// NoModifyURL: the URL was already rewritten onto the relay listener,
	// and chromedp's own /json/version probe would re-read the Windows-side
	// address and dial it.
	allocCtx, allocCancel := cdporder.NewAllocator(e.ctx, wsURL)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx, chromedp.WithErrorf(func(format string, args ...any) {
		e.logf("browser: chromedp: "+format, args...)
	}))
	// The dial must NOT go through chromedp.Do, because WebView2 answers
	// its Target.createTarget with `-32000 no browser is open`: a WebView2
	// target exists only as a launcher-created controller (WebView2 has no
	// /json/new). dialCDPBrowser (cdp_page.go) is that
	// target-less dial, shared with the headless engine, and it is also the
	// only sender of the target discovery the targetDestroyed backstop
	// reads.
	//
	// chromedp bounds none of this: a launcher that never answers would park
	// the dial forever. So the wait is ours, on attachCtx, and a timeout
	// tears the connection down rather than leaving a half-built browser
	// behind.
	targets := e.newTargets()
	e.mu.Lock()
	work := e.work
	e.mu.Unlock()
	attached := make(chan error, 1)
	work.Go(func() {
		err := dialCDPBrowser(browserCtx, func() error { return e.subscribe(browserCtx, targets, work) })
		if err == nil {
			err = enableBrowserPolicy(browserCtx)
		}
		attached <- err
	})
	select {
	case err := <-attached:
		if err != nil {
			browserCancel()
			allocCancel()
			return nil, fmt.Errorf("browser: attach to the pane browser: %w", err)
		}
	case <-attachCtx.Done():
		browserCancel()
		allocCancel()
		return nil, fmt.Errorf("browser: attach to the pane browser: %w", attachCtx.Err())
	}
	e.mu.Lock()
	e.browserCtx, e.browserCancel, e.allocCancel = browserCtx, browserCancel, allocCancel
	e.targets = targets
	watchWork := e.work
	e.mu.Unlock()
	watchWork.Go(func() { e.watchBrowser(browserCtx) })
	return browserCtx, nil
}

// newTargets makes a connection's record of its targets, numbering info
// changes across connections, since a page outlives none but its number
// must still rise past the last connection's.
func (e *hostedEngine) newTargets() *cdpTargets {
	return newCDPTargets(func() uint64 { return e.infoOrder.Add(1) })
}

// connectionLostReason is the crash reason of a page whose CDP connection
// through the relay ended without Stop ending it.
const connectionLostReason = "connection to the pane browser lost"

// watchBrowser retires a browser connection that ended on its own (the
// launcher, its relay or WebView2's browser process went): every page's CDP
// session went with it, so each page bound to it is reported crashed, its
// tab stays failed at its address, and its Reload or a tool call creates the
// page again on a new connection. An attach that finds the connection ended
// first claims those pages itself (ensureBrowser), and Stop forgets every
// page first; either leaves this nothing to report.
func (e *hostedEngine) watchBrowser(browserCtx context.Context) {
	<-browserCtx.Done()
	if e.connectionEnded != nil {
		e.connectionEnded()
	}
	e.mu.Lock()
	pages := e.claimLostLocked(browserCtx)
	e.mu.Unlock()
	e.reportLost(pages)
}

// claimLostLocked retires conn, a browser connection that has ended: it
// drops conn as the engine's connection if it still is, and takes the pages
// bound to it, which only this claim reports, so each is reported once
// whichever of the watcher and the next attach claims first, and a page of
// another connection never is. The caller holds e.mu and reports the pages
// (reportLost).
func (e *hostedEngine) claimLostLocked(conn context.Context) []ids.PageHandle {
	if e.browserCtx == conn {
		// The allocator is cancelled nowhere else.
		e.allocCancel()
		e.browserCtx, e.browserCancel, e.allocCancel = nil, nil, nil
		// Its targets went with it.
		e.targets = e.newTargets()
	}
	var pages []ids.PageHandle
	for pageID, pageConn := range e.pageConn {
		if pageConn == conn {
			pages = append(pages, pageID)
			delete(e.pageConn, pageID)
		}
	}
	slices.Sort(pages)
	return pages
}

// reportLost reports pages, claimed from a lost connection, crashed, each
// after the reports already accepted for it (acceptCrash).
func (e *hostedEngine) reportLost(pages []ids.PageHandle) {
	for _, pageID := range pages {
		e.acceptCrash(pageID, connectionLostReason)
	}
}

func (e *hostedEngine) browser() (context.Context, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.browserCtx == nil || e.browserCtx.Err() != nil {
		return nil, false
	}
	return e.browserCtx, true
}

// subscribe connects the browser-level CDP events of browserCtx to the seam.
// Target ids are the engine's private business, so every event is re-keyed
// onto the page id the Manager knows; an event for a target this engine did
// not create is dropped rather than reported under a handle nobody owns.
//
// Lifecycle is the launcher's to report (`closed` / `process-failed`), and
// targetDestroyed is the backstop for a controller that dies without one.
// A popup is the launcher's to report too (hosted_popups.go); the target
// events only name its opener, for the browser-wide navigation policy,
// whose paused requests this connection answers.
func (e *hostedEngine) subscribe(browserCtx context.Context, targets *cdpTargets, work *workgroup.Group) error {
	// The first subscription connects the browser (dialCDPBrowser), so the
	// session is read after it.
	if err := onBrowserEvent(browserCtx, work, target.TargetCreated, e.logf, func(event target.EventTargetCreated) {
		if event.TargetInfo != nil {
			targets.created(event.TargetInfo, nil)
		}
	}); err != nil {
		return err
	}
	session := chromedp.FromContext(browserCtx).Browser
	if err := onBrowserEvent(browserCtx, work, fetch.RequestPaused, e.logf, func(event fetch.EventRequestPaused) {
		frame := frameID(event.FrameID)
		answerPausedRequest(browserCtx, work, session, event, func(rawURL string) bool {
			return awaitRequestOwner(browserCtx, e.ownerWait, func() (bool, bool) { return e.allowRequest(targets, frame, rawURL) }, e.logf)
		})
	}); err != nil {
		return err
	}
	if err := onBrowserEvent(browserCtx, work, target.TargetDestroyed, e.logf, func(event target.EventTargetDestroyed) {
		e.targetDestroyed(targets, event)
	}); err != nil {
		return err
	}
	if err := onBrowserEvent(browserCtx, work, target.TargetCrashed, e.logf, e.targetCrashed); err != nil {
		return err
	}
	return onBrowserEvent(browserCtx, work, target.TargetInfoChanged, e.logf, func(event target.EventTargetInfoChanged) {
		e.targetInfoChanged(targets, event)
	})
}

// targetCrashed reports a page whose renderer died. The launcher's
// process-failed report says the same for the controller; whichever the
// Manager handles first turns the tab into a crashed one, and the other then
// finds no live page. It runs after the page's reports already accepted
// (acceptCrash), so it overtakes no download's end.
func (e *hostedEngine) targetCrashed(event target.EventTargetCrashed) {
	if pageID, ok := e.pageForTarget(event.TargetID); ok {
		e.acceptCrash(pageID, cdpCrashReason(event))
	}
}

func (e *hostedEngine) targetDestroyed(targets *cdpTargets, event target.EventTargetDestroyed) {
	targets.destroyed(event.TargetID, nil)
	if pageID, ok := e.pageForTarget(event.TargetID); ok {
		e.awaitLauncherClose(pageID)
	}
}

// awaitLauncherClose leaves a page whose target went to the launcher's
// close, which follows the ends of the page's downloads in the launcher's
// ordered reports, so none of those ends is overtaken. Past
// closeFallback the engine accepts the close itself (acceptClose), which
// retires the page on its lane, after its reports already accepted and
// never on the goroutine reading target events: retirePage ends in the
// Manager's teardown.
func (e *hostedEngine) awaitLauncherClose(pageID ids.PageHandle) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, waiting := e.closeFallbacks[pageID]; waiting {
		return
	}
	wait := e.closeFallback
	e.closeFallbacks[pageID] = time.AfterFunc(wait, func() {
		e.logf("browser: pane page %s lost its target and the launcher reported no close within %v", pageID, wait)
		e.acceptClose(pageID)
	})
}

// endCloseFallbackLocked ends the wait for pageID's close, which has come
// or is no longer needed. The caller holds e.mu.
func (e *hostedEngine) endCloseFallbackLocked(pageID ids.PageHandle) {
	if timer, waiting := e.closeFallbacks[pageID]; waiting {
		timer.Stop()
		delete(e.closeFallbacks, pageID)
	}
}

// targetInfoChanged delivers a page's info change, or holds the change of a
// target no page answers to yet (a page being created before it is bound,
// or a popup before the launcher's report of it), which the page takes as
// it is bound or reported (takeTargetInfo).
func (e *hostedEngine) targetInfoChanged(targets *cdpTargets, event target.EventTargetInfoChanged) {
	info := event.TargetInfo
	if info == nil || info.Type != "page" {
		return
	}
	var pageID ids.PageHandle
	order, ok := targets.changed(info, func() bool {
		var found bool
		pageID, found = e.pageForTarget(info.TargetID)
		return found
	})
	if ok {
		e.events.PageInfoChanged(pageID, info.URL, info.Title, order)
	}
}

// takeTargetInfo delivers the info held for targetID to pageID, a page that
// has just come to answer to it.
func (e *hostedEngine) takeTargetInfo(pageID ids.PageHandle, targetID target.ID) {
	if info, order, ok := e.currentTargets().takeHeld(targetID); ok {
		e.events.PageInfoChanged(pageID, info.URL, info.Title, order)
	}
}

// currentTargets answers the current connection's record of its targets.
func (e *hostedEngine) currentTargets() *cdpTargets {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.targets
}
