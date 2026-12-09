package mcpapp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"agent-overflow/internal/claudeconfig"
	"agent-overflow/internal/codexconfig"
	"agent-overflow/internal/mcpstatus"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
)

// ThreadMCPServer is the per-thread MCP row the composer menu renders.
// The provider session is the source of truth for what a thread can
// actually see (Source "session"); when no session is live the row
// comes from provider-native config plus the status cache (Source
// "config"). The shape deliberately carries no command/args/env/headers
// — server config can hold live tokens and this shape flows to the
// wire (see claude.MCPServerStatus's config rationale).
type ThreadMCPServer struct {
	Provider string `json:"provider"`
	Name     string `json:"name"`
	// Status is a mcpstatus.Status string ("not-started", "connected",
	// "needs-auth", "failed", "starting", "disabled", "unknown").
	Status string   `json:"status"`
	Error  string   `json:"error,omitempty"`
	Tools  []string `json:"tools,omitempty"`
	// Scope is provider vocabulary: Claude session rows report the
	// CLI's own scope ("user", "project", "local", "dynamic" for
	// plugin servers), config rows report the claudeconfig source
	// ("user", "local", "plugin", "project"). Codex rows carry no
	// scope.
	Scope string `json:"scope,omitempty"`
	// AuthStatus is Codex's own auth enum for the row —
	// "unsupported" | "notLoggedIn" | "bearerToken" | "oAuth" | "unknown"
	// (`McpAuthStatus`, codex >= 0.147) — carried through so the UI can
	// tell a failed server that HAS an OAuth grant (offer "Sign in
	// again") from one that never needed credentials. "unknown" means
	// the server's OAuth support could not be determined, which is a
	// statement about the PROBE, not about the server: the codex
	// projection puts it in the evidence-decides set alongside
	// "unsupported"/"bearerToken"/"oAuth" rather than the give-up set
	// (internal/provider/codex/mcpstatus.go).
	// Session rows carry it from the live list; config rows carry the
	// cache's copy (the ephemeral fetch records it). Empty on Claude
	// rows and on config rows the cache has never seen.
	AuthStatus string `json:"authStatus,omitempty"`
	// Disabled is the saved preference, independent of runtime Status.
	Disabled bool `json:"disabled"`
	// ToggleDisabledReason is empty when this surface can change the preference.
	ToggleDisabledReason string `json:"toggleDisabledReason,omitempty"`
	// Source is "session" when the row is live provider truth for this
	// thread, "config" when it is the config+cache fallback.
	Source string `json:"source"`
	// Stale marks a config row whose Status is a last-known value from
	// an expired cache entry. Membership is still real — the menu keeps
	// rendering the row — but the frontend chains a background status
	// refresh instead of trusting it.
	Stale bool `json:"stale,omitempty"`
}

const (
	mcpRowSourceSession = "session"
	mcpRowSourceConfig  = "config"

	// mcpScopeClaudeAI marks claude.ai cloud connectors in Claude's
	// mcp_status response. Out of scope for AO's menu — they belong to
	// the claude.ai account, not the local workspace.
	mcpScopeClaudeAI = "claudeai"
)

// ListThreadMcpServers returns the MCP servers as THIS thread sees
// them. With a live session the provider process answers (Claude
// `mcp_status`, Codex `mcpServerStatus/list` scoped by threadId) —
// including plugin/project-layer servers AO's config files know nothing
// about. Without one, the provider-native config plus the status cache
// stand in, labeled Source "config" so the UI can say the rows describe
// what the next session will get rather than a running one.
func (a *Service) ListThreadMcpServers(threadID string) ([]ThreadMCPServer, error) {
	if a.store == nil {
		return nil, errors.New("list thread mcp servers: store unavailable")
	}
	t, err := a.store.GetThread(threadID)
	if err != nil {
		return nil, fmt.Errorf("list thread mcp servers: load thread: %w", err)
	}
	if sess, ok := a.session(threadID); ok {
		ctx, cancel := context.WithTimeout(a.lifeCtx(), mcpLiveApplyTimeout)
		defer cancel()
		switch {
		case sess.Claude != nil:
			rows, err := claudeSessionMCPRows(ctx, sess.Claude)
			if err != nil {
				return nil, fmt.Errorf("list thread mcp servers: %w", err)
			}
			return rows, nil
		case sess.Codex != nil:
			rows, err := a.codexSessionMCPRows(ctx, sess.Codex)
			if err != nil {
				return nil, fmt.Errorf("list thread mcp servers: %w", err)
			}
			return rows, nil
		}
	}
	return a.ListWorkspaceMcpServers(t.Provider, t.WorkspacePath)
}

