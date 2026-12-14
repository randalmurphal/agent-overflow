package mcpapp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"agent-overflow/internal/agyconfig"
	"agent-overflow/internal/claudeconfig"
	"agent-overflow/internal/codexconfig"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/logging"
	"agent-overflow/internal/mcpstatus"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/workgroup"
)

// Session is the provider-specific portion of one live App session.
type Session struct {
	Claude *claude.Session
	Codex  *codex.Session
}

// CodexLiveSession identifies a live Codex process for provider-global reloads.
type CodexLiveSession struct {
	ThreadID string
	Session  *codex.Session
}

// ClaudeLiveSession identifies a live Claude process in one workspace.
type ClaudeLiveSession struct {
	ThreadID string
	Session  *claude.Session
}

// Sessions is the live provider sessions the service reads and starts.
type Sessions interface {
	// Ensure starts the thread's session when none is live.
	Ensure(threadID string) error
	Get(threadID string) (Session, bool)
	// Codex lists the live Codex sessions.
	Codex() []CodexLiveSession
	// Claude lists the live Claude sessions running in workspacePath.
	Claude(workspacePath string) []ClaudeLiveSession
}

// Deps supplies root-owned lifecycle, session, credential, and event seams.
type Deps struct {
	// Context is the owner's lifetime, required. The owner cancels it
	// before Close joins the work that runs on it.
	Context func() context.Context
	// Reaper ends the provider processes this service starts if the
	// backend dies first.
	Reaper            procutil.Reaper
	IsShuttingDown    func() bool
	Sessions          Sessions
	ProviderBinary    func(providerName string) string
	SessionProcessEnv func(providerName string) provider.EnvInput
	// AgyCanonicalHome decides the home and login store of a canonical agy
	// process, as it starts (agy.HomeSource).
	AgyCanonicalHome func(ctx context.Context) (agy.Home, error)
	// ClaudeRetention is a Claude sign-in process's answer to the
	// transcript sweep (claude.Config.Retention).
	ClaudeRetention      func(home provider.Home, workDir string) claude.Retention
	ReadClaudeCredential func() ([]byte, error)
	Emit                 func(eventchan.Event)
	EmitThreadError      func(threadID, message string)
	EmitWireError        func(threadID, message string)
	Store                *store.Store
	Logger               *logging.Logger
	// MainHome is the user's home, whose main provider home's settings
	// files hold the MCP servers this service reads and writes, and whose
	// main provider home its MCP sign-in processes carry
	// (claude.Config.Home).
	MainHome             func() (provider.UserHome, error)
	ClaudeConfig         *claudeconfig.Store
	CodexConfig          *codexconfig.Store
	AgyConfig            *agyconfig.Store
	StatusCache          *mcpstatus.Cache
	WorkspaceAuthStarter WorkspaceAuthStarter
	ShutdownError        error
}

// Service owns MCP configuration, status, OAuth, and live reload coordination.
type Service struct {
	deps   Deps
	store  *store.Store
	logger *logging.Logger

	claudeConfigOnce  sync.Once
	claudeConfigStore *claudeconfig.Store
	claudeConfigErr   error
	codexConfigOnce   sync.Once
	codexConfigStore  *codexconfig.Store
	codexConfigErr    error
	agyConfigOnce     sync.Once
	agyConfigStore    *agyconfig.Store
	agyConfigErr      error
	statusCacheOnce   sync.Once
	statusCache       *mcpstatus.Cache

	claudeOAuthPollsMu   sync.Mutex
	claudeOAuthPolls     map[string]*claudeMCPOAuthPoll
	workspaceAuthMu      sync.Mutex
	workspaceAuthFlows   map[workspaceMCPAuthKey]*workspaceMCPAuthRun
	workspaceAuthStarter WorkspaceAuthStarter
	codexReloadsMu       sync.Mutex
	codexReloads         map[string]*codexMCPReloadState

	// work joins the OAuth polls, Codex reload runners and workspace
	// sign-ins; Close stops and joins it.
	work workgroup.Group
}

