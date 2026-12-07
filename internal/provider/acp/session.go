package acp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agent-overflow/internal/provider"
)

const (
	chunkCoalesceWindow    = 35 * time.Millisecond
	chunkCoalesceBytes     = 2048
	interruptSettleTimeout = 5 * time.Second
)

// SessionConfig holds thread-scoped configuration for opening an ACP Session on
// a shared or dedicated Conn.
type SessionConfig struct {
	WorkDir               string
	ResumeSessionID       string
	Model                 string
	ReasoningEffort       string
	RuntimeMode           provider.RuntimeMode
	InteractionMode       provider.InteractionMode
	SystemPrompt          string
	AppendSystemPrompt    string
	AdditionalDirectories []string
	DisabledTools         []string
	MCPServers            []MCPServerConfig
	Flavor                Flavor
}

// LiveUpdate describes config changes that apply live on a running ACP Session
// without restarting it.
type LiveUpdate struct {
	Model           string
	ReasoningEffort string
	RuntimeMode     provider.RuntimeMode
	InteractionMode provider.InteractionMode
	HasModel        bool
	HasEffort       bool
	HasRuntimeMode  bool
	HasInteraction  bool
}

// PlanLiveUpdate compares launch options against target options and returns
// (update, true) when every difference can be applied live over ACP, or
// (zero, false) when a spawn-only axis changed and a restart is required.
//
// Resume, ResumeAt, and ForkSession are session lifecycle state, not config:
// a fresh thread records its SessionRef after EventInit, so those fields
// legitimately drift from LaunchOptions and are excluded from the comparison.
func PlanLiveUpdate(from, to provider.SessionOptions) (LiveUpdate, bool) {
	if from.WorkDir != to.WorkDir ||
		from.SystemPrompt != to.SystemPrompt ||
		!slices.Equal(from.DisabledTools, to.DisabledTools) {
		return LiveUpdate{}, false
	}
	var u LiveUpdate
	if from.Model != to.Model {
		u.Model = to.Model
		u.HasModel = true
	}
	if from.ReasoningEffort != to.ReasoningEffort {
		u.ReasoningEffort = string(to.ReasoningEffort)
		u.HasEffort = true
	}
	if from.RuntimeMode != to.RuntimeMode {
		u.RuntimeMode = to.RuntimeMode
		u.HasRuntimeMode = true
	}
	if from.Mode != to.Mode {
		u.InteractionMode = to.Mode
		u.HasInteraction = true
	}
	return u, true
}

type pendingPermission struct {
	rpcID       json.RawMessage
	toolCallID  string
	optionByKey map[string]string
	isUserInput bool
}

type pendingSubagentResume struct {
	ownerSessionID  string
	rawToolCallID   string
	parentToolUseID string
	turnID          string
	parentModel     string
	parentEffort    string
	rawInput        json.RawMessage
	started         NormalizedToolStart
	info            SubagentResumeInfo
	handle          SubagentResumeHandle
}

type pendingToolQuestion struct {
	toolCallID string
	questions  []provider.UserInputQuestion
	answering  bool
}

type pendingPromptConfirm struct {
	seq               uint64
	uuid              string
	content           string
	isCompact         bool
	beforeToken       any
	requireStepAnchor bool
	sawWireResp       bool
	cancelled         bool
	resolvedAnchor    string // guarded by Session.mu
	confirmed         atomic.Bool
}

type chunkBuffer struct {
	kind       provider.EventKind // EventTextDelta or EventThinking
	buf        strings.Builder
	timer      *time.Timer
	timerArmed bool
}

type pendingBackgroundCommand struct {
	ownerSessionID       string
	rawToolCallID        string
	parentToolUseID      string
	turnID               string
	minStepIdx           int
	startedAt            time.Time
	liveCheckDelay       time.Duration
	completionCheckDelay time.Duration
	completionCheckAfter time.Time
	nextCheckAt          time.Time
	retryCount           int
	promoted             bool
}

// Session represents one ACP conversation multiplexed onto a *Conn.
// Implements provider.Session.
type Session struct {
	conn            *Conn
	releaseConn     func()
	releaseConnOnce sync.Once

	threadID      string
	instanceID    string
	workDir       string
	flavor        Flavor
	onEvent       func(provider.ProviderEvent)
	approvals     provider.ApprovalRegistry
	disabledTools map[string]struct{}

	// questionActionMu serializes ask_question answer dispatch, ordinary Send
	// replies, and Interrupt so an interrupt or Send can never steal a pending
	// question mid-write or leave an orphaned follow-up prompt.
	questionActionMu sync.Mutex

	// chunkEmitMu serializes chunk flushes, EventContentBlockStop, and
	// EventUserText prompt confirmations across the read loop, the 35ms
	// coalesce timer, and finishPrompt/Interrupt goroutines. Always acquired
	// BEFORE s.mu and never while holding s.mu.
	chunkEmitMu sync.Mutex

	// bgCmdEmitMu serializes background-command promotion (EventToolStart with
	// meta_update_only) against command completion (EventBackgroundTaskTerminal /
	// EventToolComplete) so promotion never races after completion. Always
	// acquired BEFORE s.mu and never while holding s.mu or chunkEmitMu.
	bgCmdEmitMu sync.Mutex

	mu                       sync.Mutex
	sessionID                string
	model                    string
	reasoningEffort          string
	runtimeMode              provider.RuntimeMode
	interactionMode          provider.InteractionMode
	permissionPolicy         PermissionPolicy
	availableModes           []SessionMode
	configOptions            []ConfigOption
	currentModeID            string
	lastRequestedModeID      string
	lastContextSize          int
	lastUsedTokens           int
	preCompactUsedTokens     int
	lastCompactionIdx        int
	compactionCheckPending   bool
	compactionPendingCompact bool
	inFlightPrompts          int
	activeFinishers          int
	wireInFlightPrompts      int
	closeTimeout             time.Duration
	cancelling               bool
	inFlightZeroCh           chan struct{}
	confirmSeq               uint64
	inFlightConfirms         []*pendingPromptConfirm
	armedConfirms            []*pendingPromptConfirm
	stagedSteerConfirms      []*pendingPromptConfirm
	lastWireConfirm          *pendingPromptConfirm
	lastWireStopReason       string
	lastWireError            bool
	lastWireErrorMsg         string
	turnOpen                 bool
	spontaneousTurnOpen      bool
	spontaneousWakeUsageSeen bool
	turnSeq                  int
	activeTurnID             string
	turnBeforeToken          any
	turnBeforeSet            bool
	promptUsage              provider.TokenUsage
	promptUsageSeen          bool
	promptModelUsage         []provider.ModelTokenUsage
	turnHasOutputSchema      bool
	turnLastAssistantText    strings.Builder
	activeBlockKind          provider.EventKind
	startedTools             map[string]NormalizedToolStart
	childStartedTools        map[string]NormalizedToolStart
	childLaunchByConvID      map[string]string
	childToolUses            map[string]int
	trackedSubagents         map[string]SubagentLaunchContext
	trackedSubagentResumes   map[string]pendingSubagentResume
	activeSubagentWatchers   int
	pendingPerms             map[string]pendingPermission
	pendingToolQuestions     map[string]pendingToolQuestion
	suppressedTodoTools      map[string]bool
	pendingBgCommands        map[string]pendingBackgroundCommand
	bgCmdWatcherRunning      bool
	bgCmdWakeCh              chan struct{}
	chunk                    chunkBuffer
	promptWG                 sync.WaitGroup
	subagentWG               sync.WaitGroup
	bgCmdWG                  sync.WaitGroup

	sessionCtx         context.Context
	sessionCancel      context.CancelFunc
	closed             bool
	needsCancelOnClose bool
	closing            atomic.Bool
	teardownEmitted    atomic.Bool
	readDone           chan struct{}
	readDoneOnce       sync.Once
}

var _ provider.Session = (*Session)(nil)

// Open attaches a new or resumed Session to this Conn. Closing the returned
// Session closes only the conversation, leaving the Conn alive for sibling
// sessions.
func (c *Conn) Open(ctx context.Context, threadID string, cfg SessionConfig, onEvent func(provider.ProviderEvent)) (*Session, error) {
	return c.open(ctx, threadID, cfg, onEvent, nil)
}

// OpenPooled attaches a Session to this shared Conn and invokes releaseConn
// when the session closes (or if Open fails).
func (c *Conn) OpenPooled(ctx context.Context, threadID string, cfg SessionConfig, onEvent func(provider.ProviderEvent), releaseConn func()) (*Session, error) {
	return c.open(ctx, threadID, cfg, onEvent, releaseConn)
}

func (c *Conn) open(
	ctx context.Context,
	threadID string,
	cfg SessionConfig,
	onEvent func(provider.ProviderEvent),
	releaseConn func(),
) (*Session, error) {
	flavor := cfg.Flavor
	if flavor == nil {
		flavor = c.flavor
	}
	if flavor == nil {
		flavor = DefaultFlavor{Kind: provider.ProviderKind(c.providerName)}
	}
	rtMode := provider.NormalizeRuntimeMode(string(cfg.RuntimeMode))
	imMode := cfg.InteractionMode
	if imMode == "" {
		imMode = provider.ModeChat
	}

	requestedModel := strings.TrimSpace(cfg.Model)
	requestedEffort := strings.TrimSpace(cfg.ReasoningEffort)
	_, initialPolicy := flavor.MapRuntimeMode(rtMode, imMode, nil)

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	disabledTools := make(map[string]struct{}, len(cfg.DisabledTools))
	for _, tool := range cfg.DisabledTools {
		if t := strings.ToLower(strings.TrimSpace(tool)); t != "" {
			disabledTools[t] = struct{}{}
		}
	}

	s := &Session{
		conn:                   c,
		releaseConn:            releaseConn,
		threadID:               threadID,
		instanceID:             newSessionInstanceID(),
		workDir:                cfg.WorkDir,
		flavor:                 flavor,
		onEvent:                onEvent,
		disabledTools:          disabledTools,
		runtimeMode:            rtMode,
		interactionMode:        imMode,
		permissionPolicy:       initialPolicy,
		lastCompactionIdx:      -1,
		startedTools:           make(map[string]NormalizedToolStart),
		childStartedTools:      make(map[string]NormalizedToolStart),
		childLaunchByConvID:    make(map[string]string),
		childToolUses:          make(map[string]int),
		trackedSubagents:       make(map[string]SubagentLaunchContext),
		trackedSubagentResumes: make(map[string]pendingSubagentResume),
		pendingPerms:           make(map[string]pendingPermission),
		pendingToolQuestions:   make(map[string]pendingToolQuestion),
		suppressedTodoTools:    make(map[string]bool),
		pendingBgCommands:      make(map[string]pendingBackgroundCommand),
		bgCmdWakeCh:            make(chan struct{}, 1),
		sessionCtx:             sessionCtx,
		sessionCancel:          sessionCancel,
		readDone:               make(chan struct{}),
	}

	mcpServers := cfg.MCPServers
	if mcpServers == nil {
		mcpServers = []MCPServerConfig{}
	}
	meta := flavor.BuildSessionMeta(cfg)

	var rawOpen json.RawMessage
	var err error
	resuming := strings.TrimSpace(cfg.ResumeSessionID) != ""
	if resuming {
		// Pre-register before session/resume so immediate notifications route here,
		// refusing atomically if a ReplayLoad currently owns this native sessionId.
		s.mu.Lock()
		s.sessionID = cfg.ResumeSessionID
		s.mu.Unlock()
		if !c.registerSession(cfg.ResumeSessionID, s) {
			sessionCancel()
			if releaseConn != nil {
				s.releasePoolRef()
			}
			return nil, ErrSessionBusy
		}

		rawOpen, err = c.sendRequest(ctx, "session/resume", SessionResumeParams{
			SessionID:             cfg.ResumeSessionID,
			CWD:                   cfg.WorkDir,
			MCPServers:            mcpServers,
			AdditionalDirectories: cfg.AdditionalDirectories,
			Meta:                  meta,
		})
	} else {
		rawOpen, err = c.sendSessionNewRequest(ctx, SessionNewParams{
			CWD:                   cfg.WorkDir,
			MCPServers:            mcpServers,
			AdditionalDirectories: cfg.AdditionalDirectories,
			Meta:                  meta,
		}, s)
	}
	cleanupOpen := func(closeRemote bool, sid string) {
		sessionCancel()
		// dispatchLine may already have registered a fresh sessionId on s even
		// if ctx cancelled or decoding failed before openRes was unpacked.
		s.mu.Lock()
		registeredSID := s.sessionID
		s.mu.Unlock()
		if sid == "" {
			sid = registeredSID
		}
		if sid != "" && (closeRemote || (!resuming && registeredSID != "")) {
			closeCtx, cancel := context.WithTimeout(context.Background(), defaultCloseTimeout)
			_, _ = c.sendRequest(closeCtx, "session/close", SessionCloseParams{SessionID: sid})
			cancel()
		}
		if sid != "" {
			c.unregisterSession(sid, s)
		}
		if releaseConn != nil {
			s.releasePoolRef()
		}
	}
	if err != nil {
		cleanupOpen(false, cfg.ResumeSessionID)
		return nil, err
	}

	var openRes SessionOpenResult
	if err := json.Unmarshal(rawOpen, &openRes); err != nil {
		cleanupOpen(true, cfg.ResumeSessionID)
		return nil, fmt.Errorf("acp: decode session open response: %w", err)
	}
	sessionID := openRes.SessionID
	if sessionID == "" {
		sessionID = cfg.ResumeSessionID
	}
	if sessionID == "" {
		cleanupOpen(true, "")
		return nil, errors.New("acp: session open response missing sessionId")
	}

	s.mu.Lock()
	s.sessionID = sessionID
	s.configOptions = append([]ConfigOption(nil), openRes.ConfigOptions...)
	if openRes.Modes != nil {
		s.availableModes = append([]SessionMode(nil), openRes.Modes.AvailableModes...)
		s.currentModeID = openRes.Modes.CurrentModeID
	}
	if s.currentModeID == "" {
		s.currentModeID = currentModeConfigValue(s.configOptions)
	}
	_, s.permissionPolicy = flavor.MapRuntimeMode(rtMode, imMode, s.availableModes)
	if serverModel := currentConfigValue(s.configOptions, "model"); serverModel != "" {
		s.model = serverModel
	} else if openRes.Models != nil && openRes.Models.CurrentModelID != "" {
		s.model = openRes.Models.CurrentModelID
	}
	if serverEffort := currentConfigValue(s.configOptions, "thought_level"); serverEffort != "" {
		s.reasoningEffort = serverEffort
	}
	s.mu.Unlock()
	c.registerSession(sessionID, s)

	// Re-apply desired model, thought_level, and mode immediately (required on
	// both fresh sessions and cold session/resume where servers reset to defaults).
	if err := s.applyConfigAxes(ctx, requestedModel, requestedEffort, rtMode, imMode, requestedModel != "", requestedEffort != "", true, false, false, false); err != nil {
		cleanupOpen(true, sessionID)
		return nil, fmt.Errorf("acp: apply initial session config: %w", err)
	}

	compactionCursor := flavor.InitCompactionCursor(ctx, sessionID)

	s.mu.Lock()
	s.lastCompactionIdx = compactionCursor
	effectiveModel := s.model
	if effectiveModel == "" {
		effectiveModel = currentConfigValue(s.configOptions, "model")
		if effectiveModel == "" && openRes.Models != nil {
			effectiveModel = openRes.Models.CurrentModelID
		}
		s.model = effectiveModel
	}
	// Refresh effective reasoning effort from the post-model-switch
	// configOptions so a switched model's default (or absence of thought_level)
	// replaces the server's pre-switch default.
	if requestedEffort == "" {
		s.reasoningEffort = currentConfigValue(s.configOptions, "thought_level")
	}
	s.mu.Unlock()

	s.flavor.AdvanceSpontaneousWakeUsageCursor(s.sessionCtx, sessionID)

	initMeta, _ := json.Marshal(provider.SessionInfo{
		SessionID: sessionID,
		Model:     effectiveModel,
		CWD:       cfg.WorkDir,
		Version:   c.agentInfo.Version,
	})
	s.emitEvent(provider.ProviderEvent{
		Kind:      provider.EventInit,
		ThreadID:  threadID,
		Meta:      initMeta,
		Timestamp: time.Now(),
	})

	return s, nil
}

// SessionID returns the ACP server's sessionId.
func (s *Session) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// ConfigOptions returns a copy of the latest ACP configOptions reported for this session.
func (s *Session) ConfigOptions() []ConfigOption {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ConfigOption(nil), s.configOptions...)
}

// Modes returns the session's authoritative runtime and interaction modes.
func (s *Session) Modes() (provider.RuntimeMode, provider.InteractionMode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runtimeMode, s.interactionMode
}

// SupportsInteractionMode reports whether the server advertised an ACP mode
// matching im for the session's current runtime mode.
func (s *Session) SupportsInteractionMode(im provider.InteractionMode) bool {
	s.mu.Lock()
	rt := s.runtimeMode
	available := append([]SessionMode(nil), s.availableModes...)
	s.mu.Unlock()
	modeID, _ := s.flavor.MapRuntimeMode(rt, im, available)
	return modeID != ""
}

func (s *Session) PID() int {
	if s == nil || s.conn == nil {
		return 0
	}
	return s.conn.PID()
}

// ServerVersion returns the ACP agentInfo.version reported during initialize.
func (s *Session) ServerVersion() string {
	if s == nil || s.conn == nil {
		return ""
	}
	return s.conn.AgentInfo().Version
}

func (s *Session) Connection() provider.Connection {
	if s == nil {
		return nil
	}
	return s.conn
}

func (s *Session) OwnedProcesses() []provider.OwnedProcess {
	pid := s.PID()
	if pid <= 0 {
		return nil
	}
	return []provider.OwnedProcess{{PID: pid, PGID: pid, WorkDir: s.workDir}}
}

// ApplyLiveUpdate applies model, reasoning effort, runtime mode, and
// interaction mode changes live on the running session without restarting.
func (s *Session) ApplyLiveUpdate(ctx context.Context, u LiveUpdate) error {
	s.mu.Lock()
	model := s.model
	effort := s.reasoningEffort
	rt := s.runtimeMode
	im := s.interactionMode
	s.mu.Unlock()

	if u.HasModel {
		model = strings.TrimSpace(u.Model)
	}
	if u.HasEffort {
		effort = strings.TrimSpace(u.ReasoningEffort)
	}
	if u.HasRuntimeMode {
		rt = provider.NormalizeRuntimeMode(string(u.RuntimeMode))
	}
	if u.HasInteraction {
		im = u.InteractionMode
	}
	return s.applyConfigAxes(ctx, model, effort, rt, im, u.HasModel, u.HasEffort || u.HasModel, u.HasRuntimeMode || u.HasInteraction, true, u.HasEffort, u.HasModel)
}

