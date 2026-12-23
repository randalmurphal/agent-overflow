//go:build (linux && cgo && !gtk3 && !android && !server && !nogui) || (darwin && cgo && !ios && !server && !nogui)

package browser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/filepreview"
	"agent-overflow/internal/testutil/waitfor"
)

// smokeServedTab is app.servedTab for a run with no app.
type smokeServedTab struct{ *filepreview.Tab }

func (t smokeServedTab) Same(other ServedPage) bool {
	tab, ok := other.(smokeServedTab)
	return ok && t.Tab.Same(tab.Tab)
}

// TestNativeEngineRealFiles opens files in this platform's WebKit as
// TestHeadlessChromiumRealBuiltPage and TestHeadlessChromiumRealNavigationPolicy
// do in Chromium: a built app from the workspace, for the person and for an
// agent, and a page of the person's outside it that uses files in other folders.
func TestNativeEngineRealFiles(t *testing.T) {
	window := smokeWindow(t)
	manager := NewManager(t.TempDir(), Config{Enabled: true}, ManagerOptions{
		NativeWindow: window.NativeWindow,
		ServePage: func(file, workspace, site string) (ServedPage, error) {
			tab, err := filepreview.OpenTab(file, workspace, site)
			if tab == nil || err != nil {
				return nil, err
			}
			return smokeServedTab{tab}, nil
		},
	})
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	workspace := resolvedTempDir(t)
	access := manager.Bind(Caller{ThreadID: "native-smoke-files", Workspace: workspace})
	person := func(t *testing.T, file string) string {
		t.Helper()
		tab, err := manager.NewPage(ctx, access)
		if err != nil {
			t.Fatal(err)
		}
		if tab, err = manager.NavigateCompanion(ctx, access, PageID(tab.ID), file); err != nil || tab.URL != smokeFileURL(file) {
			t.Fatalf("the person's open shows %q, %v", tab.URL, err)
		}
		return tab.ID
	}
	agent := func(t *testing.T, file string) string {
		t.Helper()
		tab, err := manager.OpenFile(ctx, access, file, OpenOptions{})
		if err != nil || tab.URL != smokeFileURL(file) {
			t.Fatalf("an agent's open shows %q, %v", tab.URL, err)
		}
		return tab.ID
	}
	eval := func(t *testing.T, id, code string) string {
		t.Helper()
		value, _, err := manager.Evaluate(ctx, access, PageID(id), code, nil)
		if err != nil {
			t.Fatalf("evaluate %s: %v", code, err)
		}
		return fmt.Sprint(value)
	}
	shows := func(t *testing.T, id, want string) {
		t.Helper()
		waitfor.Until(t, "the page to show "+want, func() bool {
			text, _, err := manager.Evaluate(ctx, access, PageID(id), `document.body ? document.body.textContent : ""`, nil)
			if err != nil && !errors.Is(err, errDocumentReplaced) {
				t.Fatalf("read the page: %v", err)
			}
			return strings.Contains(fmt.Sprint(text), want)
		})
	}

	t.Run("a built app", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Join(workspace, "dist", "assets"), 0o700); err != nil {
			t.Fatal(err)
		}
		dist := filepath.Join(workspace, "dist")
		index := writeSmokeFile(t, dist, "index.html", `<!doctype html><title>built</title><script type="module" crossorigin src="/assets/app.js"></script><body>`)
		writeSmokeFile(t, filepath.Join(dist, "assets"), "app.js", `document.body.textContent = "ran " + (await (await fetch("/data.json")).json()).ok`)
		writeSmokeFile(t, dist, "data.json", `{"ok":"yes"}`)
		second := writeSmokeFile(t, dist, "second.html", `<!doctype html><title>second</title><body>second page`)
		for who, open := range map[string]func(*testing.T, string) string{"person": person, "agent": agent} {
			t.Run(who, func(t *testing.T) {
				id := open(t, index)
				shows(t, id, "ran yes")
				if _, err := manager.History(ctx, access, PageID(id), "reload"); err != nil {
					t.Fatal(err)
				}
				shows(t, id, "ran yes")
				if _, err := manager.NavigateCompanion(ctx, access, PageID(id), second); err != nil {
					t.Fatal(err)
				}
				shows(t, id, "second page")
				if _, err := manager.History(ctx, access, PageID(id), "back"); err != nil {
					t.Fatal(err)
				}
				shows(t, id, "ran yes")
			})
		}
	})

	// A script still running as its page goes to another document ends then, not
	// at the operation's timeout.
	t.Run("a script its page leaves", func(t *testing.T) {
		next := writeSmokeFile(t, workspace, "next.html", `<body>next page</body>`)
		id := agent(t, writeSmokeFile(t, workspace, "first.html", `<body>first page</body>`))
		began := time.Now()
		_, _, err := manager.Evaluate(ctx, access, PageID(id), fmt.Sprintf(
			`new Promise((done) => { setTimeout(() => { location.href = %q }, 200); setTimeout(done, 20000) })`, smokeFileURL(next)), nil)
		if !errors.Is(err, errDocumentReplaced) || time.Since(began) > 10*time.Second {
			t.Errorf("the script = %v after %v", err, time.Since(began))
		}
		shows(t, id, "next page")
	})

	t.Run("a page of the person's outside the workspace", func(t *testing.T) {
		outside, other := resolvedTempDir(t), resolvedTempDir(t)
		writeSmokeFile(t, other, "s.js", `got.push("script")`)
		writeSmokeFile(t, other, "s.css", `body { color: rgb(1, 2, 3) }`)
		picture := writeSmokeFile(t, other, "img.svg", `<svg xmlns="http://www.w3.org/2000/svg" width="4" height="4"/>`)
		linked := smokeFileURL(writeSmokeFile(t, other, "linked.html", `<body>linked page</body>`))
		again := smokeFileURL(writeSmokeFile(t, outside, "again.html", `<body>second folder</body>`))
		id := person(t, writeSmokeFile(t, outside, "mine.html", fmt.Sprintf(
			`<!doctype html><title>mine</title><script>window.got = []</script><link rel="stylesheet" href=%q><body><script src=%q></script><img src=%q onload="got.push('img')"><a id="link" href=%q>go</a>
			<script>fetch(%q).then(() => got.push("read"), () => got.push("kept"))</script>`,
			relativeTo(t, outside, filepath.Join(other, "s.css")), relativeTo(t, outside, filepath.Join(other, "s.js")), smokeFileURL(picture), linked, linked)))
		var got string
		const want = `["img","kept","script"] rgb(1, 2, 3)`
		for end := time.Now().Add(10 * time.Second); got != want && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			got = eval(t, id, `JSON.stringify(got.slice().sort()) + " " + getComputedStyle(document.body).color`)
		}
		if got != want {
			t.Errorf("the page used %s, want %s", got, want)
		}

		before := smokePopups(ctx, t, manager, access, id)
		eval(t, id, `String(window.open(document.getElementById("link").href))`)
		var popup string
		waitfor.Until(t, "the window it opened", func() bool {
			for _, open := range smokePopups(ctx, t, manager, access, id) {
				if !strings.Contains(strings.Join(before, " "), open) {
					popup = open
				}
			}
			return popup != ""
		})
		shows(t, popup, "linked page")
		eval(t, popup, fmt.Sprintf(`location.href = %q`, again))
		shows(t, popup, "second folder")
		eval(t, id, `document.getElementById("link").click()`)
		shows(t, id, "linked page")
	})
}
