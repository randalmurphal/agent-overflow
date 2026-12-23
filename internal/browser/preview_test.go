package browser

import (
	"agent-overflow/internal/browser/ids"
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/entityid"
)

func TestCarriedViewerUsesPrivateStateAndCannotReadLocalFiles(t *testing.T) {
	m, _ := newDisposeCountingManager(t)
	m.config.AllowOutsideWorkspace = true
	id := ThreadID("viewer:" + entityid.New() + ":" + entityid.CopiedThread(entityid.New()))
	caller, err := ViewerCaller(id)
	if err != nil {
		t.Fatal(err)
	}
	access := m.Bind(caller)
	const address = "https://computer.test:5173/demo?ao_preview=secret&x=1#step"
	m.openViewerPreview = func(_ context.Context, computer string, u *url.URL) (*url.URL, func(), error) {
		if computer != id.viewerComputer() || u.String() != address {
			t.Fatalf("unexpected viewer target for %s", computer)
		}
		u.Scheme, u.Host = "http", "127.0.0.1:52345"
		return u, func() {}, nil
	}
	var leaked atomic.Bool
	m.SetEventSink(func(event CompanionEvent) {
		for _, page := range event.Pages {
			if strings.Contains(page.URL+page.Title, "secret") {
				leaked.Store(true)
			}
		}
	})
	page, err := m.NewCompanionPage(t.Context(), access, address)
	if err != nil || page.URL != "http://127.0.0.1:52345/demo?x=1#step" || leaked.Load() {
		t.Fatalf("preview page %+v, ticket in event %t, err %v", page, leaked.Load(), err)
	}
	m.mu.Lock()
	p, _ := m.livePageLocked(PageID(page.ID))
	m.mu.Unlock()
	for url, want := range map[string]bool{"http://127.0.0.1:52345/app": true, "http://127.0.0.1:52346": true, "https://other.test": true, "file:///etc/hosts": false} {
		if m.pageHooks(p).Allow(url) != want {
			t.Errorf("navigation policy for %s", url)
		}
	}
	name := filepath.Join(t.TempDir(), "local.html")
	if err := os.WriteFile(name, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.OpenFile(t.Context(), access, name, OpenOptions{}); err == nil {
		t.Fatal("opened a local file")
	}
	if err := m.SetJar(t.Context(), access, JarThread, JarSwitchConfirmed); err == nil {
		t.Fatal("switched to a persistent jar")
	}
	mounted, err := m.AttachPane(caller, nil)
	if err != nil {
		t.Fatal(err)
	}
	if mounted.State.Jar != JarPrivate || len(m.RecentAddresses(caller)) != 0 {
		t.Fatalf("viewer state %+v", mounted.State)
	}
	m.DetachPane(MountID(mounted.ID))
	if access.End() == nil || len(m.CompanionState(caller).Pages) != 0 {
		t.Fatal("last mount left the viewer running")
	}
}

func TestUnreachablePreviewDoesNotPresentABlankTab(t *testing.T) {
	m, _ := newDisposeCountingManager(t)
	caller, err := ViewerCaller(ThreadID("viewer:" + entityid.New() + ":" + entityid.New()))
	if err != nil {
		t.Fatal(err)
	}
	unreachable := errors.New("cannot reach the paired computer")
	m.openViewerPreview = func(context.Context, string, *url.URL) (*url.URL, func(), error) {
		return nil, nil, unreachable
	}
	var shown atomic.Bool
	m.SetEventSink(func(event CompanionEvent) {
		if len(event.Pages) != 0 {
			shown.Store(true)
		}
	})
	access := m.Bind(caller)
	for _, host := range []string{"192.168.1.5", "computer.test"} {
		_, err := m.NewCompanionPage(t.Context(), access, "https://"+host+":5173/?ao_preview=ticket")
		if !errors.Is(err, unreachable) || shown.Load() || len(m.CompanionState(caller).Pages) != 0 {
			t.Errorf("failed preview on %s: tab shown = %v, err = %v", host, shown.Load(), err)
		}
	}
}

func TestPreviewTargets(t *testing.T) {
	for address, want := range map[string]PreviewTarget{
		"http://[::1]:8080/a%2Fb?view=x#y":     ServerPreview{8080, "/a%2Fb?view=x#y"},
		"http://127.0.0.2:3000":                ServerPreview{3000, "/"},
		"https://127.example.com:8080/":        (WebsitePreview{Address: "https://127.example.com:8080/", Host: "127.example.com:8080"}),
		"file:///home/user/.evidence/app.html": previewFileURL("file:///home/user/.evidence/app.html"),
		"file:///home/user/.env":               nil, "http://localhost": nil, "https://name:pw@host/": nil,
		"https://host/?ao_preview=old": nil, "javascript:alert(1)": nil,
		"http://127.1/": nil, "http://2130706433": nil, "https://10.1.1.1": nil, "http://lan.local/": nil, "http://100.91.2.1": nil,
		"https://[fd00::1]": nil, "http://0x7f000001/": nil,
	} {
		if got := previewTarget(address); got != want {
			t.Errorf("%s: got %v, want %v", address, got, want)
		}
	}
}

func TestScreenshotSharingRequiresOptIn(t *testing.T) {
	server := NewMCPServer(&fakeController{}, true)
	count := 0
	server.ShareScreenshot = func(id ThreadID, jpeg []byte) (string, error) {
		count++
		if id != "thread" || string(jpeg) != "jpg" {
			t.Errorf("screenshot %s: %q", id, jpeg)
		}
		return ".ao-screenshots/example.jpg", nil
	}
	url := registerTestThread(t, server)
	for _, share := range []bool{false, true} {
		response := postRPC(t, url, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "browser_screenshot", "arguments": map[string]any{"share": share}}})
		content := response["result"].(map[string]any)["content"].([]any)
		if !share && (len(content) != 1 || count != 0) {
			t.Fatal("private screenshot persisted")
		}
		if share && (len(content) != 2 || count != 1 || content[1].(map[string]any)["text"] != "![Screenshot](.ao-screenshots/example.jpg)") {
			t.Fatalf("shared screenshot %v", content)
		}
	}
}

