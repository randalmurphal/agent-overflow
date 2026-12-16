package claudeconfig

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mirrorHomes is a main home and a dedicated home, each a Store.
type mirrorHomes struct {
	main, dedicated *Store
}

func newMirrorHomes(t *testing.T) mirrorHomes {
	t.Helper()
	root := t.TempDir()
	dedicated := filepath.Join(root, "dedicated")
	if err := os.MkdirAll(dedicated, 0o700); err != nil {
		t.Fatal(err)
	}
	return mirrorHomes{
		main:      newStore(t, filepath.Join(root, ".claude.json"), filepath.Join(root, ".claude")),
		dedicated: newStore(t, filepath.Join(dedicated, ".claude.json"), dedicated),
	}
}

// put writes body at path, creating its directory.
func put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, body)
}

func (h mirrorHomes) mirror(t *testing.T, workspace string) Mirror {
	t.Helper()
	mirror, err := h.main.MirrorInto(h.dedicated, workspace, func(name string) bool { return name == "ANTHROPIC_API_KEY" })
	if err != nil {
		t.Fatalf("MirrorInto: %v", err)
	}
	return mirror
}

// regular reads path, failing unless it is a regular 0600 file.
func regular(t *testing.T, path string) string {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s: %v, %v; want a regular 0600 file", path, info, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The dedicated home's settings.json and CLAUDE.md are regular copies of
// the main home's, refreshed at each start, with the login keys, the plugin
// enablement and the withheld env entries gone; a link there is replaced,
// not written through, and a copy whose original is gone is removed. The
// directories link to the main home's, and a plugin the main home loads
// becomes a plugin directory.
func TestMirrorIntoCopiesFilesAndLinksDirectories(t *testing.T) {
	t.Parallel()
	h := newMirrorHomes(t)
	mainSettings := filepath.Join(h.main.configDir, "settings.json")
	settingsBody := `{"model": "opus", "apiKeyHelper": "helper", "enabledPlugins": {"on@market": true, "off@market": false},
	"extraKnownMarketplaces": {}, "env": {"ANTHROPIC_API_KEY": "key", "ANTHROPIC_MODEL": "m", "PLAIN": "v"}, "zeta": 1}`
	put(t, mainSettings, settingsBody)
	put(t, filepath.Join(h.main.configDir, "CLAUDE.md"), "memory")
	put(t, filepath.Join(h.main.configDir, "skills", "s", "SKILL.md"), "skill")
	put(t, filepath.Join(h.main.configDir, "plugins", "installed_plugins.json"), `{"plugins": {
		"on@market": [{"scope": "user", "installPath": "/plugins/on"}],
		"off@market": [{"scope": "user", "installPath": "/plugins/off"}]}}`)
	for _, name := range []string{"settings.json", "CLAUDE.md"} {
		if err := os.Symlink(filepath.Join(h.main.configDir, name), filepath.Join(h.dedicated.configDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(h.dedicated.configDir, "commands")); err != nil {
		t.Fatal(err)
	}

	mirror := h.mirror(t, t.TempDir())

	got := regular(t, filepath.Join(h.dedicated.configDir, "settings.json"))
	for _, gone := range []string{"apiKeyHelper", "enabledPlugins", "extraKnownMarketplaces", "ANTHROPIC_API_KEY"} {
		if strings.Contains(got, gone) {
			t.Errorf("the copied settings keep %s:\n%s", gone, got)
		}
	}
	if !strings.Contains(got, `"ANTHROPIC_MODEL": "m"`) || !strings.Contains(got, `"PLAIN": "v"`) {
		t.Errorf("the copied settings dropped an env entry the launch keeps:\n%s", got)
	}
	if strings.Index(got, `"model"`) > strings.Index(got, `"env"`) || strings.Index(got, `"env"`) > strings.Index(got, `"zeta"`) {
		t.Errorf("the copied settings lost the key order:\n%s", got)
	}
	if data, _ := os.ReadFile(mainSettings); string(data) != settingsBody {
		t.Errorf("the main settings changed:\n%s", data)
	}
	if got := regular(t, filepath.Join(h.dedicated.configDir, "CLAUDE.md")); got != "memory" {
		t.Errorf("CLAUDE.md copy = %q", got)
	}
	if target, err := os.Readlink(filepath.Join(h.dedicated.configDir, "skills")); err != nil || target != filepath.Join(h.main.configDir, "skills") {
		t.Errorf("skills link = %q, %v; want the main home's", target, err)
	}
	if _, err := os.Lstat(filepath.Join(h.dedicated.configDir, "commands")); !os.IsNotExist(err) {
		t.Errorf("the stale commands link stayed: %v", err)
	}
	if dirs := mirror.PluginDirs(); !slices.Equal(dirs, []string{"/plugins/on"}) {
		t.Errorf("PluginDirs = %v, want the enabled plugin's only", dirs)
	}

	if err := os.Remove(filepath.Join(h.main.configDir, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	h.mirror(t, t.TempDir())
	if _, err := os.Lstat(filepath.Join(h.dedicated.configDir, "CLAUDE.md")); !os.IsNotExist(err) {
		t.Errorf("the CLAUDE.md copy outlived the main one: %v", err)
	}
}

// A real directory where a link to the main home's belongs refuses the
// mirror, naming it; it stays while the main home has none. A home never
// mirrors itself.
func TestMirrorIntoRefusesWhatItWouldReplace(t *testing.T) {
	t.Parallel()
	h := newMirrorHomes(t)
	agents := filepath.Join(h.dedicated.configDir, "agents")
	put(t, filepath.Join(agents, "own.md"), "own")
	h.mirror(t, t.TempDir())
	put(t, filepath.Join(h.main.configDir, "agents", "a.md"), "main")
	if _, err := h.main.MirrorInto(h.dedicated, t.TempDir(), func(string) bool { return false }); err == nil || !strings.Contains(err.Error(), agents+" is not a link") {
		t.Errorf("MirrorInto over a real agents directory = %v, want a refusal naming it", err)
	}
	put(t, filepath.Join(h.main.configDir, "settings.json"), `{"apiKeyHelper": "helper"}`)
	if _, err := h.main.MirrorInto(h.main, t.TempDir(), func(string) bool { return false }); err == nil {
		t.Error("a home mirrored itself")
	}
	if data, _ := os.ReadFile(filepath.Join(h.main.configDir, "settings.json")); !strings.Contains(string(data), "apiKeyHelper") {
		t.Errorf("mirroring a home into itself rewrote its settings: %s", data)
	}
	// A dedicated directory that is a link to the main one is the main home.
	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(h.main.configDir, linked); err != nil {
		t.Fatal(err)
	}
	if _, err := h.main.MirrorInto(newStore(t, filepath.Join(linked, "other.json"), linked), t.TempDir(), func(string) bool { return false }); err == nil {
		t.Error("a home mirrored itself through a link")
	}
	if data, _ := os.ReadFile(filepath.Join(h.main.configDir, "settings.json")); !strings.Contains(string(data), "apiKeyHelper") {
		t.Errorf("mirroring a home into a link to itself rewrote its settings: %s", data)
	}
}

// The dedicated `.claude.json` is seeded once from the main one, without the
// identity, the stored API key and its approvals, the environment and every
// MCP server, keeping each project's disabled list; the main home's user
// and local servers go to the session instead, local winning a shared name.
// A later start leaves the seeded file to the CLI, and a link there is
// refused.
func TestMirrorIntoSeedsTheConfigOnce(t *testing.T) {
	t.Parallel()
	h := newMirrorHomes(t)
	workspace := t.TempDir()
	key := ProjectKey(workspace)
	put(t, h.main.path, `{"numStartups": 3, "oauthAccount": {"emailAddress": "e"}, "primaryApiKey": "k",
	"customApiKeyResponses": {"approved": ["k"]}, "env": {"PLAIN": "v"},
	"mcpServers": {"user-only": {"command": "u", "env": {"TOKEN": "t"}}, "shared": {"command": "from-user"}},
	"projects": {`+quoteJSON(key)+`: {"mcpServers": {"shared": {"command": "from-local"}, "local-only": {"type": "http", "url": "https://x.test"}},
		"disabledMcpServers": ["user-only"]}, "/other": {"mcpServers": {"elsewhere": {"command": "o"}}}}}`)

	mirror := h.mirror(t, workspace)

	var seeded map[string]json.RawMessage
	if err := json.Unmarshal([]byte(regular(t, h.dedicated.path)), &seeded); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"oauthAccount", "primaryApiKey", "customApiKeyResponses", "env", "mcpServers"} {
		if _, ok := seeded[gone]; ok {
			t.Errorf("the seed kept %s", gone)
		}
	}
	if string(seeded["numStartups"]) != "3" {
		t.Errorf("the seed lost numStartups: %s", seeded["numStartups"])
	}
	var projects map[string]map[string]json.RawMessage
	if err := json.Unmarshal(seeded["projects"], &projects); err != nil {
		t.Fatal(err)
	}
	for name, project := range projects {
		if _, ok := project["mcpServers"]; ok {
			t.Errorf("the seed kept the servers of project %s", name)
		}
	}
	if got := string(projects[key]["disabledMcpServers"]); strings.Join(strings.Fields(got), "") != `["user-only"]` {
		t.Errorf("the seed's disabled list = %s, want the main one", got)
	}
	servers := mirror.MCPServers()
	if names := slices.Sorted(maps.Keys(servers)); !slices.Equal(names, []string{"local-only", "shared", "user-only"}) ||
		servers["shared"].(map[string]any)["command"] != "from-local" {
		t.Errorf("mirrored servers = %v, want user and local, local winning", servers)
	}

	put(t, h.dedicated.path, `{"cliOwned": true}`)
	h.mirror(t, workspace)
	if got := regular(t, h.dedicated.path); got != `{"cliOwned": true}` {
		t.Errorf("a second start rewrote the seeded config: %s", got)
	}
	if err := os.Remove(h.dedicated.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(h.main.path, h.dedicated.path); err != nil {
		t.Fatal(err)
	}
	if _, err := h.main.MirrorInto(h.dedicated, workspace, func(string) bool { return false }); err == nil {
		t.Error("MirrorInto accepted a link as the dedicated .claude.json")
	}
}

// A start the main home's servers refuse writes no seed: the seed is never
// refreshed, so one left by a refused start would stay.
func TestMirrorIntoRefusedLeavesNoSeed(t *testing.T) {
	t.Parallel()
	h := newMirrorHomes(t)
	put(t, h.main.path, `{"numStartups": 1, "mcpServers": {"broken": "not an object"}}`)
	if _, err := h.main.MirrorInto(h.dedicated, t.TempDir(), func(string) bool { return false }); err == nil {
		t.Fatal("MirrorInto accepted a server entry that is not an object")
	}
	if _, err := os.Lstat(h.dedicated.path); !os.IsNotExist(err) {
		t.Errorf("a refused start left a seeded %s: %v", h.dedicated.path, err)
	}
}