func (s *Session) applyConfigAxes(
	ctx context.Context,
	model, effort string,
	rt provider.RuntimeMode,
	im provider.InteractionMode,
	applyModel, applyEffort, applyMode, strict, strictEffort, forceModel bool,
) error {
	s.mu.Lock()
	sessionID := s.sessionID
	availableModes := append([]SessionMode(nil), s.availableModes...)
	opts := append([]ConfigOption(nil), s.configOptions...)
	currentMode := s.currentModeID
	s.mu.Unlock()

	if sessionID == "" {
		return nil
	}

	var errs []error
	if applyModel && model != "" {
		modelApplied := true
		if forceModel || currentConfigValue(opts, "model") != model {
			newOpts, err := s.conn.SetConfigOption(ctx, sessionID, "model", model)
			if err != nil {
				// Fallback to legacy session/set_model if config option is unsupported.
				if IsMethodNotFound(err) {
					_, legacyErr := s.conn.sendRequest(ctx, "session/set_model", SessionSetModelParams{
						SessionID: sessionID,
						ModelID:   model,
					})
					if legacyErr != nil {
						modelApplied = false
						if !IsMethodNotFound(legacyErr) {
							errs = append(errs, legacyErr)
						} else if strict {
							errs = append(errs, fmt.Errorf("acp: server does not support changing model to %q", model))
						}
					}
				} else {
					errs = append(errs, err)
					modelApplied = false
				}
			} else if len(newOpts) > 0 {
				opts = newOpts
				s.mu.Lock()
				s.configOptions = append([]ConfigOption(nil), newOpts...)
				s.mu.Unlock()
			}
		}
		if modelApplied {
			s.mu.Lock()
			s.model = model
			s.mu.Unlock()
		} else if len(errs) > 0 {
			// Do not mutate effort or mode against the old model after a failed
			// model switch.
			return errors.Join(errs...)
		}
	}

	if applyEffort {
		if effort != "" {
			if optionOffered(opts, "thought_level", effort) {
				effortApplied := true
				if currentConfigValue(opts, "thought_level") != effort {
					newOpts, err := s.conn.SetConfigOption(ctx, sessionID, "thought_level", effort)
					if err != nil {
						errs = append(errs, err)
						effortApplied = false
					} else if len(newOpts) > 0 {
						s.mu.Lock()
						s.configOptions = append([]ConfigOption(nil), newOpts...)
						s.mu.Unlock()
					}
				}
				if effortApplied {
					s.mu.Lock()
					s.reasoningEffort = effort
					s.mu.Unlock()
				}
			} else {
				// Server does not offer this effort (or thought_level at all):
				// reflect the server's actual active value rather than claiming
				// an unoffered effort took effect. Only fail when the caller
				// explicitly asked to change thought_level; a model switch onto
				// a model without that tier falls back to the model's default
				// without forcing a session restart.
				s.mu.Lock()
				s.reasoningEffort = currentConfigValue(opts, "thought_level")
				s.mu.Unlock()
				if strict && strictEffort {
					errs = append(errs, fmt.Errorf("acp: thought_level %q is not offered by server", effort))
				}
			}
		} else {
			s.mu.Lock()
			s.reasoningEffort = currentConfigValue(opts, "thought_level")
			s.mu.Unlock()
		}
	}

	if applyMode {
		targetModeID, policy := s.flavor.MapRuntimeMode(rt, im, availableModes)
		modeApplied := true
		if targetModeID == "" && (im == provider.ModePlan || (len(availableModes) > 0 && strict)) {
			modeApplied = false
			errs = append(errs, fmt.Errorf("acp: server does not advertise a mode matching runtime=%s interaction=%s", rt, im))
		} else if targetModeID != "" && targetModeID != currentMode {
			s.mu.Lock()
			s.lastRequestedModeID = targetModeID
			s.mu.Unlock()
			if _, err := s.conn.sendRequest(ctx, "session/set_mode", SessionSetModeParams{
				SessionID: sessionID,
				ModeID:    targetModeID,
			}); err != nil {
				s.mu.Lock()
				if s.lastRequestedModeID == targetModeID {
					s.lastRequestedModeID = ""
				}
				s.mu.Unlock()
				if !IsMethodNotFound(err) || strict || im == provider.ModePlan {
					errs = append(errs, err)
					modeApplied = false
				}
			} else {
				s.mu.Lock()
				s.currentModeID = targetModeID
				s.mu.Unlock()
			}
		}
		if modeApplied {
			s.mu.Lock()
			s.runtimeMode = rt
			s.interactionMode = im
			s.permissionPolicy = policy
			s.mu.Unlock()
		}
	}

	return errors.Join(errs...)
}

// Send writes a session/prompt request and returns immediately while a tracked
// goroutine awaits the turn's response and emits EventTurnComplete. Calling
// Send while a prompt is already in flight steers the active turn without
// cancelling it.
func (s *Session) Send(ctx context.Context, content string, opts provider.SendOptions) error {
	return s.sendPrompt(ctx, content, opts, false)
}

// Steer sends a mid-turn prompt into the currently active turn. Returns
// ErrNoActiveTurn when no turn is active (or while an interrupt is settling)
// so the flush dispatcher can start a fresh turn instead.
func (s *Session) Steer(ctx context.Context, content string, opts provider.SendOptions) error {
	return s.sendPrompt(ctx, content, opts, true)
}