// New constructs an MCP application service from explicit root dependencies.
func New(deps Deps) *Service {
	return &Service{
		deps: deps, store: deps.Store, logger: deps.Logger,
		claudeConfigStore: deps.ClaudeConfig, codexConfigStore: deps.CodexConfig,
		agyConfigStore: deps.AgyConfig,
		statusCache:    deps.StatusCache, workspaceAuthStarter: deps.WorkspaceAuthStarter,
	}
}

func (a *Service) lifeCtx() context.Context {
	return a.deps.Context()
}

// Close refuses new OAuth polls, Codex reloads and workspace sign-ins, and
// joins those running. Each ends on Deps.Context, which the owner cancels
// first; a sign-in also closes its temporary provider process before it
// leaves. A refused sign-in fails with the shutdown error; a refused poll or
// reload is dropped, as shutdown's cancellation drops a running one.
func (a *Service) Close() {
	a.work.Close()
}

func (a *Service) emit(evt eventchan.Event) {
	if a != nil && a.deps.Emit != nil {
		a.deps.Emit(evt)
	}
}

func (a *Service) providerBinaryPath(providerName string) string {
	if a == nil || a.deps.ProviderBinary == nil {
		return ""
	}
	return a.deps.ProviderBinary(providerName)
}

// agyCanonicalHome is an agy.HomeSource, which the MCP status fetcher runs
// only once it starts `agy mcp list`: a cached answer decides nothing.
func (a *Service) agyCanonicalHome(ctx context.Context) (agy.Home, error) {
	if a == nil || a.deps.AgyCanonicalHome == nil {
		return agy.Home{}, errors.New("mcp status: the Antigravity home is unavailable")
	}
	return a.deps.AgyCanonicalHome(ctx)
}

func (a *Service) sessionProcessEnv(providerName string) provider.EnvInput {
	if a == nil || a.deps.SessionProcessEnv == nil {
		return provider.EnvInput{}
	}
	return a.deps.SessionProcessEnv(providerName)
}

// mainHome is the user's home (Deps.MainHome). A missing resolver and a
// resolver that answers with no home are both refused before any path is
// built from it.
func (a *Service) mainHome() (provider.UserHome, error) {
	if a.deps.MainHome == nil {
		return provider.UserHome{}, provider.ErrNoHome
	}
	home, err := a.deps.MainHome()
	if err != nil {
		return provider.UserHome{}, err
	}
	if home.IsZero() {
		return provider.UserHome{}, provider.ErrNoHome
	}
	return home, nil
}

// claudeRetention is the zero Retention, which refuses the launch, when the
// dependency is missing.
func (a *Service) claudeRetention(home provider.Home, workDir string) claude.Retention {
	if a == nil || a.deps.ClaudeRetention == nil {
		return claude.Retention{}
	}
	return a.deps.ClaudeRetention(home, workDir)
}

func (a *Service) shutdownError() error {
	if a != nil && a.deps.ShutdownError != nil {
		return a.deps.ShutdownError
	}
	return context.Canceled
}

func (a *Service) session(threadID string) (Session, bool) {
	if a == nil || a.deps.Sessions == nil {
		return Session{}, false
	}
	return a.deps.Sessions.Get(threadID)
}

func (a *Service) isShuttingDown() bool {
	return a != nil && a.deps.IsShuttingDown != nil && a.deps.IsShuttingDown()
}

func (a *Service) ensureSession(threadID string) error {
	if a == nil || a.deps.Sessions == nil {
		return ErrMCPSessionUnavailable
	}
	return a.deps.Sessions.Ensure(threadID)
}

func (a *Service) emitErrorToThread(threadID, message string) {
	if a != nil && a.deps.EmitThreadError != nil {
		a.deps.EmitThreadError(threadID, message)
	}
}

func (a *Service) emitWireErrorToThread(threadID, message string) {
	if a != nil && a.deps.EmitWireError != nil {
		a.deps.EmitWireError(threadID, message)
	}
}

// mcpStatusCacheTTL bounds how long a provider-derived status entry
// stays "fresh" before the popup will hit the ephemeral fetcher on
// next read. Live thread sessions overwrite entries continuously
// (free path), so this only matters for inactive-thread reads. 30s
// keeps the popup snappy on rapid open/close without re-spawning the
// CLI every time, while ensuring a stale "needs-auth" after a real
// sign-in flips within a popup-open of the OAuth invalidate firing.
const mcpStatusCacheTTL = 30 * time.Second

