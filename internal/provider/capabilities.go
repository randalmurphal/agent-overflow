package provider

type ContextControl uint8

const (
	NoContextControl ContextControl = iota
	ModelCapacity
	CompactWindow
	FixedWindow
)

type ModelCatalogSource string

const (
	// StaticModelCatalog — the shipped list is the whole answer.
	StaticModelCatalog ModelCatalogSource = "static"
	// CodexLiveModelCatalog — app-server `model/list` REPLACES the shipped
	// list; a model missing from it is authoritatively unavailable.
	CodexLiveModelCatalog ModelCatalogSource = "codex_live"
	// ClaudeProbeEnrichedCatalog — the shipped list is merged with the models
	// the zero-token account probe's `initialize` response reports. The wire
	// ENRICHES (capability flags) and EXTENDS (models we don't ship yet) the
	// lookup list and decides which rows pickers offer; rows it omits stay for
	// capability lookup, marked ProviderUnlisted. See internal/claudemodels.
	ClaudeProbeEnrichedCatalog ModelCatalogSource = "claude_probe"
	// ACPLiveModelCatalog — discovered live over ACP configOptions (zero-token
	// probe on the live or ephemeral ACP connection).
	ACPLiveModelCatalog ModelCatalogSource = "acp_live"
)

// IsLive reports whether the provider's model catalog is fetched live from the
// provider runtime (so remembered user choices outlive temporary catalog
// unavailability instead of being coerced against a static list).
func (s ModelCatalogSource) IsLive() bool {
	return s == CodexLiveModelCatalog || s == ACPLiveModelCatalog
}

type BackgroundTerminalCleaner string

const (
	NoBackgroundTerminalCleaner    BackgroundTerminalCleaner = ""
	CodexBackgroundTerminalCleaner BackgroundTerminalCleaner = "codex"
)

type ImageIngestion string

const (
	// InlineImageIngestion (the zero value, the safe default) sends image bytes
	// inline as base64 in the message body — headless Claude, whose Anthropic
	// Messages API has no local-path image source.
	InlineImageIngestion ImageIngestion = ""
	// PathImageIngestion sends each image's on-disk PATH and lets the provider read
	// the file itself — claude-tui pastes the path into the real TUI composer, and
	// Codex takes a `localImage` input item (which also earns Codex's native
	// numbered "<image name=…>" tag). The app resolves these attachments to a Path
	// rather than bytes (resolveSendMessageAttachments).
	PathImageIngestion ImageIngestion = "path"
)

// ResumeTranscript is where a provider keeps the transcript a resume reads,
// for a check before a start tears the running session down.
type ResumeTranscript string

const (
	// NoResumeTranscript: nothing to check before the start. Codex refuses
	// thread/resume of a thread it no longer has, after the start.
	NoResumeTranscript ResumeTranscript = ""
	// ClaudeProjectsTranscript: a session JSONL under the account's Claude
	// projects directory, which sessionfork.ResumeTranscriptGone checks.
	ClaudeProjectsTranscript ResumeTranscript = "claude_projects"
)

// AccountMode describes how AO manages provider accounts and credentials.
type AccountMode string

const (
	// AccountModeNone: the provider does not have its own account surface
	// (claude-tui shares claude's login and billing).
	AccountModeNone AccountMode = ""
	// AccountModeSingle: AO observes the provider's single native login
	// (identity, usage, canonical sign-in when unauthenticated) without copying,
	// swapping, or vaulting credentials across multiple accounts.
	AccountModeSingle AccountMode = "single"
	// AccountModeMulti: AO manages saved credential slots, account switching,
	// and auto-switch pools.
	AccountModeMulti AccountMode = "multi"
)

// RollbackGranularity describes the unit at which a provider can truncate its
// native conversation history during revert / edit-and-resend.
type RollbackGranularity string

const (
	RollbackNone RollbackGranularity = ""
	// RollbackTurn truncates on a turn boundary (Codex thread/revert & fork).
	RollbackTurn RollbackGranularity = "turn"
	// RollbackItem truncates at an exact user message item (Claude JSONL slice).
	RollbackItem RollbackGranularity = "item"
)

