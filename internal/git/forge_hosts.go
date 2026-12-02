package git

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"agent-overflow/internal/forgeapi"
)

// maxCLIHostConfigBytes bounds how much of a gh or glab config file host
// discovery will read. Both files are small (typically <4 KiB).
const maxCLIHostConfigBytes = 256 << 10

// cliHostStatInterval coalesces repeated os.Stat checks during status bursts;
// explicit cache invalidation bypasses it so Refresh picks up a new login at once.
const cliHostStatInterval = time.Second

type forgeHostOutcome int

const (
	forgeHostUnknown forgeHostOutcome = iota
	forgeHostKnown
	forgeHostAmbiguous
)

type forgeHostResult struct {
	outcome forgeHostOutcome
	forge   string // set only when outcome == forgeHostKnown
}

// cliHostEnv holds the environment inputs for CLI-config host discovery.
// Production populates it from os.Getenv / os.UserHomeDir / runtime.GOOS;
// tests inject explicit values without mutating process environment.
type cliHostEnv struct {
	goos     string
	getenv   func(string) string
	homeDir  func() (string, error)
	statFile func(string) (os.FileInfo, error)
	openFile func(string) (*os.File, error)
}

func defaultCLIHostEnv() cliHostEnv {
	return cliHostEnv{
		goos:     runtime.GOOS,
		getenv:   os.Getenv,
		homeDir:  os.UserHomeDir,
		statFile: os.Stat,
		openFile: os.Open,
	}
}

type cachedHostFile struct {
	path  string
	info  os.FileInfo
	valid bool
	hosts []string
	// ghHasPublic records whether gh's hosts.yml contains github.com (used by
	// ghDefaultHost when GH_REPO=OWNER/REPO has no host).
	ghHasPublic bool
}

type forgeHostMode int

const (
	// forgeHostsBuiltInOnly classifies only github.com, *.ghe.com and
	// gitlab.com, with zero host filesystem access. Default for NewCore()
	// and isolated boots without injected hosts.
	forgeHostsBuiltInOnly forgeHostMode = iota
	// forgeHostsCLI reads gh/hosts.yml, glab-cli/config.yml, and their host
	// env vars on the machine running the backend.
	forgeHostsCLI
	// forgeHostsStatic classifies from an explicit host->forge map (used by
	// isolated harness boots and unit tests).
	forgeHostsStatic
)

type revokedForgeHost struct {
	forge string
	host  string
}

// forgeHostCatalog resolves a canonical web host authority ("github.com",
// "acme.ghe.com", "github.acme.corp", "gitlab.example.com:8443") to its forge.
// Owned by a Core instance; never global mutable state. Safe for concurrent use.
type forgeHostCatalog struct {
	mu      sync.Mutex
	mode    forgeHostMode
	env     cliHostEnv
	nowFn   func() time.Time
	checked time.Time

	// onRevoked is invoked outside mu whenever a previously admitted custom
	// host is removed, becomes ambiguous, or switches forge, so its cached
	// credential can be zeroed immediately.
	onRevoked func(forge, host string)

	ghFile   cachedHostFile
	glabFile cachedHostFile

	// ghHosts and glabHosts hold the normalized custom hosts discovered from
	// each CLI (built-ins are resolved before consulting these).
	ghHosts   map[string]struct{}
	glabHosts map[string]struct{}

	// static holds host -> forge (or "" for ambiguous) when mode == forgeHostsStatic.
	static map[string]forgeHostResult
}

func newForgeHostCatalog(nowFn func() time.Time) *forgeHostCatalog {
	return &forgeHostCatalog{
		mode:  forgeHostsBuiltInOnly,
		env:   defaultCLIHostEnv(),
		nowFn: nowFn,
	}
}

