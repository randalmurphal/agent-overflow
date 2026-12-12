package claude

import (
	"encoding/json"
	"log"
	"log/slog"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/stringsx"
)

const maxTrackedDirectSlashCommands = 64

// directSlashCommand is the command-router input AO put on stdin. It is
// recorded independently of the asynchronously advertised command list:
// command-shaped text is native Claude syntax even when discovery has not
// arrived yet, and unknown names must reach Claude's own visible error.
type directSlashCommand struct {
	Name     string
	Argument string
	Internal bool
}

type directSlashCommands struct {
	mu     sync.Mutex
	byUUID map[string]directSlashCommand
}

type mirroredCommand struct {
	command           directSlashCommand
	launchID          string
	agentID           string
	rootProjectionKey string
	skillName         string
	provisional       bool
	forked            bool
	// forkTaskID is the task a local_agent task_started naming no tool_use
	// announced while the command ran (Claude 2.1.284+): the fork's own,
	// which the mirror confirms by its agentId. An older CLI's fork has
	// none, so its row gets no task to be stopped by.
	forkTaskID string
	// forkFailed: the fork's own task ended without completing. A stopped
	// typed fork's turn still ends with a successful result
	// (forked_skill_direct_command_stop_task_20261014).
	forkFailed    bool
	pendingOutput []provider.ProviderEvent
}

func (l *directSlashCommands) note(uuid, content string, opts provider.SendOptions) {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" || opts.GuardClaudeSlashCommand || !startsWithCommandShapedWord(content) {
		return
	}
	name, argument := outboundSlashCommandPreservingArgument(content)
	if name == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byUUID == nil {
		l.byUUID = make(map[string]directSlashCommand, 2)
	}
	if _, exists := l.byUUID[uuid]; exists {
		return
	}
	if len(l.byUUID) >= maxTrackedDirectSlashCommands {
		log.Printf("claude: direct slash-command tracking limit reached; command %q will not be mirror-classified", name)
		return
	}
	l.byUUID[uuid] = directSlashCommand{Name: name, Argument: argument, Internal: opts.InternalCommand}
}

func (l *directSlashCommands) get(uuid string) (directSlashCommand, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	command, ok := l.byUUID[uuid]
	return command, ok
}

func (l *directSlashCommands) release(uuid string) {
	if uuid == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.byUUID, uuid)
}

func outboundSlashCommandPreservingArgument(content string) (name, argument string) {
	if !startsWithCommandShapedWord(content) {
		return "", ""
	}
	end := len(content)
	for i := 1; i < len(content); i++ {
		if !isCommandNameByte(content[i]) {
			end = i
			break
		}
	}
	name = strings.ToLower(content[1:end])
	argument, _, _ = strings.Cut(strings.TrimSpace(content[end:]), "\n")
	return name, strings.TrimSpace(argument)
}

func (p *Parser) startMirroredCommand(threadID, commandUUID string, now time.Time) []provider.ProviderEvent {
	if p == nil || p.peerTurns == nil {
		return nil
	}
	command, ok := p.peerTurns.directSlashCommand(commandUUID)
	if !ok {
		return nil
	}
	state := p.ensureTranscriptMirrorState()
	state.commands[commandUUID] = &mirroredCommand{command: command}
	if command.Internal {
		return nil
	}
	return p.provisionalMirroredCommandEvent(threadID, commandUUID, now)
}

func (p *Parser) holdMirroredCommandOutput(commandUUID string, events []provider.ProviderEvent) bool {
	if p == nil || p.transcriptMirror == nil {
		return false
	}
	command := p.transcriptMirror.commands[commandUUID]
	if command == nil {
		return false
	}
	command.pendingOutput = append(command.pendingOutput, events...)
	return true
}

// directCommandLaunchPrefix marks the row a direct command stands on. The
// command has no tool_use of its own, so nothing Claude forwards on stdout
// is ever parented to it.
const directCommandLaunchPrefix = "claude-command:"

func directCommandLaunchID(commandUUID string) string {
	return directCommandLaunchPrefix + commandUUID
}

func isDirectCommandLaunchID(id string) bool {
	return strings.HasPrefix(id, directCommandLaunchPrefix)
}