// Capabilities names provider-level behavior that app code can depend on.
// Concrete protocol routing still belongs at the call site or in
// provider-specific code, so fields that require provider-specific plumbing use
// typed values instead of generic booleans.
type Capabilities struct {
	ModelCatalog              ModelCatalogSource
	BackgroundTerminalCleaner BackgroundTerminalCleaner
	ImageIngestion            ImageIngestion
	// EnforcesRuntimeMode reports whether the provider's session config
	// actually applies the thread's RuntimeMode. False means the thread row's
	// runtime mode is inert for this provider — permissions are governed
	// somewhere we do not drive (claude-tui hands them to the real TUI).
	//
	// Callers that treat a runtime mode as a guarantee rather than a
	// preference — a workflow phase's `access` declaration is the one that
	// exists today — must refuse to start on a provider where this is false,
	// instead of running unenforced under a mode nothing reads.
	EnforcesRuntimeMode bool
	// ReadOnlyOnOwnProcess says a read-only session runs on a provider
	// process that hosts only read-only sessions, so a change into or out of
	// read-only moves the session instead of applying live (agy: its
	// read-only guard is a hook every session on the process runs).
	ReadOnlyOnOwnProcess bool
	// ResumeTranscript says how a start can tell, before it stops anything,
	// that the provider no longer has the session it resumes.
	ResumeTranscript ResumeTranscript
	// OwnThreadHomes reports whether the provider's threads can have a
	// provider home of their own. claude-tui shares Claude's login, so it
	// answers as Claude does.
	OwnThreadHomes bool
	// DedicatedAccounts reports whether a thread of the provider can be bound
	// to a dedicated account: a login of its own, in a provider home of its
	// own, outside the account pool. Only Claude and Codex threads can. A
	// claude-tui thread cannot, though it shares Claude's login, and
	// Antigravity is single-account and never can.
	DedicatedAccounts bool
	// ReadsDedicatedUsage reports whether the app reads a dedicated account's
	// usage itself, from the provider's usage endpoint. Claude's sessions
	// report none, so its is read. A Codex session reports its account's
	// usage on its own stream, and none is read for it.
	ReadsDedicatedUsage bool
	// SessionProcessHoldsAccount reports whether a session of a thread bound
	// to a dedicated account runs on a process of its own, which holds the
	// account until it exits. Claude's does. A Codex session runs on a pooled
	// app-server that holds the account for the connection lifetime.
	SessionProcessHoldsAccount bool
	// SwitchesSessions reports whether a thread of the provider can end its
	// live session and start its next one, on this provider or another,
	// in the same thread. claude-tui cannot: the person drives its
	// terminal, so no turn end is the app's to read.
	SwitchesSessions bool
	// UsageFamily normalizes dependent provider surfaces (like claude-tui) to
	// their parent billing/usage family.
	UsageFamily    ProviderKind
	ContextControl ContextControl
	// StandardContextWindow and ExtendedContextWindow are the provider-level
	// fallback context windows when a model has no explicit window options.
	StandardContextWindow int
	ExtendedContextWindow int
	// SupportsAppManagedMCP reports whether the provider accepts AO's
	// loopback HTTP MCP servers (browser, remote tools, thread tools).
	SupportsAppManagedMCP bool
	// SupportsWorkflowMCP reports whether the provider accepts ao-workflow-tools.
	SupportsWorkflowMCP bool
	// SupportsTrackerMCP reports whether the provider accepts ao-tracker-tools.
	// agy does not: it admits without a prompt only the app servers it
	// trusts (agy/flavor.go recordSessionMCPTrust), and the tracker tools are
	// not one of them.
	SupportsTrackerMCP bool
	// SupportsAppendSystemPrompt reports whether the provider can append
	// instructions / agent guide text to its system prompt.
	SupportsAppendSystemPrompt bool
	// HidesMCPInstructions reports that the provider never shows the model
	// an MCP server's `initialize` instructions. AO's server guides then
	// ride the session's appended prompt instead.
	HidesMCPInstructions bool
	// SupportsOwnMemory reports whether the provider has a native memory
	// feature that AO can toggle off for assistants.
	SupportsOwnMemory bool
	// MemoryHookLeavesNotes reports that the provider's memory hook can
	// leave notes beside a thread's memory records for the app to take at
	// the end of a turn (agy: delivery running without confirmation from
	// its history, agy.MemoryUnconfirmedNote).
	MemoryHookLeavesNotes bool
	// AssistantBlockInMemoryHook reports that an assistant's instructions
	// reach the provider through its memory hook, because it keeps the
	// appended prompt a conversation opened with across a resume (agy). The
	// appended prompt then leaves them out.
	AssistantBlockInMemoryHook bool
	// SharesMCPConnections says a process of the provider connects to an MCP
	// server once for all its sessions and fixes an open session's servers
	// (agy). The app then gives a process shared endpoints named for their
	// tool lists, and reopens a session whose tools changed.
	SharesMCPConnections bool
	// MaxMCPWaitSeconds caps wait_seconds on AO's built-in MCP tools when the
	// provider enforces a shorter per-call timeout that AO cannot raise via
	// session config (for example, agy 1.5.16's hardcoded 180s MCP call
	// timeout with no ACP timeoutSeconds field). Zero means no cap below the
	// tool's own maximum.
	MaxMCPWaitSeconds int
	// AccountMode describes whether AO manages a multi-account credential
	// vault, observes a single native login, or exposes no account surface.
	AccountMode AccountMode
	// RollbackGranularity reports whether and at what granularity the provider
	// supports anchored conversation rollback.
	RollbackGranularity RollbackGranularity
	// SteersActiveTurn reports whether a message sent while a turn runs joins
	// that turn and is bounded by it (Codex turn/steer, ACP prompt append).
	// False means mid-turn input is not bounded to the turn it joins, so a
	// flush starts its own turn and a workflow cannot steer the phase.
	SteersActiveTurn bool
	// EchoesUserMessageID reports whether the provider accepts an AO-minted
	// id for a user message and reports it back as that message's transcript
	// item id, so the row is anchored before the provider's echo arrives.
	EchoesUserMessageID bool
	// AccountSwitchReachesRunningTurns reports whether a running session
	// picks up a switched account on its next request instead of keeping the
	// old one until it reconnects.
	AccountSwitchReachesRunningTurns bool
	// KeysTaskListBySession reports whether the provider keys its task list
	// by SessionOptions.TaskListID (Claude's CLAUDE_CODE_TASK_LIST_ID), so a
	// session start names the list from the thread's live session.
	KeysTaskListBySession bool
}