func (s *Session) sendPrompt(ctx context.Context, content string, opts provider.SendOptions, requireActiveTurn bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.closing.Load() {
		return errors.New("acp: session is closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.questionActionMu.Lock()
	defer s.questionActionMu.Unlock()
	if s.closing.Load() {
		return errors.New("acp: session is closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if requireActiveTurn {
		s.mu.Lock()
		active := s.turnOpen && !s.cancelling
		s.mu.Unlock()
		if !active {
			return ErrNoActiveTurn
		}
	}

	// Reconcile per-turn InteractionMode (chat vs plan) before sending prompt.
	// Return the error rather than sending under the wrong mode.
	if opts.InteractionMode != "" {
		s.mu.Lock()
		curIM := s.interactionMode
		rt := s.runtimeMode
		s.mu.Unlock()
		if opts.InteractionMode != curIM {
			if err := s.applyConfigAxes(ctx, "", "", rt, opts.InteractionMode, false, false, true, true, false, false); err != nil {
				return fmt.Errorf("acp: reconcile interaction mode %s: %w", opts.InteractionMode, err)
			}
		}
	}

	hasOutputSchema := len(opts.OutputSchema) > 0
	promptText := content
	if hasOutputSchema {
		promptText = appendOutputSchemaInstruction(content, opts.OutputSchema)
	}
	blocks := buildPromptBlocks(promptText, opts.Attachments)
	if len(blocks) == 0 {
		return errors.New("acp: cannot send empty prompt")
	}

	return s.dispatchPrompt(ctx, blocks, hasOutputSchema, strings.TrimSpace(opts.UserMessageUUID), content, true)
}

func (s *Session) startPromptRequest(ctx context.Context, sessionID string, blocks []ContentBlock, onResponse func(rawLine []byte)) (func(context.Context) (json.RawMessage, error), error) {
	if sessionID == "" {
		return nil, errors.New("acp: session not initialized")
	}

	// No timeout on session/prompt: turns can run for minutes or hours.
	wait, err := s.conn.startRequestWithOnResponse(ctx, "session/prompt", SessionPromptParams{
		SessionID: sessionID,
		Prompt:    blocks,
	}, 0, onResponse)
	if err != nil {
		return nil, err
	}
	return wait, nil
}

func (s *Session) resolveStepAnchorCached(c *pendingPromptConfirm, sessionID string) string {
	if c == nil || sessionID == "" {
		return ""
	}
	s.mu.Lock()
	cached := c.resolvedAnchor
	s.mu.Unlock()
	if cached != "" {
		return cached
	}
	anchor := strings.TrimSpace(s.flavor.ResolvePromptStepAnchor(s.sessionCtx, sessionID, c.content, c.beforeToken))
	if anchor != "" {
		s.mu.Lock()
		if c.resolvedAnchor == "" {
			c.resolvedAnchor = anchor
		} else {
			anchor = c.resolvedAnchor
		}
		s.mu.Unlock()
	}
	return anchor
}

func (s *Session) emitPromptConfirmation(c *pendingPromptConfirm) {
	s.emitPromptConfirmationWithAnchor(c, "")
}

func (s *Session) emitPromptConfirmationWithAnchor(c *pendingPromptConfirm, resolvedAnchor string) {
	if c == nil || c.uuid == "" || s.closing.Load() || !c.confirmed.CompareAndSwap(false, true) {
		return
	}
	s.mu.Lock()
	sessionID := s.sessionID
	if resolvedAnchor != "" && c.resolvedAnchor == "" {
		c.resolvedAnchor = strings.TrimSpace(resolvedAnchor)
	}
	s.mu.Unlock()
	metaFields := map[string]any{
		"provider_item_id":                         c.uuid,
		provider.MetaUserTextTranscriptRecordedKey: true,
	}
	anchor := strings.TrimSpace(resolvedAnchor)
	if anchor == "" && sessionID != "" {
		anchor = s.resolveStepAnchorCached(c, sessionID)
	}
	if anchor != "" {
		metaFields["parent_uuid"] = anchor
	}
	confirmMeta, _ := json.Marshal(metaFields)
	s.emitEvent(provider.ProviderEvent{
		Kind:      provider.EventUserText,
		ThreadID:  s.threadID,
		Role:      "user",
		Content:   c.content,
		Meta:      confirmMeta,
		Timestamp: time.Now(),
	})
}

func (s *Session) emitCommandCancelled(c *pendingPromptConfirm, turnID string) {
	if c == nil || c.uuid == "" || s.closing.Load() || !c.confirmed.CompareAndSwap(false, true) {
		return
	}
	lcMeta, _ := json.Marshal(provider.CommandLifecycleMeta{
		CommandUUID: c.uuid,
		State:       provider.CommandCancelled,
	})
	s.emitEvent(provider.ProviderEvent{
		Kind:      provider.EventCommandLifecycle,
		ThreadID:  s.threadID,
		TurnID:    turnID,
		Meta:      lcMeta,
		Timestamp: time.Now(),
	})
}

// resolveCancelledOrSiblingConfirm settles an unconfirmed prompt at turn end
// after a non-Interrupt cancel or sibling RPC error. When the flavor can verify
// native USER_INPUT steps, persisted prompts are confirmed with their step
// anchor so timeline history and revert targets match provider context;
// unwritten or unverifiable prompts are retired as CommandCancelled.
func (s *Session) resolveCancelledOrSiblingConfirm(c *pendingPromptConfirm, sessionID, turnID string) {
	if c == nil || c.uuid == "" || c.confirmed.Load() || s.closing.Load() {
		return
	}
	if sessionID != "" && s.flavor.CanVerifyPromptStep(sessionID, c.beforeToken) {
		if anchor := s.resolveStepAnchorCached(c, sessionID); anchor != "" {
			s.emitPromptConfirmationWithAnchor(c, anchor)
			return
		}
	}
	s.emitCommandCancelled(c, turnID)
}

func (s *Session) removeInFlightConfirmLocked(c *pendingPromptConfirm) {
	if len(s.inFlightConfirms) == 0 {
		return
	}
	for i, entry := range s.inFlightConfirms {
		if entry == c {
			last := len(s.inFlightConfirms) - 1
			copy(s.inFlightConfirms[i:], s.inFlightConfirms[i+1:])
			s.inFlightConfirms[last] = nil
			s.inFlightConfirms = s.inFlightConfirms[:last]
			return
		}
	}
}

func responseStopReason(rawLine []byte) string {
	if len(rawLine) == 0 {
		return ""
	}
	var env struct {
		Result *struct {
			StopReason string `json:"stopReason"`
		} `json:"result"`
	}
	if json.Unmarshal(rawLine, &env) != nil || env.Result == nil {
		return ""
	}
	return env.Result.StopReason
}

func responseHasError(rawLine []byte) bool {
	if len(rawLine) == 0 {
		return false
	}
	var env struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(rawLine, &env) != nil {
		return false
	}
	trimmed := strings.TrimSpace(string(env.Error))
	return trimmed != "" && trimmed != "null"
}

func appendUniqueConfirmLocked(dst []*pendingPromptConfirm, c *pendingPromptConfirm) []*pendingPromptConfirm {
	if c == nil || c.uuid == "" || c.confirmed.Load() {
		return dst
	}
	for _, existing := range dst {
		if existing == c {
			return dst
		}
	}
	if c.seq > 0 {
		for i, existing := range dst {
			if existing != nil && existing.seq > c.seq {
				dst = append(dst, nil)
				copy(dst[i+1:], dst[i:])
				dst[i] = c
				return dst
			}
		}
	}
	return append(dst, c)
}

func (s *Session) hasEarlierUnconfirmedLocked(c *pendingPromptConfirm) bool {
	if c == nil || c.seq == 0 {
		return false
	}
	for _, entry := range s.inFlightConfirms {
		if entry != nil && entry != c && entry.seq > 0 && entry.seq < c.seq &&
			entry.uuid != "" && !entry.confirmed.Load() && !containsConfirmLocked(s.armedConfirms, entry) {
			return true
		}
	}
	for _, entry := range s.stagedSteerConfirms {
		if entry != nil && entry != c && entry.seq > 0 && entry.seq < c.seq &&
			entry.uuid != "" && !entry.cancelled && !entry.confirmed.Load() {
			return true
		}
	}
	return false
}

func hasLaterStepAnchor(rest []*pendingPromptConfirm) bool {
	for _, c := range rest {
		if c != nil && !c.confirmed.Load() && c.requireStepAnchor {
			return true
		}
	}
	return false
}

func (s *Session) resetTurnWireOutcomeLocked() {
	s.lastWireConfirm = nil
	s.lastWireStopReason = ""
	s.lastWireError = false
	s.lastWireErrorMsg = ""
}

func (s *Session) parkArmedConfirmsLocked() {
	for _, c := range s.armedConfirms {
		s.stagedSteerConfirms = appendUniqueConfirmLocked(s.stagedSteerConfirms, c)
	}
	s.armedConfirms = nil
}

func (s *Session) restoreConfirmsAfterInterruptAbortLocked() {
	s.cancelling = false
	if s.spontaneousTurnOpen || s.closing.Load() || !s.turnOpen {
		return
	}
	if len(s.stagedSteerConfirms) > 0 {
		var kept []*pendingPromptConfirm
		for _, c := range s.stagedSteerConfirms {
			if c == nil || c.confirmed.Load() {
				continue
			}
			if c.requireStepAnchor && !c.cancelled {
				s.armedConfirms = appendUniqueConfirmLocked(s.armedConfirms, c)
			} else {
				kept = appendUniqueConfirmLocked(kept, c)
			}
		}
		s.stagedSteerConfirms = kept
	}
	s.promoteStagedSteersLocked()
	if s.lastWireStopReason != "cancelled" {
		s.rearmNextConfirmLocked(true)
	}
}

func removeConfirmSliceLocked(dst []*pendingPromptConfirm, c *pendingPromptConfirm) []*pendingPromptConfirm {
	for i, existing := range dst {
		if existing == c {
			last := len(dst) - 1
			copy(dst[i:], dst[i+1:])
			dst[last] = nil
			return dst[:last]
		}
	}
	return dst
}

func containsConfirmLocked(dst []*pendingPromptConfirm, c *pendingPromptConfirm) bool {
	for _, existing := range dst {
		if existing == c {
			return true
		}
	}
	return false
}

func (s *Session) shouldStageSteerLocked() bool {
	return s.hasForegroundStartedToolsLocked()
}

func (s *Session) promoteStagedSteersLocked() {
	if len(s.stagedSteerConfirms) == 0 || s.cancelling || s.spontaneousTurnOpen {
		return
	}
	if s.hasForegroundStartedToolsLocked() || s.activeBlockKind != "" {
		return
	}
	var kept []*pendingPromptConfirm
	for _, c := range s.stagedSteerConfirms {
		if c == nil || c.confirmed.Load() {
			continue
		}
		if c.cancelled {
			kept = appendUniqueConfirmLocked(kept, c)
			continue
		}
		s.armedConfirms = appendUniqueConfirmLocked(s.armedConfirms, c)
	}
	s.stagedSteerConfirms = kept
}

func (s *Session) rearmNextConfirmLocked(armNext bool) {
	if s.spontaneousTurnOpen {
		s.armedConfirms = nil
		s.stagedSteerConfirms = nil
		return
	}
	if !armNext || s.cancelling {
		// Stop later in-flight prompts from arming during Interrupt or a
		// non-Interrupt cancel, while parking any already-armed unconfirmed
		// sibling so finishPrompt (or a timed-out Interrupt rollback) keeps it.
		s.parkArmedConfirmsLocked()
		return
	}
	s.promoteStagedSteersLocked()
	if len(s.inFlightConfirms) > 0 {
		head := s.inFlightConfirms[0]
		if head != nil && !head.confirmed.Load() {
			if !head.requireStepAnchor && s.shouldStageSteerLocked() {
				s.stagedSteerConfirms = appendUniqueConfirmLocked(s.stagedSteerConfirms, head)
			} else {
				s.armedConfirms = appendUniqueConfirmLocked(s.armedConfirms, head)
			}
			return
		}
	}
}

func (s *Session) makeWirePromptSettler(confirm *pendingPromptConfirm) func(rawLine []byte) {
	var once sync.Once
	return func(rawLine []byte) {
		once.Do(func() {
			s.mu.Lock()
			isHead := len(s.inFlightConfirms) > 0 && s.inFlightConfirms[0] == confirm
			hasPendingSteer := len(s.inFlightConfirms) > 1
			nextRequiresAnchor := hasPendingSteer && s.inFlightConfirms[1] != nil && s.inFlightConfirms[1].requireStepAnchor
			deferBlockClose := hasPendingSteer && (s.shouldStageSteerLocked() || nextRequiresAnchor)
			s.mu.Unlock()
			if len(rawLine) > 0 && isHead && !deferBlockClose {
				// Synchronously flush and close the settling head prompt's
				// buffered content block on the read loop BEFORE arming the
				// next steered prompt so Prompt #1's tail cannot leak below
				// User Message #2. Skip closing when agy's FinishSteer settles
				// Prompt #1 mid-step while foreground tools or agy streaming
				// output are still in progress.
				s.closeActiveContentBlock()
			}
			// Do not arm the next steered prompt on session/cancel (which cancels
			// all in-flight prompts); DO rearm when the head prompt ends normally,
			// fails with a per-prompt RPC error, or fails pre-wire while a later
			// prompt remains. Never keep or stage a prompt whose own response
			// carried an RPC error, cancellation, or transport abort.
			hasError := responseHasError(rawLine)
			wireStopReason := responseStopReason(rawLine)
			wasCancelled := wireStopReason == "cancelled"
			cleanResponse := len(rawLine) > 0 && !hasError && !wasCancelled
			armNext := !wasCancelled && !s.closing.Load()
			s.mu.Lock()
			wasHead := len(s.inFlightConfirms) > 0 && s.inFlightConfirms[0] == confirm
			wasStaged := containsConfirmLocked(s.stagedSteerConfirms, confirm)
			s.removeInFlightConfirmLocked(confirm)
			if s.wireInFlightPrompts > 0 {
				s.wireInFlightPrompts--
			}
			if len(rawLine) > 0 {
				if confirm != nil {
					confirm.sawWireResp = true
				}
				s.lastWireConfirm = confirm
				s.lastWireStopReason = wireStopReason
				s.lastWireError = hasError
				if !hasError {
					s.lastWireErrorMsg = ""
				}
			}
			keepUnconfirmed := cleanResponse && !s.spontaneousTurnOpen &&
				confirm != nil && confirm.uuid != "" && !confirm.confirmed.Load()
			if keepUnconfirmed {
				// Retain any cleanly settled unconfirmed prompt (head or
				// early-returning steer) in dispatch order until confirmArmedPrompt
				// emits it or the final finishPrompt drains it at remaining == 0.
				// While cancelling, park in stagedSteerConfirms so streaming does
				// not confirm mid-interrupt yet a failed/timed-out Interrupt keeps it.
				if s.cancelling || (!confirm.requireStepAnchor && (wasStaged || s.hasForegroundStartedToolsLocked() || s.activeBlockKind != "")) {
					s.armedConfirms = removeConfirmSliceLocked(s.armedConfirms, confirm)
					s.stagedSteerConfirms = appendUniqueConfirmLocked(s.stagedSteerConfirms, confirm)
				} else {
					s.stagedSteerConfirms = removeConfirmSliceLocked(s.stagedSteerConfirms, confirm)
					s.armedConfirms = appendUniqueConfirmLocked(s.armedConfirms, confirm)
				}
			} else {
				s.armedConfirms = removeConfirmSliceLocked(s.armedConfirms, confirm)
				s.stagedSteerConfirms = removeConfirmSliceLocked(s.stagedSteerConfirms, confirm)
			}
			if wasHead {
				s.rearmNextConfirmLocked(armNext)
			}
			s.mu.Unlock()
		})
	}
}

type readyPromptConfirm struct {
	confirm *pendingPromptConfirm
	anchor  string
}

func (s *Session) confirmArmedPrompt() {
	s.mu.Lock()
	empty := len(s.armedConfirms) == 0
	s.mu.Unlock()
	if empty {
		return
	}

	s.chunkEmitMu.Lock()
	defer s.chunkEmitMu.Unlock()

	s.mu.Lock()
	if len(s.armedConfirms) == 0 {
		s.mu.Unlock()
		return
	}
	pending := make([]*pendingPromptConfirm, 0, len(s.armedConfirms))
	for _, c := range s.armedConfirms {
		if c != nil && !c.confirmed.Load() && s.hasEarlierUnconfirmedLocked(c) {
			break
		}
		pending = append(pending, c)
	}
	sessionID := s.sessionID
	s.mu.Unlock()
	if len(pending) == 0 {
		return
	}

	var ready []readyPromptConfirm
	for i, c := range pending {
		if c == nil || c.confirmed.Load() {
			ready = append(ready, readyPromptConfirm{confirm: c})
			continue
		}
		if c.requireStepAnchor {
			anchor := s.resolveStepAnchorCached(c, sessionID)
			if anchor == "" {
				// The provider has not persisted this steered prompt's
				// native USER_INPUT step yet, so the incoming stream frame
				// still belongs to the pre-steer step. Preserve FIFO order
				// by keeping this confirm and any later confirms armed.
				break
			}
			ready = append(ready, readyPromptConfirm{confirm: c, anchor: anchor})
			continue
		}
		anchor := ""
		if sessionID != "" && hasLaterStepAnchor(pending[i+1:]) {
			// Resolve unanchored predecessor before scanning any later
			// requireStepAnchor entry so monotonic flavor cursors (such as
			// agy's lastResolvedUserStepIdx) advance strictly in dispatch order.
			anchor = s.resolveStepAnchorCached(c, sessionID)
		}
		ready = append(ready, readyPromptConfirm{confirm: c, anchor: anchor})
	}
	if len(ready) == 0 {
		return
	}

	var toEmit []readyPromptConfirm
	var flushKind, stopKind provider.EventKind
	var flushText, turnID string
	s.mu.Lock()
	for _, r := range ready {
		if !containsConfirmLocked(s.armedConfirms, r.confirm) {
			continue
		}
		s.armedConfirms = removeConfirmSliceLocked(s.armedConfirms, r.confirm)
		if r.confirm != nil && r.confirm.uuid != "" && !r.confirm.confirmed.Load() {
			toEmit = append(toEmit, r)
		}
	}
	if len(toEmit) > 0 {
		// Flush and close any still-open content block from a prior prompt before
		// emitting EventUserText so the new user message lands after prior output.
		flushKind, flushText, stopKind, turnID = s.drainAndCloseActiveBlockLocked()
	}
	s.mu.Unlock()
	if len(toEmit) == 0 {
		return
	}
	if !s.closing.Load() {
		if flushText != "" {
			s.emitChunk(flushKind, turnID, flushText)
		}
		if stopKind != "" {
			s.emitContentBlockStop(stopKind, turnID)
		}
	}
	for _, r := range toEmit {
		s.emitPromptConfirmationWithAnchor(r.confirm, r.anchor)
	}
}

func (s *Session) signalInFlightZeroLocked() {
	if s.inFlightZeroCh != nil {
		close(s.inFlightZeroCh)
		s.inFlightZeroCh = nil
	}
}

func isCompactPromptText(text string) bool {
	trimmed := strings.TrimSpace(text)
	return trimmed == "/compact" || strings.HasPrefix(trimmed, "/compact ")
}

func buildDetachedQuestionAnswers(questions []provider.UserInputQuestion, reply string) map[string]provider.UserInputAnswer {
	answers := make(map[string]provider.UserInputAnswer, len(questions)+1)
	if len(questions) == 0 {
		answers["reply"] = provider.UserInputAnswer{reply}
		return answers
	}
	for _, q := range questions {
		key := strings.TrimSpace(q.ID)
		if key == "" {
			key = strings.TrimSpace(q.Header)
		}
		if key == "" {
			key = strings.TrimSpace(q.Question)
		}
		if key != "" {
			answers[key] = provider.UserInputAnswer{reply}
		}
	}
	if len(answers) == 0 {
		answers["reply"] = provider.UserInputAnswer{reply}
	}
	return answers
}

func (s *Session) dispatchPrompt(ctx context.Context, blocks []ContentBlock, hasOutputSchema bool, userMsgUUID, userContent string, detachQuestions bool) error {
	s.mu.Lock()
	if s.closed || s.closing.Load() {
		s.mu.Unlock()
		return errors.New("acp: session is closed")
	}
	sessionID := s.sessionID
	s.mu.Unlock()
	if sessionID == "" {
		return errors.New("acp: session not initialized")
	}

	// Capture any pre-prompt flavor token (e.g. agy SQLite max step idx)
	// BEFORE registering in-flight state, detaching pending questions, or
	// arming armedConfirm so neither delayed updates nor the original
	// prompt's waiter can race this I/O window.
	beforeToken := s.flavor.BeforePrompt(ctx, sessionID)
	canVerifyStep := s.flavor.CanVerifyPromptStep(sessionID, beforeToken)

	isCompact := isCompactPromptText(userContent)
	confirm := &pendingPromptConfirm{uuid: userMsgUUID, content: userContent, isCompact: isCompact, beforeToken: beforeToken}

	// Atomically detach pre-existing pending questions AND register in-flight
	// state under the same s.mu lock BEFORE writing session/prompt so:
	// (a) an earlier prompt's finishPrompt cannot observe 0 prompts + 0
	//     questions and prematurely close the held turn,
	// (b) a fast completion of this prompt cannot see the old question and
	//     hold the turn open, and
	// (c) early updates on the shared reader goroutine cannot open a
	//     spontaneous wake turn.
	var openTurnID string
	var prevOutputSchema bool
	var takeoverSpontaneous bool
	var takeoverModel string
	var detachedQuestions map[string]pendingToolQuestion
	var detachedTools map[string]NormalizedToolStart
	var detachTurnID string
	s.mu.Lock()
	// Re-check closing/closed under s.mu after BeforePrompt so MarkClosing
	// (which sets closing and latches needsCancelOnClose under s.mu) and prompt
	// admission are strictly ordered: either inFlightPrompts++ runs first so
	// MarkClosing latches needsCancelOnClose, or closing is seen here and no
	// prompt is admitted or written to the wire.
	if s.closed || s.closing.Load() {
		s.mu.Unlock()
		return errors.New("acp: session is closed")
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	if detachQuestions && len(s.pendingToolQuestions) > 0 {
		detachedQuestions = make(map[string]pendingToolQuestion, len(s.pendingToolQuestions))
		detachedTools = make(map[string]NormalizedToolStart, len(s.pendingToolQuestions))
		detachTurnID = s.activeTurnID
		for id, q := range s.pendingToolQuestions {
			detachedQuestions[id] = q
			if st, ok := s.startedTools[id]; ok {
				detachedTools[id] = st
				delete(s.startedTools, id)
			}
			delete(s.pendingToolQuestions, id)
		}
	}
	priorWireInFlight := s.wireInFlightPrompts
	isMidTurnSteer := priorWireInFlight > 0 || s.spontaneousTurnOpen
	if isMidTurnSteer && canVerifyStep {
		confirm.requireStepAnchor = true
	}
	s.inFlightPrompts++
	s.activeFinishers++
	s.wireInFlightPrompts++
	s.cancelling = false
	s.spontaneousWakeUsageSeen = false
	s.compactionCheckPending = true
	if isCompact {
		s.compactionPendingCompact = true
		s.preCompactUsedTokens = s.lastUsedTokens
	}
	s.confirmSeq++
	confirm.seq = s.confirmSeq
	s.inFlightConfirms = append(s.inFlightConfirms, confirm)
	if !s.turnBeforeSet {
		s.turnBeforeToken = beforeToken
		s.turnBeforeSet = true
	}
	if !s.turnOpen {
		s.turnSeq++
		s.activeTurnID = s.nextTurnID("turn")
		s.turnOpen = true
		s.spontaneousTurnOpen = false
		s.resetTurnWireOutcomeLocked()
		s.promptUsage = provider.TokenUsage{}
		s.promptUsageSeen = false
		s.promptModelUsage = nil
		s.turnHasOutputSchema = hasOutputSchema
		s.turnLastAssistantText.Reset()
		openTurnID = s.activeTurnID
	} else {
		// A user prompt steered during an open spontaneous wake takes ownership
		// of the turn so a trailing wake usage_update cannot prematurely close
		// it and the user prompt confirms before its reply.
		if s.spontaneousTurnOpen && priorWireInFlight == 0 {
			s.spontaneousTurnOpen = false
			takeoverSpontaneous = true
			takeoverModel = s.model
		}
		prevOutputSchema = s.turnHasOutputSchema
		if hasOutputSchema {
			s.turnHasOutputSchema = true
		}
	}
	// Arm immediately when no other wire prompt is active. Background
	// commands/subagents do not prevent confirming this user prompt on the
	// first parent-scope response update.
	if priorWireInFlight == 0 && !s.spontaneousTurnOpen && confirm.uuid != "" {
		s.armedConfirms = appendUniqueConfirmLocked(s.armedConfirms, confirm)
	} else if s.spontaneousTurnOpen {
		s.armedConfirms = nil
		s.stagedSteerConfirms = nil
	}
	s.mu.Unlock()

	if takeoverSpontaneous {
		// Collect any unbilled spontaneous-wake steps written before this
		// explicit prompt goes on the wire so finishPrompt's cursor advance
		// does not skip them.
		if wakeUsage, wakeModelUsage := s.flavor.CollectSpontaneousWakeUsage(s.sessionCtx, sessionID, takeoverModel); wakeUsage != nil && !wakeUsage.IsZero() {
			s.mu.Lock()
			s.promptUsage.Add(*wakeUsage)
			s.promptUsageSeen = true
			if len(wakeModelUsage) > 0 {
				s.promptModelUsage = mergeModelUsage(s.promptModelUsage, wakeModelUsage...)
			} else {
				s.promptModelUsage = mergeModelUsage(s.promptModelUsage, buildModelUsage(takeoverModel, wakeUsage)...)
			}
			s.mu.Unlock()
		}
	}

	settleWire := s.makeWirePromptSettler(confirm)
	wait, err := s.startPromptRequest(ctx, sessionID, blocks, settleWire)
	if err != nil {
		settleWire(nil)
		s.mu.Lock()
		if s.inFlightPrompts > 0 {
			s.inFlightPrompts--
		}
		if s.activeFinishers > 0 {
			s.activeFinishers--
		}
		if s.inFlightPrompts == 0 {
			s.turnBeforeToken = nil
			s.turnBeforeSet = false
			s.compactionPendingCompact = false
			if s.activeFinishers == 0 {
				s.signalInFlightZeroLocked()
			}
		}
		if openTurnID != "" && s.inFlightPrompts == 0 {
			s.turnOpen = false
			s.turnHasOutputSchema = false
		} else if openTurnID == "" {
			if takeoverSpontaneous && s.inFlightPrompts == 0 && s.turnOpen {
				s.spontaneousTurnOpen = true
			}
			s.turnHasOutputSchema = prevOutputSchema
		}
		for id, q := range detachedQuestions {
			if _, exists := s.pendingToolQuestions[id]; !exists {
				s.pendingToolQuestions[id] = q
			}
		}
		for id, st := range detachedTools {
			if _, exists := s.startedTools[id]; !exists {
				s.startedTools[id] = st
			}
		}
		s.mu.Unlock()
		return err
	}

	if openTurnID != "" {
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventTurnStart,
			ThreadID:  s.threadID,
			TurnID:    openTurnID,
			Timestamp: time.Now(),
		})
	}
	if len(detachedQuestions) > 0 {
		s.emitResolvedDetachedToolQuestions(detachedQuestions, detachTurnID, "answered", userContent)
	}

	s.mu.Lock()
	if s.closed {
		if s.inFlightPrompts > 0 {
			s.inFlightPrompts--
		}
		if s.activeFinishers > 0 {
			s.activeFinishers--
		}
		if s.inFlightPrompts == 0 && s.activeFinishers == 0 {
			s.signalInFlightZeroLocked()
		}
		s.mu.Unlock()
		settleWire(nil)
		return errors.New("acp: session is closed")
	}
	s.promptWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.promptWG.Done()
		rawResp, waitErr := wait(s.sessionCtx)
		settleWire(nil)
		s.finishPrompt(rawResp, waitErr, beforeToken, confirm)
	}()

	return nil
}

func acpAPIErrorEnum(code string) string {
	switch code {
	case "rate_limit", "authentication_failed", "billing_error", "invalid_request", "server_error", "max_output_tokens":
		return code
	case "upstream_error":
		return "server_error"
	default:
		return ""
	}
}

func (s *Session) finishPrompt(rawResp json.RawMessage, waitErr error, beforeToken any, confirm *pendingPromptConfirm) {
	defer func() {
		// Unblock Interrupt waiters ONLY after AfterPrompt and EventTurnComplete
		// have finished emitting so a post-interrupt resend cannot race ahead of
		// the cancelled turn's completion.
		s.mu.Lock()
		if s.activeFinishers > 0 {
			s.activeFinishers--
		}
		if s.inFlightPrompts == 0 && s.activeFinishers == 0 {
			s.cancelling = false
			s.signalInFlightZeroLocked()
		}
		s.mu.Unlock()
	}()

	var res SessionPromptResult
	if waitErr == nil && len(rawResp) > 0 {
		if err := json.Unmarshal(rawResp, &res); err != nil {
			slog.Warn("internal/provider/acp: decode session JSON", "error", err)
		}
	}

	closing := s.closing.Load()
	if closing {
		s.stopChunkTimer()
	} else {
		// Advance the spontaneous-wake cursor while this prompt still owns the
		// turn (before inFlightPrompts hits 0 and turnOpen becomes false) so a
		// subsequent spontaneous wake cannot race ahead and get skipped.
		s.mu.Lock()
		cursorSessionID := s.sessionID
		s.mu.Unlock()
		if cursorSessionID != "" {
			s.flavor.AdvanceSpontaneousWakeUsageCursor(s.sessionCtx, cursorSessionID)
		}
	}

	s.mu.Lock()
	sessionID := s.sessionID
	model := s.model
	if res.Usage != nil {
		converted := s.flavor.ConvertUsage(*res.Usage, model)
		s.promptUsage.Add(converted)
		s.promptUsageSeen = true
		s.promptModelUsage = mergeModelUsage(s.promptModelUsage, buildModelUsage(model, &converted)...)
	}
	if s.inFlightPrompts > 0 {
		s.inFlightPrompts--
	}
	remaining := s.inFlightPrompts
	turnID := s.activeTurnID
	wasInterruptCancel := s.cancelling
	effectiveBeforeToken := beforeToken
	if s.turnBeforeSet {
		effectiveBeforeToken = s.turnBeforeToken
	}
	wasCompact := confirm != nil && confirm.isCompact
	preCompactTokens := s.preCompactUsedTokens
	ownsLastWire := s.lastWireConfirm == nil || s.lastWireConfirm == confirm || (confirm != nil && !confirm.sawWireResp)
	isLastWire := s.lastWireConfirm == nil || s.lastWireConfirm == confirm
	lastWireStopReason := ""
	if !isLastWire {
		lastWireStopReason = s.lastWireStopReason
	}
	lastWireCancelled := lastWireStopReason == "cancelled"
	lastWireError := !isLastWire && s.lastWireError
	lastWireErrMsg := ""
	if lastWireError {
		lastWireErrMsg = s.lastWireErrorMsg
	}
	var fallbackConfirms []*pendingPromptConfirm
	var verifyOrCancelConfirms []*pendingPromptConfirm
	var cancelledConfirms []*pendingPromptConfirm
	if remaining == 0 {
		nonCleanTurn := waitErr != nil || res.StopReason == "cancelled" || lastWireCancelled || lastWireError
		if !closing {
			switch {
			case !nonCleanTurn:
				for _, c := range s.armedConfirms {
					if c != nil && c.cancelled {
						verifyOrCancelConfirms = appendUniqueConfirmLocked(verifyOrCancelConfirms, c)
					} else {
						fallbackConfirms = appendUniqueConfirmLocked(fallbackConfirms, c)
					}
				}
				for _, c := range s.stagedSteerConfirms {
					if c != nil && c.cancelled {
						verifyOrCancelConfirms = appendUniqueConfirmLocked(verifyOrCancelConfirms, c)
					} else {
						fallbackConfirms = appendUniqueConfirmLocked(fallbackConfirms, c)
					}
				}
				fallbackConfirms = appendUniqueConfirmLocked(fallbackConfirms, confirm)
			case waitErr == nil && !wasInterruptCancel:
				// Either this waiter carries stopReason=="cancelled" or the
				// final wire response belonged to an earlier waiter that
				// returned cancelled or an RPC error; verify every retained
				// prompt against native history instead of confirming blindly.
				for _, c := range s.armedConfirms {
					verifyOrCancelConfirms = appendUniqueConfirmLocked(verifyOrCancelConfirms, c)
				}
				for _, c := range s.stagedSteerConfirms {
					verifyOrCancelConfirms = appendUniqueConfirmLocked(verifyOrCancelConfirms, c)
				}
				verifyOrCancelConfirms = appendUniqueConfirmLocked(verifyOrCancelConfirms, confirm)
			case waitErr != nil && !wasInterruptCancel:
				// confirm itself is retired via failed_provider_item_id on EventError;
				// resolve any earlier unconfirmed sibling so triage.SendsPending cannot stick.
				for _, c := range s.armedConfirms {
					if c != confirm {
						verifyOrCancelConfirms = appendUniqueConfirmLocked(verifyOrCancelConfirms, c)
					}
				}
				for _, c := range s.stagedSteerConfirms {
					if c != confirm {
						verifyOrCancelConfirms = appendUniqueConfirmLocked(verifyOrCancelConfirms, c)
					}
				}
			}
		}
		s.armedConfirms = nil
		s.stagedSteerConfirms = nil
	} else if waitErr != nil {
		s.armedConfirms = removeConfirmSliceLocked(s.armedConfirms, confirm)
		s.stagedSteerConfirms = removeConfirmSliceLocked(s.stagedSteerConfirms, confirm)
		if s.wireInFlightPrompts == 0 && ownsLastWire {
			s.lastWireConfirm = confirm
			s.lastWireStopReason = ""
			s.lastWireError = true
			s.lastWireErrorMsg = waitErr.Error()
		}
	} else if !closing && waitErr == nil && res.StopReason == "cancelled" && !wasInterruptCancel {
		s.armedConfirms = removeConfirmSliceLocked(s.armedConfirms, confirm)
		s.stagedSteerConfirms = removeConfirmSliceLocked(s.stagedSteerConfirms, confirm)
		if s.wireInFlightPrompts == 0 && ownsLastWire {
			// No wire prompt remains and this was the final wire response; hand
			// it to the last finishing waiter so it is verified in dispatch
			// order and emitted before EventTurnComplete regardless of scheduling.
			s.lastWireConfirm = confirm
			s.lastWireStopReason = "cancelled"
			s.lastWireError = false
			s.lastWireErrorMsg = ""
			if confirm != nil && confirm.uuid != "" && !confirm.confirmed.Load() {
				confirm.cancelled = true
				s.stagedSteerConfirms = appendUniqueConfirmLocked(s.stagedSteerConfirms, confirm)
			}
		} else {
			cancelledConfirms = appendUniqueConfirmLocked(cancelledConfirms, confirm)
		}
	} else if s.wireInFlightPrompts == 0 && ownsLastWire && res.StopReason != "" {
		s.lastWireConfirm = confirm
		s.lastWireStopReason = res.StopReason
	}
	// When the server ends a prompt solely to pause for a pending ask_question
	// tool (e.g. agy emitting tool_call(status="pending") + end_turn before the
	// user's answer prompt), hold the logical turn open so triage keeps
	// pendingUserInputs alive and does not force-close AskUserQuestion as errored.
	holdForToolQuestion := remaining == 0 &&
		waitErr == nil &&
		!lastWireCancelled &&
		!lastWireError &&
		(lastWireStopReason == "" || lastWireStopReason == "end_turn") &&
		(res.StopReason == "" || res.StopReason == "end_turn") &&
		len(s.pendingToolQuestions) > 0
	var totalUsage *provider.TokenUsage
	var totalModelUsage []provider.ModelTokenUsage
	var structuredOutput json.RawMessage
	var releasedResumes []SubagentResumeHandle
	if remaining == 0 && !holdForToolQuestion {
		if s.promptUsageSeen {
			u := s.promptUsage
			totalUsage = &u
		}
		totalModelUsage = s.promptModelUsage
		if len(totalModelUsage) == 0 {
			totalModelUsage = buildModelUsage(model, totalUsage)
		}
		if s.turnHasOutputSchema {
			structuredOutput = extractStructuredJSONObject(s.turnLastAssistantText.String())
		}
		s.promptUsage = provider.TokenUsage{}
		s.promptUsageSeen = false
		s.promptModelUsage = nil
		s.turnHasOutputSchema = false
		s.turnLastAssistantText.Reset()
		s.turnBeforeToken = nil
		s.turnBeforeSet = false
		s.compactionCheckPending = false
		s.compactionPendingCompact = false
		s.preCompactUsedTokens = 0
		s.turnOpen = false
		s.spontaneousTurnOpen = false
		s.spontaneousWakeUsageSeen = false
		s.resetTurnWireOutcomeLocked()
		// Scrub orphaned foreground tool entries whose terminal tool_call_update
		// never arrived (cancel/error/crash) so they neither retain large raw
		// inputs nor permanently poison hasForegroundStartedToolsLocked.
		for id, st := range s.startedTools {
			if !st.IsBackground {
				if _, isPendingQ := s.pendingToolQuestions[id]; !isPendingQ {
					delete(s.startedTools, id)
					delete(s.pendingBgCommands, id)
				}
			}
		}
		for id, st := range s.childStartedTools {
			if !st.IsBackground {
				delete(s.childStartedTools, id)
				delete(s.pendingBgCommands, id)
			}
		}
		for id, pr := range s.trackedSubagentResumes {
			if pr.handle != nil {
				releasedResumes = append(releasedResumes, pr.handle)
			}
			delete(s.trackedSubagentResumes, id)
		}
		clear(s.suppressedTodoTools)
	}
	s.mu.Unlock()

	for _, h := range releasedResumes {
		h.Release()
	}

	if closing || s.closing.Load() {
		return
	}

	// Only close the active content block here once no sibling steered prompt
	// remains in flight; when a predecessor prompt settles while Prompt #2 is
	// already running, onResp already closed Prompt #1's block on the read loop.
	if remaining == 0 {
		s.closeActiveContentBlock()
	}

	// Fallback confirmation for prompts that completed cleanly without
	// emitting any intermediate parent update (e.g. /compact or empty reply),
	// only once the final in-flight prompt finishes. Steered prompts that
	// returned early while Prompt #1 kept streaming stay staged until the
	// model actually begins its next step.
	if len(fallbackConfirms) > 0 {
		s.chunkEmitMu.Lock()
		for _, c := range fallbackConfirms {
			s.emitPromptConfirmation(c)
		}
		s.chunkEmitMu.Unlock()
	}

	// Resolve unconfirmed prompts after a non-Interrupt cancel or final-prompt
	// RPC error: confirm those already persisted in native history and cancel
	// those absent or unverifiable so steered messages never strand pending.
	if len(verifyOrCancelConfirms) > 0 {
		s.chunkEmitMu.Lock()
		for _, c := range verifyOrCancelConfirms {
			s.resolveCancelledOrSiblingConfirm(c, sessionID, turnID)
		}
		s.chunkEmitMu.Unlock()
	}

	for _, c := range cancelledConfirms {
		s.emitCommandCancelled(c, turnID)
	}

	if waitErr != nil {
		errMsg := waitErr.Error()
		failure := &provider.FailureMeta{
			Class:    provider.FailureFatal,
			Boundary: provider.FailureBoundaryTurn,
		}
		errMetaFields := map[string]any{}
		if IsAuthRequired(waitErr) {
			failure.Code = "authentication_failed"
			errMetaFields["api_error_enum"] = "authentication_failed"
			errMetaFields["error"] = "authentication_failed"
		}
		if remaining == 0 {
			errMetaFields["expect_turn_complete"] = true
		}
		if confirm != nil && confirm.uuid != "" && !confirm.confirmed.Load() {
			errMetaFields["failed_provider_item_id"] = confirm.uuid
		}
		var errMeta json.RawMessage
		if len(errMetaFields) > 0 {
			errMeta, _ = json.Marshal(errMetaFields)
		}
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventError,
			ThreadID:  s.threadID,
			TurnID:    turnID,
			Content:   errMsg,
			Meta:      errMeta,
			Failure:   failure,
			Timestamp: time.Now(),
		})
		if remaining > 0 {
			return
		}
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventTurnComplete,
			ThreadID:  s.threadID,
			TurnID:    turnID,
			Timestamp: time.Now(),
			TurnComplete: &provider.WireTurnCompleteMeta{
				UsageScope:   s.usageScope(),
				StopReason:   "error",
				Usage:        totalUsage,
				ModelUsage:   totalModelUsage,
				OwnUsage:     totalUsage,
				ErrorMessage: errMsg,
			},
		})
		return
	}

	if holdForToolQuestion {
		return
	}

	if wasCompact {
		s.maybeEmitCompaction(sessionID, turnID, "manual", preCompactTokens)
	}

	// Another steered prompt is still running for this logical turn; let its
	// completion settle the turn with the combined usage.
	if remaining > 0 {
		return
	}

	stopReason := res.StopReason
	var carriedErrMsg string
	if !isLastWire {
		if lastWireError {
			stopReason = "error"
			carriedErrMsg = lastWireErrMsg
		} else if lastWireStopReason != "" {
			stopReason = lastWireStopReason
		}
	}
	if stopReason == "" {
		stopReason = "end_turn"
	}

	// Check flavor out-of-band outcome override (e.g. agy silent step_type=17 errors).
	if stopReason != "error" {
		if override := s.flavor.AfterPrompt(s.sessionCtx, sessionID, stopReason, effectiveBeforeToken); override != nil && override.ErrorMessage != "" {
			failure := override.Failure
			if failure == nil {
				failure = &provider.FailureMeta{
					Class:    provider.FailureTransient,
					Boundary: provider.FailureBoundaryTurn,
				}
			}
			errMetaFields := map[string]any{
				"expect_turn_complete": true,
			}
			if enum := acpAPIErrorEnum(failure.Code); enum != "" {
				errMetaFields["api_error_enum"] = enum
				errMetaFields["error"] = enum
			} else if failure.Code != "" {
				errMetaFields["error"] = failure.Code
			}
			errMeta, _ := json.Marshal(errMetaFields)
			s.emitEvent(provider.ProviderEvent{
				Kind:      provider.EventError,
				ThreadID:  s.threadID,
				TurnID:    turnID,
				Content:   override.ErrorMessage,
				Meta:      errMeta,
				Failure:   failure,
				Timestamp: time.Now(),
			})
			s.emitEvent(provider.ProviderEvent{
				Kind:      provider.EventTurnComplete,
				ThreadID:  s.threadID,
				TurnID:    turnID,
				Timestamp: time.Now(),
				TurnComplete: &provider.WireTurnCompleteMeta{
					UsageScope:   s.usageScope(),
					StopReason:   "error",
					Usage:        totalUsage,
					ModelUsage:   totalModelUsage,
					OwnUsage:     totalUsage,
					ErrorMessage: override.ErrorMessage,
				},
			})
			return
		}
	}

	meta := &provider.WireTurnCompleteMeta{
		UsageScope:   s.usageScope(),
		StopReason:   stopReason,
		Usage:        totalUsage,
		ModelUsage:   totalModelUsage,
		OwnUsage:     totalUsage,
		ErrorMessage: carriedErrMsg,
		Aborted:      stopReason == "cancelled",
	}
	if stopReason == "refusal" {
		meta.ErrorMessage = "provider refused the turn"
		errMeta, _ := json.Marshal(map[string]any{"expect_turn_complete": true})
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventError,
			ThreadID:  s.threadID,
			TurnID:    turnID,
			Content:   meta.ErrorMessage,
			Meta:      errMeta,
			Failure:   &provider.FailureMeta{Class: provider.FailureFatal, Boundary: provider.FailureBoundaryTurn, Code: "refusal"},
			Timestamp: time.Now(),
		})
	}
	s.emitEvent(provider.ProviderEvent{
		Kind:             provider.EventTurnComplete,
		ThreadID:         s.threadID,
		TurnID:           turnID,
		Timestamp:        time.Now(),
		TurnComplete:     meta,
		StructuredOutput: structuredOutput,
	})
}

