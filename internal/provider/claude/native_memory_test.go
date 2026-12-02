package claude

import (
	"path"
	"strings"
	"testing"

	"agent-overflow/internal/provider"
)

// NativeMemoryOff sends `autoMemoryEnabled: false` in the inline settings,
// alone or beside the block's other keys, and states the variable that would
// force memory back on in the inline settings' env, which outranks the user's
// settings files and the inherited environment. Without it neither the key
// nor the variable is sent, so the user's own settings decide.
func TestNativeMemoryOffRidesTheInlineSettings(t *testing.T) {
	for name, opts := range map[string]provider.SessionOptions{
		"alone":       {Provider: "claude", Model: "claude-opus-4-7"},
		"beside keys": {Provider: "claude", Model: "claude-opus-4-7", FastMode: true},
	} {
		cfg := ConfigFromOptions(opts)
		cfg.NativeMemoryOff = true
		settings := settingsArg(t, buildArgs(cfg, "", ""))
		if got, ok := settings["autoMemoryEnabled"]; !ok || got != false {
			t.Errorf("%s: autoMemoryEnabled = %v, %v", name, got, ok)
		}
		if env, _ := settings["env"].(map[string]any); env[AutoMemoryOffEnv] != "1" {
			t.Errorf("%s: inline env = %v", name, env)
		}
		cfg.NativeMemoryOff = false
		joined := strings.Join(buildArgs(cfg, "", ""), " ")
		if strings.Contains(joined, "autoMemoryEnabled") || strings.Contains(joined, AutoMemoryOffEnv) {
			t.Errorf("%s: sent autoMemoryEnabled or %s without NativeMemoryOff: %s", name, AutoMemoryOffEnv, joined)
		}
	}
}

// AccessDirs ride the inline settings' permissions, never `--add-dir`,
// which would make each a root Claude Code loads skills and CLAUDE.md from.
func TestAccessDirsRideTheInlinePermissions(t *testing.T) {
	cfg := ConfigFromOptions(provider.SessionOptions{Provider: "claude", Model: "claude-opus-4-7"})
	cfg.AdditionalDirs = []string{"/attachments"}
	cfg.AccessDirs = []string{"/memory/user", "/memory/projects/app"}
	args := buildArgs(cfg, "", "")
	permissions, ok := settingsArg(t, args)["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("no permissions in the inline settings: %q", args)
	}
	if got, _ := permissions["additionalDirectories"].([]any); len(got) != 2 || got[0] != "/memory/user" || got[1] != "/memory/projects/app" {
		t.Fatalf("additionalDirectories = %v", permissions["additionalDirectories"])
	}
	joined := strings.Join(args, "\x00")
	if !strings.Contains(joined, "--add-dir\x00/attachments") || strings.Contains(joined, "--add-dir\x00/memory") {
		t.Fatalf("--add-dir carries the wrong folders: %q", args)
	}
	cfg.AccessDirs = nil
	if _, ok := settingsArg(t, buildArgs(cfg, "", ""))["permissions"]; ok {
		t.Fatal("permissions sent without AccessDirs")
	}

	// ReadFiles emit exact-file Read(//...) allow rules (including paths with
	// spaces, parentheses, and glob metacharacters) and are omitted when Read
	// is disallowed.
	cfg.ReadFiles = []string{
		"/Users/demo/Agent Data (Work)/attachments/src/legacy.png",
		"/Users/demo/dir [1]/a*b?c.png",
	}
	permissions, ok = settingsArg(t, buildArgs(cfg, "", ""))["permissions"].(map[string]any)
	if !ok {
		t.Fatal("missing permissions for ReadFiles")
	}
	gotAllow, _ := permissions["allow"].([]any)
	wantParenRule := `Read(//Users/demo/Agent Data \(Work\)/attachments/src/legacy.png)`
	wantGlobRule := `Read(//Users/demo/dir \\[1\\]/a\\*b\\?c.png)`
	if len(gotAllow) != 2 || gotAllow[0] != wantParenRule || gotAllow[1] != wantGlobRule {
		t.Fatalf("permissions.allow = %#v, want [%q, %q]", gotAllow, wantParenRule, wantGlobRule)
	}
	// Verify Claude Code's two-stage decode (unescapeRuleContent -> gitignore
	// literal match): `[1]` matches `[1]` and does NOT match neighbor `1`.
	unescapeClaudeRule := func(rule string) string {
		if !strings.HasPrefix(rule, "Read(") || !strings.HasSuffix(rule, ")") {
			t.Fatalf("unexpected rule format %q", rule)
		}
		raw := rule[len("Read(") : len(rule)-1]
		raw = strings.ReplaceAll(raw, `\(`, `(`)
		raw = strings.ReplaceAll(raw, `\)`, `)`)
		raw = strings.ReplaceAll(raw, `\\`, `\`)
		return raw
	}
	if got := unescapeClaudeRule(wantParenRule); got != `//Users/demo/Agent Data (Work)/attachments/src/legacy.png` {
		t.Fatalf("unescaped paren rule = %q", got)
	}
	globPattern := strings.TrimPrefix(unescapeClaudeRule(wantGlobRule), "/")
	if globPattern != `/Users/demo/dir \[1\]/a\*b\?c.png` {
		t.Fatalf("unescaped glob pattern = %q", globPattern)
	}
	if ok, err := path.Match(globPattern, "/Users/demo/dir [1]/a*b?c.png"); err != nil || !ok {
		t.Fatalf("escaped glob pattern %q failed to match literal target (ok=%v err=%v)", globPattern, ok, err)
	}
	if ok, err := path.Match(globPattern, "/Users/demo/dir 1/a*b?c.png"); err != nil || ok {
		t.Fatalf("escaped glob pattern %q matched neighbor '1' (ok=%v err=%v)", globPattern, ok, err)
	}
	if ok, err := path.Match(globPattern, "/Users/demo/dir [1]/axbzc.png"); err != nil || ok {
		t.Fatalf("escaped glob pattern %q matched wildcard expansion (ok=%v err=%v)", globPattern, ok, err)
	}

	cfg.DisallowedTools = []string{"Read"}
	if _, ok := settingsArg(t, buildArgs(cfg, "", ""))["permissions"]; ok {
		t.Fatal("Read allow rule emitted even though Read is disallowed")
	}
}
