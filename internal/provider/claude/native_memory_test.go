package claude

import (
	"regexp"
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
		"/Users/demo/Data?/legacy.png",
	}
	permissions, ok = settingsArg(t, buildArgs(cfg, "", ""))["permissions"].(map[string]any)
	if !ok {
		t.Fatal("missing permissions for ReadFiles")
	}
	gotAllow, _ := permissions["allow"].([]any)
	wantParenRule := `Read(//Users/demo/Agent Data \(Work\)/attachments/src/legacy.png)`
	wantGlobRule := `Read(//Users/demo/dir \\[1\\]/a\\x2ab\\x3fc.png)`
	wantQMarkRule := `Read(//Users/demo/Data\\x3f/legacy.png)`
	if len(gotAllow) != 3 || gotAllow[0] != wantParenRule || gotAllow[1] != wantGlobRule || gotAllow[2] != wantQMarkRule {
		t.Fatalf("permissions.allow = %#v, want [%q, %q, %q]", gotAllow, wantParenRule, wantGlobRule, wantQMarkRule)
	}

	cfg.DisallowedTools = []string{"Read"}
	if _, ok := settingsArg(t, buildArgs(cfg, "", ""))["permissions"]; ok {
		t.Fatal("Read allow rule emitted even though Read is disallowed")
	}
}

// TestExactReadRuleMatchesClaudeIgnore7Semantics verifies exactReadRule against
// Claude Code's two-stage decode (permissionRuleParser.ts unescapeRuleContent ->
// filesystem.ts patternWithRoot -> ignore@7.0.5 REPLACERS). In particular,
// ignore@7.0.5 compiles every `?` via `/(?!\\)\?/g` (negative lookahead, NOT
// lookbehind), so naive `\?` or `[?]` fails to match a literal `?`.
func TestExactReadRuleMatchesClaudeIgnore7Semantics(t *testing.T) {
	// Sanity-check the oracle reproduces ignore@7.0.5's `?` quirk: naive `\?`
	// and `[?]` do NOT match literal `?`.
	if compileIgnore7Pattern(t, `/Data\?/legacy.png`).MatchString("Data?/legacy.png") {
		t.Fatal("oracle failed to reproduce ignore@7.0.5 rejecting \\?")
	}
	if compileIgnore7Pattern(t, `/Data[?]/legacy.png`).MatchString("Data?/legacy.png") {
		t.Fatal("oracle failed to reproduce ignore@7.0.5 rejecting [?]")
	}

	cases := []struct {
		name      string
		target    string
		neighbors []string
	}{
		{
			name:   "spaces and parentheses",
			target: "/Users/demo/Agent Data (Work)/attachments/src/legacy.png",
			neighbors: []string{
				"/Users/demo/Agent Data Work/attachments/src/legacy.png",
				"/Users/demo/Agent Data (Work)/attachments/src/other.png",
			},
		},
		{
			name:   "brackets star and question mark",
			target: "/Users/demo/dir [1]/a*b?c.png",
			neighbors: []string{
				"/Users/demo/dir 1/a*b?c.png",
				"/Users/demo/dir [1]/axb?c.png",
				"/Users/demo/dir [1]/a*bxc.png",
			},
		},
		{
			name:   "question mark in dir name",
			target: "/Users/demo/Data?/legacy.png",
			neighbors: []string{
				"/Users/demo/DataX/legacy.png",
				"/Users/demo/Data/legacy.png",
				"/Users/demo/Datax3f/legacy.png",
			},
		},
		{
			name:   "globstar and trailing star",
			target: "/Users/demo/a/**/b/trailing*",
			neighbors: []string{
				"/Users/demo/a/b/trailing*",
				"/Users/demo/a/x/b/trailing*",
				"/Users/demo/a/**/b/trailingx",
			},
		},
		{
			name:   "backslash hash bang and regex metachars",
			target: `/Users/demo/a\b/c[0-9]/#hash/!bang/g$h+i|j{k}^l.png`,
			neighbors: []string{
				`/Users/demo/ab/c[0-9]/#hash/!bang/g$h+i|j{k}^l.png`,
				`/Users/demo/a\b/c5/#hash/!bang/g$h+i|j{k}^l.png`,
			},
		},
		{
			name:   "trailing space",
			target: "/Users/demo/dir/file.png ",
			neighbors: []string{
				"/Users/demo/dir/file.png",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule, ok := exactReadRule(tc.target)
			if !ok {
				t.Fatalf("exactReadRule(%q) = false", tc.target)
			}
			// Stage 1: Claude Code permissionRuleValueFromString + unescapeRuleContent.
			decoded := decodeClaudeReadRule(t, rule)
			if !strings.HasPrefix(decoded, "//") {
				t.Fatalf("decoded rule %q missing // root anchor", decoded)
			}
			// Stage 2: patternWithRoot strips one leading slash for POSIX root `/`.
			relPattern := decoded[1:]
			re := compileIgnore7Pattern(t, relPattern)

			targetRel := strings.TrimPrefix(tc.target, "/")
			if !re.MatchString(targetRel) {
				t.Fatalf("rule %q (pattern %q, regex %q) failed to match target %q", rule, relPattern, re.String(), targetRel)
			}
			for _, neighbor := range tc.neighbors {
				neighborRel := strings.TrimPrefix(neighbor, "/")
				if re.MatchString(neighborRel) {
					t.Fatalf("rule %q (pattern %q, regex %q) over-matched neighbor %q", rule, relPattern, re.String(), neighborRel)
				}
			}
		})
	}
}