func TestPreviewOfferFollowsExplicitShowAndEndsWithItsTab(t *testing.T) {
	m, _ := newDisposeCountingManager(t)
	a := m.Bind(Caller{ThreadID: "thread", Workspace: t.TempDir()})
	page, err := m.NewCompanionPage(t.Context(), a, "https://example.org/one")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.NewPage(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	var events []PreviewOffer
	m.SetPreviewSink(func(offer PreviewOffer) { events = append(events, offer) })
	show := true
	if _, err = m.Visibility(t.Context(), a, &show, PageID(page.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err = m.NavigateCompanion(t.Context(), a, PageID(page.ID), "https://other.test/two"); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Host != "example.org" {
		t.Fatalf("offers: %+v", events)
	}
	got, err := m.PreviewTarget(t.Context(), a.Caller(), events[0].ID)
	if err != nil || got != (WebsitePreview{Address: "https://example.org/one", Host: "example.org"}) {
		t.Fatalf("preview after navigation: %v %v", got, err)
	}
	if _, err = m.Visibility(t.Context(), a, &show, PageID(page.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err = m.PreviewTarget(t.Context(), a.Caller(), events[0].ID); err == nil {
		t.Fatal("superseded offer redeemed")
	}
	if err = m.ClosePage(t.Context(), a, PageID(page.ID)); err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[1].Host != "other.test" || events[2].ID != "" || events[2].Seq <= events[1].Seq {
		t.Fatalf("offers: %+v", events)
	}
}

func TestViewerTabsBrowseAndKeepThePreview(t *testing.T) {
	m, _ := newDisposeCountingManager(t)
	closed := make(chan struct{})
	m.openViewerPreview = func(context.Context, string, *url.URL) (*url.URL, func(), error) {
		u, err := url.Parse("http://127.0.0.1:51234/report?ao_preview=local")
		return u, func() { close(closed) }, err
	}
	caller, err := ViewerCaller(ThreadID("viewer:" + entityid.New() + ":" + entityid.New()))
	if err != nil {
		t.Fatal(err)
	}
	a := m.Bind(caller)
	page, err := m.NewCompanionPage(t.Context(), a, "https://192.168.1.5:53210/report?ao_preview=remote")
	if err != nil {
		t.Fatal(err)
	}
	if page.URL != "http://127.0.0.1:51234/report" {
		t.Fatalf("unexpected preview address %q", page.URL)
	}
	if err := m.DuplicateCompanionPage(t.Context(), a, PageID(page.ID)); err != nil {
		t.Fatal(err)
	}
	if err := m.CloseCompanionPage(t.Context(), a, PageID(page.ID)); err != nil {
		t.Fatal(err)
	}
	tabs := m.CompanionState(caller).Pages
	if len(tabs) != 1 || tabs[0].URL != page.URL || !tabs[0].PrivatePreview {
		t.Fatalf("remaining tabs: %+v", tabs)
	}
	m.mu.Lock()
	p, _ := m.livePageLocked(PageID(tabs[0].ID))
	m.mu.Unlock()
	// The tab leads anywhere, as in any browser, and Back returns to a preview
	// that is still there.
	if _, err := m.NavigateCompanion(t.Context(), a, p.id, "https://other.test/"); err != nil {
		t.Fatal(err)
	}
	if tab := m.CompanionState(caller).Pages[0]; tab.URL != "https://other.test/" || tab.PrivatePreview {
		t.Fatalf("after a link: %+v", tab)
	}
	if _, err := m.History(t.Context(), a, p.id, "back"); err != nil {
		t.Fatal(err)
	}
	if tab := m.CompanionState(caller).Pages[0]; tab.URL != page.URL || !tab.PrivatePreview {
		t.Fatalf("after going back: %+v", tab)
	}
	m.mu.Lock()
	held := a.tb.viewerOrigins["127.0.0.1:51234"]
	m.mu.Unlock()
	if held == nil {
		t.Fatal("the preview ended when the tab left it")
	}
	select {
	case <-closed:
		t.Fatal("relay closed before duplicate")
	default:
	}
	if err := m.CloseCompanionPage(t.Context(), a, p.id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("last tab left relay running")
	}
}

// A link in another computer's preview opens a new tab, as in any browser, and a
// tab of the preview itself outlives the one that opened it.
func TestViewerPreviewOpensTabs(t *testing.T) {
	m, engine := newAdoptionBrowser(t, downloadsSavedByEngine)
	closed := make(chan struct{})
	m.openViewerPreview = func(context.Context, string, *url.URL) (*url.URL, func(), error) {
		u, err := url.Parse("http://127.0.0.1:51234/report?ao_preview=local")
		return u, func() { close(closed) }, err
	}
	caller, err := ViewerCaller(ThreadID("viewer:" + entityid.New() + ":" + entityid.New()))
	if err != nil {
		t.Fatal(err)
	}
	a := m.Bind(caller)
	page, err := m.NewCompanionPage(t.Context(), a, "https://192.168.1.5:53210/report?ao_preview=remote")
	if err != nil {
		t.Fatal(err)
	}
	opener := driverHandle(m, a, page.ID)
	for handle, address := range map[ids.PageHandle]string{"docs": "https://other.test/docs", "detail": "about:blank"} {
		popup := engine.popup(opener, handle)
		popup.URL = address
		m.popupOpened(popup)
		awaitAdmission(t, m, string(handle))
		if !listed(m, handle) {
			t.Fatalf("the link to %s opened no tab", address)
		}
	}
	m.mu.Lock()
	tabs := a.tb.viewerOrigins["127.0.0.1:51234"].tabs
	m.mu.Unlock()
	if tabs != 3 {
		t.Fatalf("%d tabs hold the preview; want the opener and both it opened", tabs)
	}
	// The opener's script leads its blank tab to the preview.
	detail := listedPage(t, m, "detail")
	if err := detail.driver.Navigate(t.Context(), "http://127.0.0.1:51234/detail"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.readInfo(t.Context(), detail, pageListing{}); err != nil {
		t.Fatal(err)
	}
	for _, tab := range m.CompanionState(caller).Pages {
		if tab.PrivatePreview == (tab.ID == string(listedPage(t, m, "docs").id)) {
			t.Errorf("tab at %s is marked private: %v", tab.URL, tab.PrivatePreview)
		}
	}
	if err := m.CloseCompanionPage(t.Context(), a, listedPage(t, m, "docs").id); err != nil {
		t.Fatal(err)
	}
	if err := m.CloseCompanionPage(t.Context(), a, PageID(page.ID)); err != nil {
		t.Fatal(err)
	}
	if err := m.CloseCompanionPage(t.Context(), a, detail.id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the preview outlived its last tab")
	}
}

// A popup adopted as the last tab of its preview closes either holds the preview
// or finds it gone.
func TestAPreviewEndsAsAPopupTakesIt(t *testing.T) {
	m, _ := newDisposeCountingManager(t)
	tb := &threadBrowser{id: "viewer"}
	for range 3000 {
		closed := make(chan struct{})
		release := m.holdViewerOrigin(tb, &url.URL{Scheme: "http", Host: "127.0.0.1:51234"}, func() { close(closed) })
		popup := newManagedPage(tb, Caller{})
		ctx, end := context.WithCancel(t.Context())
		popup.ctx = ctx
		var racing sync.WaitGroup
		racing.Go(release)
		racing.Go(func() { m.holdPreview(popup, "127.0.0.1:51234") })
		racing.Wait()
		end()
		await(t, closed, "the preview to end")
	}
}