// ListWorkspaceMcpServers returns the config+cache view of a
// provider's MCP servers for a workspace — what a session started
// there would get. Backs the composer's draft/new-thread menu and the
// no-live-session fallback of ListThreadMcpServers. For Claude,
// membership is fully config-derived with zero spawns (user/local
// entries, enabled plugins' manifests, .mcp.json files) and
// `disabledMcpServers` is read from the workspace's canonical project
// entry — a worktree shares the main checkout's toggles, exactly like
// the CLI. For Codex the `enabled` flag is global and workspacePath is
// ignored.
func (a *Service) ListWorkspaceMcpServers(providerName, workspacePath string) ([]ThreadMCPServer, error) {
	switch providerName {
	case mcpProviderClaude:
		return a.claudeConfigMCPRows(workspacePath)
	case mcpProviderCodex:
		return a.codexConfigMCPRows()
	case mcpProviderAgy:
		return a.agyConfigMCPRows()
	default:
		return nil, fmt.Errorf("%w: %s", ErrMCPProviderUnsupported, providerName)
	}
}

// SetThreadMcpServerEnabled toggles one MCP server for a thread the
// way the thread's provider does it natively. Claude with a live
// session: `mcp_toggle`, which disconnects/reconnects the server AND
// persists the name into the canonical project entry's
// `disabledMcpServers` — the CLI owns the config write (it is
// debounced CLI-side, so AO never double-writes or reads it back to
// confirm). Claude without a live session: AO writes the same list directly,
// keyed identically (claudeconfig.ProjectKey). Codex: the global `enabled`
// flag in ~/.codex/config.toml,
// hot-reloaded into this thread's live session when there is one.
// Other running threads keep their current state until their next
// session start — provider-native semantics, by design.
func (a *Service) SetThreadMcpServerEnabled(threadID, name string, enabled bool) error {
	if a.store == nil {
		return errors.New("set thread mcp server enabled: store unavailable")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("set thread mcp server enabled: server name is required")
	}
	t, err := a.store.GetThread(threadID)
	if err != nil {
		return fmt.Errorf("set thread mcp server enabled: load thread: %w", err)
	}
	switch t.Provider {
	case string(provider.Claude):
		return a.setClaudeThreadMCPEnabled(t, name, enabled)
	case string(provider.Codex):
		return a.setCodexMCPEnabled(t.ID, name, enabled)
	case string(provider.Agy):
		return a.setAgyMCPEnabled(name, enabled)
	default:
		return fmt.Errorf("%w: %s", ErrMCPProviderUnsupported, t.Provider)
	}
}

// SetWorkspaceMcpServerEnabled is the draft-composer counterpart of
// SetThreadMcpServerEnabled: no thread row exists yet, so the toggle
// goes straight to provider-native config for the workspace a new
// thread would start in.
func (a *Service) SetWorkspaceMcpServerEnabled(providerName, workspacePath, name string, enabled bool) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("set workspace mcp server enabled: server name is required")
	}
	switch providerName {
	case mcpProviderClaude:
		return a.setClaudeWorkspaceMCPDisabled(workspacePath, name, !enabled)
	case mcpProviderCodex:
		return a.setCodexMCPEnabled("", name, enabled)
	case mcpProviderAgy:
		return a.setAgyMCPEnabled(name, enabled)
	default:
		return fmt.Errorf("%w: %s", ErrMCPProviderUnsupported, providerName)
	}
}

// ---------------- Claude ----------------