// mcpStatus returns the lazy-init status cache. Tests building a
// bare *Service via &App{...} get a working cache on first call without
// pre-wiring; production wiring doesn't need an explicit init.
func (a *Service) mcpStatus() *mcpstatus.Cache {
	a.statusCacheOnce.Do(func() {
		if a.statusCache == nil {
			a.statusCache = mcpstatus.NewCache(mcpStatusCacheTTL, &appMCPStatusBus{app: a})
		}
	})
	return a.statusCache
}

// StatusCache exposes the shared status cache to the root session-event
// adapter. Provider notifications and binding reads must use the same cache.
func (a *Service) StatusCache() *mcpstatus.Cache {
	return a.mcpStatus()
}

// appMCPStatusBus wires every cache Put / Invalidate into the
// `mcp:status` event channel so the frontend store can update
// reactively without polling. Failure to emit (transport not yet
// wired during early startup) is silent — the cache state still
// stands; the UI hydrates on its next MCP server listing.
type appMCPStatusBus struct {
	app *Service
}

func (b *appMCPStatusBus) Emit(s mcpstatus.ServerStatus) {
	if b.app == nil {
		return
	}
	b.app.emit(StatusChannel.With(s))
}

// claudeConfig returns the lazy-init Claude config-file adapter bound to
// the main home's `.claude.json`. Tests can pre-populate a.claudeConfigStore
// before calling this.
func (a *Service) claudeConfig() (*claudeconfig.Store, error) {
	if a.claudeConfigStore != nil {
		return a.claudeConfigStore, nil
	}
	a.claudeConfigOnce.Do(func() {
		home, err := a.mainHome()
		if err != nil {
			a.claudeConfigErr = err
			return
		}
		json, err := home.Home().ClaudeConfigJSON()
		if err != nil {
			a.claudeConfigErr = err
			return
		}
		dir, err := home.Home().ClaudeConfigDir()
		if err != nil {
			a.claudeConfigErr = err
			return
		}
		a.claudeConfigStore, a.claudeConfigErr = claudeconfig.New(json, dir)
	})
	if a.claudeConfigErr != nil {
		return nil, fmt.Errorf("claude config: %w", a.claudeConfigErr)
	}
	return a.claudeConfigStore, nil
}

// ClaudeConfig exposes the provider-native config adapter to adjacent root
// services that share Claude's MCP configuration source.
func (a *Service) ClaudeConfig() (*claudeconfig.Store, error) {
	return a.claudeConfig()
}

// codexConfig returns the lazy-init Codex TOML adapter bound to the main
// home's `.codex/config.toml`. Same test-injection pattern as claudeConfig.
func (a *Service) codexConfig() (*codexconfig.Store, error) {
	if a.codexConfigStore != nil {
		return a.codexConfigStore, nil
	}
	a.codexConfigOnce.Do(func() {
		home, err := a.mainHome()
		if err != nil {
			a.codexConfigErr = err
			return
		}
		dir, err := home.Home().CodexDir()
		if err != nil {
			a.codexConfigErr = err
			return
		}
		a.codexConfigStore = codexconfig.New(codexconfig.PathIn(dir))
	})
	if a.codexConfigErr != nil {
		return nil, fmt.Errorf("codex config: %w", a.codexConfigErr)
	}
	return a.codexConfigStore, nil
}

// CodexConfig exposes the provider-native config adapter for focused root
// integration tests and adjacent adapters.
func (a *Service) CodexConfig() (*codexconfig.Store, error) {
	return a.codexConfig()
}

// agyConfig returns the lazy-init Antigravity MCP JSON adapter bound to the
// main home's `.gemini/config/mcp_config.json`.
func (a *Service) agyConfig() (*agyconfig.Store, error) {
	if a.agyConfigStore != nil {
		return a.agyConfigStore, nil
	}
	a.agyConfigOnce.Do(func() {
		home, err := a.mainHome()
		if err != nil {
			a.agyConfigErr = err
			return
		}
		a.agyConfigStore = agyconfig.New(agyconfig.PathForHome(home.Dir()))
	})
	if a.agyConfigErr != nil {
		return nil, fmt.Errorf("agy config: %w", a.agyConfigErr)
	}
	return a.agyConfigStore, nil
}