// UsesClaudeProjectsDir reports whether the provider keeps its per-workspace
// state (session transcripts and native memory) under the Claude projects
// directory, keyed by the working directory, so a workspace move must
// relocate it.
func (c Capabilities) UsesClaudeProjectsDir() bool {
	return c.ResumeTranscript == ClaudeProjectsTranscript
}

// LearnsModelCatalogPerAccount reports whether the model catalog is learned
// from each account's identity probe, so an account switch needs a fresh
// probe before the picker reflects the new account.
func (c Capabilities) LearnsModelCatalogPerAccount() bool {
	return c.ModelCatalog == ClaudeProbeEnrichedCatalog
}

// SupportsMultipleAccounts reports whether the provider supports saved
// multi-account credential slots, switching, and auto-switch pools.
func (c Capabilities) SupportsMultipleAccounts() bool {
	return c.AccountMode == AccountModeMulti
}

// IsSingleAccount reports whether AO observes a single native login for this
// provider without multi-account credential vaulting or switching.
func (c Capabilities) IsSingleAccount() bool {
	return c.AccountMode == AccountModeSingle
}

// EffectiveMaxMCPWaitSeconds returns defaultMax bounded by this provider's
// MaxMCPWaitSeconds cap when one is configured.
func (c Capabilities) EffectiveMaxMCPWaitSeconds(defaultMax int) int {
	if c.MaxMCPWaitSeconds > 0 && c.MaxMCPWaitSeconds < defaultMax {
		return c.MaxMCPWaitSeconds
	}
	return defaultMax
}

// SupportsConversationRollback reports whether the provider supports anchored
// conversation revert / edit-and-resend.
func (c Capabilities) SupportsConversationRollback() bool {
	return c.RollbackGranularity != RollbackNone
}

