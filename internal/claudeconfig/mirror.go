package claudeconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"agent-overflow/internal/atomicfile"
)

// Mirror is what a session in a dedicated home takes from the main home on
// its command line: the plugin directories the main home loads for the
// workspace, and the main home's user and local MCP servers. MirrorInto
// builds it; the zero value mirrors nothing.
type Mirror struct {
	// home is the dedicated configuration directory the mirror was made in,
	// and workspace the session's working directory it was made for.
	home, workspace string
	pluginDirs      []string
	// servers are raw server configs, which can hold credentials.
	servers map[string]map[string]any
}

// Of reports whether m was made in the dedicated configuration directory
// configDir for a session working in workspacePath.
func (m Mirror) Of(configDir, workspacePath string) bool {
	return m.home != "" && m.home == filepath.Clean(configDir) && m.workspace == filepath.Clean(workspacePath)
}

// IsZero reports whether m mirrors nothing.
func (m Mirror) IsZero() bool { return m.home == "" }

// PluginDirs are the installation directories of the plugins the main home
// loads for the workspace, by plugin id, one `--plugin-dir` each.
func (m Mirror) PluginDirs() []string { return slices.Clone(m.pluginDirs) }

// MCPServers are the main home's user-scope servers and its local-scope
// servers for the workspace, local winning a shared name. Each value is the
// server's raw config: it may go only into the session's 0600
// `--mcp-config` file.
func (m Mirror) MCPServers() map[string]any {
	out := make(map[string]any, len(m.servers))
	for name, spec := range m.servers {
		out[name] = spec
	}
	return out
}

// mirroredDirs are the main home's directories a dedicated home links to,
// so an edit in either shows in both. Only directories are linked: a file
// the CLI rewrites (settings.json, .claude.json, CLAUDE.md) is never a link.
var mirroredDirs = []string{"skills", "commands", "agents", "rules", "output-styles", "workflows", "routines"}

// settingsKeysNotMirrored are the user settings a dedicated home's copy
// leaves out: every login and credential helper, and the plugin enablement
// and marketplaces, so the user settings make its CLI install no plugin
// (the session takes the main home's through PluginDirs).
var settingsKeysNotMirrored = []string{
	"apiKeyHelper", "awsAuthRefresh", "awsCredentialExport", "gcpAuthRefresh",
	"otelHeadersHelper", "forceLoginMethod", "forceLoginOrgUUID",
	"enabledPlugins", "extraKnownMarketplaces",
}

// seedKeysNotMirrored are the top-level keys of the main `.claude.json`
// that a dedicated home's first `.claude.json` leaves out: the identity,
// the stored API key and its approvals, the environment the CLI applies
// from it, and the user-scope MCP servers, which reach the session through
// MCPServers instead. Every project's local servers are left out as well.
var seedKeysNotMirrored = []string{oauthAccountKey, "primaryApiKey", "customApiKeyResponses", "env", "mcpServers"}

// MirrorInto makes dedicated, a dedicated Claude home, mirror s, the main
// home, for a session started in workspacePath, and returns what the
// session's command line carries. withheld reports the environment names a
// launch in dedicated withholds.
//
// It refreshes dedicated's settings.json (filtered: settingsKeysNotMirrored
// and the withheld names of its `env` are dropped) and CLAUDE.md from the
// main home, removing a copy whose original is gone, and links mirroredDirs
// to the main home's. A real file or directory where a link belongs is
// refused. dedicated's `.claude.json` is written once, from the main one,
// when dedicated has none; the CLI owns it after that.
func (s *Store) MirrorInto(dedicated *Store, workspacePath string, withheld func(name string) bool) (Mirror, error) {
	if same, err := sameDir(s.configDir, dedicated.configDir); err != nil {
		return Mirror{}, err
	} else if same {
		return Mirror{}, fmt.Errorf("claudeconfig: the home %s cannot mirror itself (%s)", s.configDir, dedicated.configDir)
	}
	settings := func(data []byte) ([]byte, error) { return mirroredSettings(data, withheld) }
	if err := refreshCopy(filepath.Join(s.configDir, "settings.json"), filepath.Join(dedicated.configDir, "settings.json"), settings); err != nil {
		return Mirror{}, err
	}
	if err := refreshCopy(filepath.Join(s.configDir, "CLAUDE.md"), filepath.Join(dedicated.configDir, "CLAUDE.md"), nil); err != nil {
		return Mirror{}, err
	}
	for _, name := range mirroredDirs {
		if err := linkDir(filepath.Join(s.configDir, name), filepath.Join(dedicated.configDir, name)); err != nil {
			return Mirror{}, err
		}
	}
	data, _, err := atomicfile.ReadWithStat(s.path)
	if err != nil {
		return Mirror{}, err
	}
	main := newOrderedJSON()
	if data != nil {
		if main, err = parseOrderedJSON(data); err != nil {
			return Mirror{}, fmt.Errorf("claudeconfig: parse %s: %w", s.path, err)
		}
	}
	servers, err := mirroredServers(main, ProjectKey(workspacePath))
	if err != nil {
		return Mirror{}, fmt.Errorf("claudeconfig: MCP servers of %s: %w", s.path, err)
	}
	plugins, err := s.loadedPlugins(workspacePath)
	if err != nil {
		return Mirror{}, err
	}
	// Last: the seed is never refreshed, so a start refused above leaves none.
	if data != nil {
		if err := dedicated.seed(s.path, data); err != nil {
			return Mirror{}, err
		}
	}
	mirror := Mirror{home: filepath.Clean(dedicated.configDir), workspace: filepath.Clean(workspacePath), servers: servers}
	for _, plugin := range plugins {
		mirror.pluginDirs = append(mirror.pluginDirs, plugin.path)
	}
	return mirror, nil
}