func (p *Parser) provisionalMirroredCommandEvent(threadID, commandUUID string, now time.Time) []provider.ProviderEvent {
	if p == nil || p.transcriptMirror == nil {
		return nil
	}
	command := p.transcriptMirror.commands[commandUUID]
	if command == nil || command.launchID != "" {
		return nil
	}
	command.launchID = directCommandLaunchID(commandUUID)
	command.provisional = true
	input := map[string]any{"command": "/" + command.command.Name}
	if command.command.Argument != "" {
		input["args"] = command.command.Argument
	}
	meta, _ := json.Marshal(map[string]any{
		"toolName":                         "Command",
		"input":                            input,
		provider.MetaTranscriptMirroredKey: true,
	})
	return []provider.ProviderEvent{{
		Kind:      provider.EventToolStart,
		ThreadID:  threadID,
		ItemID:    command.launchID,
		ItemType:  "Command",
		Meta:      meta,
		Timestamp: now,
	}}
}

// turnOpener reports what opened the CLI turn a `system/init` announces.
// The started window (activeCommandUUID) opens at a message's
// `command_lifecycle started` and closes at the turn's result, so a window
// open at init names the message the turn was started for. A mid-loop
// message's `started` arrives after its turn's init and cannot be read here.
func (p *Parser) turnOpener() provider.TurnOpener {
	if p.activeCommandUUID == "" {
		return ""
	}
	if p.peerTurns != nil {
		if command, ok := p.peerTurns.directSlashCommand(p.activeCommandUUID); ok && command.Internal {
			return provider.TurnOpenerInternalCommand
		}
	}
	return provider.TurnOpenerCommand
}

// directCommandOpen reports whether the CLI turn running now was started
// for a direct slash command: the started window names a command the
// mirror tracks (startMirroredCommand), not an ordinary message.
func (p *Parser) directCommandOpen() bool {
	return p != nil && p.activeCommandUUID != "" && p.transcriptMirror != nil && p.transcriptMirror.commands[p.activeCommandUUID] != nil
}

// settleMirroredCommandAtTurnResult closes a direct command on Claude's
// authoritative turn result. The wire emits result before the command's
// terminal command_lifecycle frame, while triage force-closes every unresolved
// foreground tool at EventTurnComplete. Emitting the command completion first
// preserves that safety net without falsely failing every native command.
//
// The later lifecycle frame still releases send-side delivery bookkeeping.
// It may also be the only terminal signal when a command is cancelled before
// it opens a turn, so finishMirroredCommand remains idempotent through removal
// of the command state here.
func (p *Parser) settleMirroredCommandAtTurnResult(threadID string, failed bool, now time.Time) []provider.ProviderEvent {
	if p == nil || p.activeCommandUUID == "" {
		return nil
	}
	commandUUID := p.activeCommandUUID
	// A result closes the only window in which synthetic command output can
	// arrive. Clear it now rather than letting a malformed post-result envelope
	// inherit this command's correlation while lifecycle bookkeeping catches up.
	p.activeCommandUUID = ""
	terminal := provider.CommandCompleted
	if failed {
		terminal = provider.CommandCancelled
	}
	return p.finishMirroredCommand(threadID, commandUUID, terminal, now)
}

// noteCommandForkTask records the first unbound local_agent task the
// running command announces: a typed fork's task_started names no tool_use.
func (p *Parser) noteCommandForkTask(taskID string) {
	if p == nil || p.transcriptMirror == nil || p.activeCommandUUID == "" {
		return
	}
	if command := p.transcriptMirror.commands[p.activeCommandUUID]; command != nil && command.forkTaskID == "" {
		command.forkTaskID = taskID
	}
}

// noteMirroredForkTerminal records a typed fork's own task terminal on its
// command, so a fork that was stopped settles its row as failed.
func (p *Parser) noteMirroredForkTerminal(taskID, status string) {
	if p == nil || p.transcriptMirror == nil || status == "" || status == "completed" {
		return
	}
	for _, command := range p.transcriptMirror.commands {
		if command.forked && command.agentID == taskID {
			command.forkFailed = true
		}
	}
}

