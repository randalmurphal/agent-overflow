package provider

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// UserHome is the user's own home directory, the one every provider keeps
// its main home under: `<Dir>/.claude`, `<Dir>/.claude.json` and
// `<Dir>/.codex`. It is the account manager's, the import scan's and
// Antigravity's root. Work on a provider's files takes the Home it yields
// instead, which derives each path for its layout.
type UserHome struct {
	dir string
}

// NewUserHome is the user's home rooted at dir, which must be absolute.
func NewUserHome(dir string) (UserHome, error) {
	if !filepath.IsAbs(dir) {
		return UserHome{}, fmt.Errorf("provider home %q is not an absolute path", dir)
	}
	return UserHome{dir: filepath.Clean(dir)}, nil
}

// Dir is the user's home directory.
func (u UserHome) Dir() string { return u.dir }

// IsZero reports whether u names no directory.
func (u UserHome) IsZero() bool { return u.dir == "" }

// Home is the canonical provider home under u: every provider's main home.
// The zero UserHome yields the zero Home.
func (u UserHome) Home() Home {
	if u.IsZero() {
		return Home{}
	}
	return Home{
		root:       u.dir,
		claudeDir:  filepath.Join(u.dir, ".claude"),
		claudeJSON: filepath.Join(u.dir, ".claude.json"),
		codexDir:   filepath.Join(u.dir, ".codex"),
	}
}

// dedicatedHomesDirName is the directory, inside a provider's main home,
// that holds its dedicated homes.
const dedicatedHomesDirName = "agent-overflow-homes"

// DedicatedHomeOf is the dedicated home of accountID, a dedicated account of
// provider kind, under u: DedicatedHome of DedicatedHomeDir.
func (u UserHome) DedicatedHomeOf(kind ProviderKind, accountID string) (Home, error) {
	dir, err := u.DedicatedHomeDir(kind, accountID)
	if err != nil {
		return Home{}, err
	}
	return DedicatedHome(kind, dir)
}