// sameDir reports whether the directories a and b resolve to are one
// directory. A missing one is no directory.
func sameDir(a, b string) (bool, error) {
	infoA, err := os.Stat(a)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("claudeconfig: inspect %s: %w", a, err)
	}
	infoB, err := os.Stat(b)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("claudeconfig: inspect %s: %w", b, err)
	}
	return os.SameFile(infoA, infoB), nil
}

// mirroredSettings is the main settings.json data without
// settingsKeysNotMirrored and without the `env` entries withheld covers.
func mirroredSettings(data []byte, withheld func(name string) bool) ([]byte, error) {
	root, err := parseOrderedJSON(data)
	if err != nil {
		return nil, err
	}
	for _, key := range settingsKeysNotMirrored {
		root.delete(key)
	}
	env, err := root.getObject("env")
	if err != nil {
		return nil, err
	}
	if env != nil {
		for _, name := range slices.Clone(env.keys) {
			if withheld(name) {
				env.delete(name)
			}
		}
	}
	return root.marshalIndented()
}

// refreshCopy replaces destination with source's contents, passed through
// filter when it is not nil, as a regular 0600 file; a link at destination
// is replaced, never written through. A missing source removes destination.
func refreshCopy(source, destination string, filter func([]byte) ([]byte, error)) error {
	data, err := os.ReadFile(source)
	if errors.Is(err, fs.ErrNotExist) {
		return atomicfile.Remove(destination)
	}
	if err != nil {
		return fmt.Errorf("claudeconfig: read %s: %w", source, err)
	}
	if filter != nil {
		if data, err = filter(data); err != nil {
			return fmt.Errorf("claudeconfig: parse %s: %w", source, err)
		}
	}
	return atomicfile.Write(destination, data)
}

// linkDir makes link a symbolic link to target, a directory of the main
// home, or removes a link there when target does not exist. A real file or
// directory at link is refused while target exists.
func linkDir(target, link string) error {
	if _, err := os.Stat(target); errors.Is(err, fs.ErrNotExist) {
		if info, err := os.Lstat(link); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return atomicfile.Remove(link)
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("claudeconfig: inspect %s: %w", target, err)
	}
	info, err := os.Lstat(link)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("claudeconfig: inspect %s: %w", link, err)
	case info.Mode()&fs.ModeSymlink == 0:
		return fmt.Errorf("claudeconfig: %s is not a link to the main home's %s, which a dedicated home shares: move what it holds into %s and remove it", link, target, target)
	default:
		if current, err := os.Readlink(link); err == nil && current == target {
			return nil
		}
	}
	// A new link replaces the old one by rename, so a concurrent start
	// never sees the name missing.
	staged := link + ".link-" + strconv.FormatUint(rand.Uint64(), 36)
	if err := os.Symlink(target, staged); err != nil {
		return fmt.Errorf("claudeconfig: link %s to %s: %w", link, target, err)
	}
	if err := os.Rename(staged, link); err != nil {
		return errors.Join(fmt.Errorf("claudeconfig: link %s to %s: %w", link, target, err), os.Remove(staged))
	}
	return nil
}

// mirroredServers are root's user-scope servers and the local-scope
// servers of project key, local winning a shared name, as raw configs.
func mirroredServers(root *orderedJSON, key string) (map[string]map[string]any, error) {
	servers := map[string]map[string]any{}
	user, err := root.getObject("mcpServers")
	if err != nil {
		return nil, err
	}
	if err := addRawServers(servers, user); err != nil {
		return nil, err
	}
	projects, err := root.getObject("projects")
	if err != nil || projects == nil {
		return servers, err
	}
	project, err := projects.getObject(key)
	if err != nil || project == nil {
		return servers, err
	}
	local, err := project.getObject("mcpServers")
	if err != nil {
		return nil, err
	}
	return servers, addRawServers(servers, local)
}

func addRawServers(servers map[string]map[string]any, mcps *orderedJSON) error {
	if mcps == nil {
		return nil
	}
	for _, name := range mcps.keys {
		raw, _ := mcps.values[name].(json.RawMessage)
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var spec map[string]any
		if err := decoder.Decode(&spec); err != nil || spec == nil {
			return fmt.Errorf("server %q is not a JSON object", name)
		}
		servers[name] = spec
	}
	return nil
}

// seed writes data, the main home's `.claude.json` read from source, as
// s's `.claude.json` without seedKeysNotMirrored and every project's
// `mcpServers`, when s has none. It parses its own copy, so its caller's
// view of the main file is unchanged. It never replaces a file, a concurrent
// creator's included. A link there is refused.
func (s *Store) seed(source string, data []byte) error {
	if info, err := os.Lstat(s.path); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("claudeconfig: %s is a link; a dedicated home's .claude.json must be its own file: remove the link", s.path)
		}
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("claudeconfig: inspect %s: %w", s.path, err)
	}
	main, err := parseOrderedJSON(data)
	if err != nil {
		return fmt.Errorf("claudeconfig: parse %s: %w", source, err)
	}
	for _, key := range seedKeysNotMirrored {
		main.delete(key)
	}
	projects, err := main.getObject("projects")
	if err != nil {
		return err
	}
	if projects != nil {
		for _, key := range projects.keys {
			project, err := projects.getObject(key)
			if err != nil {
				return err
			}
			project.delete("mcpServers")
		}
	}
	seeded, err := main.marshalIndented()
	if err != nil {
		return err
	}
	committed, err := s.writeIfUnchanged(s.path, seeded, nil)
	if committed && err != nil {
		// Written; only its directory entry may not survive a power loss.
		s.logf("claudeconfig: %v", err)
		return nil
	}
	return err
}