func (s *Session) usageScope() string {
	return fmt.Sprintf("acp:%d:%s", s.PID(), s.SessionID())
}

func buildModelUsage(model string, total *provider.TokenUsage) []provider.ModelTokenUsage {
	if total == nil || total.IsZero() {
		return nil
	}
	if model == "" {
		model = "unknown"
	}
	return []provider.ModelTokenUsage{{
		Model:      model,
		TokenUsage: *total,
	}}
}

func mergeModelUsage(dst []provider.ModelTokenUsage, src ...provider.ModelTokenUsage) []provider.ModelTokenUsage {
	for _, m := range src {
		if m.IsZero() {
			continue
		}
		model := m.Model
		if model == "" {
			model = "unknown"
		}
		found := false
		for i := range dst {
			if dst[i].Model == model {
				dst[i].Add(m.TokenUsage)
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, provider.ModelTokenUsage{
				Model:      model,
				TokenUsage: m.TokenUsage,
			})
		}
	}
	return dst
}

func combineWakeUsage(prior *provider.TokenUsage, priorModels []provider.ModelTokenUsage, wake *provider.TokenUsage, wakeModels []provider.ModelTokenUsage, fallbackModel string) (*provider.TokenUsage, []provider.ModelTokenUsage) {
	var total provider.TokenUsage
	hasTotal := false
	if prior != nil && !prior.IsZero() {
		total.Add(*prior)
		hasTotal = true
	}
	if wake != nil && !wake.IsZero() {
		total.Add(*wake)
		hasTotal = true
	}
	if !hasTotal {
		return nil, nil
	}
	models := mergeModelUsage(nil, priorModels...)
	if len(wakeModels) > 0 {
		models = mergeModelUsage(models, wakeModels...)
	} else if wake != nil && !wake.IsZero() {
		models = mergeModelUsage(models, buildModelUsage(fallbackModel, wake)...)
	}
	if len(models) == 0 {
		models = buildModelUsage(fallbackModel, &total)
	}
	return &total, models
}

// Interrupt sends the ACP session/cancel notification, drains pending approvals,
// and waits briefly for in-flight prompts to settle so a subsequent resend
// after Stop does not race into the cancelling turn.
func (s *Session) Interrupt(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.closing.Load() {
		return errors.New("acp: session is closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.questionActionMu.Lock()
	if s.closing.Load() {
		s.questionActionMu.Unlock()
		return errors.New("acp: session is closed")
	}
	if err := ctx.Err(); err != nil {
		s.questionActionMu.Unlock()
		return err
	}
	s.mu.Lock()
	sessionID := s.sessionID
	heldForQuestion := s.turnOpen && s.inFlightPrompts == 0 && len(s.pendingToolQuestions) > 0
	spontaneousOnly := s.spontaneousTurnOpen && s.inFlightPrompts == 0 && !heldForQuestion
	hasInFlight := s.inFlightPrompts > 0 || s.activeFinishers > 0
	turnID := s.activeTurnID
	model := s.model
	if hasInFlight {
		s.parkArmedConfirmsLocked()
	} else {
		s.armedConfirms = nil
		s.stagedSteerConfirms = nil
	}
	var waitCh chan struct{}
	if hasInFlight {
		s.cancelling = true
		if s.inFlightZeroCh == nil {
			s.inFlightZeroCh = make(chan struct{})
		}
		waitCh = s.inFlightZeroCh
	}
	var totalUsage *provider.TokenUsage
	var totalModelUsage []provider.ModelTokenUsage
	if heldForQuestion || spontaneousOnly {
		if s.promptUsageSeen {
			u := s.promptUsage
			totalUsage = &u
		}
		totalModelUsage = s.promptModelUsage
		s.promptUsage = provider.TokenUsage{}
		s.promptUsageSeen = false
		s.promptModelUsage = nil
		s.turnOpen = false
		s.spontaneousTurnOpen = false
		s.spontaneousWakeUsageSeen = false
		s.resetTurnWireOutcomeLocked()
		s.turnHasOutputSchema = false
		s.turnLastAssistantText.Reset()
		s.turnBeforeToken = nil
		s.turnBeforeSet = false
		s.compactionCheckPending = false
		s.compactionPendingCompact = false
		s.preCompactUsedTokens = 0
	}
	s.mu.Unlock()
	if sessionID == "" {
		s.questionActionMu.Unlock()
		return nil
	}
	if heldForQuestion || spontaneousOnly {
		s.closeActiveContentBlock()
		if heldForQuestion {
			s.resolvePendingToolQuestions("declined", nil)
		}
		s.drainPendingApprovalsCtx(ctx, "lost", false, true)
		writeErr := s.conn.writeNotificationCtx(ctx, "session/cancel", SessionCancelParams{
			SessionID: sessionID,
		})
		s.questionActionMu.Unlock()
		if spontaneousOnly {
			wakeUsage, wakeModelUsage := s.flavor.CollectSpontaneousWakeUsage(s.sessionCtx, sessionID, model)
			totalUsage, totalModelUsage = combineWakeUsage(totalUsage, totalModelUsage, wakeUsage, wakeModelUsage, model)
		} else if len(totalModelUsage) == 0 {
			totalModelUsage = buildModelUsage(model, totalUsage)
		}
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventTurnComplete,
			ThreadID:  s.threadID,
			TurnID:    turnID,
			Timestamp: time.Now(),
			TurnComplete: &provider.WireTurnCompleteMeta{
				UsageScope: s.usageScope(),
				StopReason: "cancelled",
				Usage:      totalUsage,
				ModelUsage: totalModelUsage,
				OwnUsage:   totalUsage,
				Aborted:    true,
			},
		})
		return writeErr
	}
	s.drainPendingApprovalsCtx(ctx, "lost", false, true)
	writeErr := s.conn.writeNotificationCtx(ctx, "session/cancel", SessionCancelParams{
		SessionID: sessionID,
	})
	s.questionActionMu.Unlock()
	if writeErr != nil {
		s.mu.Lock()
		s.restoreConfirmsAfterInterruptAbortLocked()
		s.mu.Unlock()
		return writeErr
	}
	if waitCh != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		timer := time.NewTimer(interruptSettleTimeout)
		defer timer.Stop()
		select {
		case <-waitCh:
		case <-s.sessionCtx.Done():
		case <-ctx.Done():
			s.mu.Lock()
			s.restoreConfirmsAfterInterruptAbortLocked()
			s.mu.Unlock()
			return ctx.Err()
		case <-timer.C:
			s.mu.Lock()
			stillActive := s.inFlightPrompts > 0 || s.activeFinishers > 0
			if stillActive {
				s.restoreConfirmsAfterInterruptAbortLocked()
			} else {
				s.cancelling = false
			}
			s.mu.Unlock()
			if stillActive {
				return errors.New("acp: interrupt timed out waiting for in-flight prompt to settle")
			}
		}
	}
	return nil
}

// RespondToApproval forwards the user's decision for a pending
// session/request_permission callback back to the ACP server.
func (s *Session) RespondToApproval(_ context.Context, resp provider.ApprovalResponse) error {
	s.mu.Lock()
	pending, ok := s.pendingPerms[resp.RequestID]
	sessionID := s.sessionID
	s.mu.Unlock()
	if !ok {
		return provider.ErrStaleInteractiveRequest
	}

	decision := resp.Decision
	var result RequestPermissionResult
	if decision == "cancel" {
		result = RequestPermissionResult{
			Outcome: PermissionOutcome{Outcome: "cancelled"},
		}
	} else if optionID := pending.optionByKey[decision]; optionID != "" {
		result = RequestPermissionResult{
			Outcome: PermissionOutcome{
				Outcome:  "selected",
				OptionID: optionID,
			},
		}
	} else {
		result = RequestPermissionResult{
			Outcome: PermissionOutcome{Outcome: "cancelled"},
		}
	}
	if !s.approvals.Claim(resp.RequestID, provider.EventApprovalResolved) {
		return provider.ErrStaleInteractiveRequest
	}
	if err := s.conn.writeResponse(pending.rpcID, result); err != nil {
		// Re-track so the caller can retry after a transient write failure.
		s.approvals.Track(resp.RequestID, provider.EventApprovalResolved, nil)
		return err
	}
	s.mu.Lock()
	delete(s.pendingPerms, resp.RequestID)
	s.resetBgCommandAfterApprovalLocked(pending.toolCallID)
	s.mu.Unlock()
	if decision == "cancel" && sessionID != "" {
		_ = s.conn.writeNotification("session/cancel", SessionCancelParams{SessionID: sessionID})
	}
	return nil
}

// RespondToUserInput answers either an interaction_* permission question (via
// JSON-RPC permission response) or a pending ask_question tool (via text
// session/prompt).
func (s *Session) RespondToUserInput(ctx context.Context, resp provider.UserInputResponse) error {
	decision, err := provider.NormalizeUserInputDecision(resp.Decision)
	if err != nil {
		return err
	}

	s.questionActionMu.Lock()
	s.mu.Lock()
	pendingPermPeek, isPermPeek := s.pendingPerms[resp.RequestID]
	pendingQPeek, isToolQPeek := s.pendingToolQuestions[resp.RequestID]
	if isToolQPeek && !isPermPeek {
		if pendingQPeek.answering {
			s.mu.Unlock()
			s.questionActionMu.Unlock()
			return provider.ErrStaleInteractiveRequest
		}
		pendingQPeek.answering = true
		s.pendingToolQuestions[resp.RequestID] = pendingQPeek
	}
	s.mu.Unlock()
	if !isToolQPeek || isPermPeek {
		s.questionActionMu.Unlock()
	}

	if isPermPeek {
		var result RequestPermissionResult
		if decision == "decline" {
			result = RequestPermissionResult{Outcome: PermissionOutcome{Outcome: "cancelled"}}
		} else {
			optionID := resolveUserInputOptionID(resp.Answers, pendingPermPeek.optionByKey)
			if optionID == "" {
				return errors.New("acp: selected option does not match any advertised permission option")
			}
			result = RequestPermissionResult{
				Outcome: PermissionOutcome{Outcome: "selected", OptionID: optionID},
			}
		}
		if !s.approvals.Claim(resp.RequestID, provider.EventUserInputResolved) {
			return provider.ErrStaleInteractiveRequest
		}
		if err := s.conn.writeResponse(pendingPermPeek.rpcID, result); err != nil {
			s.approvals.Track(resp.RequestID, provider.EventUserInputResolved, nil)
			return err
		}
		s.mu.Lock()
		delete(s.pendingPerms, resp.RequestID)
		s.resetBgCommandAfterApprovalLocked(pendingPermPeek.toolCallID)
		s.mu.Unlock()
		return nil
	}

	if !isToolQPeek {
		return provider.ErrStaleInteractiveRequest
	}
	defer s.questionActionMu.Unlock()

	replyText := formatToolQuestionAnswer(pendingQPeek.questions, resp.Answers, decision)
	if decision != "decline" && strings.TrimSpace(replyText) == "" {
		s.mu.Lock()
		if cur, ok := s.pendingToolQuestions[resp.RequestID]; ok {
			cur.answering = false
			s.pendingToolQuestions[resp.RequestID] = cur
		}
		s.mu.Unlock()
		return errors.New("acp: ask_question response requires at least one answer")
	}

	// Claim BEFORE dispatching the follow-up prompt so a concurrent drain
	// cannot invalidate our claim after we already wrote to the wire.
	if !s.approvals.Claim(resp.RequestID, provider.EventUserInputResolved) {
		s.mu.Lock()
		if cur, ok := s.pendingToolQuestions[resp.RequestID]; ok {
			cur.answering = false
			s.pendingToolQuestions[resp.RequestID] = cur
		}
		s.mu.Unlock()
		return provider.ErrStaleInteractiveRequest
	}

	var (
		followUpWait   func(context.Context) (json.RawMessage, error)
		followUpSettle func(rawLine []byte)
		followUpBefore any
		openedTurnID   string
	)
	if replyText != "" {
		if s.closing.Load() {
			s.mu.Lock()
			if cur, ok := s.pendingToolQuestions[resp.RequestID]; ok {
				cur.answering = false
				s.pendingToolQuestions[resp.RequestID] = cur
			}
			s.mu.Unlock()
			s.approvals.Track(resp.RequestID, provider.EventUserInputResolved, pendingQPeek.questions)
			return errors.New("acp: session is closed")
		}
		s.mu.Lock()
		sessionID := s.sessionID
		s.mu.Unlock()
		if sessionID != "" {
			followUpBefore = s.flavor.BeforePrompt(ctx, sessionID)
		}
		placeholder := &pendingPromptConfirm{}
		placeholder.confirmed.Store(true)
		s.mu.Lock()
		if s.closed || s.closing.Load() {
			if cur, ok := s.pendingToolQuestions[resp.RequestID]; ok {
				cur.answering = false
				s.pendingToolQuestions[resp.RequestID] = cur
			}
			s.mu.Unlock()
			s.approvals.Track(resp.RequestID, provider.EventUserInputResolved, pendingQPeek.questions)
			return errors.New("acp: session is closed")
		}
		s.inFlightPrompts++
		s.activeFinishers++
		s.wireInFlightPrompts++
		s.inFlightConfirms = append(s.inFlightConfirms, placeholder)
		s.compactionCheckPending = true
		if !s.turnBeforeSet {
			s.turnBeforeToken = followUpBefore
			s.turnBeforeSet = true
		}
		if !s.turnOpen {
			s.turnSeq++
			s.activeTurnID = s.nextTurnID("turn")
			s.turnOpen = true
			s.spontaneousTurnOpen = false
			s.resetTurnWireOutcomeLocked()
			s.promptUsage = provider.TokenUsage{}
			s.promptUsageSeen = false
			openedTurnID = s.activeTurnID
		}
		s.mu.Unlock()
		followUpSettle = s.makeWirePromptSettler(placeholder)
		followUpWait, err = s.startPromptRequest(s.sessionCtx, sessionID, []ContentBlock{{Type: "text", Text: replyText}}, followUpSettle)
		if err != nil {
			followUpSettle(nil)
			s.mu.Lock()
			if s.inFlightPrompts > 0 {
				s.inFlightPrompts--
			}
			if s.activeFinishers > 0 {
				s.activeFinishers--
			}
			if s.inFlightPrompts == 0 {
				s.turnBeforeToken = nil
				s.turnBeforeSet = false
				if openedTurnID != "" {
					s.turnOpen = false
				}
				if s.activeFinishers == 0 {
					s.signalInFlightZeroLocked()
				}
			}
			if cur, ok := s.pendingToolQuestions[resp.RequestID]; ok {
				cur.answering = false
				s.pendingToolQuestions[resp.RequestID] = cur
			}
			s.mu.Unlock()
			s.approvals.Track(resp.RequestID, provider.EventUserInputResolved, pendingQPeek.questions)
			return err
		}
	}

	s.mu.Lock()
	pendingQ, isToolQ := s.pendingToolQuestions[resp.RequestID]
	turnID := s.activeTurnID
	if isToolQ {
		delete(s.pendingToolQuestions, resp.RequestID)
		delete(s.startedTools, pendingQ.toolCallID)
	}
	s.mu.Unlock()

	if openedTurnID != "" {
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventTurnStart,
			ThreadID:  s.threadID,
			TurnID:    openedTurnID,
			Timestamp: time.Now(),
		})
	}

	if isToolQ {
		itemStatus := "completed"
		if decision == "decline" {
			itemStatus = "declined"
		}
		completeMetaFields := map[string]any{
			"toolName":    "AskUserQuestion",
			"item_status": itemStatus,
			"answers":     resp.Answers,
		}
		if followUpWait != nil {
			completeMetaFields["prompt_dispatched"] = true
		}
		completeMeta, _ := json.Marshal(completeMetaFields)
		s.emitEvent(provider.ProviderEvent{
			Kind:           provider.EventToolComplete,
			ThreadID:       s.threadID,
			TurnID:         turnID,
			ItemID:         pendingQ.toolCallID,
			ItemType:       "AskUserQuestion",
			Content:        replyText,
			ContentPresent: replyText != "",
			Meta:           completeMeta,
			Timestamp:      time.Now(),
		})
	}
	if followUpWait != nil {
		s.mu.Lock()
		spawnFollowUp := !s.closed
		if spawnFollowUp {
			s.promptWG.Add(1)
		} else {
			if s.inFlightPrompts > 0 {
				s.inFlightPrompts--
			}
			if s.activeFinishers > 0 {
				s.activeFinishers--
			}
			if s.inFlightPrompts == 0 && s.activeFinishers == 0 {
				s.signalInFlightZeroLocked()
			}
		}
		s.mu.Unlock()
		if spawnFollowUp {
			go func() {
				defer s.promptWG.Done()
				rawResp, waitErr := followUpWait(s.sessionCtx)
				if followUpSettle != nil {
					followUpSettle(nil)
				}
				s.finishPrompt(rawResp, waitErr, followUpBefore, nil)
			}()
		} else if followUpSettle != nil {
			followUpSettle(nil)
		}
	}
	return nil
}