func (a *Service) setClaudeThreadMCPEnabled(t store.Thread, name string, enabled bool) error {
	if sess, ok := a.session(t.ID); ok && sess.Claude != nil {
		ctx, cancel := context.WithTimeout(a.lifeCtx(), mcpLiveApplyTimeout)
		defer cancel()
		if err := sess.Claude.ToggleMCPServer(ctx, name, enabled); err != nil {
			return err
		}
		a.mcpStatus().Invalidate(mcpstatus.Key{Provider: mcpstatus.ProviderClaude, Name: name})
		return nil
	}
	return a.setClaudeWorkspaceMCPDisabled(t.WorkspacePath, name, !enabled)
}

func (a *Service) setClaudeWorkspaceMCPDisabled(workspacePath, name string, disabled bool) error {
	workspacePath = strings.TrimSpace(workspacePath)
	if workspacePath == "" {
		return errors.New("set claude mcp disabled: workspace path is required")
	}
	st, err := a.claudeConfig()
	if err != nil {
		return err
	}
	if err := st.SetDisabled(workspacePath, name, disabled); err != nil {
		return fmt.Errorf("set claude mcp disabled: %w", err)
	}
	a.mcpStatus().Invalidate(mcpstatus.Key{Provider: mcpstatus.ProviderClaude, Name: name})
	return nil
}

// claudeSessionMCPRows projects a live session's `mcp_status` answer
// onto menu rows. claude.ai cloud connectors are filtered out; plugin
// servers arrive with scope "dynamic" and their qualified
// `plugin:<plugin>:<server>` name, which is also the name mcp_toggle
// expects back.
func claudeSessionMCPRows(ctx context.Context, sess *claude.Session) ([]ThreadMCPServer, error) {
	statuses, err := sess.QueryMCPStatus(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]ThreadMCPServer, 0, len(statuses))
	for _, st := range statuses {
		if st.Scope == mcpScopeClaudeAI {
			continue
		}
		mapped := claude.MCPStatusFromRaw(st.Status)
		rows = append(rows, ThreadMCPServer{
			Provider: mcpProviderClaude,
			Name:     st.Name,
			Status:   string(mapped),
			Error:    sanitizeMCPError(st.Error),
			Tools:    st.ToolNames(),
			Scope:    st.Scope,
			Disabled: mapped == mcpstatus.StatusDisabled,
			Source:   mcpRowSourceSession,
		})
	}
	sortThreadMCPServers(rows)
	return rows, nil
}

func (a *Service) claudeConfigMCPRows(workspacePath string) ([]ThreadMCPServer, error) {
	st, err := a.claudeConfig()
	if err != nil {
		return nil, err
	}
	servers, err := st.ListServers(workspacePath)
	if err != nil {
		return nil, fmt.Errorf("list claude mcp servers: %w", err)
	}
	cached := a.cachedMCPStatusByName(mcpstatus.ProviderClaude)
	rows := make([]ThreadMCPServer, 0, len(servers))
	for _, srv := range servers {
		if srv.Source == claudeconfig.SourceCloud {
			continue
		}
		rows = append(rows, configMCPRow(mcpProviderClaude, srv.Name, string(srv.Source), srv.Disabled, cached))
	}
	sortThreadMCPServers(rows)
	return rows, nil
}

// ---------------- Codex ----------------

// setCodexMCPEnabled writes the global `enabled` flag and, when
// reloadThreadID names a thread with a live Codex session, hot-reloads
// that session so the toggle applies without a restart (pass "" for the
// no-thread workspace toggle). The reload is async: enabling can mean a
// cold server spawn, and the menu click shouldn't block on it.
func (a *Service) setCodexMCPEnabled(reloadThreadID, name string, enabled bool) error {
	st, err := a.codexConfig()
	if err != nil {
		return err
	}
	if reloadThreadID != "" {
		if sess, ok := a.session(reloadThreadID); ok && sess.Codex != nil {
			ctx, cancel := context.WithTimeout(a.lifeCtx(), mcpLiveApplyTimeout)
			defer cancel()
			rows, err := a.codexSessionMCPRows(ctx, sess.Codex)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.Name == name && row.ToggleDisabledReason != "" {
					return errors.New(row.ToggleDisabledReason)
				}
			}
		}
	}
	if err := st.SetEnabled(name, enabled); err != nil {
		return fmt.Errorf("set codex mcp enabled: %w", err)
	}
	a.mcpStatus().Invalidate(mcpstatus.Key{Provider: mcpstatus.ProviderCodex, Name: name})
	if reloadThreadID == "" {
		return nil
	}
	sess, ok := a.session(reloadThreadID)
	if !ok || sess.Codex == nil {
		return nil
	}
	sess.Codex.ForgetMCPStartupState(name)
	a.requestCodexMCPReload(reloadThreadID, name)
	return nil
}

