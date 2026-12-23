package filepreview

import (
	"net/http"
	"net/http/cookiejar"
	"os"
	"testing"
)

// The app's own tabs share one origin per directory, keep every directory open
// until Close, and resolve root-relative and full paths inside it.
func TestTabsServeADirectoryUntilClosed(t *testing.T) {
	workspace := t.TempDir()
	index := writePage(t, workspace, "dist/index.html", "<h1>app</h1>")
	asset := writePage(t, workspace, "assets/app.js", "ok")
	tabs := NewTabs()
	t.Cleanup(tabs.Close)
	first, directory, err := tabs.Open(index, workspace)
	if err != nil || directory != workspace {
		t.Fatalf("Open = %q, %q, %v; want the workspace served", first, directory, err)
	}
	for range maxDirectories + 1 {
		other := t.TempDir()
		if _, _, err := tabs.Open(writePage(t, other, "a.html", ""), other); err != nil {
			t.Fatal(err)
		}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	get := func(client *http.Client, address string) *http.Response {
		t.Helper()
		res, err := client.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	res := get(client, first)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the first directory answered %d after others opened", res.StatusCode)
	}
	origin := "http://" + res.Request.URL.Host
	for _, address := range []string{origin + "/assets/app.js", origin + asset} {
		res := get(client, address)
		if res.StatusCode != http.StatusOK || res.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" {
			t.Errorf("GET %s = %d, policy %q", address, res.StatusCode, res.Header.Get("Cross-Origin-Resource-Policy"))
		}
	}
	// A build deletes its directory and writes it again.
	if err := os.RemoveAll(workspace); err != nil {
		t.Fatal(err)
	}
	writePage(t, workspace, "assets/app.js", "rebuilt")
	if res := get(client, origin+"/assets/app.js"); res.StatusCode != http.StatusOK {
		t.Errorf("a rebuilt directory answered %d", res.StatusCode)
	}
	if res := get(http.DefaultClient, origin+"/assets/app.js"); res.StatusCode == http.StatusOK {
		t.Error("a client with no grant read a file")
	}
	tabs.Close()
	if _, _, err := tabs.Open(index, workspace); err == nil {
		t.Error("opened a file after Close")
	}
}