func (p *Parser) finishMirroredCommand(threadID, commandUUID string, terminal provider.CommandLifecycleState, now time.Time) []provider.ProviderEvent {
	if p == nil || p.transcriptMirror == nil {
		return nil
	}
	state := p.transcriptMirror
	command := state.commands[commandUUID]
	if command == nil {
		return nil
	}
	delete(state.commands, commandUUID)
	delete(state.degradedCommands, commandUUID)
	for key, owner := range state.pendingOwner {
		if owner == commandUUID {
			state.clearPending(key)
		}
	}
	if command.launchID == "" {
		return command.pendingOutput
	}

	var events []provider.ProviderEvent
	for key, projection := range state.projections {
		if projection.commandUUID != commandUUID {
			continue
		}
		result := projection.projector.Close()
		events = append(events, state.providerEvents(threadID, result, key)...)
		state.removeProjection(key)
	}
	metaFields := map[string]any{}
	if command.forked {
		metaFields["directCommandFork"] = true
		metaFields["skillFork"] = map[string]string{
			"agentId":     command.agentID,
			"commandName": stringsx.FirstNonEmpty(command.skillName, command.command.Name),
		}
	}
	var content strings.Builder
	var raw []byte
	var forkResult *provider.ProviderEvent
	if command.forked && len(command.pendingOutput) > 0 {
		output := command.pendingOutput[0]
		for _, part := range command.pendingOutput {
			if content.Len() > 0 && part.Content != "" {
				content.WriteString("\n\n")
			}
			content.WriteString(part.Content)
			if len(part.Raw) > 0 {
				raw = part.Raw
			}
		}
		if content.Len() > 0 {
			var resultMeta provider.CommandResultMeta
			if err := json.Unmarshal(output.Meta, &resultMeta); err != nil {
				slog.Warn("internal/provider/claude: decode direct_command JSON", "error", err)
			}
			resultMeta.CommandUUID = commandUUID
			resultMeta.Suppressed = false
			resultMeta.AgentResult = &provider.CommandAgentResultMeta{
				LaunchID:   command.launchID,
				SourceKind: "skill",
				SourceName: stringsx.FirstNonEmpty(command.skillName, command.command.Name),
			}
			output.Meta, _ = json.Marshal(resultMeta)
			// Keep the result top-level. Parenting it to the Skill would make the
			// grouping projection hide the answer whenever the activity card is
			// collapsed.
			output.ParentToolUseID = ""
			output.Content = content.String()
			output.ContentPresent = true
			output.Raw = raw
			output.Timestamp = now
			forkResult = &output
		}
	} else {
		for _, output := range command.pendingOutput {
			var resultMeta provider.CommandResultMeta
			if err := json.Unmarshal(output.Meta, &resultMeta); err != nil {
				slog.Warn("internal/provider/claude: decode direct_command JSON", "error", err)
			}
			resultMeta.CommandUUID = commandUUID
			if content.Len() > 0 && output.Content != "" {
				content.WriteString("\n\n")
			}
			content.WriteString(output.Content)
			if len(output.Raw) > 0 {
				raw = output.Raw
			}
			resultMeta.Suppressed = true
			output.Meta, _ = json.Marshal(resultMeta)
			events = append(events, output)
		}
	}
	// A synthetic command result is a completed local-command answer. Claude
	// can still close the command-lifecycle bracket as cancelled after the
	// fork's own reporting tool failed and recovered; that transport state must
	// not overwrite the answer the command actually returned.
	if (terminal != provider.CommandCompleted && forkResult == nil) || command.forkFailed {
		metaFields["is_error"] = true
	}
	if forkResult != nil {
		metaFields["directCommandResult"] = true
	}
	meta, _ := json.Marshal(metaFields)
	completion := provider.ProviderEvent{
		Kind:      provider.EventToolComplete,
		ThreadID:  threadID,
		ItemID:    command.launchID,
		Meta:      meta,
		Timestamp: now,
	}
	if !command.forked && content.Len() > 0 {
		completion.Content = content.String()
		completion.ContentPresent = true
		completion.Raw = raw
	}
	events = append(events, completion)
	if forkResult != nil {
		events = append(events, *forkResult)
	}
	return events
}