// classifyBuiltInHost resolves hosts owned by GitHub or GitLab cloud platforms
// without touching the filesystem.
func classifyBuiltInHost(host string) string {
	switch {
	case host == "github.com" || forgeapi.IsGitHubTenancyHost(host):
		return forgeapi.ForgeGitHub
	case host == "gitlab.com":
		return forgeapi.ForgeGitLab
	default:
		return ""
	}
}

// lookup classifies a canonical host authority (lowercase, default port
// stripped, IPv6 bracketed). Built-in hosts return without acquiring the lock
// or touching the filesystem.
func (cat *forgeHostCatalog) lookup(host string) forgeHostResult {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return forgeHostResult{outcome: forgeHostUnknown}
	}
	if forge := classifyBuiltInHost(h); forge != "" {
		return forgeHostResult{outcome: forgeHostKnown, forge: forge}
	}
	var (
		res     forgeHostResult
		revoked []revokedForgeHost
		cb      func(string, string)
	)
	cat.mu.Lock()
	cb = cat.onRevoked
	switch cat.mode {
	case forgeHostsBuiltInOnly:
		res = forgeHostResult{outcome: forgeHostUnknown}
	case forgeHostsStatic:
		if hit, ok := cat.static[h]; ok {
			res = hit
		}
	case forgeHostsCLI:
		revoked = cat.refreshCLILocked(false)
		_, inGH := cat.ghHosts[h]
		_, inGL := cat.glabHosts[h]
		switch {
		case inGH && inGL:
			res = forgeHostResult{outcome: forgeHostAmbiguous}
		case inGH:
			res = forgeHostResult{outcome: forgeHostKnown, forge: forgeapi.ForgeGitHub}
		case inGL:
			res = forgeHostResult{outcome: forgeHostKnown, forge: forgeapi.ForgeGitLab}
		}
	}
	cat.mu.Unlock()
	notifyRevoked(cb, revoked)
	return res
}

func notifyRevoked(cb func(forge, host string), revoked []revokedForgeHost) {
	if cb == nil {
		return
	}
	for _, r := range revoked {
		cb(r.forge, r.host)
	}
}

// forceRefresh bypasses the stat coalesce window and file metadata cache on
// the next lookup so explicit refresh observes in-place edits and chmod changes.
func (cat *forgeHostCatalog) forceRefresh() {
	cat.mu.Lock()
	cat.checked = time.Time{}
	cat.ghFile.valid = false
	cat.glabFile.valid = false
	cat.mu.Unlock()
}

// ghDefaultHost returns the host `gh` selects when GH_REPO=OWNER/REPO has no
// host prefix and GH_HOST is unset: github.com unless gh/hosts.yml holds a
// single non-github.com host.
func (cat *forgeHostCatalog) ghDefaultHost() string {
	cat.mu.Lock()
	cb := cat.onRevoked
	if cat.mode != forgeHostsCLI {
		cat.mu.Unlock()
		return "github.com"
	}
	revoked := cat.refreshCLILocked(false)
	host := "github.com"
	if !cat.ghFile.ghHasPublic && len(cat.ghHosts) == 1 {
		for h := range cat.ghHosts {
			host = h
		}
	}
	cat.mu.Unlock()
	notifyRevoked(cb, revoked)
	return host
}

// setStatic switches the catalog to an explicit host->forge map. Passing nil
// or an empty map clears all custom hosts (leaving built-ins active).
func (cat *forgeHostCatalog) setStatic(hosts map[string]string) {
	cat.mu.Lock()
	cb := cat.onRevoked
	prev := cat.admittedHostsLocked()
	cat.mode = forgeHostsStatic
	cat.checked = time.Time{}
	cat.ghHosts = nil
	cat.glabHosts = nil
	if len(hosts) == 0 {
		cat.static = nil
	} else {
		next := make(map[string]forgeHostResult, len(hosts))
		for rawHost, forge := range hosts {
			h, ok := normalizeHostAuthority(rawHost, false)
			if !ok || classifyBuiltInHost(h) != "" {
				continue
			}
			switch forge {
			case forgeapi.ForgeGitHub, forgeapi.ForgeGitLab:
				next[h] = forgeHostResult{outcome: forgeHostKnown, forge: forge}
			case "ambiguous":
				next[h] = forgeHostResult{outcome: forgeHostAmbiguous}
			}
		}
		cat.static = next
	}
	revoked := diffRevokedHosts(prev, cat.admittedHostsLocked())
	cat.mu.Unlock()
	notifyRevoked(cb, revoked)
}