// decodeClaudeReadRule mirrors Claude Code's permissionRuleValueFromString +
// unescapeRuleContent (src/utils/permissions/permissionRuleParser.ts).
func decodeClaudeReadRule(t *testing.T, rule string) string {
	t.Helper()
	if !strings.HasPrefix(rule, "Read(") || !strings.HasSuffix(rule, ")") {
		t.Fatalf("malformed Read rule %q", rule)
	}
	// Verify closing paren is unescaped (preceded by an even number of backslashes).
	slashes := 0
	for i := len(rule) - 2; i >= 0 && rule[i] == '\\'; i-- {
		slashes++
	}
	if slashes%2 == 1 {
		t.Fatalf("closing paren in %q is escaped", rule)
	}
	raw := rule[len("Read(") : len(rule)-1]
	// Reverse order of escapeRuleContent: parens first, then backslashes.
	raw = strings.ReplaceAll(raw, `\(`, `(`)
	raw = strings.ReplaceAll(raw, `\)`, `)`)
	raw = strings.ReplaceAll(raw, `\\`, `\`)
	return raw
}

// compileIgnore7Pattern faithfully mirrors ignore@7.0.5's REPLACERS pipeline
// (index.js lines 76-290) for leading-`/` root-anchored patterns, including
// `ignore()`'s default case-insensitive matching (`(?i)`). Legacy flat
// attachment filenames are generated lowercase UUIDs (`<uuid>.<ext>`), so
// case-only sibling collisions do not occur in `<root>/<ancestor>/`.
func compileIgnore7Pattern(t *testing.T, pattern string) *regexp.Regexp {
	t.Helper()
	s := pattern
	// Trailing spaces ignored unless backslash-escaped (`\ `).
	s = regexp.MustCompile(`((?:\\\\)*?)(\\?\s+)$`).ReplaceAllStringFunc(s, func(m string) string {
		sub := regexp.MustCompile(`((?:\\\\)*?)(\\?\s+)$`).FindStringSubmatch(m)
		if strings.HasPrefix(sub[2], `\`) {
			return sub[1] + " "
		}
		return sub[1]
	})
	// `(\ )` -> ` `
	s = regexp.MustCompile(`(\\+?)\s`).ReplaceAllStringFunc(s, func(m string) string {
		slashes := m[:len(m)-1]
		return slashes[:len(slashes)-len(slashes)%2] + " "
	})
	// Step 4: escape regex metacharacters `[\\$.|*+(){^]`.
	s = regexp.MustCompile(`[\\$.|*+(){^]`).ReplaceAllString(s, `\$0`)
	// Step 5: ignore@7.0.5 `/(?!\\)\?/g` replaces EVERY `?` with `[^/]`.
	s = strings.ReplaceAll(s, "?", "[^/]")
	// Step 6: leading `/` -> `^`.
	s = strings.TrimPrefix(s, "/")
	// Step 12: unescape `\\\\\\` before `[$.|*+(){^]` -> `\`.
	s = regexp.MustCompile(`\\\\\\([$.|*+(){^])`).ReplaceAllString(s, `\$1`)
	// Step 13: `\\\\` -> `\`.
	s = strings.ReplaceAll(s, `\\`, `\`)
	// Step 14: range notation `(\\)?\[([^\]/]*?)(\\*)($|\])`.
	s = regexp.MustCompile(`(\\)?\[([^\]/]*?)(\\*)($|\])`).ReplaceAllStringFunc(s, func(m string) string {
		sub := regexp.MustCompile(`(\\)?\[([^\]/]*?)(\\*)($|\])`).FindStringSubmatch(m)
		lead, rng, endSlash, cls := sub[1], sub[2], sub[3], sub[4]
		if lead == `\` {
			cleanEnd := endSlash[:len(endSlash)-len(endSlash)%2]
			return `\[` + rng + cleanEnd + cls
		}
		if cls == "]" && len(endSlash)%2 == 0 {
			return "[" + rng + endSlash + "]"
		}
		return "[]"
	})
	// Trailing wildcard (`REGEX_REPLACE_TRAILING_WILDCARD`) in ignore@7.0.5.
	s = regexp.MustCompile(`(^|/)\\\*$`).ReplaceAllString(s, `${1}[^/]*`)
	re, err := regexp.Compile("(?i)^(?:" + s + ")(?:$|/$)")
	if err != nil {
		t.Fatalf("compileIgnore7Pattern(%q) -> %q failed: %v", pattern, s, err)
	}
	return re
}