// DedicatedHomeDir is the configuration directory of accountID, a dedicated
// account of provider kind, under u: `<ClaudeConfigDir>/agent-overflow-homes/<id>`
// or `<CodexDir>/agent-overflow-homes/<id>` of u's main home. accountID must
// be one path element.
func (u UserHome) DedicatedHomeDir(kind ProviderKind, accountID string) (string, error) {
	if accountID == "" || accountID == "." || accountID == ".." || strings.ContainsAny(accountID, `/\`) {
		return "", fmt.Errorf("dedicated %s account id %q is not one path element", kind, accountID)
	}
	main := u.Home()
	var base string
	var err error
	switch kind {
	case Claude:
		base, err = main.ClaudeConfigDir()
	case Codex:
		base, err = main.CodexDir()
	case ClaudeTUI, Agy:
		return "", fmt.Errorf("provider %q has no dedicated home", kind)
	default:
		return "", fmt.Errorf("unknown provider %q has no dedicated home", kind)
	}
	if err != nil {
		return "", err
	}
	return filepath.Join(base, dedicatedHomesDirName, accountID), nil
}

// Home is the provider home Agent Overflow reads and writes a session's
// files under. The application resolves one for each operation it admits and
// passes it down; a session config carries it so that no session starts
// without one having been chosen.
//
// A Home is the only place a provider's directories are derived, and each
// accessor answers for one provider. The canonical home (UserHome.Home) has
// every provider's directory beneath the user's home. A dedicated home
// (DedicatedHome) is one provider's configuration directory, the directory
// CLAUDE_CONFIG_DIR or CODEX_HOME names, and has no other provider's: its
// accessors for another provider refuse (ErrNotInHome), so no caller can
// derive a path the provider would not use.
//
// A Home does not choose the HOME a spawned process runs under: the process
// inherits that from its environment. What a Home does decide is what a
// launch in it takes from it (homeLaunch): whether a Claude launch names its
// configuration directory (ClaudeLaunchConfigDir), and whether the home is a
// dedicated account's (Dedicated), whose Claude launch also withholds
// ClaudeOtherLogins and whose Codex launch names CODEX_HOME.
//
// The zero value names no home, and every API that takes a Home refuses it
// (ErrNoHome).
type Home struct {
	// root is the directory the home is rooted at, for messages only.
	root string
	// claudeDir is Claude's configuration directory, claudeJSON its
	// `.claude.json`, and codexDir the Codex home; empty when the home has
	// no directory for that provider.
	claudeDir  string
	claudeJSON string
	codexDir   string
	// launch is what a launch in the home takes from it.
	launch homeLaunch
}

// homeLaunch is what a launch takes from its home.
type homeLaunch int

const (
	// homeLaunchDefault names no directory: the canonical home, where a
	// Claude launch leaves CLAUDE_CONFIG_DIR unset and a Codex launch clears
	// CODEX_HOME.
	homeLaunchDefault homeLaunch = iota
	// homeLaunchNamed names the Claude configuration directory and keeps the
	// configured environment: a pool sign-in's temporary home
	// (ClaudeSignInHome).
	homeLaunchNamed
	// homeLaunchDedicated is a dedicated account's home (DedicatedHome): a
	// launch names the configuration directory, and a Claude launch also
	// withholds ClaudeOtherLogins from the environment it is given.
	homeLaunchDedicated
)

// ErrNoHome is the refusal of an operation that was given no provider home.
var ErrNoHome = errors.New("no provider home was resolved for this operation")

// ErrNotInHome is the refusal of a provider path from a home that has no
// directory for that provider: a dedicated home of another provider.
var ErrNotInHome = errors.New("this provider home has no directory for that provider")

// CanonicalHome is the canonical provider home under the user's home dir,
// which must be absolute: UserHome.Home of NewUserHome(dir).
func CanonicalHome(dir string) (Home, error) {
	user, err := NewUserHome(dir)
	if err != nil {
		return Home{}, err
	}
	return user.Home(), nil
}

// DedicatedHome is a home of one provider whose configuration directory is
// configDir, which must be absolute: the directory the provider is started
// with as CLAUDE_CONFIG_DIR (Claude) or CODEX_HOME (Codex). Claude keeps its
// `.claude.json` inside that directory when CLAUDE_CONFIG_DIR is set
// (docs/references/claude.md, "Configuration directory").
func DedicatedHome(kind ProviderKind, configDir string) (Home, error) {
	if !filepath.IsAbs(configDir) {
		return Home{}, fmt.Errorf("dedicated %s home %q is not an absolute path", kind, configDir)
	}
	switch kind {
	case Claude:
		return claudeConfigDirHome(configDir, homeLaunchDedicated), nil
	case Codex:
		dir := filepath.Clean(configDir)
		return Home{root: dir, codexDir: dir, launch: homeLaunchDedicated}, nil
	case ClaudeTUI, Agy:
		return Home{}, fmt.Errorf("provider %q has no dedicated home", kind)
	default:
		return Home{}, fmt.Errorf("unknown provider %q has no dedicated home", kind)
	}
}

// ClaudeSignInHome is the temporary home of a pool sign-in and of the probe
// of its login: configDir, which must be absolute, as a dedicated Claude
// home, except that a launch in it keeps the configured environment, whose
// endpoint is part of the login's identity.
func ClaudeSignInHome(configDir string) (Home, error) {
	if !filepath.IsAbs(configDir) {
		return Home{}, fmt.Errorf("sign-in %s home %q is not an absolute path", Claude, configDir)
	}
	return claudeConfigDirHome(configDir, homeLaunchNamed), nil
}

// claudeConfigDirHome is the Claude home whose configuration directory is
// configDir, an absolute path, launched as launch says. Claude keeps its
// `.claude.json` inside that directory when CLAUDE_CONFIG_DIR is set.
func claudeConfigDirHome(configDir string, launch homeLaunch) Home {
	dir := filepath.Clean(configDir)
	return Home{root: dir, claudeDir: dir, claudeJSON: filepath.Join(dir, ".claude.json"), launch: launch}
}

// Dedicated reports that h is a dedicated account's home (DedicatedHome): a
// Codex launch in it names CODEX_HOME, and a Claude launch names
// CLAUDE_CONFIG_DIR and withholds ClaudeOtherLogins from the environment it
// is given.
func (h Home) Dedicated() bool { return h.launch == homeLaunchDedicated }

// IsZero reports whether h names no home.
func (h Home) IsZero() bool { return h.root == "" }

// Require returns ErrNoHome for the zero Home.
func (h Home) Require() error {
	if h.IsZero() {
		return ErrNoHome
	}
	return nil
}

// String names the directory the home is rooted at, for messages.
func (h Home) String() string { return h.root }

// ClaudeConfigDir is Claude's configuration directory: `~/.claude` in the
// canonical home.
func (h Home) ClaudeConfigDir() (string, error) {
	return h.path(h.claudeDir, Claude)
}

// ClaudeLaunchConfigDir is the CLAUDE_CONFIG_DIR a Claude launch in h sets:
// the configuration directory of a home DedicatedHome or ClaudeSignInHome
// made, with named true. The canonical home names none: Claude takes the
// variable's presence, whatever its value, as a home other than the
// default, which on macOS names another Keychain item, so a launch there
// must leave it unset. A home with no Claude directory refuses
// (ErrNotInHome).
func (h Home) ClaudeLaunchConfigDir() (dir string, named bool, err error) {
	dir, err = h.ClaudeConfigDir()
	if err != nil || h.launch == homeLaunchDefault {
		return "", false, err
	}
	return dir, true, nil
}

// ClaudeConfigJSON is Claude's `.claude.json`: `~/.claude.json` in the
// canonical home, inside the configuration directory in a dedicated one.
func (h Home) ClaudeConfigJSON() (string, error) {
	return h.path(h.claudeJSON, Claude)
}

// ClaudeProjectsDir is where Claude files session transcripts:
// `<ClaudeConfigDir>/projects`.
func (h Home) ClaudeProjectsDir() (string, error) {
	dir, err := h.ClaudeConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "projects"), nil
}

// CodexDir is the Codex home: `~/.codex` in the canonical home.
func (h Home) CodexDir() (string, error) {
	return h.path(h.codexDir, Codex)
}

// ConfigDir is the directory kind keeps its configuration and its login in:
// ClaudeConfigDir for Claude, CodexDir for Codex.
func (h Home) ConfigDir(kind ProviderKind) (string, error) {
	switch kind {
	case Claude:
		return h.ClaudeConfigDir()
	case Codex:
		return h.CodexDir()
	case ClaudeTUI, Agy:
		return "", fmt.Errorf("%s configuration in %s: %w", kind, h.root, ErrNotInHome)
	default:
		return "", fmt.Errorf("unknown provider %q has no configuration in %s: %w", kind, h.root, ErrNotInHome)
	}
}

// CredentialFile is the file kind keeps its login in, inside ConfigDir:
// `.credentials.json` for Claude, `auth.json` for Codex. On macOS Claude
// keeps it in a Keychain item named from ConfigDir instead.
func (h Home) CredentialFile(kind ProviderKind) (string, error) {
	dir, err := h.ConfigDir(kind)
	if err != nil {
		return "", err
	}
	if kind == Claude {
		return filepath.Join(dir, ".credentials.json"), nil
	}
	return filepath.Join(dir, "auth.json"), nil
}

func (h Home) path(path string, kind ProviderKind) (string, error) {
	if err := h.Require(); err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("%s path in %s: %w", kind, h.root, ErrNotInHome)
	}
	return path, nil
}