// mergeStatic merges additional host->forge entries into the static catalog
// (preserving previously seeded hosts across successive HarnessForgeSeed calls).
func (cat *forgeHostCatalog) mergeStatic(hosts map[string]string) {
	if len(hosts) == 0 {
		return
	}
	cat.mu.Lock()
	cb := cat.onRevoked
	prev := cat.admittedHostsLocked()
	cat.mode = forgeHostsStatic
	if cat.static == nil {
		cat.static = make(map[string]forgeHostResult, len(hosts))
	}
	for rawHost, forge := range hosts {
		h, ok := normalizeHostAuthority(rawHost, false)
		if !ok || classifyBuiltInHost(h) != "" {
			continue
		}
		switch forge {
		case forgeapi.ForgeGitHub, forgeapi.ForgeGitLab:
			cat.static[h] = forgeHostResult{outcome: forgeHostKnown, forge: forge}
		case "ambiguous":
			cat.static[h] = forgeHostResult{outcome: forgeHostAmbiguous}
		}
	}
	revoked := diffRevokedHosts(prev, cat.admittedHostsLocked())
	cat.mu.Unlock()
	notifyRevoked(cb, revoked)
}

func (cat *forgeHostCatalog) setCLI(env cliHostEnv) {
	cat.mu.Lock()
	cb := cat.onRevoked
	prev := cat.admittedHostsLocked()
	cat.mode = forgeHostsCLI
	cat.env = env
	cat.checked = time.Time{}
	cat.ghFile = cachedHostFile{}
	cat.glabFile = cachedHostFile{}
	cat.ghHosts = nil
	cat.glabHosts = nil
	cat.static = nil
	cat.mu.Unlock()
	notifyRevoked(cb, diffRevokedHosts(prev, nil))
}

func (cat *forgeHostCatalog) disableCLI() {
	cat.mu.Lock()
	cb := cat.onRevoked
	var revoked []revokedForgeHost
	if cat.mode == forgeHostsCLI {
		prev := cat.admittedHostsLocked()
		cat.mode = forgeHostsBuiltInOnly
		cat.checked = time.Time{}
		cat.ghFile = cachedHostFile{}
		cat.glabFile = cachedHostFile{}
		cat.ghHosts = nil
		cat.glabHosts = nil
		revoked = diffRevokedHosts(prev, nil)
	}
	cat.mu.Unlock()
	notifyRevoked(cb, revoked)
}

func (cat *forgeHostCatalog) admittedHostsLocked() map[string]string {
	switch cat.mode {
	case forgeHostsStatic:
		if len(cat.static) == 0 {
			return nil
		}
		out := make(map[string]string, len(cat.static))
		for h, res := range cat.static {
			if res.outcome == forgeHostKnown {
				out[h] = res.forge
			}
		}
		return out
	case forgeHostsCLI:
		if len(cat.ghHosts) == 0 && len(cat.glabHosts) == 0 {
			return nil
		}
		out := make(map[string]string, len(cat.ghHosts)+len(cat.glabHosts))
		for h := range cat.ghHosts {
			if _, both := cat.glabHosts[h]; !both {
				out[h] = forgeapi.ForgeGitHub
			}
		}
		for h := range cat.glabHosts {
			if _, both := cat.ghHosts[h]; !both {
				out[h] = forgeapi.ForgeGitLab
			}
		}
		return out
	case forgeHostsBuiltInOnly:
		return nil
	default:
		return nil
	}
}

