package agy

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A hook folder holds its handlers' hooks, read-only on disk; removing it,
// or a sweep of the root, deletes it whole.
func TestHookFolderLifecycle(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "hooks")
	gate, err := ReadOnlyGateHook(filepath.Join(t.TempDir(), "agent overflow"))
	if err != nil {
		t.Fatal(err)
	}
	handlers := []HookHandler{gate}
	first, err := CreateHookFolder(root, handlers)
	if err != nil {
		t.Fatal(err)
	}
	second, err := CreateHookFolder(root, handlers)
	if err != nil {
		t.Fatal(err)
	}
	if first == second || filepath.Dir(first) != root || filepath.Dir(second) != root {
		t.Fatalf("hook folders %q and %q, want two under %q", first, second, root)
	}
	hooksPath := filepath.Join(first, ".agents", "hooks.json")
	hooks, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	want, err := HooksFile(handlers)
	if err != nil {
		t.Fatal(err)
	}
	if string(hooks) != string(want) {
		t.Fatalf("hooks.json = %s, want %s", hooks, want)
	}
	info, err := os.Stat(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Errorf("hooks.json mode %v is writable", info.Mode().Perm())
	}

	if err := RemoveHookFolder(first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("removed hook folder: stat err %v", err)
	}
	if err := RemoveHookFolder(first); err != nil {
		t.Fatalf("removing a gone hook folder: %v", err)
	}
	if err := SweepHookFolders(root); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("after the sweep: entries %v err %v", entries, err)
	}
	if err := SweepHookFolders(filepath.Join(t.TempDir(), "never-made")); err != nil {
		t.Fatalf("sweeping a missing root: %v", err)
	}
}

// A hook folder whose hooks cannot be written, or that would hold no
// handler, is not left behind.
func TestCreateHookFolderLeavesNothingWhenItFails(t *testing.T) {
	t.Parallel()
	gate, err := ReadOnlyGateHook("/opt/ao/agent-overflow")
	if err != nil {
		t.Fatal(err)
	}
	failing := func(string, []byte) error { return errors.New("disk full") }
	for name, tc := range map[string]struct {
		handlers []HookHandler
		write    func(string, []byte) error
	}{
		"write fails": {[]HookHandler{gate}, failing},
		"no handlers": {nil, func(string, []byte) error { t.Error("wrote an empty hooks file"); return nil }},
	} {
		root := filepath.Join(t.TempDir(), "hooks")
		if dir, err := createHookFolder(root, tc.handlers, tc.write); err == nil || dir != "" {
			t.Fatalf("%s: createHookFolder = %q, %v; want a failure", name, dir, err)
		}
		if entries, err := os.ReadDir(root); err != nil && !errors.Is(err, fs.ErrNotExist) || len(entries) != 0 {
			t.Fatalf("%s: after the failure: entries %v err %v", name, entries, err)
		}
	}
}

// Every handler gets its own name in hooks.json. A tool event's handler
// sits in a group under its matcher and any other event's directly in the
// event's list, as agy 1.5.28 reads them: written the other way, agy
// refuses the whole file. A second handler with a taken name, and a
// matcher where it does not belong or missing where it does, are refused.
func TestHooksFileKeysEachHandlerByName(t *testing.T) {
	t.Parallel()
	gate := HookHandler{Name: "!!a", Event: "PreToolUse", Matcher: ".*", Command: "'/x' a", Timeout: 5}
	other := HookHandler{Name: "b", Event: "PreInvocation", Command: "'/x' b", Timeout: 7}
	data, err := HooksFile([]HookHandler{gate, other})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]map[string][]map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc) != 2 || len(doc["!!a"]["PreToolUse"]) != 1 || len(doc["b"]["PreInvocation"]) != 1 {
		t.Fatalf("hooks.json = %s", data)
	}
	group := doc["!!a"]["PreToolUse"][0]
	if group["matcher"] != ".*" || len(group) != 2 {
		t.Fatalf("the tool hook is not a matcher group: %s", data)
	}
	flat := doc["b"]["PreInvocation"][0]
	if flat["type"] != "command" || flat["command"] != "'/x' b" || flat["timeout"] != float64(7) || len(flat) != 3 {
		t.Fatalf("the PreInvocation hook is not a flat handler: %s", data)
	}
	for name, bad := range map[string][]HookHandler{
		"a taken name":               {gate, {Name: "!!a", Event: "PreInvocation"}},
		"a matcher on a flat event":  {{Name: "c", Event: "PreInvocation", Matcher: ".*"}},
		"no matcher on a tool event": {{Name: "c", Event: "PreToolUse"}},
	} {
		if _, err := HooksFile(bad); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
