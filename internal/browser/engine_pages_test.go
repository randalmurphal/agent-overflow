package browser

import (
	"context"
	"slices"
	"testing"
	"time"
)

// A page whose engine reports it closed (for example a popup calling
// window.close()) must still have its driver closed: WebKit's close callbacks
// only notify the host and leave the native view and its clipping container
// mounted until driver.Close tears them down.
func TestEngineClosedPageClosesDriverAndPresentsRemainingTab(t *testing.T) {
	manager, engine, access, firstID, secondID := newPaneHostManager(t)
	firstHandle := paneHandle(manager, access, firstID)
	second := livePage(t, manager, access, secondID)
	secondFake := second.driver.(*fakePage)

	show := true
	if _, err := manager.Visibility(t.Context(), access, &show, PageID(secondID)); err != nil {
		t.Fatalf("visibility: %v", err)
	}
	mount, err := manager.AttachPane(access.Caller(), untiedPane)
	if err != nil {
		t.Fatalf("attach pane: %v", err)
	}
	applied := make(chan string, 8)
	manager.viewportApplied = func(threadID ThreadID) { applied <- string(threadID) }
	rect := PaneRect{X: 10, Y: 20, Width: 800, Height: 600, ViewportWidth: 1920, ViewportHeight: 1080, Visible: true}
	if err := manager.SetPaneRect(MountID(mount.ID), rect); err != nil {
		t.Fatalf("set pane rect: %v", err)
	}
	select {
	case <-applied:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for active tab layout")
	}
	engine.take()

	// The second tab closes itself while the first stays open in the same scope.
	manager.removeClosedPage(secondFake.Handle())

	secondFake.mu.Lock()
	closed := secondFake.closed
	secondFake.mu.Unlock()
	if !closed || secondFake.ctx.Err() == nil {
		t.Fatal("the engine-closed page's driver was not closed")
	}

	// Wait for the newly active first tab to lay out at the pane size and present.
	select {
	case <-applied:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for remaining tab layout")
	}
	if got := activeTab(manager, access); got != firstID {
		t.Fatalf("active tab = %q, want %q", got, firstID)
	}
	calls := engine.take()
	if !slices.Contains(calls, "show:"+firstHandle) {
		t.Fatalf("remaining tab was not presented after engine close; calls = %v", calls)
	}
}

// An engine-reported close cancels an operation holding the page so it gives
// up the page lock and lets driver.Close run.
func TestEngineClosedPageCancelsOperationHoldingThePage(t *testing.T) {
	manager, _, access, firstID, _ := newPaneHostManager(t)
	p := livePage(t, manager, access, firstID)
	fake := p.driver.(*fakePage)
	entered := make(chan struct{})
	fake.mu.Lock()
	fake.navigateHook = func(ctx context.Context, _ string) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	fake.mu.Unlock()

	done := async(func() error {
		_, err := manager.Open(context.Background(), access, "https://example.test/slow", OpenOptions{PageID: PageID(firstID)})
		return err
	})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("navigation never started")
	}

	removed := async(func() struct{} {
		manager.removeClosedPage(fake.Handle())
		return struct{}{}
	})
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("navigation succeeded after engine close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("engine close did not cancel the operation holding the page")
	}
	select {
	case <-removed:
	case <-time.After(2 * time.Second):
		t.Fatal("removeClosedPage did not finish")
	}

	fake.mu.Lock()
	closed := fake.closed
	fake.mu.Unlock()
	if !closed || fake.ctx.Err() == nil {
		t.Fatal("the engine-closed page's driver was not closed")
	}
}