func diffRevokedHosts(prev, next map[string]string) []revokedForgeHost {
	if len(prev) == 0 {
		return nil
	}
	var out []revokedForgeHost
	for h, oldForge := range prev {
		if next[h] != oldForge {
			out = append(out, revokedForgeHost{forge: oldForge, host: h})
		}
	}
	return out
}

func (cat *forgeHostCatalog) refreshCLILocked(force bool) []revokedForgeHost {
	now := cat.nowFn()
	if !force && !cat.checked.IsZero() && now.Sub(cat.checked) < cliHostStatInterval {
		return nil
	}
	cat.checked = now
	prev := cat.admittedHostsLocked()

	ghPath := resolveGHHostsPath(cat.env)
	ghFileHosts := cat.readCachedHostsLocked(&cat.ghFile, ghPath, false, false, parseGHHostsYAML)
	ghSet := make(map[string]struct{}, len(ghFileHosts)+1)
	for _, h := range ghFileHosts {
		ghSet[h] = struct{}{}
	}
	if envHost := strings.TrimSpace(cat.env.getenv("GH_HOST")); envHost != "" {
		if h, ok := normalizeHostAuthority(envHost, false); ok && classifyBuiltInHost(h) == "" {
			ghSet[h] = struct{}{}
		}
	}
	cat.ghHosts = ghSet

	glabPath, glabSystem := resolveGlabConfigPath(cat.env)
	glabFileHosts := cat.readCachedHostsLocked(&cat.glabFile, glabPath, true, glabSystem, parseGlabConfigYAML)
	glabSet := make(map[string]struct{}, len(glabFileHosts)+1)
	for _, h := range glabFileHosts {
		glabSet[h] = struct{}{}
	}
	// GITLAB_HOST takes precedence over GITLAB_URI in glab.
	glabEnvHost := strings.TrimSpace(cat.env.getenv("GITLAB_HOST"))
	if glabEnvHost == "" {
		glabEnvHost = strings.TrimSpace(cat.env.getenv("GITLAB_URI"))
	}
	if glabEnvHost != "" {
		if h, ok := normalizeHostAuthority(glabEnvHost, true); ok && classifyBuiltInHost(h) == "" {
			glabSet[h] = struct{}{}
		}
	}
	cat.glabHosts = glabSet
	return diffRevokedHosts(prev, cat.admittedHostsLocked())
}

func (cat *forgeHostCatalog) readCachedHostsLocked(cache *cachedHostFile, path string, checkGlabPerms, isSystem bool, parse func([]byte) ([]string, bool)) []string {
	if path == "" {
		*cache = cachedHostFile{}
		return nil
	}
	enforcePerms := checkGlabPerms && cat.env.goos != "windows"
	info, err := cat.env.statFile(path)
	if err != nil {
		*cache = cachedHostFile{path: path}
		return nil
	}
	if !info.Mode().IsRegular() || info.Size() > maxCLIHostConfigBytes {
		*cache = cachedHostFile{path: path}
		return nil
	}
	if enforcePerms && !glabConfigPermissionsAllowed(info.Mode(), isSystem) {
		*cache = cachedHostFile{path: path}
		return nil
	}
	if cache.valid && cache.path == path && os.SameFile(cache.info, info) &&
		cache.info.ModTime().Equal(info.ModTime()) && cache.info.Size() == info.Size() && cache.info.Mode() == info.Mode() {
		return cache.hosts
	}
	data, openedInfo, err := readBoundedRegularFile(cat.env.openFile, path, maxCLIHostConfigBytes, info, enforcePerms, isSystem)
	if err != nil {
		// Never cache a failed open or post-open check failure as valid so
		// permission/transient recovery works on the next check.
		*cache = cachedHostFile{path: path}
		return nil
	}
	hosts, hasPublic := parse(data)
	clear(data)
	*cache = cachedHostFile{
		path:        path,
		info:        openedInfo,
		valid:       true,
		hosts:       hosts,
		ghHasPublic: hasPublic,
	}
	return hosts
}