func (s *Session) closeTimeoutDuration() time.Duration {
	if s.closeTimeout > 0 {
		return s.closeTimeout
	}
	return defaultCloseTimeout
}

// Close detaches this session from its Conn, sending session/close on it.
func (s *Session) Close() error {
	s.mu.Lock()
	s.closed = true
	s.closing.Store(true)
	sessionID := s.sessionID
	inFlight := s.inFlightPrompts > 0 || s.needsCancelOnClose
	s.needsCancelOnClose = false
	closeTimeout := s.closeTimeoutDuration()
	var releasedResumes []SubagentResumeHandle
	for id, pr := range s.trackedSubagentResumes {
		if pr.handle != nil {
			releasedResumes = append(releasedResumes, pr.handle)
		}
		delete(s.trackedSubagentResumes, id)
	}
	s.mu.Unlock()

	for _, h := range releasedResumes {
		h.Release()
	}

	if s.sessionCancel != nil {
		s.sessionCancel()
	}
	s.stopChunkTimer()
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), closeTimeout)
	s.drainPendingApprovalsCtx(drainCtx, "lost", true, true)
	cancelDrain()

	var err error

	connAlive := true
	select {
	case <-s.conn.Done():
		connAlive = false
	default:
	}

	if connAlive && sessionID != "" {
		var cancelErr error
		if inFlight {
			cancelCtx, cancelNotif := context.WithTimeout(context.Background(), closeTimeout)
			cancelErr = s.conn.writeNotificationCtx(cancelCtx, "session/cancel", SessionCancelParams{SessionID: sessionID})
			cancelNotif()
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		_, closeErr := s.conn.sendRequest(closeCtx, "session/close", SessionCloseParams{SessionID: sessionID})
		cancel()
		// The connection reads as alive until its read loop has seen the
		// exit. Before that, a write says the process is gone or condemned:
		// one to a process that exited, or one the connection aborted, which
		// makes it kill the process. No session is left there to close.
		gone := errors.Is(closeErr, provider.ErrProcessExited) || errors.Is(closeErr, provider.ErrStdinWriteAborted)
		if closeErr != nil && !gone && !IsMethodNotFound(closeErr) && !IsSessionNotFound(closeErr) {
			err = closeErr
		} else if IsMethodNotFound(closeErr) && cancelErr != nil {
			err = fmt.Errorf("acp: close could not cancel in-flight prompt (session/close unsupported): %w", cancelErr)
		}
	}

	if sessionID != "" {
		s.conn.unregisterSession(sessionID, s)
	}
	s.promptWG.Wait()
	s.subagentWG.Wait()
	s.bgCmdWG.Wait()
	s.emitTeardownOnce(nil, true)
	s.finishReadDone()
	s.releasePoolRef()
	return err
}

// MarkClosing records that an intentional teardown of this session has begun
// so a concurrent connection disconnect treats this session as intentionally
// stopped while sibling sessions still observe an unexpected connection loss.
// Latches needsCancelOnClose if any prompt is currently in flight BEFORE
// cancelling sessionCtx so Close still sends session/cancel even if local
// finishers decrement inFlightPrompts to 0 first. Also cancels sessionCtx so
// any RespondToUserInput follow-up prompt holding questionActionMu unwinds
// immediately and releases questionActionMu.
func (s *Session) MarkClosing() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.inFlightPrompts > 0 {
		s.needsCancelOnClose = true
	}
	s.closing.Store(true)
	s.mu.Unlock()
	if s.sessionCancel != nil {
		s.sessionCancel()
	}
}

func (s *Session) onConnClosed(exitMeta json.RawMessage, connClosing bool) {
	wasClosing := s.closing.Swap(true)
	if s.sessionCancel != nil {
		s.sessionCancel()
	}
	s.mu.Lock()
	s.cancelling = false
	s.signalInFlightZeroLocked()
	s.mu.Unlock()
	s.stopChunkTimer()
	s.drainPendingApprovalsCtx(context.Background(), "lost", true, false)
	s.emitTeardownOnce(exitMeta, connClosing || wasClosing)
	s.finishReadDone()
}

func (s *Session) releasePoolRef() {
	if s.releaseConn != nil {
		s.releaseConnOnce.Do(s.releaseConn)
	}
}

func (s *Session) finishReadDone() {
	s.readDoneOnce.Do(func() {
		close(s.readDone)
	})
}

func (s *Session) emitTeardownOnce(exitMeta json.RawMessage, intentional bool) {
	if !s.teardownEmitted.CompareAndSwap(false, true) {
		return
	}
	provider.EmitTeardownStatusWithMeta(s.emitEvent, s.threadID, exitMeta, intentional)
}

func (s *Session) drainPendingApprovalsCtx(ctx context.Context, decision string, closeRegistry bool, writeWire bool) {
	released := s.approvals.Drain(closeRegistry)
	s.mu.Lock()
	perms := s.pendingPerms
	s.pendingPerms = make(map[string]pendingPermission)
	s.pendingToolQuestions = make(map[string]pendingToolQuestion)
	s.mu.Unlock()

	for _, r := range released {
		if writeWire {
			if p, ok := perms[r.RequestID]; ok {
				_ = s.conn.writeResponseCtx(ctx, p.rpcID, RequestPermissionResult{
					Outcome: PermissionOutcome{Outcome: "cancelled"},
				})
			}
		}
		s.emitEvent(provider.ProviderEvent{
			Kind:      r.ResolveKind,
			ThreadID:  s.threadID,
			ItemID:    r.RequestID,
			Meta:      r.Meta(decision),
			Timestamp: time.Now(),
		})
	}
}

func (s *Session) emitResolvedDetachedToolQuestions(qs map[string]pendingToolQuestion, turnID, decision, replyText string) {
	if len(qs) == 0 {
		return
	}
	itemStatus := "completed"
	if decision == "declined" || decision == "decline" {
		itemStatus = "declined"
	}
	for id, q := range qs {
		if !s.approvals.Claim(id, provider.EventUserInputResolved) {
			continue
		}
		answers := buildDetachedQuestionAnswers(q.questions, replyText)
		now := time.Now()
		meta, _ := json.Marshal(map[string]any{
			"requestId": id,
			"decision":  decision,
			"answers":   answers,
		})
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventUserInputResolved,
			ThreadID:  s.threadID,
			ItemID:    id,
			Meta:      meta,
			Timestamp: now,
		})
		completeMeta, _ := json.Marshal(map[string]any{
			"toolName":    "AskUserQuestion",
			"item_status": itemStatus,
			"answers":     answers,
		})
		s.emitEvent(provider.ProviderEvent{
			Kind:           provider.EventToolComplete,
			ThreadID:       s.threadID,
			TurnID:         turnID,
			ItemID:         id,
			ItemType:       "AskUserQuestion",
			Content:        replyText,
			ContentPresent: replyText != "",
			Meta:           completeMeta,
			Timestamp:      now,
		})
	}
}

func (s *Session) snapshotPendingToolQuestionIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingToolQuestions) == 0 {
		return nil
	}
	ids := make([]string, 0, len(s.pendingToolQuestions))
	for id := range s.pendingToolQuestions {
		ids = append(ids, id)
	}
	return ids
}

func (s *Session) resolvePendingToolQuestions(decision string, answers map[string]provider.UserInputAnswer) {
	s.resolveSpecificToolQuestions(s.snapshotPendingToolQuestionIDs(), decision, answers)
}

func (s *Session) resolveSpecificToolQuestions(targetIDs []string, decision string, answers map[string]provider.UserInputAnswer) {
	if len(targetIDs) == 0 {
		return
	}
	s.mu.Lock()
	if len(s.pendingToolQuestions) == 0 {
		s.mu.Unlock()
		return
	}
	ids := make([]string, 0, len(targetIDs))
	turnID := s.activeTurnID
	for _, id := range targetIDs {
		if _, ok := s.pendingToolQuestions[id]; !ok {
			continue
		}
		ids = append(ids, id)
		delete(s.pendingToolQuestions, id)
		delete(s.startedTools, id)
	}
	s.mu.Unlock()

	itemStatus := "completed"
	if decision == "declined" || decision == "decline" {
		itemStatus = "declined"
	}
	for _, id := range ids {
		if !s.approvals.Claim(id, provider.EventUserInputResolved) {
			continue
		}
		now := time.Now()
		meta, _ := json.Marshal(map[string]any{
			"requestId": id,
			"decision":  decision,
			"answers":   answers,
		})
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventUserInputResolved,
			ThreadID:  s.threadID,
			ItemID:    id,
			Meta:      meta,
			Timestamp: now,
		})
		completeMeta, _ := json.Marshal(map[string]any{
			"toolName":    "AskUserQuestion",
			"item_status": itemStatus,
			"answers":     answers,
		})
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventToolComplete,
			ThreadID:  s.threadID,
			TurnID:    turnID,
			ItemID:    id,
			ItemType:  "AskUserQuestion",
			Meta:      completeMeta,
			Timestamp: now,
		})
	}
}

func (s *Session) handleUpdate(u SessionUpdate) {
	switch u.SessionUpdate {
	case "agent_thought_chunk":
		block, ok := u.decodeContentBlock()
		if !ok || block.Text == "" {
			return
		}
		s.confirmArmedPrompt()
		s.ensureSpontaneousTurnOpen()
		s.checkPendingCompaction()
		s.bufferChunk(provider.EventThinking, block.Text)

	case "agent_message_chunk":
		block, ok := u.decodeContentBlock()
		if !ok || block.Text == "" {
			return
		}
		s.confirmArmedPrompt()
		s.ensureSpontaneousTurnOpen()
		s.checkPendingCompaction()
		s.mu.Lock()
		if s.turnHasOutputSchema {
			s.turnLastAssistantText.WriteString(block.Text)
		}
		s.mu.Unlock()
		s.bufferChunk(provider.EventTextDelta, block.Text)

	case "tool_call":
		tc := u.toToolCallUpdate()
		parentID, isChild, drop := s.resolveChildParentToolUseID(tc.ToolCallID)
		if drop {
			return
		}
		if !isChild {
			s.confirmArmedPrompt()
			s.closeActiveContentBlock()
			s.ensureSpontaneousTurnOpen()
			s.checkPendingCompaction()
			s.mu.Lock()
			if s.turnHasOutputSchema {
				s.turnLastAssistantText.Reset()
			}
			s.mu.Unlock()
		}
		s.handleToolCallStart(&tc, parentID)
		if isTerminalToolCallStatus(tc.Status) {
			s.handleToolCallComplete(&tc, parentID)
		}

	case "tool_call_update":
		tc := u.toToolCallUpdate()
		parentID, isChild, drop := s.resolveChildParentToolUseID(tc.ToolCallID)
		if drop {
			return
		}
		if !isChild {
			s.flushChunks()
		}
		switch {
		case isTerminalToolCallStatus(tc.Status):
			s.handleToolCallComplete(&tc, parentID)
		case tc.Status == "pending":
			if !isChild {
				s.closeActiveContentBlock()
				s.ensureSpontaneousTurnOpen()
			}
			s.handleToolCallPending(&tc, parentID)
		case tc.Status == "in_progress":
			s.handleToolCallInProgress(&tc, parentID)
		}

	case "plan":
		s.confirmArmedPrompt()
		s.closeActiveContentBlock()
		s.handlePlanUpdate(u.Entries)

	case "compaction_update":
		s.closeActiveContentBlock()
		s.mu.Lock()
		sessionID := s.sessionID
		turnID := s.activeTurnID
		preTokens := s.lastUsedTokens
		s.compactionCheckPending = false
		s.compactionPendingCompact = false
		s.mu.Unlock()
		if sessionID != "" {
			if cursor := s.flavor.InitCompactionCursor(s.sessionCtx, sessionID); cursor > 0 {
				s.mu.Lock()
				if cursor > s.lastCompactionIdx {
					s.lastCompactionIdx = cursor
				}
				s.mu.Unlock()
			}
		}
		meta, _ := json.Marshal(map[string]any{
			"trigger":    "auto",
			"pre_tokens": preTokens,
		})
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventCompactBoundary,
			ThreadID:  s.threadID,
			TurnID:    turnID,
			Content:   "Context compacted",
			Meta:      meta,
			Timestamp: time.Now(),
		})

	case "usage_update":
		s.closeActiveContentBlock()
		s.mu.Lock()
		s.promoteStagedSteersLocked()
		s.mu.Unlock()
		s.handleUsageUpdate(u.Used, u.Size)

	case "available_commands_update":
		s.handleAvailableCommands(u.AvailableCommands)

	case "config_option_update":
		var updatedModeID string
		s.mu.Lock()
		if len(u.ConfigOptions) > 0 {
			s.configOptions = append([]ConfigOption(nil), u.ConfigOptions...)
			if m := currentConfigValue(s.configOptions, "model"); m != "" {
				s.model = m
			}
			s.reasoningEffort = currentConfigValue(s.configOptions, "thought_level")
			if modeVal := currentModeConfigValue(s.configOptions); modeVal != "" && modeVal != s.currentModeID {
				updatedModeID = modeVal
			}
		}
		s.mu.Unlock()
		if updatedModeID != "" {
			s.handleCurrentModeUpdate(updatedModeID)
		}

	case "current_mode_update":
		s.handleCurrentModeUpdate(u.CurrentModeID)

	case "session_info_update":
		if title := strings.TrimSpace(u.Title); title != "" {
			s.emitEvent(provider.ProviderEvent{
				Kind:      provider.EventThreadRenamed,
				ThreadID:  s.threadID,
				Content:   title,
				Timestamp: time.Now(),
			})
		}
	}
}

func (s *Session) nextTurnID(kind string) string {
	if s.instanceID != "" {
		return fmt.Sprintf("acp-%s-%s-%d", kind, s.instanceID, s.turnSeq)
	}
	return fmt.Sprintf("acp-%s-%d", kind, s.turnSeq)
}

func newSessionInstanceID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

func (s *Session) ensureSpontaneousTurnOpen() {
	var openTurnID string
	var sessionID string
	s.mu.Lock()
	s.spontaneousWakeUsageSeen = false
	if !s.turnOpen && s.inFlightPrompts == 0 {
		s.turnSeq++
		s.activeTurnID = s.nextTurnID("wake")
		s.turnOpen = true
		s.spontaneousTurnOpen = true
		s.resetTurnWireOutcomeLocked()
		s.promptUsage = provider.TokenUsage{}
		s.promptUsageSeen = false
		s.promptModelUsage = nil
		openTurnID = s.activeTurnID
		sessionID = s.sessionID
	}
	s.mu.Unlock()
	if openTurnID != "" {
		if sessionID != "" {
			// Non-blockingly wake any active subagent watchers so a child that
			// just reported back settles before the parent sends a follow-up.
			s.flavor.NudgeSubagentWatchers(sessionID)
		}
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventTurnStart,
			ThreadID:  s.threadID,
			TurnID:    openTurnID,
			Timestamp: time.Now(),
		})
	}
}

func (s *Session) bufferChunk(kind provider.EventKind, text string) {
	s.chunkEmitMu.Lock()
	defer s.chunkEmitMu.Unlock()

	var flushKind provider.EventKind
	var flushText string
	var stopPrevKind provider.EventKind
	var curText string
	var turnID string

	s.mu.Lock()
	turnID = s.activeTurnID
	if s.activeBlockKind != "" && s.activeBlockKind != kind {
		stopPrevKind = s.activeBlockKind
		if s.chunk.buf.Len() > 0 {
			flushKind = s.chunk.kind
			flushText = s.chunk.buf.String()
			s.chunk.buf.Reset()
			if s.chunk.timer != nil && s.chunk.timerArmed {
				s.chunk.timer.Stop()
				s.chunk.timerArmed = false
			}
		}
	}
	s.activeBlockKind = kind
	s.chunk.kind = kind
	s.chunk.buf.WriteString(text)
	if s.chunk.buf.Len() >= chunkCoalesceBytes {
		curText = s.chunk.buf.String()
		s.chunk.buf.Reset()
		if s.chunk.timer != nil && s.chunk.timerArmed {
			s.chunk.timer.Stop()
			s.chunk.timerArmed = false
		}
	} else if !s.chunk.timerArmed {
		if s.chunk.timer == nil {
			s.chunk.timer = time.AfterFunc(chunkCoalesceWindow, s.flushChunks)
		} else {
			s.chunk.timer.Reset(chunkCoalesceWindow)
		}
		s.chunk.timerArmed = true
	}
	s.mu.Unlock()

	if s.closing.Load() {
		return
	}
	if flushText != "" {
		s.emitChunk(flushKind, turnID, flushText)
	}
	if stopPrevKind != "" {
		s.emitContentBlockStop(stopPrevKind, turnID)
	}
	if curText != "" {
		s.emitChunk(kind, turnID, curText)
	}
}

// drainAndCloseActiveBlockLocked atomically drains any buffered chunk and
// clears s.activeBlockKind. Caller holds both s.chunkEmitMu and s.mu.
func (s *Session) drainAndCloseActiveBlockLocked() (flushKind provider.EventKind, flushText string, stopKind provider.EventKind, turnID string) {
	if s.chunk.timer != nil && s.chunk.timerArmed {
		s.chunk.timer.Stop()
		s.chunk.timerArmed = false
	}
	turnID = s.activeTurnID
	if s.chunk.buf.Len() > 0 {
		flushKind = s.chunk.kind
		flushText = s.chunk.buf.String()
		s.chunk.buf.Reset()
	}
	stopKind = s.activeBlockKind
	s.activeBlockKind = ""
	return flushKind, flushText, stopKind, turnID
}

func (s *Session) emitContentBlockStop(kind provider.EventKind, turnID string) {
	if s.closing.Load() || kind == "" {
		return
	}
	blockType := "text"
	if kind == provider.EventThinking {
		blockType = "thinking"
	}
	meta, _ := json.Marshal(map[string]any{"blockType": blockType})
	s.emitEvent(provider.ProviderEvent{
		Kind:      provider.EventContentBlockStop,
		ThreadID:  s.threadID,
		TurnID:    turnID,
		Meta:      meta,
		Timestamp: time.Now(),
	})
}

func (s *Session) closeActiveContentBlock() {
	s.chunkEmitMu.Lock()
	defer s.chunkEmitMu.Unlock()

	s.mu.Lock()
	flushKind, flushText, stopKind, turnID := s.drainAndCloseActiveBlockLocked()
	s.mu.Unlock()

	if s.closing.Load() {
		return
	}
	if flushText != "" {
		s.emitChunk(flushKind, turnID, flushText)
	}
	if stopKind != "" {
		s.emitContentBlockStop(stopKind, turnID)
	}
}

func (s *Session) flushChunks() {
	s.chunkEmitMu.Lock()
	defer s.chunkEmitMu.Unlock()

	s.mu.Lock()
	if s.chunk.timer != nil && s.chunk.timerArmed {
		s.chunk.timer.Stop()
		s.chunk.timerArmed = false
	}
	if s.chunk.buf.Len() == 0 {
		s.mu.Unlock()
		return
	}
	kind := s.chunk.kind
	text := s.chunk.buf.String()
	turnID := s.activeTurnID
	s.chunk.buf.Reset()
	s.mu.Unlock()

	if s.closing.Load() {
		return
	}
	s.emitChunk(kind, turnID, text)
}