func CapabilitiesForProvider(providerName string) Capabilities {
	switch providerName {
	case string(Codex):
		return Capabilities{
			ModelCatalog:               CodexLiveModelCatalog,
			BackgroundTerminalCleaner:  CodexBackgroundTerminalCleaner,
			ImageIngestion:             PathImageIngestion,
			EnforcesRuntimeMode:        true,
			OwnThreadHomes:             true,
			DedicatedAccounts:          true,
			SwitchesSessions:           true,
			UsageFamily:                Codex,
			ContextControl:             ModelCapacity,
			StandardContextWindow:      CodexStandardContextWindow,
			ExtendedContextWindow:      CodexExtendedContextWindow,
			SupportsAppManagedMCP:      true,
			SupportsWorkflowMCP:        true,
			SupportsTrackerMCP:         true,
			SupportsAppendSystemPrompt: true,
			HidesMCPInstructions:       true,
			SupportsOwnMemory:          true,
			AccountMode:                AccountModeMulti,
			RollbackGranularity:        RollbackTurn,
			SteersActiveTurn:           true,
		}
	case string(ClaudeTUI):
		// Same model catalog as headless claude (one binary, one login, so the
		// same probe answer enriches both) and no background-terminal cleaner,
		// but ingests images by pasting their on-disk path into the real TUI
		// composer. claudetui.ConfigFromOptions keeps only model / workdir /
		// resume / effort from the shared options — permission flags never reach
		// the TUI, which owns approvals itself — so RuntimeMode is inert here.
		return Capabilities{
			ModelCatalog:               ClaudeProbeEnrichedCatalog,
			ImageIngestion:             PathImageIngestion,
			ResumeTranscript:           ClaudeProjectsTranscript,
			OwnThreadHomes:             CapabilitiesForProvider(string(Claude)).OwnThreadHomes,
			UsageFamily:                Claude,
			ContextControl:             CompactWindow,
			StandardContextWindow:      ClaudeStandardContextWindow,
			ExtendedContextWindow:      ClaudeExtendedContextWindow,
			SupportsWorkflowMCP:        true,
			SupportsAppendSystemPrompt: true,
			SupportsOwnMemory:          true,
			AccountMode:                AccountModeNone,
			KeysTaskListBySession:      true,
		}
	case string(Claude):
		// Headless: base64-inlines image bytes (the zero-value ingestion); named
		// explicitly so it reads as a known provider rather than a default
		// fall-through.
		return Capabilities{
			ModelCatalog:                     ClaudeProbeEnrichedCatalog,
			EnforcesRuntimeMode:              true,
			ResumeTranscript:                 ClaudeProjectsTranscript,
			OwnThreadHomes:                   true,
			DedicatedAccounts:                true,
			ReadsDedicatedUsage:              true,
			SessionProcessHoldsAccount:       true,
			SwitchesSessions:                 true,
			UsageFamily:                      Claude,
			ContextControl:                   CompactWindow,
			StandardContextWindow:            ClaudeStandardContextWindow,
			ExtendedContextWindow:            ClaudeExtendedContextWindow,
			SupportsAppManagedMCP:            true,
			SupportsWorkflowMCP:              true,
			SupportsTrackerMCP:               true,
			SupportsAppendSystemPrompt:       true,
			SupportsOwnMemory:                true,
			AccountMode:                      AccountModeMulti,
			RollbackGranularity:              RollbackItem,
			EchoesUserMessageID:              true,
			AccountSwitchReachesRunningTurns: true,
			KeysTaskListBySession:            true,
		}
	case string(Agy):
		return Capabilities{
			ModelCatalog:               ACPLiveModelCatalog,
			EnforcesRuntimeMode:        true,
			ReadOnlyOnOwnProcess:       true,
			SwitchesSessions:           true,
			UsageFamily:                Agy,
			ContextControl:             FixedWindow,
			StandardContextWindow:      AgyStandardContextWindow,
			ExtendedContextWindow:      AgyStandardContextWindow,
			SupportsAppManagedMCP:      true,
			SupportsWorkflowMCP:        true,
			SupportsAppendSystemPrompt: true,
			HidesMCPInstructions:       true,
			SharesMCPConnections:       true,
			// agy 1.5.16 hardcodes a 180s MCP tool call timeout when ACP
			// session/new has no timeoutSeconds override; keep 30s headroom
			// so AO returns a backgrounded receipt before agy aborts the call.
			MaxMCPWaitSeconds:     150,
			AccountMode:           AccountModeSingle,
			RollbackGranularity:   RollbackItem,
			SteersActiveTurn:      true,
			EchoesUserMessageID:   true,
			MemoryHookLeavesNotes: true,

			AssistantBlockInMemoryHook: true,
		}
	default:
		return Capabilities{}
	}
}