// codexMCPReloadState coalesces concurrent live-reload requests for one
// thread's Codex session. Present in Service.codexReloads exactly while a
// reload runner is live for the thread.
type codexMCPReloadState struct {
	rerun bool
	names map[string]struct{}
}

// CodexReloadRunningForTesting reports whether a reload runner is live for
// threadID. A request registers its runner before returning, so a test that
// sees false after its requests knows every reload RPC they caused has
// settled.
func (a *Service) CodexReloadRunningForTesting(threadID string) bool {
	a.codexReloadsMu.Lock()
	defer a.codexReloadsMu.Unlock()
	_, ok := a.codexReloads[threadID]
	return ok
}

// requestCodexMCPReload schedules an async `config/mcpServer/reload` on
// the thread's live Codex session. The RPC is a level trigger — it
// re-reads the whole config — so N requests while one is in flight
// (several OAuth completions landing together, a fast toggle run)
// collapse into a single follow-up run instead of N stacked round-trips;
// the follow-up re-reads config written by every request it absorbed.
//
// A reload failure surfaces through emitWireErrorToThread: by the time
// the RPC settles the triggering call has long returned, and the
// stopped-thread gate is what should decide whether an error for a
// since-closed thread still matters (Bug B5 / invariant 29). The one
// silent path is app shutdown — a timeout is a real failure the user
// sees.
func (a *Service) requestCodexMCPReload(threadID, name string) {
	a.codexReloadsMu.Lock()
	if st, ok := a.codexReloads[threadID]; ok {
		st.rerun = true
		st.names[name] = struct{}{}
		a.codexReloadsMu.Unlock()
		return
	}
	leave, admitted := a.work.Enter()
	if !admitted {
		a.codexReloadsMu.Unlock()
		return
	}
	if a.codexReloads == nil {
		a.codexReloads = map[string]*codexMCPReloadState{}
	}
	st := &codexMCPReloadState{names: map[string]struct{}{name: {}}}
	a.codexReloads[threadID] = st
	a.codexReloadsMu.Unlock()

	a.work.GoEntered(leave, func() {
		for {
			err := a.runCodexMCPReload(threadID)

			a.codexReloadsMu.Lock()
			names := make([]string, 0, len(st.names))
			for name := range st.names {
				names = append(names, name)
			}
			rerun := st.rerun
			st.rerun = false
			if !rerun {
				delete(a.codexReloads, threadID)
			}
			a.codexReloadsMu.Unlock()

			for _, name := range names {
				a.mcpStatus().Invalidate(mcpstatus.Key{Provider: mcpstatus.ProviderCodex, Name: name})
			}
			if err != nil && a.lifeCtx().Err() == nil {
				a.emitWireErrorToThread(threadID, fmt.Sprintf("mcp: live reload failed: %s", sanitizeMCPError(err.Error())))
			}
			if !rerun {
				return
			}
		}
	})
}

// runCodexMCPReload performs one bounded reload RPC. A session that is
// gone by now is a no-op, not an error: the next session start loads
// the current config anyway, so there is nothing left to reload and
// nothing to report.
func (a *Service) runCodexMCPReload(threadID string) error {
	sess, ok := a.session(threadID)
	if !ok || sess.Codex == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(a.lifeCtx(), mcpLiveApplyTimeout)
	defer cancel()
	return sess.Codex.RefreshMCPServers(ctx)
}