func (s *Session) stopChunkTimer() {
	s.mu.Lock()
	if s.chunk.timer != nil {
		s.chunk.timer.Stop()
		s.chunk.timer = nil
	}
	s.chunk.timerArmed = false
	s.mu.Unlock()
}

func (s *Session) emitChunk(kind provider.EventKind, turnID, text string) {
	if text == "" {
		return
	}
	s.emitEvent(provider.ProviderEvent{
		Kind:      kind,
		ThreadID:  s.threadID,
		TurnID:    turnID,
		Content:   text,
		Timestamp: time.Now(),
	})
}

func looksLikeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

const maxSessionChildLaunchEntries = 256

func (s *Session) registerChildLaunch(childConvID, launchToolCallID string) {
	if childConvID == "" || launchToolCallID == "" {
		return
	}
	s.mu.Lock()
	if s.childLaunchByConvID == nil || len(s.childLaunchByConvID) >= maxSessionChildLaunchEntries {
		s.childLaunchByConvID = make(map[string]string)
	}
	s.childLaunchByConvID[childConvID] = launchToolCallID
	s.mu.Unlock()
}

// resolveChildParentToolUseID detects subagent tool calls forwarded by an ACP
// server onto the parent stream with IDs shaped "<childConversationId>:<callId>".
// When correlated to an invoke_subagent launch, it returns that launch's
// ToolCallID as parentID so the call nests inside the subagent's pane. When a
// foreign child UUID cannot be correlated, drop is true so child work never
// leaks into the main timeline.
func (s *Session) resolveChildParentToolUseID(toolCallID string) (parentID string, isChild bool, drop bool) {
	colon := strings.IndexByte(toolCallID, ':')
	if colon <= 0 {
		return "", false, false
	}
	prefix := toolCallID[:colon]
	if !looksLikeUUID(prefix) {
		return "", false, false
	}
	s.mu.Lock()
	sessionID := s.sessionID
	cached := s.childLaunchByConvID[prefix]
	var candidateOwners map[string]struct{}
	if cached == "" && prefix != sessionID && len(s.childLaunchByConvID) > 0 {
		candidateOwners = make(map[string]struct{}, len(s.childLaunchByConvID))
		for convID := range s.childLaunchByConvID {
			if convID != prefix && convID != sessionID {
				candidateOwners[convID] = struct{}{}
			}
		}
	}
	s.mu.Unlock()
	if prefix == sessionID {
		return "", false, false
	}
	if cached != "" {
		return cached, true, false
	}
	// Fast O(1) parent lookup: reads the child's inbox once to extract its owner
	// conversation ID and launch call ID rather than probing every historical
	// subagent owner in O(N).
	if ownerConvID, rawLaunchID, handled := s.flavor.LookupSubagentParent(s.sessionCtx, prefix); handled {
		if ownerConvID == sessionID && rawLaunchID != "" {
			s.registerChildLaunch(prefix, rawLaunchID)
			return rawLaunchID, true, false
		}
		if ownerConvID != "" && rawLaunchID != "" {
			if _, known := candidateOwners[ownerConvID]; known {
				fullLaunchID := ownerConvID + ":" + rawLaunchID
				s.registerChildLaunch(prefix, fullLaunchID)
				return fullLaunchID, true, false
			}
		}
		return "", true, true
	}
	if launchID, ok := s.flavor.ResolveSubagentLaunch(s.sessionCtx, sessionID, prefix); ok && launchID != "" {
		s.registerChildLaunch(prefix, launchID)
		return launchID, true, false
	}
	// Fallback for flavors that only implement ResolveSubagentLaunch.
	for ownerConvID := range candidateOwners {
		if rawLaunchID, ok := s.flavor.ResolveSubagentLaunch(s.sessionCtx, ownerConvID, prefix); ok && rawLaunchID != "" {
			fullLaunchID := ownerConvID + ":" + rawLaunchID
			s.registerChildLaunch(prefix, fullLaunchID)
			return fullLaunchID, true, false
		}
	}
	return "", true, true
}

func (s *Session) handleToolCallStart(tc *ToolCallUpdate, parentToolUseID string) {
	if tc.ToolCallID == "" {
		return
	}
	if entries, isTodo := s.flavor.ExtractTodoUpdate(tc); isTodo {
		s.mu.Lock()
		turnID := s.activeTurnID
		if s.suppressedTodoTools == nil {
			s.suppressedTodoTools = make(map[string]bool)
		}
		emitted := parentToolUseID != "" || len(entries) > 0
		s.suppressedTodoTools[tc.ToolCallID] = emitted
		s.mu.Unlock()
		if parentToolUseID == "" && len(entries) > 0 {
			s.emitTodoUpdate(turnID, tc.ToolCallID, entries)
		}
		return
	}
	norm := s.flavor.NormalizeToolStart(tc)

	s.mu.Lock()
	sessionID := s.sessionID
	turnID := s.activeTurnID
	parentModel := s.model
	parentEffort := s.reasoningEffort
	s.mu.Unlock()

	ownerSessionID := sessionID
	rawLaunchCallID := tc.ToolCallID
	if parentToolUseID != "" {
		if colon := strings.IndexByte(tc.ToolCallID, ':'); colon > 0 && looksLikeUUID(tc.ToolCallID[:colon]) {
			ownerSessionID = tc.ToolCallID[:colon]
			rawLaunchCallID = tc.ToolCallID[colon+1:]
		}
	}

	s.flavor.EnrichToolStart(s.sessionCtx, ownerSessionID, parentToolUseID, tc, &norm)

	var preparedHandle SubagentResumeHandle
	var preparedResume SubagentResumeInfo
	if !norm.SubagentLaunch && s.flavor.CanTrackSubagent(ownerSessionID) {
		preparedHandle = s.flavor.PrepareSubagentResume(s.sessionCtx, ownerSessionID, tc)
		if preparedHandle != nil {
			preparedResume = preparedHandle.Info()
			if parentToolUseID != "" && preparedResume.TranscriptRootID != "" && !strings.Contains(preparedResume.TranscriptRootID, ":") {
				preparedResume.TranscriptRootID = ownerSessionID + ":" + preparedResume.TranscriptRootID
			}
		}
	}

	s.mu.Lock()
	if norm.SubagentLaunch && s.flavor.CanTrackSubagent(ownerSessionID) {
		norm.IsBackground = true
		launchCallID := tc.ToolCallID
		if s.trackedSubagents == nil {
			s.trackedSubagents = make(map[string]SubagentLaunchContext)
		}
		s.trackedSubagents[tc.ToolCallID] = SubagentLaunchContext{
			SessionID:           ownerSessionID,
			ThreadID:            s.threadID,
			TurnID:              turnID,
			ToolCallID:          launchCallID,
			RawLaunchToolCallID: rawLaunchCallID,
			TranscriptRootID:    launchCallID,
			ParentToolUseID:     parentToolUseID,
			RawInput:            append(json.RawMessage(nil), tc.EffectiveInput()...),
			Started:             norm,
			ParentModel:         parentModel,
			ParentEffort:        parentEffort,
			Emit:                s.emitEvent,
			OnChildDiscovered: func(childConvID string) {
				s.registerChildLaunch(childConvID, launchCallID)
			},
		}
	} else if preparedHandle != nil {
		if s.trackedSubagentResumes == nil {
			s.trackedSubagentResumes = make(map[string]pendingSubagentResume)
		}
		if prev, exists := s.trackedSubagentResumes[tc.ToolCallID]; exists && prev.handle != nil {
			prev.handle.Release()
		}
		s.trackedSubagentResumes[tc.ToolCallID] = pendingSubagentResume{
			ownerSessionID:  ownerSessionID,
			rawToolCallID:   rawLaunchCallID,
			parentToolUseID: parentToolUseID,
			turnID:          turnID,
			parentModel:     parentModel,
			parentEffort:    parentEffort,
			rawInput:        append(json.RawMessage(nil), tc.EffectiveInput()...),
			started:         norm,
			info:            preparedResume,
			handle:          preparedHandle,
		}
	}
	var childToolUses int
	if parentToolUseID == "" {
		s.startedTools[tc.ToolCallID] = norm
	} else {
		if s.childStartedTools == nil {
			s.childStartedTools = make(map[string]NormalizedToolStart)
		}
		if s.childToolUses == nil {
			s.childToolUses = make(map[string]int)
		}
		s.childStartedTools[tc.ToolCallID] = norm
		s.childToolUses[parentToolUseID]++
		childToolUses = s.childToolUses[parentToolUseID]
	}
	var startBgWatch bool
	if !norm.SubagentLaunch && norm.ItemType != "AskUserQuestion" && s.flavor.CanLookupBackgroundCommands(ownerSessionID) {
		now := time.Now()
		liveDelay, completionDelay := computeBgCommandDelays(norm)
		if s.pendingBgCommands == nil {
			s.pendingBgCommands = make(map[string]pendingBackgroundCommand)
		}
		minStepIdx := -1
		if ownerSessionID == s.sessionID {
			if beforeIdx, ok := s.turnBeforeToken.(int); ok {
				minStepIdx = beforeIdx
			}
		}
		s.pendingBgCommands[tc.ToolCallID] = pendingBackgroundCommand{
			ownerSessionID:       ownerSessionID,
			rawToolCallID:        rawLaunchCallID,
			parentToolUseID:      parentToolUseID,
			turnID:               turnID,
			minStepIdx:           minStepIdx,
			startedAt:            now,
			liveCheckDelay:       liveDelay,
			completionCheckDelay: completionDelay,
			completionCheckAfter: now.Add(completionDelay),
			nextCheckAt:          now.Add(liveDelay),
		}
		startBgWatch = s.armBgCmdWatcherLocked()
	}
	s.mu.Unlock()

	meta := buildToolStartMeta(norm)
	s.emitEvent(provider.ProviderEvent{
		Kind:            provider.EventToolStart,
		ThreadID:        s.threadID,
		TurnID:          turnID,
		ItemID:          tc.ToolCallID,
		ItemType:        norm.ItemType,
		ParentToolUseID: parentToolUseID,
		Meta:            meta,
		Timestamp:       time.Now(),
	})
	if startBgWatch {
		go s.runBgCmdWatcher()
	}

	if parentToolUseID != "" && childToolUses > 0 {
		progMeta, _ := json.Marshal(provider.SubagentProgressMeta{
			ToolUses:     childToolUses,
			LastToolName: norm.ToolName,
		})
		s.emitEvent(provider.ProviderEvent{
			Kind:            provider.EventSubagentProgress,
			ThreadID:        s.threadID,
			TurnID:          turnID,
			ItemID:          parentToolUseID,
			ParentToolUseID: parentToolUseID,
			Meta:            progMeta,
			Timestamp:       time.Now(),
		})
	}

	if tc.Status == "pending" {
		s.handleToolCallPending(tc, parentToolUseID)
	}
}

func (s *Session) handleToolCallInProgress(tc *ToolCallUpdate, parentToolUseID string) {
	if tc.ToolCallID == "" {
		return
	}
	s.mu.Lock()
	todoEmitted, isSuppressedTodo := s.suppressedTodoTools[tc.ToolCallID]
	var started NormalizedToolStart
	if !isSuppressedTodo {
		if parentToolUseID == "" {
			started = s.startedTools[tc.ToolCallID]
		} else {
			started = s.childStartedTools[tc.ToolCallID]
		}
	}
	turnID := s.activeTurnID
	s.mu.Unlock()
	if isSuppressedTodo {
		if !todoEmitted && parentToolUseID == "" {
			if entries, ok := s.flavor.ExtractTodoUpdate(tc); ok && len(entries) > 0 {
				s.mu.Lock()
				if _, still := s.suppressedTodoTools[tc.ToolCallID]; still {
					s.suppressedTodoTools[tc.ToolCallID] = true
				}
				s.mu.Unlock()
				s.emitTodoUpdate(turnID, tc.ToolCallID, entries)
			}
		}
		return
	}

	if tc.Kind != "execute" && started.ItemType != "command_execution" {
		return
	}
	norm := s.flavor.NormalizeToolComplete(tc, started)
	if norm.IsBackground {
		s.promoteBackgroundCommand(tc.ToolCallID, parentToolUseID, turnID, BackgroundCommandInfo{
			TaskID:     norm.BackgroundTaskID,
			OutputFile: norm.OutputFile,
		})
		// Keep the launch row header-only once backgrounded with a task log
		// (matching Claude's background Bash launch row); live output tails in
		// the tray and final output lands on the completion sibling.
		if norm.OutputFile != "" {
			return
		}
	}
	if norm.CommandOut == "" {
		return
	}
	cmdMeta, _ := json.Marshal(map[string]any{
		"command":  norm.CommandLine,
		"toolName": norm.ToolName,
	})
	s.emitEvent(provider.ProviderEvent{
		Kind:            provider.EventCommandOutput,
		ThreadID:        s.threadID,
		TurnID:          turnID,
		ItemID:          tc.ToolCallID,
		ItemType:        "command_execution",
		ParentToolUseID: parentToolUseID,
		Content:         norm.CommandOut,
		Meta:            cmdMeta,
		Replace:         true,
		Timestamp:       time.Now(),
	})
}

func computeBgCommandDelays(norm NormalizedToolStart) (liveDelay, completionDelay time.Duration) {
	if norm.IsBackground {
		return 100 * time.Millisecond, 0
	}
	if norm.ItemType != "command_execution" {
		// Fast synchronous tools (read, edit, grep) complete well under 250ms
		// and remove themselves before any DB lookup occurs, while detached
		// async tools (schedule, run_workflow, or future background tools)
		// remain open and promote promptly on the first watcher tick.
		return 500 * time.Millisecond, 250 * time.Millisecond
	}
	wait := 500 * time.Millisecond
	if len(norm.Input) > 0 {
		var in struct {
			Timeout int `json:"timeout"`
		}
		if json.Unmarshal(norm.Input, &in) == nil && in.Timeout > 0 {
			wait = time.Duration(in.Timeout) * time.Millisecond
		}
	}
	liveDelay = wait + 100*time.Millisecond
	if wait > 250*time.Millisecond {
		completionDelay = wait - 250*time.Millisecond
	}
	return liveDelay, completionDelay
}

func (s *Session) hasPendingPermForToolLocked(toolCallID string) bool {
	if toolCallID == "" || len(s.pendingPerms) == 0 {
		return false
	}
	for _, perm := range s.pendingPerms {
		if perm.toolCallID == toolCallID {
			return true
		}
	}
	return false
}

func (s *Session) resetBgCommandAfterApprovalLocked(toolCallID string) {
	if toolCallID == "" {
		return
	}
	cur, ok := s.pendingBgCommands[toolCallID]
	if !ok {
		return
	}
	now := time.Now()
	cur.startedAt = now
	cur.nextCheckAt = now.Add(cur.liveCheckDelay)
	cur.completionCheckAfter = now.Add(cur.completionCheckDelay)
	cur.retryCount = 0
	s.pendingBgCommands[toolCallID] = cur
	s.nudgeBgCmdWatcherLocked()
}

func (s *Session) armBgCmdWatcherLocked() bool {
	if s.closed || s.closing.Load() {
		return false
	}
	if !s.bgCmdWatcherRunning {
		s.bgCmdWatcherRunning = true
		s.bgCmdWG.Add(1)
		return true
	}
	s.nudgeBgCmdWatcherLocked()
	return false
}

func (s *Session) nudgeBgCmdWatcherLocked() {
	if s.bgCmdWakeCh == nil {
		return
	}
	select {
	case s.bgCmdWakeCh <- struct{}{}:
	default:
	}
}

func (s *Session) emitBackgroundPromotion(toolCallID, parentToolUseID, turnID string, info BackgroundCommandInfo) {
	bgFields := map[string]any{
		"meta_update_only": true,
		"is_background":    true,
	}
	if info.TaskID != "" {
		bgFields["task_id"] = info.TaskID
	}
	if info.OutputFile != "" {
		bgFields["output_file"] = info.OutputFile
	}
	bgMeta, _ := json.Marshal(bgFields)
	// Omit ItemType on meta_update_only so triage preserves the existing Bash
	// command summary instead of rewriting it.
	s.emitEvent(provider.ProviderEvent{
		Kind:            provider.EventToolStart,
		ThreadID:        s.threadID,
		TurnID:          turnID,
		ItemID:          toolCallID,
		ParentToolUseID: parentToolUseID,
		Meta:            bgMeta,
		Timestamp:       time.Now(),
	})
}

func (s *Session) promoteBackgroundCommand(toolCallID, parentToolUseID, turnID string, info BackgroundCommandInfo) {
	s.promoteBackgroundCommandWithClose(toolCallID, parentToolUseID, turnID, info, true)
}

func (s *Session) promoteBackgroundCommandWithClose(toolCallID, parentToolUseID, turnID string, info BackgroundCommandInfo, checkSpontaneousClose bool) {
	s.bgCmdEmitMu.Lock()

	var emitBgMeta bool
	var sessionID string
	var shouldCheckSpontaneous bool
	s.mu.Lock()
	sessionID = s.sessionID
	var cur NormalizedToolStart
	var exists bool
	if parentToolUseID == "" {
		cur, exists = s.startedTools[toolCallID]
	} else {
		cur, exists = s.childStartedTools[toolCallID]
	}
	if exists {
		prevOut, _ := cur.ExtraMeta["output_file"].(string)
		prevTask, _ := cur.ExtraMeta["task_id"].(string)
		if !cur.IsBackground || (info.OutputFile != "" && prevOut == "") || (info.TaskID != "" && prevTask == "") {
			cur.IsBackground = true
			if cur.ExtraMeta == nil {
				cur.ExtraMeta = map[string]any{}
			}
			if info.OutputFile != "" && prevOut == "" {
				cur.ExtraMeta["output_file"] = info.OutputFile
			}
			if info.TaskID != "" && prevTask == "" {
				cur.ExtraMeta["task_id"] = info.TaskID
			}
			if parentToolUseID == "" {
				s.startedTools[toolCallID] = cur
				s.promoteStagedSteersLocked()
				if checkSpontaneousClose && s.spontaneousTurnOpen && s.spontaneousWakeUsageSeen &&
					s.inFlightPrompts == 0 && !s.hasForegroundStartedToolsLocked() &&
					len(s.pendingPerms) == 0 && len(s.pendingToolQuestions) == 0 {
					shouldCheckSpontaneous = true
				}
			} else {
				s.childStartedTools[toolCallID] = cur
			}
			emitBgMeta = true
		}
		if curOut, _ := cur.ExtraMeta["output_file"].(string); curOut != "" {
			delete(s.pendingBgCommands, toolCallID)
		}
	} else {
		delete(s.pendingBgCommands, toolCallID)
	}
	s.mu.Unlock()

	if emitBgMeta && !s.closing.Load() {
		s.emitBackgroundPromotion(toolCallID, parentToolUseID, turnID, info)
	}
	s.bgCmdEmitMu.Unlock()

	if shouldCheckSpontaneous && !s.closing.Load() {
		s.tryCloseSpontaneousWake(sessionID)
	}
}

