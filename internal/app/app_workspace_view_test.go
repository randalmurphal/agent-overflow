package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"agent-overflow/internal/identity"
)

func TestReadWorkspaceText(t *testing.T) {
	app := identityApp(t)
	root := t.TempDir()
	ref := testWorkspaceRef(t, app, root)
	// A device that reads this checkout, and one with the computer's terminal.
	reader := callFrom(pairSessionWithScopes(t, app, "thumb-reader", []identity.Scope{identity.ScopeFilesRead}).ID, false)
	owner := callFrom(pairSessionWithScopes(t, app, "thumb-owner", identity.Scopes).ID, false)
	file := filepath.Join(root, "file.md")
	outside := filepath.Join(t.TempDir(), "file.md")
	for _, p := range []string{file, outside} {
		if err := os.WriteFile(p, []byte("héllo\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{file, "file.md"} {
		if got, err := app.ReadWorkspaceText(reader, ref, p); err != nil || got != "héllo\n" {
			t.Errorf("read %s: %q %v", p, got, err)
		}
	}
	alias := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	viaAlias := ref
	viaAlias.WorkspacePath = alias
	if got, err := app.ReadWorkspaceText(reader, viaAlias, filepath.Join(alias, "file.md")); err != nil || got != "héllo\n" {
		t.Errorf("aliased workspace: %q, %v", got, err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{outside, "link", "../file.md", "."} {
		if _, err := app.ReadWorkspaceText(reader, ref, p); err == nil {
			t.Errorf("accepted %s", p)
		}
	}
	for _, p := range []string{file, "file.md", outside, "link"} {
		if got, err := app.ReadWorkspaceText(owner, ref, p); err != nil || got != "héllo\n" {
			t.Errorf("read %s with the computer's terminal: %q %v", p, got, err)
		}
	}
	if _, err := app.ReadWorkspaceText(owner, ref, filepath.Dir(outside)); err == nil {
		t.Error("read a folder")
	}
	for _, data := range [][]byte{{0xff}, {0}, bytes.Repeat([]byte("x"), (2<<20)+1)} {
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := app.ReadWorkspaceText(reader, ref, file); err == nil {
			t.Errorf("accepted %d bytes", len(data))
		}
	}
	ref.WorkspacePath = filepath.Dir(outside)
	if _, err := app.ReadWorkspaceText(reader, ref, outside); err == nil {
		t.Error("accepted forged checkout")
	}
}

func TestDesktopDownload(t *testing.T) {
	app, base := attachmentTransportApp(t)
	if !app.downloadsIsolated {
		t.Fatal("test must use isolated downloads")
	}
	dir, err := DesktopDownloads(app).Directory()
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("desktop bytes")
	put := func(url string, data []byte, status int) string {
		req, err := http.NewRequest(http.MethodPut, base+url, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer closeChecked(t, "upload response", resp.Body)
		if resp.StatusCode != status {
			t.Fatalf("status %d, want %d", resp.StatusCode, status)
		}
		if status != http.StatusOK {
			return ""
		}
		var path string
		if err := json.NewDecoder(resp.Body).Decode(&path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, name := range []string{"pic.png", "pic (2).png"} {
		url, err := app.MintDesktopDownloadTicket(t.Context(), "../pic.png", "image/png", int64(len(payload)))
		if err != nil {
			t.Fatal(err)
		}
		got := put(url, payload, http.StatusOK)
		if got != filepath.Join(dir, name) {
			t.Fatalf("wrote %q", got)
		}
		data, err := os.ReadFile(got)
		if err != nil || !bytes.Equal(data, payload) {
			t.Fatalf("read %q: %v", data, err)
		}
		put(url, payload, http.StatusNotFound)
	}
	server := app.transportServer.Load()
	if _, err := server.MintAttachmentUploadTicket("", "file", "", 1); err == nil {
		t.Error("ordinary attachment ticket could select Downloads")
	}
	if _, err := server.MintDesktopDownloadTicket("file", "", 257<<20); err == nil {
		t.Error("accepted oversized download")
	}
}