// glabConfigPermissionsAllowed enforces glab's Unix config permission policy:
// user configs must not grant group/other access (0600 or stricter); system
// configs may be world-readable but must not be group/other-writable.
func glabConfigPermissionsAllowed(mode os.FileMode, isSystem bool) bool {
	if isSystem {
		return mode.Perm()&0o022 == 0
	}
	return mode.Perm()&0o077 == 0
}

func readBoundedRegularFile(openFn func(string) (*os.File, error), path string, limit int64, expected os.FileInfo, checkGlabPerms, isSystem bool) ([]byte, os.FileInfo, error) {
	f, err := openFn(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, nil, errors.New("config file is not a bounded regular file")
	}
	if expected != nil && !os.SameFile(expected, info) {
		return nil, nil, errors.New("config file changed between stat and open")
	}
	if checkGlabPerms && !glabConfigPermissionsAllowed(info.Mode(), isSystem) {
		return nil, nil, errors.New("config file permissions are too permissive")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		clear(data)
		return nil, nil, err
	}
	if int64(len(data)) > limit {
		clear(data)
		return nil, nil, errors.New("config file exceeds byte bound")
	}
	return data, info, nil
}

// resolveGHHostsPath follows cli/go-gh's config directory selection:
//  1. $GH_CONFIG_DIR/hosts.yml (authoritative even if absent)
//  2. $XDG_CONFIG_HOME/gh/hosts.yml
//  3. %AppData%\GitHub CLI\hosts.yml (Windows only)
//  4. ~/.config/gh/hosts.yml
func resolveGHHostsPath(env cliHostEnv) string {
	if dir := strings.TrimSpace(env.getenv("GH_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "hosts.yml")
	}
	if xdg := strings.TrimSpace(env.getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "gh", "hosts.yml")
	}
	if env.goos == "windows" {
		if appData := strings.TrimSpace(env.getenv("AppData")); appData != "" {
			return filepath.Join(appData, "GitHub CLI", "hosts.yml")
		}
	}
	home, err := env.homeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "gh", "hosts.yml")
}