// codexSessionMCPRows merges the live session's thread-scoped
// `mcpServerStatus/list` (every server the thread actually loaded,
// including plugin/project layers) with the config file's disabled
// entries omitted by older providers. Saved preferences remain separate
// from the runtime state and from whether AO can edit the server.
//
// Codex 0.150's runtimeStatus is the current thread manager's lifecycle
// state and wins over retained startup notifications. Older servers and
// entries whose runtimeStatus is unavailable still use a retained terminal
// startup state because the list's serverInfo/tools inference describes a
// fresh probe rather than that thread's manager. When both sources report
// failure, the retained notification supplies the error text the list omits.
// The list stays the membership answer, so a startup state for a removed
// server has no row to land on.
func (a *Service) codexSessionMCPRows(ctx context.Context, sess *codex.Session) ([]ThreadMCPServer, error) {
	list, err := sess.ListMCPServerStatuses(ctx)
	if err != nil {
		return nil, err
	}
	st, err := a.codexConfig()
	if err != nil {
		return nil, err
	}
	servers, err := st.ListServers()
	if err != nil {
		return nil, fmt.Errorf("list codex mcp servers: %w", err)
	}
	configured := make(map[string]codexconfig.Server, len(servers))
	for _, srv := range servers {
		configured[srv.Name] = srv
	}
	startupStates := sess.MCPStartupStates()
	rows := make([]ThreadMCPServer, 0, len(list.Data))
	seen := make(map[string]struct{}, len(list.Data))
	for _, entry := range list.Data {
		row := ThreadMCPServer{
			Provider:   mcpProviderCodex,
			Name:       entry.Name,
			AuthStatus: entry.AuthStatus,
			Tools:      entry.ToolNames(),
			Source:     mcpRowSourceSession,
		}
		row.Status = string(codex.MCPStatusFromList(entry))
		if u, ok := startupStates[entry.Name]; ok && u.TerminalFailure() {
			notificationStatus := string(codex.MCPStatusFromNotif(u))
			if entry.RuntimeStatus == nil {
				row.Status = notificationStatus
			}
			if row.Status == notificationStatus {
				row.Error = sanitizeMCPError(u.Error)
				row.Tools = nil
			}
		}
		applyCodexMCPPreference(&row, configured)
		// Without a current runtime, an off preference is stronger evidence
		// than the status probe's missing connection or retained startup error.
		if row.Disabled && entry.RuntimeStatus == nil {
			row.Status = string(mcpstatus.StatusDisabled)
			row.Tools = nil
			row.Error = ""
		}
		rows = append(rows, row)
		seen[entry.Name] = struct{}{}
	}
	for _, srv := range servers {
		if _, ok := seen[srv.Name]; ok || srv.Enabled {
			continue
		}
		rows = append(rows, ThreadMCPServer{
			Provider: mcpProviderCodex,
			Name:     srv.Name,
			Status:   string(mcpstatus.StatusDisabled),
			Disabled: true,
			Source:   mcpRowSourceConfig,
		})
	}
	sortThreadMCPServers(rows)
	return rows, nil
}

func applyCodexMCPPreference(row *ThreadMCPServer, configured map[string]codexconfig.Server) {
	if row.Status == string(mcpstatus.StatusDisabled) {
		row.Tools = nil
		row.Error = ""
	}
	srv, ok := configured[row.Name]
	if !ok {
		row.Disabled = row.Status == string(mcpstatus.StatusDisabled)
		row.ToggleDisabledReason = "This server is managed outside the Codex user configuration."
		return
	}
	row.Disabled = !srv.Enabled
	// Codex omits runtimeStatus when its loaded configuration differs from
	// the latest effective configuration. Explicit disabled with a saved on
	// preference therefore reflects an overriding provider configuration.
	if srv.Enabled && row.Status == string(mcpstatus.StatusDisabled) {
		row.ToggleDisabledReason = "This server is disabled by the provider configuration."
	}
}

// CodexSessionMCPRows exposes the live-session projection to the app shell's
// focused integration tests without duplicating provider row-merging policy.
func (a *Service) CodexSessionMCPRows(ctx context.Context, sess *codex.Session) ([]ThreadMCPServer, error) {
	return a.codexSessionMCPRows(ctx, sess)
}

