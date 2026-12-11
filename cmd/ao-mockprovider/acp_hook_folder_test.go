package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The session the app opens in a process's hook folder is told from a
// thread's session by the folder's hooks.json alone.
func TestHookFolderSessionNeedsTheHooksFile(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	params := func(cwd string) json.RawMessage {
		data, _ := json.Marshal(map[string]any{"cwd": cwd, "mcpServers": []any{}})
		return data
	}
	if hookFolderSession(params(folder)) {
		t.Fatal("a folder without hooks.json is a hook folder")
	}
	if err := os.MkdirAll(filepath.Join(folder, ".agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, ".agents", "hooks.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hookFolderSession(params(folder)) {
		t.Fatal("a folder with hooks.json is not a hook folder")
	}
	if hookFolderSession(json.RawMessage(`{"mcpServers":[]}`)) {
		t.Fatal("a session/new without a cwd is a hook folder")
	}
}