// resolveGlabConfigPath follows glab's global config file precedence (never
// reading repository-local .git/glab-cli/config.yml):
//  1. $GLAB_CONFIG_DIR/config.yml (authoritative even if absent)
//  2. Legacy ~/.config/glab-cli/config.yml if it exists
//  3. $XDG_CONFIG_HOME/glab-cli/config.yml, else platform user config dir
//     (macOS ~/Library/Application Support/glab-cli, Windows %LocalAppData%\glab-cli
//     or %AppData%\glab-cli, Linux ~/.config/glab-cli)
//  4. On Unix, system-wide $XDG_CONFIG_DIRS (default /etc/xdg)/glab-cli/config.yml
//     when no user config file exists.
func resolveGlabConfigPath(env cliHostEnv) (path string, isSystem bool) {
	if dir := strings.TrimSpace(env.getenv("GLAB_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "config.yml"), false
	}
	home, homeErr := env.homeDir()
	if homeErr == nil && home != "" {
		legacy := filepath.Join(home, ".config", "glab-cli", "config.yml")
		if info, statErr := env.statFile(legacy); statErr == nil && info.Mode().IsRegular() {
			return legacy, false
		}
	}
	var userPath string
	if xdg := strings.TrimSpace(env.getenv("XDG_CONFIG_HOME")); xdg != "" {
		userPath = filepath.Join(xdg, "glab-cli", "config.yml")
	} else if homeErr == nil && home != "" {
		switch env.goos {
		case "darwin":
			userPath = filepath.Join(home, "Library", "Application Support", "glab-cli", "config.yml")
		case "windows":
			if local := strings.TrimSpace(env.getenv("LocalAppData")); local != "" {
				userPath = filepath.Join(local, "glab-cli", "config.yml")
			} else if appData := strings.TrimSpace(env.getenv("AppData")); appData != "" {
				userPath = filepath.Join(appData, "glab-cli", "config.yml")
			}
		default:
			userPath = filepath.Join(home, ".config", "glab-cli", "config.yml")
		}
	}
	if userPath != "" {
		if info, statErr := env.statFile(userPath); statErr == nil && info.Mode().IsRegular() {
			return userPath, false
		}
	}
	if env.goos != "windows" {
		if sys := resolveGlabSystemConfigPath(env); sys != "" {
			return sys, true
		}
	}
	return userPath, false
}

func resolveGlabSystemConfigPath(env cliHostEnv) string {
	dirs := strings.TrimSpace(env.getenv("XDG_CONFIG_DIRS"))
	if dirs == "" {
		dirs = "/etc/xdg"
	}
	for _, dir := range strings.Split(dirs, ":") {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, "glab-cli", "config.yml")
		if info, err := env.statFile(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

// parseGHHostsYAML decodes only the top-level host keys from gh's hosts.yml.
// Credential values are discarded by decoding into empty structs.
func parseGHHostsYAML(data []byte) (hosts []string, hasPublic bool) {
	var raw map[string]struct{}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, false
	}
	for key := range raw {
		h, ok := normalizeHostAuthority(key, false)
		if !ok {
			continue
		}
		if h == "github.com" {
			hasPublic = true
			continue
		}
		if classifyBuiltInHost(h) == "" {
			hosts = append(hosts, h)
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts), hasPublic
}

type glabHostEntryYAML struct {
	APIHost string `yaml:"api_host"`
}

type glabConfigHostsYAML struct {
	Host  string                       `yaml:"host"`
	Hosts map[string]glabHostEntryYAML `yaml:"hosts"`
}

// parseGlabConfigYAML decodes only top-level `host`, the keys of `hosts`, and
// same-hostname `api_host` port overrides from glab's config.yml. Token values
// are discarded by omitting them from the destination struct.
func parseGlabConfigYAML(data []byte) ([]string, bool) {
	var raw glabConfigHostsYAML
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, false
	}
	var out []string
	if h, ok := normalizeHostAuthority(raw.Host, true); ok && classifyBuiltInHost(h) == "" {
		out = append(out, h)
	}
	for key, entry := range raw.Hosts {
		h, ok := normalizeHostAuthority(key, true)
		if !ok {
			continue
		}
		if classifyBuiltInHost(h) == "" {
			out = append(out, h)
		}
		if apiH, ok := normalizeHostAuthority(entry.APIHost, true); ok &&
			apiH != h &&
			strings.EqualFold(hostWithoutPort(apiH), hostWithoutPort(h)) &&
			classifyBuiltInHost(apiH) == "" {
			out = append(out, apiH)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), false
}

// normalizeHostAuthority parses a configured host value into canonical
// URL.host form (lowercase, IPv6 bracketed, default scheme port omitted).
// When allowScheme is true, http(s):// URLs with empty or "/" path are also
// accepted. Userinfo, non-empty paths, queries, fragments and whitespace are
// always rejected.
func normalizeHostAuthority(raw string, allowScheme bool) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n?#@\\") {
		return "", false
	}
	scheme := "https"
	if strings.Contains(s, "://") {
		if !allowScheme {
			return "", false
		}
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return "", false
		}
		if u.Path != "" && u.Path != "/" {
			return "", false
		}
		scheme = strings.ToLower(u.Scheme)
		if scheme != "https" && scheme != "http" {
			return "", false
		}
		s = u.Host
	} else if strings.Contains(s, "/") {
		return "", false
	}
	u, err := url.Parse(scheme + "://" + s + "/")
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	name := strings.ToLower(u.Hostname())
	if name == "" {
		return "", false
	}
	if strings.Contains(name, ":") {
		name = "[" + name + "]"
	}
	port := u.Port()
	if port == "" {
		return name, true
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		return "", false
	}
	if (scheme == "https" && n == 443) || (scheme == "http" && n == 80) {
		return name, true
	}
	return name + ":" + strconv.Itoa(n), true
}