func (a *Service) codexConfigMCPRows() ([]ThreadMCPServer, error) {
	st, err := a.codexConfig()
	if err != nil {
		return nil, err
	}
	servers, err := st.ListServers()
	if err != nil {
		return nil, fmt.Errorf("list codex mcp servers: %w", err)
	}
	cached := a.cachedMCPStatusByName(mcpstatus.ProviderCodex)
	rows := make([]ThreadMCPServer, 0, len(servers))
	for _, srv := range servers {
		rows = append(rows, configMCPRow(mcpProviderCodex, srv.Name, "", !srv.Enabled, cached))
	}
	// No cache-only merge for Codex: config.toml enumerates the global
	// server set completely, and a cached name it doesn't carry is a
	// project-layer server from whatever cwd fed the cache — surfacing
	// it here would leak it across workspaces. Project-layer servers
	// show through live-session truth (codexSessionMCPRows).
	sortThreadMCPServers(rows)
	return rows, nil
}

// ---------------- Antigravity ----------------

func (a *Service) agyConfigMCPRows() ([]ThreadMCPServer, error) {
	st, err := a.agyConfig()
	if err != nil {
		return nil, err
	}
	servers, err := st.ListServers()
	if err != nil {
		return nil, fmt.Errorf("list agy mcp servers: %w", err)
	}
	cached := a.cachedMCPStatusByName(mcpstatus.ProviderAgy)
	rows := make([]ThreadMCPServer, 0, len(servers))
	for _, srv := range servers {
		rows = append(rows, configMCPRow(mcpProviderAgy, srv.Name, "", srv.Disabled, cached))
	}
	sortThreadMCPServers(rows)
	return rows, nil
}

func (a *Service) setAgyMCPEnabled(name string, enabled bool) error {
	st, err := a.agyConfig()
	if err != nil {
		return err
	}
	if err := st.SetDisabled(name, !enabled); err != nil {
		return fmt.Errorf("set agy mcp enabled: %w", err)
	}
	a.mcpStatus().Invalidate(mcpstatus.Key{Provider: mcpstatus.ProviderAgy, Name: name})
	return nil
}

// ---------------- shared row shaping ----------------

// configMCPRow builds a config-sourced row: disabled state comes from
// the config file, connection status from the cache when it has an
// entry (a disabled server's cached status is stale by definition, so
// it reports "disabled" instead). An expired cache entry still lends
// its last-known status, marked Stale.
func configMCPRow(providerName, name, scope string, disabled bool, cached map[string]mcpstatus.CachedStatus) ThreadMCPServer {
	row := ThreadMCPServer{
		Provider: providerName,
		Name:     name,
		Status:   string(mcpstatus.StatusUnknown),
		Scope:    scope,
		Disabled: disabled,
		Source:   mcpRowSourceConfig,
	}
	if disabled {
		row.Status = string(mcpstatus.StatusDisabled)
		return row
	}
	// A cached "disabled" is another workspace's view (this row's config
	// says enabled) — keep the status unknown rather than contradicting
	// the toggle.
	if cs, ok := cached[name]; ok && cs.Status != mcpstatus.StatusDisabled {
		row.Status = string(cs.Status)
		row.Error = cs.Error
		row.Tools = cs.Tools
		// Without this an inactive thread's failed-oAuth row could never
		// offer "Sign in again" — the exact dead end the auth enum exists
		// to remove, on the most common (no live session) path.
		row.AuthStatus = cs.AuthStatus
		row.Stale = !cs.Fresh
	}
	return row
}

func (a *Service) cachedMCPStatusByName(prov mcpstatus.Provider) map[string]mcpstatus.CachedStatus {
	snapshot := a.mcpStatus().SnapshotProviderWithFreshness(prov)
	out := make(map[string]mcpstatus.CachedStatus, len(snapshot))
	for _, entry := range snapshot {
		out[entry.Name] = entry
	}
	return out
}

func sortThreadMCPServers(rows []ThreadMCPServer) {
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
}
