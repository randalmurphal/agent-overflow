package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The session the app opens in a process's hook folder is told from a
// thread's session by the folder's place and its hooks.json: a workspace
// that holds hooks of its own is a thread's.
func TestHookFolderSessionIsTheAppsHookFolder(t *testing.T) {
	t.Parallel()
	params := func(cwd string) json.RawMessage {
		data, _ := json.Marshal(map[string]any{"cwd": cwd, "mcpServers": []any{}})
		return data
	}
	withHooks := func(dir string) string {
		if err := os.MkdirAll(filepath.Join(dir, ".agents"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".agents", "hooks.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	config := t.TempDir()
	folder := filepath.Join(config, "agy-hooks", "process-123")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if hookFolderSession(params(folder)) {
		t.Fatal("a hook folder without hooks.json is the app's hook folder")
	}
	withHooks(folder)
	if !hookFolderSession(params(folder)) {
		t.Fatal("the app's hook folder is not a hook folder")
	}
	for name, dir := range map[string]string{
		"a workspace with hooks":         withHooks(filepath.Join(t.TempDir(), "repo")),
		"another folder under agy-hooks": withHooks(filepath.Join(config, "agy-hooks", "repo")),
		"a process folder elsewhere":     withHooks(filepath.Join(t.TempDir(), "process-456")),
	} {
		if hookFolderSession(params(dir)) {
			t.Errorf("%s is taken for the app's hook folder", name)
		}
	}
	if hookFolderSession(json.RawMessage(`{"mcpServers":[]}`)) {
		t.Fatal("a session/new without a cwd is a hook folder")
	}
}