func (s *Session) runBgCmdWatcher() {
	defer s.bgCmdWG.Done()
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	for {
		s.mu.Lock()
		if s.closing.Load() || len(s.pendingBgCommands) == 0 {
			s.bgCmdWatcherRunning = false
			s.mu.Unlock()
			return
		}
		now := time.Now()

		type dueEntry struct {
			toolCallID string
			pending    pendingBackgroundCommand
		}
		var due []dueEntry
		var nextWake time.Time
		for id, p := range s.pendingBgCommands {
			if s.hasPendingPermForToolLocked(id) {
				continue
			}
			if _, isPendingQ := s.pendingToolQuestions[id]; isPendingQ {
				continue
			}
			if !now.Before(p.nextCheckAt) {
				due = append(due, dueEntry{toolCallID: id, pending: p})
				continue
			}
			if nextWake.IsZero() || p.nextCheckAt.Before(nextWake) {
				nextWake = p.nextCheckAt
			}
		}
		s.mu.Unlock()

		if len(due) > 0 {
			bySession := make(map[string][]dueEntry)
			for _, d := range due {
				bySession[d.pending.ownerSessionID] = append(bySession[d.pending.ownerSessionID], d)
			}
			for ownerSID, group := range bySession {
				rawIDs := make([]string, 0, len(group))
				minIdx := group[0].pending.minStepIdx
				for _, d := range group {
					rawIDs = append(rawIDs, d.pending.rawToolCallID)
					if d.pending.minStepIdx < minIdx {
						minIdx = d.pending.minStepIdx
					}
				}
				found := s.flavor.LookupBackgroundCommands(s.sessionCtx, ownerSID, rawIDs, false, minIdx)
				for _, d := range group {
					promotedNow := false
					if info, ok := found[d.pending.rawToolCallID]; ok {
						promotedNow = true
						s.promoteBackgroundCommand(d.toolCallID, d.pending.parentToolUseID, d.pending.turnID, info)
						if info.OutputFile != "" {
							continue
						}
					}
					// Back off next check while the command has not backgrounded
					// yet, and stop re-polling a promoted task whose provider
					// never exposes a log path after bounded retries.
					s.mu.Lock()
					if cur, stillPending := s.pendingBgCommands[d.toolCallID]; stillPending {
						if promotedNow {
							cur.promoted = true
						}
						cur.retryCount++
						if cur.promoted && cur.retryCount >= 20 {
							delete(s.pendingBgCommands, d.toolCallID)
							s.mu.Unlock()
							continue
						}
						delay := 250 * time.Millisecond
						if cur.retryCount >= 12 {
							delay = 2 * time.Second
						} else if cur.retryCount >= 6 {
							delay = time.Second
						} else if cur.retryCount >= 2 {
							delay = 500 * time.Millisecond
						}
						cur.nextCheckAt = time.Now().Add(delay)
						s.pendingBgCommands[d.toolCallID] = cur
					}
					s.mu.Unlock()
				}
			}
			continue
		}

		if nextWake.IsZero() {
			select {
			case <-s.sessionCtx.Done():
				s.mu.Lock()
				s.bgCmdWatcherRunning = false
				s.mu.Unlock()
				return
			case <-s.bgCmdWakeCh:
			}
			continue
		}

		wait := time.Until(nextWake)
		if wait <= 0 {
			continue
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)

		select {
		case <-s.sessionCtx.Done():
			s.mu.Lock()
			s.bgCmdWatcherRunning = false
			s.mu.Unlock()
			return
		case <-s.bgCmdWakeCh:
		case <-timer.C:
		}
	}
}

func (s *Session) handleToolCallPending(tc *ToolCallUpdate, parentToolUseID string) {
	if tc.ToolCallID == "" {
		return
	}
	effectiveTC := *tc
	if effectiveTC.Name == "" || len(effectiveTC.EffectiveInput()) == 0 {
		s.mu.Lock()
		var started NormalizedToolStart
		if parentToolUseID == "" {
			started = s.startedTools[tc.ToolCallID]
		} else {
			started = s.childStartedTools[tc.ToolCallID]
		}
		s.mu.Unlock()
		if effectiveTC.Name == "" {
			effectiveTC.Name = started.ToolName
		}
		if len(effectiveTC.EffectiveInput()) == 0 && len(started.Input) > 0 {
			effectiveTC.RawInput = started.Input
		}
	}
	questions, ok := s.flavor.ExtractPendingQuestion(&effectiveTC)
	if !ok || len(questions) == 0 {
		return
	}
	questions = provider.NormalizeUserInputQuestions(questions)

	s.mu.Lock()
	if _, already := s.pendingToolQuestions[tc.ToolCallID]; already {
		s.mu.Unlock()
		return
	}
	turnID := s.activeTurnID
	s.pendingToolQuestions[tc.ToolCallID] = pendingToolQuestion{
		toolCallID: tc.ToolCallID,
		questions:  questions,
	}
	s.mu.Unlock()

	s.approvals.Track(tc.ToolCallID, provider.EventUserInputResolved, questions)
	req := provider.UserInputRequest{
		RequestID: tc.ToolCallID,
		ThreadID:  s.threadID,
		TurnID:    turnID,
		ToolUseID: tc.ToolCallID,
		ToolName:  "ask_question",
		Title:     questions[0].Question,
		Questions: questions,
	}
	meta, _ := json.Marshal(req)
	s.emitEvent(provider.ProviderEvent{
		Kind:            provider.EventUserInputRequest,
		ThreadID:        s.threadID,
		TurnID:          turnID,
		ItemID:          tc.ToolCallID,
		ParentToolUseID: parentToolUseID,
		Meta:            meta,
		Timestamp:       time.Now(),
	})
}

func (s *Session) handleToolCallComplete(tc *ToolCallUpdate, parentToolUseID string) {
	if tc.ToolCallID == "" {
		return
	}
	s.mu.Lock()
	todoEmitted, isSuppressedTodo := s.suppressedTodoTools[tc.ToolCallID]
	if isSuppressedTodo {
		delete(s.suppressedTodoTools, tc.ToolCallID)
		turnID := s.activeTurnID
		s.mu.Unlock()
		if !todoEmitted && parentToolUseID == "" {
			if entries, ok := s.flavor.ExtractTodoUpdate(tc); ok && len(entries) > 0 {
				s.emitTodoUpdate(turnID, tc.ToolCallID, entries)
			}
		}
		return
	}
	s.mu.Unlock()
	// Serialize command_execution completion with background-command promotion
	// so the watcher cannot emit a meta_update_only after completion.
	s.bgCmdEmitMu.Lock()
	defer s.bgCmdEmitMu.Unlock()

	s.mu.Lock()
	var started NormalizedToolStart
	var trackedLaunch SubagentLaunchContext
	var wasTracked bool
	var watchSubagent bool
	if parentToolUseID == "" {
		started = s.startedTools[tc.ToolCallID]
		delete(s.startedTools, tc.ToolCallID)
		// A completed parent tool means the model may produce another response
		// step before the spontaneous wake ends.
		s.spontaneousWakeUsageSeen = false
		// A parent tool completion can be followed by mid-turn compaction
		// before the next planner response.
		s.compactionCheckPending = true
		s.promoteStagedSteersLocked()
	} else {
		started = s.childStartedTools[tc.ToolCallID]
		delete(s.childStartedTools, tc.ToolCallID)
	}
	pendingBg, hadPendingBg := s.pendingBgCommands[tc.ToolCallID]
	if hadPendingBg {
		delete(s.pendingBgCommands, tc.ToolCallID)
		s.nudgeBgCmdWatcherLocked()
	}
	trackedLaunch, wasTracked = s.trackedSubagents[tc.ToolCallID]
	delete(s.trackedSubagents, tc.ToolCallID)
	pendingResume, hadResume := s.trackedSubagentResumes[tc.ToolCallID]
	delete(s.trackedSubagentResumes, tc.ToolCallID)
	watchSubagent = wasTracked && tc.Status == "completed" && !s.closing.Load()
	if watchSubagent {
		s.activeSubagentWatchers++
	}
	turnID := s.activeTurnID
	s.mu.Unlock()

	var resumeHandle SubagentResumeHandle
	var resumeChildID string
	if !watchSubagent && hadResume && pendingResume.handle != nil {
		if tc.Status == "completed" && !s.closing.Load() && pendingResume.handle.Claim(tc.ToolCallID) {
			s.mu.Lock()
			s.activeSubagentWatchers++
			s.mu.Unlock()
			watchSubagent = true
			resumeHandle = pendingResume.handle
			resumeChildID = pendingResume.info.ChildID

			resumeTurnID := pendingResume.turnID
			if resumeTurnID == "" {
				resumeTurnID = turnID
			}
			scopeRootID := pendingResume.info.TranscriptRootID
			if scopeRootID != "" {
				s.registerChildLaunch(pendingResume.info.ChildID, scopeRootID)
			}
			s.emitSubagentResumeCarrier(tc.ToolCallID, parentToolUseID, resumeTurnID, pendingResume.info)

			carrierStarted := pendingResume.started
			carrierStarted.SubagentType = pendingResume.info.SubagentType
			carrierStarted.Description = pendingResume.info.Description
			if carrierStarted.ExtraMeta == nil {
				carrierStarted.ExtraMeta = map[string]any{}
			}
			carrierStarted.ExtraMeta["agent_id"] = pendingResume.info.ChildID
			trackedLaunch = SubagentLaunchContext{
				SessionID:           pendingResume.ownerSessionID,
				ThreadID:            s.threadID,
				TurnID:              resumeTurnID,
				ToolCallID:          tc.ToolCallID,
				RawLaunchToolCallID: pendingResume.rawToolCallID,
				TranscriptRootID:    pendingResume.info.TranscriptRootID,
				ParentToolUseID:     pendingResume.parentToolUseID,
				RawInput:            pendingResume.rawInput,
				Started:             carrierStarted,
				ParentModel:         pendingResume.parentModel,
				ParentEffort:        pendingResume.parentEffort,
				Emit:                s.emitEvent,
				OnChildDiscovered: func(childConvID string) {
					if scopeRootID != "" {
						s.registerChildLaunch(childConvID, scopeRootID)
					}
				},
			}
		} else {
			pendingResume.handle.Release()
		}
	}

	norm := s.flavor.NormalizeToolComplete(tc, started)
	// Fallback check for a backgrounded tool that finished near or after its
	// async threshold before the watcher ticked: check the provider's step
	// state once so it still gets promoted and emits its completion sibling
	// instead of mutating the old launch row in place.
	if hadPendingBg && !started.SubagentLaunch && !started.IsBackground && !norm.IsBackground && !s.closing.Load() {
		if !time.Now().Before(pendingBg.completionCheckAfter) {
			if found := s.flavor.LookupBackgroundCommands(s.sessionCtx, pendingBg.ownerSessionID, []string{pendingBg.rawToolCallID}, true, pendingBg.minStepIdx); len(found) > 0 {
				if info, ok := found[pendingBg.rawToolCallID]; ok {
					started.IsBackground = true
					if started.ExtraMeta == nil {
						started.ExtraMeta = map[string]any{}
					}
					if info.TaskID != "" {
						started.ExtraMeta["task_id"] = info.TaskID
					}
					if info.OutputFile != "" {
						started.ExtraMeta["output_file"] = info.OutputFile
					}
					s.emitBackgroundPromotion(tc.ToolCallID, parentToolUseID, pendingBg.turnID, info)
				}
			}
		}
	}
	if watchSubagent {
		if norm.ExtraMeta == nil {
			norm.ExtraMeta = map[string]any{}
		}
		norm.ExtraMeta["is_background"] = true
		if resumeHandle != nil && resumeChildID != "" {
			norm.ExtraMeta["task_id"] = resumeChildID
			norm.ExtraMeta["agent_id"] = resumeChildID
		} else if agentID, _ := norm.ExtraMeta["agent_id"].(string); agentID != "" {
			if trackedLaunch.Started.ExtraMeta == nil {
				trackedLaunch.Started.ExtraMeta = map[string]any{}
			}
			trackedLaunch.Started.ExtraMeta["agent_id"] = agentID
			// Register child->launch mapping immediately on the read loop so
			// early "<childUuid>:<callId>" tool frames correlate without
			// waiting for WatchSubagent's first poll tick.
			s.registerChildLaunch(agentID, tc.ToolCallID)
		}
	}
	now := time.Now()
	if started.IsBackground && !started.SubagentLaunch && !norm.IsBackground {
		// Backgrounded tools follow the Claude sibling model: keep the
		// spawn row immutable at its launch position and write a separate
		// tool_completion sibling at the chronological point of completion.
		taskID, _ := started.ExtraMeta["task_id"].(string)
		if taskID == "" {
			taskID = tc.ToolCallID
		}
		termStatus := "completed"
		switch tc.Status {
		case "failed":
			termStatus = "failed"
		case "cancelled":
			termStatus = "killed"
		default:
			if norm.IsError || (norm.ExitCode != nil && *norm.ExitCode != 0) {
				termStatus = "failed"
			}
		}
		termFields := map[string]any{
			"task_id":     taskID,
			"tool_use_id": tc.ToolCallID,
			"status":      termStatus,
			"source":      "agy_command_complete",
			"is_error":    norm.IsError,
			"end_time":    now.UnixMilli(),
		}
		if parentToolUseID != "" {
			termFields["parent_tool_use_id"] = parentToolUseID
		}
		if norm.ExitCode != nil {
			termFields["exit_code"] = *norm.ExitCode
		}
		termMeta, _ := json.Marshal(termFields)
		content := norm.CommandOut
		if content == "" {
			content = norm.Content
		}
		s.emitEvent(provider.ProviderEvent{
			Kind:            provider.EventBackgroundTaskTerminal,
			ThreadID:        s.threadID,
			TurnID:          turnID,
			ItemID:          tc.ToolCallID,
			ParentToolUseID: parentToolUseID,
			Content:         content,
			Meta:            termMeta,
			Timestamp:       now,
		})
		return
	}
	for _, evt := range buildToolCompleteEvents(s.threadID, turnID, tc.ToolCallID, norm, now) {
		evt.ParentToolUseID = parentToolUseID
		s.emitEvent(evt)
	}
	if watchSubagent {
		s.mu.Lock()
		spawnSubagent := !s.closed
		if spawnSubagent {
			s.subagentWG.Add(1)
		} else if s.activeSubagentWatchers > 0 {
			s.activeSubagentWatchers--
		}
		s.mu.Unlock()
		if spawnSubagent {
			go func() {
				defer func() {
					s.mu.Lock()
					if s.activeSubagentWatchers > 0 {
						s.activeSubagentWatchers--
					}
					delete(s.childToolUses, tc.ToolCallID)
					s.mu.Unlock()
					s.subagentWG.Done()
				}()
				if resumeHandle != nil {
					resumeHandle.Watch(s.sessionCtx, trackedLaunch)
				} else {
					s.flavor.WatchSubagent(s.sessionCtx, trackedLaunch)
				}
			}()
		} else if resumeHandle != nil {
			resumeHandle.Release()
		}
	}
}

func (s *Session) emitSubagentResumeCarrier(carrierToolCallID, parentToolUseID, turnID string, info SubagentResumeInfo) {
	now := time.Now()
	carrierMeta := provider.SubagentResumeCarrierMeta{
		MetaUpdateOnly:   true,
		TaskID:           info.ChildID,
		AgentID:          info.ChildID,
		Provider:         string(s.flavor.ProviderKind()),
		TranscriptRootID: info.TranscriptRootID,
		ResumesToolUseID: info.TranscriptRootID,
		SubagentType:     info.SubagentType,
		Description:      info.Description,
		SubagentModel:    info.Model,
		RunEffort:        info.Effort,
	}
	if encoded, err := json.Marshal(carrierMeta); err == nil {
		s.emitEvent(provider.ProviderEvent{
			Kind:            provider.EventToolStart,
			ThreadID:        s.threadID,
			TurnID:          turnID,
			ItemID:          carrierToolCallID,
			ParentToolUseID: parentToolUseID,
			Meta:            encoded,
			Timestamp:       now,
		})
	}
	if promptEvt := provider.NewSubagentResumePromptEvent(s.threadID, turnID, carrierToolCallID, info.TranscriptRootID, info.Prompt, now); promptEvt != nil {
		s.emitEvent(*promptEvt)
	}
}

// BuildToolStartMeta encodes normalized tool-start metadata for EventToolStart.
func BuildToolStartMeta(norm NormalizedToolStart) json.RawMessage {
	return buildToolStartMeta(norm)
}

// BuildToolCompleteEvents constructs the companion heavy-payload events and
// terminal EventToolComplete for a normalized tool completion.
func BuildToolCompleteEvents(threadID, turnID, toolCallID string, norm NormalizedToolComplete, now time.Time) []provider.ProviderEvent {
	return buildToolCompleteEvents(threadID, turnID, toolCallID, norm, now)
}

func buildToolStartMeta(norm NormalizedToolStart) json.RawMessage {
	metaFields := map[string]any{
		"toolName": norm.ToolName,
	}
	if len(norm.Input) > 0 {
		metaFields["input"] = norm.Input
	}
	if norm.SubagentLaunch {
		metaFields[provider.MetaSubagentLaunchKey] = true
	}
	if norm.Description != "" {
		metaFields["description"] = norm.Description
	}
	if norm.SubagentType != "" {
		metaFields["subagent_type"] = norm.SubagentType
	}
	if norm.IsBackground {
		metaFields["is_background"] = true
	}
	for k, v := range norm.ExtraMeta {
		metaFields[k] = v
	}
	meta, _ := json.Marshal(metaFields)
	return meta
}

func buildToolCompleteEvents(threadID, turnID, toolCallID string, norm NormalizedToolComplete, now time.Time) []provider.ProviderEvent {
	var events []provider.ProviderEvent

	// File-change tool rows carry structured item.changes on EventToolComplete
	// so triage.ExtractFileChangeToolResult builds exact ToolInlineDiff previews
	// and insertion/deletion tallies directly on the Edit/Write row. Only emit a
	// standalone EventDiff when the tool isn't already a file_change row with
	// structured changes.
	if !norm.DidNotApply() && norm.DiffPatch != "" && (norm.ItemType != "file_change" || len(norm.DiffChanges) == 0) {
		diffMeta, _ := json.Marshal(map[string]any{
			"filePath": norm.DiffFilePath,
			"toolName": norm.ToolName,
		})
		events = append(events, provider.ProviderEvent{
			Kind:      provider.EventDiff,
			ThreadID:  threadID,
			TurnID:    turnID,
			ItemID:    toolCallID,
			ItemType:  "file_change",
			Content:   norm.DiffPatch,
			Meta:      diffMeta,
			Replace:   true,
			Timestamp: now,
		})
	}
	if norm.CommandOut != "" {
		cmdMeta := map[string]any{
			"command":  norm.CommandLine,
			"toolName": norm.ToolName,
		}
		if norm.ExitCode != nil {
			cmdMeta["exit_code"] = *norm.ExitCode
			cmdMeta["exitCode"] = *norm.ExitCode
		}
		if norm.DurationMs != nil {
			cmdMeta["durationMs"] = *norm.DurationMs
		}
		encoded, _ := json.Marshal(cmdMeta)
		events = append(events, provider.ProviderEvent{
			Kind:      provider.EventCommandOutput,
			ThreadID:  threadID,
			TurnID:    turnID,
			ItemID:    toolCallID,
			ItemType:  "command_execution",
			Content:   norm.CommandOut,
			Meta:      encoded,
			Replace:   true,
			Timestamp: now,
		})
	}
	if !norm.DidNotApply() && norm.ProposedPlan != "" {
		events = append(events, provider.ProviderEvent{
			Kind:      provider.EventProposedPlan,
			ThreadID:  threadID,
			TurnID:    turnID,
			ItemID:    toolCallID + ":plan",
			ItemType:  "plan",
			Content:   norm.ProposedPlan,
			Timestamp: now,
		})
	}

	metaFields := map[string]any{
		"toolName": norm.ToolName,
		"is_error": norm.IsError,
	}
	if norm.CommandLine != "" {
		metaFields["command"] = norm.CommandLine
	}
	if norm.ExitCode != nil {
		metaFields["exit_code"] = *norm.ExitCode
		metaFields["exitCode"] = *norm.ExitCode
	}
	if norm.DurationMs != nil {
		metaFields["durationMs"] = *norm.DurationMs
	}
	if norm.ItemStatus != "" {
		metaFields["item_status"] = norm.ItemStatus
	}
	if norm.IsBackground {
		metaFields["is_background"] = true
	}
	if norm.BackgroundTaskID != "" {
		metaFields["task_id"] = norm.BackgroundTaskID
	}
	if norm.OutputFile != "" {
		metaFields["output_file"] = norm.OutputFile
	}
	if !norm.DidNotApply() && norm.ItemType == "file_change" && len(norm.DiffChanges) > 0 {
		changes := make([]map[string]any, 0, len(norm.DiffChanges))
		for _, ch := range norm.DiffChanges {
			kindType := ch.Kind
			if kindType == "" {
				kindType = "update"
			}
			changes = append(changes, map[string]any{
				"path": ch.Path,
				"kind": map[string]string{"type": kindType},
				"diff": ch.Diff,
			})
		}
		metaFields["item"] = map[string]any{
			"id":      toolCallID,
			"type":    "file_change",
			"status":  norm.ItemStatus,
			"changes": changes,
		}
	}
	for k, v := range norm.ExtraMeta {
		metaFields[k] = v
	}
	meta, _ := json.Marshal(metaFields)
	events = append(events, provider.ProviderEvent{
		Kind:           provider.EventToolComplete,
		ThreadID:       threadID,
		TurnID:         turnID,
		ItemID:         toolCallID,
		ItemType:       norm.ItemType,
		Content:        norm.Content,
		ContentPresent: norm.Content != "",
		Meta:           meta,
		Timestamp:      now,
	})
	return events
}

func appendOutputSchemaInstruction(content string, schema json.RawMessage) string {
	trimmedSchema := strings.TrimSpace(string(schema))
	if trimmedSchema == "" {
		return content
	}
	instruction := "\n\n<structured-output-schema>\nRespond in your final assistant message with ONLY a single valid JSON object matching this JSON Schema (no markdown fences, no commentary before or after):\n" + trimmedSchema + "\n</structured-output-schema>"
	return content + instruction
}