// hostWithoutPort returns the hostname without a trailing :port (preserving
// unbracketed IPv6 as url.URL.Hostname does) for CLI --hostname hints.
func hostWithoutPort(host string) string {
	u, err := url.Parse("https://" + host + "/")
	if err != nil || u.Hostname() == "" {
		return host
	}
	return u.Hostname()
}

// WithCLIForgeHosts enables automatic custom forge host discovery from the
// local gh and glab CLI configuration files and environment variables.
// Production App construction installs this; tests and isolated boots leave
// it off so developer CLI configs are never consulted.
func WithCLIForgeHosts() CoreOption {
	return func(c *Core) {
		if !c.forgeCLIs.isolated {
			c.forgeHosts.setCLI(defaultCLIHostEnv())
		}
	}
}

// withCLIForgeHostsEnv is the test seam for WithCLIForgeHosts with an explicit
// environment and filesystem.
func withCLIForgeHostsEnv(env cliHostEnv) CoreOption {
	return func(c *Core) {
		c.forgeHosts.setCLI(env)
	}
}

// WithStaticForgeHosts pins custom host classification to an explicit
// host -> forge map (in addition to built-in github.com, *.ghe.com, and
// gitlab.com). Used by unit tests and isolated harness boots.
func WithStaticForgeHosts(hosts map[string]string) CoreOption {
	return func(c *Core) {
		c.forgeHosts.setStatic(hosts)
	}
}

// SetIsolatedForgeHosts replaces the custom host map on an isolated Core
// (used by HarnessReset / HarnessForgeSeed).
func (c *Core) SetIsolatedForgeHosts(hosts map[string]string) {
	c.forgeHosts.setStatic(hosts)
}

// AddIsolatedForgeHosts merges custom host->forge entries into an isolated
// Core's host catalog (used by additive HarnessForgeSeed calls).
func (c *Core) AddIsolatedForgeHosts(hosts map[string]string) {
	c.forgeHosts.mergeStatic(hosts)
}

// admitForgeHost checks that host is admitted for forge before any credential
// read or HTTP request is dispatched. Built-in hosts are admitted only for
// their own forge; custom hosts must be discovered for that forge and not
// ambiguous across gh and glab.
func (c *Core) admitForgeHost(forge, host string) error {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return errors.New("forge host is required")
	}
	res := c.forgeHosts.lookup(h)
	switch res.outcome {
	case forgeHostKnown:
		if res.forge == forge {
			return nil
		}
		return &ForgeActionError{
			Kind:    ForgeErrorRefused,
			Message: fmt.Sprintf("%s is configured for %s, not %s.", h, forgeLabels(res.forge).name, forgeLabels(forge).name),
		}
	case forgeHostAmbiguous:
		return &ForgeActionError{
			Kind:    ForgeErrorRefused,
			Message: fmt.Sprintf("%s is configured in both gh and glab; remove it from the CLI that does not own it.", h),
		}
	case forgeHostUnknown:
		labels := forgeLabels(forge)
		if forge == forgeapi.ForgeGitHub && hostWithoutPort(h) != h {
			return &ForgeActionError{
				Kind:    ForgeErrorRefused,
				Message: fmt.Sprintf("%s is not configured in gh (gh auth login does not support custom ports).", h),
			}
		}
		return &ForgeActionError{
			Kind:    ForgeErrorRefused,
			Message: fmt.Sprintf("%s is not configured in %s. Run `%s auth login --hostname %s` to use it.", h, labels.binary, labels.binary, h),
		}
	default:
		return &ForgeActionError{
			Kind:    ForgeErrorRefused,
			Message: fmt.Sprintf("%s is not configured for %s.", h, forgeLabels(forge).name),
		}
	}
}