// extractStructuredJSONObject extracts a single JSON object from assistant text
// (accepting raw JSON, fenced ```json blocks, or a trailing JSON object).
func extractStructuredJSONObject(text string) json.RawMessage {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "```") {
		if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
			body := trimmed[nl+1:]
			if end := strings.LastIndex(body, "```"); end >= 0 {
				trimmed = strings.TrimSpace(body[:end])
			}
		}
	}
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed)
	}
	// Scan candidate JSON objects from the end so prose containing '{' before
	// the trailing JSON object does not invalidate extraction.
	for end := strings.LastIndexByte(trimmed, '}'); end > 0; end = strings.LastIndexByte(trimmed[:end], '}') {
		for start := strings.LastIndexByte(trimmed[:end], '{'); start >= 0; start = strings.LastIndexByte(trimmed[:start], '{') {
			candidate := strings.TrimSpace(trimmed[start : end+1])
			if json.Valid([]byte(candidate)) {
				return json.RawMessage(candidate)
			}
			if start == 0 {
				break
			}
		}
	}
	return nil
}

func (s *Session) handlePlanUpdate(entries []PlanEntry) {
	s.mu.Lock()
	s.spontaneousWakeUsageSeen = false
	turnID := s.activeTurnID
	s.mu.Unlock()
	s.emitTodoUpdate(turnID, "", entries)
}

func (s *Session) emitTodoUpdate(turnID, itemID string, entries []PlanEntry) {
	evt := buildTodoUpdateEvent(s.threadID, turnID, itemID, entries, time.Now())
	if evt == nil {
		return
	}
	s.emitEvent(*evt)
}

func buildTodoUpdateEvent(threadID, turnID, itemID string, entries []PlanEntry, ts time.Time) *provider.ProviderEvent {
	type planStep struct {
		Step   string `json:"step"`
		Status string `json:"status"`
	}
	steps := make([]planStep, 0, len(entries))
	for _, e := range entries {
		content := strings.TrimSpace(e.Content)
		if content == "" {
			continue
		}
		status := strings.TrimSpace(e.Status)
		switch strings.ToLower(status) {
		case "in_progress", "inprogress":
			status = "inProgress"
		case "done", "completed", "skipped":
			status = "completed"
		default:
			status = "pending"
		}
		steps = append(steps, planStep{Step: content, Status: status})
	}
	if len(steps) == 0 {
		return nil
	}
	meta, err := json.Marshal(map[string]any{
		"kind":  "todo_update",
		"title": "Updated Todos",
		"plan":  steps,
	})
	if err != nil {
		return nil
	}
	return &provider.ProviderEvent{
		Kind:      provider.EventTodoUpdate,
		ThreadID:  threadID,
		TurnID:    turnID,
		ItemID:    itemID,
		Content:   "Updated Todos",
		Meta:      meta,
		Timestamp: ts,
	}
}

func (s *Session) checkPendingCompaction() {
	s.mu.Lock()
	if !s.compactionCheckPending {
		s.mu.Unlock()
		return
	}
	s.compactionCheckPending = false
	wasCompact := s.compactionPendingCompact
	sessionID := s.sessionID
	turnID := s.activeTurnID
	preTokens := s.preCompactUsedTokens
	s.mu.Unlock()

	trigger := "auto"
	if wasCompact {
		trigger = "manual"
	}
	s.maybeEmitCompaction(sessionID, turnID, trigger, preTokens)
}

func (s *Session) maybeEmitCompaction(sessionID, turnID, defaultTrigger string, preTokensOverride int) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	afterIdx := s.lastCompactionIdx
	preTokens := preTokensOverride
	if preTokens <= 0 {
		preTokens = s.lastUsedTokens
	}
	s.mu.Unlock()

	nextIdx, ev := s.flavor.DetectCompaction(s.sessionCtx, sessionID, afterIdx)
	if ev == nil {
		if nextIdx > afterIdx {
			s.mu.Lock()
			if nextIdx > s.lastCompactionIdx {
				s.lastCompactionIdx = nextIdx
			}
			s.mu.Unlock()
		}
		return
	}
	s.mu.Lock()
	if nextIdx <= s.lastCompactionIdx {
		s.mu.Unlock()
		return
	}
	s.lastCompactionIdx = nextIdx
	s.compactionPendingCompact = false
	s.mu.Unlock()

	trigger := ev.Trigger
	if trigger == "" {
		trigger = defaultTrigger
	}
	if trigger == "" {
		trigger = "auto"
	}
	if ev.PreTokens > 0 {
		preTokens = ev.PreTokens
	}
	metaFields := map[string]any{
		"trigger": trigger,
	}
	if preTokens > 0 {
		metaFields["pre_tokens"] = preTokens
	}
	if ev.Summary != "" {
		metaFields["summary"] = ev.Summary
	}
	meta, _ := json.Marshal(metaFields)
	s.emitEvent(provider.ProviderEvent{
		Kind:      provider.EventCompactBoundary,
		ThreadID:  s.threadID,
		TurnID:    turnID,
		ItemID:    ev.ItemID,
		Content:   "Context compacted",
		Meta:      meta,
		Timestamp: time.Now(),
	})
}

func (s *Session) hasForegroundStartedToolsLocked() bool {
	for _, st := range s.startedTools {
		if !st.IsBackground {
			return true
		}
	}
	return false
}

func (s *Session) reconcilePendingBackgroundCommands(sessionID string) {
	if sessionID == "" || s.closing.Load() || !s.flavor.CanLookupBackgroundCommands(sessionID) {
		return
	}
	type candidate struct {
		toolCallID string
		pending    pendingBackgroundCommand
	}
	var candidates []candidate
	minIdx := -1
	s.mu.Lock()
	for id, p := range s.pendingBgCommands {
		if p.parentToolUseID != "" || p.ownerSessionID != sessionID {
			continue
		}
		st, ok := s.startedTools[id]
		if !ok || st.IsBackground {
			continue
		}
		if s.hasPendingPermForToolLocked(id) {
			continue
		}
		if _, isPendingQ := s.pendingToolQuestions[id]; isPendingQ {
			continue
		}
		if len(candidates) == 0 || p.minStepIdx < minIdx {
			minIdx = p.minStepIdx
		}
		candidates = append(candidates, candidate{toolCallID: id, pending: p})
	}
	s.mu.Unlock()
	if len(candidates) == 0 {
		return
	}
	rawIDs := make([]string, 0, len(candidates))
	for _, c := range candidates {
		rawIDs = append(rawIDs, c.pending.rawToolCallID)
	}
	found := s.flavor.LookupBackgroundCommands(s.sessionCtx, sessionID, rawIDs, false, minIdx)
	for _, c := range candidates {
		if info, ok := found[c.pending.rawToolCallID]; ok {
			s.promoteBackgroundCommandWithClose(c.toolCallID, "", c.pending.turnID, info, false)
		}
	}
}

func (s *Session) tryCloseSpontaneousWake(sessionID string) {
	if s.closing.Load() {
		return
	}
	s.mu.Lock()
	canClose := s.spontaneousTurnOpen && s.spontaneousWakeUsageSeen && s.inFlightPrompts == 0 &&
		!s.hasForegroundStartedToolsLocked() && len(s.pendingPerms) == 0 && len(s.pendingToolQuestions) == 0
	s.mu.Unlock()
	if !canClose {
		return
	}
	if s.flavor.ShouldHoldSpontaneousWakeClose(s.sessionCtx, sessionID) {
		return
	}
	var turnID, model string
	var priorUsage *provider.TokenUsage
	var priorModelUsage []provider.ModelTokenUsage
	s.mu.Lock()
	if s.spontaneousTurnOpen && s.spontaneousWakeUsageSeen && s.inFlightPrompts == 0 &&
		!s.hasForegroundStartedToolsLocked() && len(s.pendingPerms) == 0 && len(s.pendingToolQuestions) == 0 {
		if s.promptUsageSeen {
			u := s.promptUsage
			priorUsage = &u
		}
		priorModelUsage = s.promptModelUsage
		s.spontaneousTurnOpen = false
		s.spontaneousWakeUsageSeen = false
		s.turnOpen = false
		s.resetTurnWireOutcomeLocked()
		s.promptUsage = provider.TokenUsage{}
		s.promptUsageSeen = false
		s.promptModelUsage = nil
		turnID = s.activeTurnID
		model = s.model
	} else {
		canClose = false
	}
	s.mu.Unlock()
	if canClose && !s.closing.Load() {
		wakeUsage, wakeModelUsage := s.flavor.CollectSpontaneousWakeUsage(s.sessionCtx, sessionID, model)
		totalUsage, totalModelUsage := combineWakeUsage(priorUsage, priorModelUsage, wakeUsage, wakeModelUsage, model)
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventTurnComplete,
			ThreadID:  s.threadID,
			TurnID:    turnID,
			Timestamp: time.Now(),
			TurnComplete: &provider.WireTurnCompleteMeta{
				UsageScope: s.usageScope(),
				StopReason: "end_turn",
				Usage:      totalUsage,
				ModelUsage: totalModelUsage,
				OwnUsage:   totalUsage,
			},
		})
	}
}

func (s *Session) handleUsageUpdate(used, size int) {
	s.mu.Lock()
	if size > 0 {
		s.lastContextSize = size
	} else {
		size = s.lastContextSize
	}
	prevUsed := s.lastUsedTokens
	wasCompact := s.compactionPendingCompact
	preTokens := s.preCompactUsedTokens
	sessionID := s.sessionID
	checkPendingBg := s.spontaneousTurnOpen && s.inFlightPrompts == 0 &&
		len(s.pendingPerms) == 0 && len(s.pendingToolQuestions) == 0 &&
		s.hasForegroundStartedToolsLocked() && len(s.pendingBgCommands) > 0
	if s.spontaneousTurnOpen && s.inFlightPrompts == 0 {
		s.spontaneousWakeUsageSeen = true
	}
	turnID := s.activeTurnID
	s.mu.Unlock()

	// If a spontaneous wake launched an async tool (e.g. schedule or
	// run_command) and emitted usage_update before the background watcher's
	// first tick, promote any already-backgrounded tools now so the wake turn
	// closes promptly instead of hanging open until the background task fires.
	if checkPendingBg {
		s.reconcilePendingBackgroundCommands(sessionID)
	}

	// Detect out-of-band compaction (e.g. agy CHECKPOINT step_type=23) when
	// context occupancy drops, on the first usage_update after cold resume
	// (prevUsed == 0), or right after an explicit /compact.
	if (used > 0 && (prevUsed == 0 || used < prevUsed)) || wasCompact {
		trigger := "auto"
		if wasCompact {
			trigger = "manual"
		}
		s.maybeEmitCompaction(sessionID, turnID, trigger, preTokens)
	}

	if used > 0 {
		s.mu.Lock()
		s.lastUsedTokens = used
		s.mu.Unlock()
	}

	if used > 0 || size > 0 {
		cw := provider.ContextWindow{
			UsedTokens:     used,
			MaxTokens:      size,
			UsedPercentage: provider.ComputeContextPercent(s.flavor.ProviderKind(), used, size),
		}
		meta, _ := json.Marshal(cw)
		s.emitEvent(provider.ProviderEvent{
			Kind:      provider.EventTokenUsage,
			ThreadID:  s.threadID,
			TurnID:    turnID,
			Meta:      meta,
			Timestamp: time.Now(),
		})
	}

	// Trailing usage_update closes a spontaneous post-prompt wake turn once no
	// foreground parent tools, permissions, or questions remain open and the
	// flavor reports no queued high-priority wake.
	s.tryCloseSpontaneousWake(sessionID)
}

func (s *Session) handleAvailableCommands(commands []AvailableCommand) {
	out := make([]provider.SlashCommand, 0, len(commands))
	for _, cmd := range commands {
		name := strings.TrimPrefix(strings.TrimSpace(cmd.Name), "/")
		if name == "" {
			continue
		}
		hint := ""
		if cmd.Input != nil {
			hint = strings.TrimSpace(cmd.Input.Hint)
		}
		out = append(out, provider.SlashCommand{
			Name:         name,
			Description:  strings.TrimSpace(cmd.Description),
			ArgumentHint: hint,
		})
	}
	meta, _ := json.Marshal(provider.CommandsChangedMeta{Commands: out})
	s.emitEvent(provider.ProviderEvent{
		Kind:      provider.EventCommandsChanged,
		ThreadID:  s.threadID,
		Meta:      meta,
		Timestamp: time.Now(),
	})
}

func (s *Session) handleCurrentModeUpdate(modeID string) {
	modeID = strings.TrimSpace(modeID)
	if modeID == "" {
		return
	}
	s.mu.Lock()
	echo := s.lastRequestedModeID == modeID
	s.lastRequestedModeID = ""
	unchanged := s.currentModeID == modeID
	s.currentModeID = modeID
	if !echo && !unchanged {
		switch modeID {
		case "plan":
			s.interactionMode = provider.ModePlan
		case "accept-edits":
			s.interactionMode = provider.ModeChat
			// Never escalate a ReadOnly session or silently downgrade FullAccess.
			if s.runtimeMode != provider.RuntimeReadOnly && s.runtimeMode != provider.RuntimeFullAccess {
				s.runtimeMode = provider.RuntimeAutoAcceptEdits
			}
		case "auto":
			s.interactionMode = provider.ModeChat
			// FullAccess maps to ACP "auto" as well; preserve FullAccess and
			// never escalate ReadOnly.
			if s.runtimeMode != provider.RuntimeReadOnly && s.runtimeMode != provider.RuntimeFullAccess {
				s.runtimeMode = provider.RuntimeAuto
			}
		case "default", "ask":
			if s.interactionMode == provider.ModePlan {
				s.interactionMode = provider.ModeChat
			}
		}
		_, s.permissionPolicy = s.flavor.MapRuntimeMode(s.runtimeMode, s.interactionMode, s.availableModes)
	}
	s.mu.Unlock()
	if echo || unchanged {
		return
	}
	meta, _ := json.Marshal(provider.PermissionModeChangeMeta{Mode: modeID})
	s.emitEvent(provider.ProviderEvent{
		Kind:      provider.EventPermissionModeChanged,
		ThreadID:  s.threadID,
		Meta:      meta,
		Timestamp: time.Now(),
	})
}

func (s *Session) isToolDisabled(name string) bool {
	if len(s.disabledTools) == 0 {
		return false
	}
	_, disabled := s.disabledTools[strings.ToLower(strings.TrimSpace(name))]
	return disabled
}

func (s *Session) handlePermissionRequest(rpcID json.RawMessage, req RequestPermissionParams) {
	parentID, isChild, _ := s.resolveChildParentToolUseID(req.ToolCall.ToolCallID)
	if !isChild {
		s.confirmArmedPrompt()
		s.closeActiveContentBlock()
		s.ensureSpontaneousTurnOpen()
	}

	if s.isToolDisabled(req.ToolCall.Name) {
		outcome := PermissionOutcome{Outcome: "cancelled"}
		for _, opt := range req.Options {
			if opt.Kind == "reject_once" || opt.Kind == "reject_always" {
				outcome = PermissionOutcome{Outcome: "selected", OptionID: opt.OptionID}
				break
			}
		}
		_ = s.conn.writeResponse(rpcID, RequestPermissionResult{Outcome: outcome})
		return
	}

	s.mu.Lock()
	policy := s.permissionPolicy
	turnID := s.activeTurnID
	s.mu.Unlock()

	requestID := permissionRequestID(rpcID, req.ToolCall.ToolCallID)
	cls := s.flavor.ClassifyPermission(s.threadID, turnID, requestID, req, policy)

	switch cls.Action {
	case PermissionAutoAllow:
		outcome := PermissionOutcome{Outcome: "cancelled"}
		if cls.OptionID != "" {
			outcome = PermissionOutcome{Outcome: "selected", OptionID: cls.OptionID}
		}
		_ = s.conn.writeResponse(rpcID, RequestPermissionResult{Outcome: outcome})

	case PermissionAutoDeny:
		outcome := PermissionOutcome{Outcome: "cancelled"}
		if cls.OptionID != "" {
			outcome = PermissionOutcome{Outcome: "selected", OptionID: cls.OptionID}
		}
		_ = s.conn.writeResponse(rpcID, RequestPermissionResult{Outcome: outcome})

	case PermissionAskUserInput:
		s.mu.Lock()
		s.pendingPerms[requestID] = pendingPermission{
			rpcID:       append(json.RawMessage(nil), rpcID...),
			toolCallID:  req.ToolCall.ToolCallID,
			optionByKey: cls.OptionByKey,
			isUserInput: true,
		}
		s.nudgeBgCmdWatcherLocked()
		s.mu.Unlock()
		s.approvals.Track(requestID, provider.EventUserInputResolved, cls.UserInput.Questions)
		meta, _ := json.Marshal(cls.UserInput)
		s.emitEvent(provider.ProviderEvent{
			Kind:            provider.EventUserInputRequest,
			ThreadID:        s.threadID,
			TurnID:          turnID,
			ItemID:          requestID,
			ParentToolUseID: parentID,
			Meta:            meta,
			Timestamp:       time.Now(),
		})

	case PermissionAskUser:
		s.mu.Lock()
		s.pendingPerms[requestID] = pendingPermission{
			rpcID:       append(json.RawMessage(nil), rpcID...),
			toolCallID:  req.ToolCall.ToolCallID,
			optionByKey: cls.OptionByKey,
		}
		s.nudgeBgCmdWatcherLocked()
		s.mu.Unlock()
		s.approvals.Track(requestID, provider.EventApprovalResolved, nil)
		meta, _ := json.Marshal(cls.Approval)
		s.emitEvent(provider.ProviderEvent{
			Kind:            provider.EventApprovalRequest,
			ThreadID:        s.threadID,
			TurnID:          turnID,
			ItemID:          requestID,
			ParentToolUseID: parentID,
			Meta:            meta,
			Timestamp:       time.Now(),
		})
	}
}

func (s *Session) emitEvent(evt provider.ProviderEvent) {
	if s.onEvent != nil {
		s.onEvent(evt)
	}
}

func buildPromptBlocks(content string, attachments []provider.ImageAttachment) []ContentBlock {
	parts := provider.SplitContentByImageMarkers(content, len(attachments))
	blocks := make([]ContentBlock, 0, len(parts))
	for _, part := range parts {
		if part.ImageIndex < 0 {
			if part.Text != "" {
				blocks = append(blocks, ContentBlock{Type: "text", Text: part.Text})
			}
			continue
		}
		if part.ImageIndex >= len(attachments) {
			continue
		}
		att := attachments[part.ImageIndex]
		if len(att.Data) == 0 {
			continue
		}
		mime := strings.TrimSpace(att.MimeType)
		if mime == "" {
			mime = "image/png"
		}
		blocks = append(blocks, ContentBlock{
			Type:     "image",
			Data:     base64.StdEncoding.EncodeToString(att.Data),
			MimeType: mime,
		})
	}
	return blocks
}

func permissionRequestID(rpcID json.RawMessage, toolCallID string) string {
	raw := strings.TrimSpace(string(rpcID))
	raw = strings.Trim(raw, `"`)
	if raw != "" {
		return "acp-perm-" + raw
	}
	if toolCallID != "" {
		return "acp-perm-" + toolCallID
	}
	return fmt.Sprintf("acp-perm-%d", time.Now().UnixNano())
}

func currentConfigValue(opts []ConfigOption, id string) string {
	for _, opt := range opts {
		if opt.ID == id {
			return opt.CurrentValue
		}
	}
	return ""
}

func currentModeConfigValue(opts []ConfigOption) string {
	for _, opt := range opts {
		if opt.Category == "mode" || opt.ID == "mode" {
			if v := strings.TrimSpace(opt.CurrentValue); v != "" {
				return v
			}
		}
	}
	return ""
}

func optionOffered(opts []ConfigOption, configID, value string) bool {
	for _, opt := range opts {
		if opt.ID != configID {
			continue
		}
		for _, choice := range opt.Options {
			if choice.Value == value {
				return true
			}
		}
	}
	return false
}

func resolveUserInputOptionID(answers map[string]provider.UserInputAnswer, byKey map[string]string) string {
	for _, ans := range answers {
		for _, val := range ans {
			if optID, ok := byKey[val]; ok && optID != "" {
				return optID
			}
		}
	}
	return ""
}

func formatToolQuestionAnswer(questions []provider.UserInputQuestion, answers map[string]provider.UserInputAnswer, decision string) string {
	if decision == "decline" {
		return "Cancelled."
	}
	if len(questions) == 1 {
		q := questions[0]
		if ans := answers[q.ID]; len(ans) > 0 {
			// Match numbered option index if possible for concise ACP answers.
			if !q.MultiSelect && len(ans) == 1 {
				for idx, opt := range q.Options {
					if opt.Label == ans[0] {
						return strconv.Itoa(idx + 1)
					}
				}
			}
			return strings.Join(ans, ", ")
		}
	}
	var parts []string
	for _, q := range questions {
		if ans := answers[q.ID]; len(ans) > 0 {
			parts = append(parts, fmt.Sprintf("%s: %s", q.Question, strings.Join(ans, ", ")))
		}
	}
	if len(parts) == 0 {
		for _, ans := range answers {
			if len(ans) > 0 {
				parts = append(parts, strings.Join(ans, ", "))
			}
		}
	}
	return strings.Join(parts, "\n")
}
