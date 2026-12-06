package claude

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"strings"
	"time"

	"agent-overflow/internal/provider"
)

// readLoop reads stdout NDJSON lines and dispatches them as ProviderEvents.
func (s *Session) readLoop() {
	defer func() {
		if s.readDone != nil {
			defer close(s.readDone)
		}

		// Release any control_request callers still parked on a pending
		// control_response. If the subprocess died on its own (io.EOF,
		// crash) Close won't be the path that drains the map, so the
		// caller would otherwise sit idle until its own timeout fires.
		// Signalling here surfaces "session closed before response"
		// within a handful of milliseconds of the subprocess exit.
		s.clearPendingControlRequests()

		// If the CLI exits while an approval or user-input request is
		// waiting, resolve it as lost so the frontend prompt does not linger.
		s.clearPendingApprovals()

		// A start still waiting for init ends with the process.
		s.start.exited(s.proc, s.closing.Load())

		// The abnormal-exit "error" (host did not initiate this close) plus
		// the unconditional "disconnected" — shared with codex so the two
		// read loops cannot drift on the signal triage gates its synthesized
		// turn-complete on. See provider.EmitTeardownStatus.
		provider.EmitTeardownStatus(s.onEvent, s.threadID, s.proc, s.closing.Load())

		// On unexpected exit, app_provider_events unregisters the session
		// without calling Close. Remove the 0600 MCP config file once the
		// process has exited so MCP credentials do not linger until next boot.
		if !s.closing.Load() && s.mcpConfigPath != "" {
			if s.proc == nil {
				RemoveMCPConfigFile(s.mcpConfigPath)
			} else {
				select {
				case <-s.proc.Done():
					RemoveMCPConfigFile(s.mcpConfigPath)
				default:
					go func(proc *provider.Process, path string) {
						<-proc.Done()
						RemoveMCPConfigFile(path)
					}(s.proc, s.mcpConfigPath)
				}
			}
		}
	}()

	for {
		line, err := s.proc.ReadLine()
		if err != nil {
			if err != io.EOF {
				meta, _ := json.Marshal(map[string]any{"fatal": true})
				s.onEvent(provider.ProviderEvent{
					Kind:      provider.EventError,
					ThreadID:  s.threadID,
					Content:   fmt.Sprintf("claude: read error: %v", err),
					Meta:      meta,
					Failure:   &provider.FailureMeta{Class: provider.FailureFatal, Boundary: provider.FailureBoundaryEvent},
					Timestamp: time.Now(),
				})
			}
			return
		}
		s.noteReadLoopProgress()

		// Leaf tracking happens inside s.parser.ParseLine below, off the
		// same decoded map the parser builds — no separate unmarshal here.

		// Gate control_request pre-handling on a byte-prefix check so
		// every streaming text_delta line doesn't pay an extra
		// json.Unmarshal. ParseLine below still handles the line if
		// the gate skips this branch.
		if bytes.HasPrefix(line, controlRequestPrefix) {
			var raw controlRequestEnvelope
			if err := json.Unmarshal(line, &raw); err != nil {
				log.Printf("claude: control_request handling error: %v", err)
			} else if raw.Type == "control_request" {
				handled, fatalMessage, err := s.handleControlRequest(raw)
				if err != nil {
					if fatalMessage != "" {
						meta, _ := json.Marshal(map[string]any{"fatal": true})
						s.onEvent(provider.ProviderEvent{
							Kind:      provider.EventError,
							ThreadID:  s.threadID,
							Content:   fmt.Sprintf("%s: %v", fatalMessage, err),
							Meta:      meta,
							Failure:   &provider.FailureMeta{Class: provider.FailureFatal, Boundary: provider.FailureBoundaryEvent},
							Timestamp: time.Now(),
						})
						_ = s.proc.Close()
						return
					}
					log.Printf("claude: control_request handling error: %v", err)
				}
				if handled {
					continue
				}
			}
		}

		// Same prefix gating for control_response — the CLI emits these
		// only in reply to our outbound control_requests. Parse once
		// here and deliver to the waiting caller so we don't pay a
		// second json.Unmarshal on the streaming hot path.
		if bytes.HasPrefix(line, controlResponsePrefix) {
			s.handleControlResponseLine(line)
			continue
		}

		// control_cancel_request: the CLI is abandoning a prior
		// can_use_tool callback (typically because of an interrupt).
		// Drain our pending approval / user-input state so the
		// frontend panel clears immediately. We DO NOT write a
		// response — the CLI is not waiting for one.
		if bytes.HasPrefix(line, controlCancelRequestPrefix) {
			s.handleControlCancelRequestLine(line)
			continue
		}

		events, err := s.parser.ParseLine(s.threadID, line)
		if err != nil {
			log.Printf("claude: parse error: %v (line: %s)", err, string(line[:min(len(line), 200)]))
			continue
		}
		if text := s.parser.takeSessionWritesLost(); text != "" {
			s.lostWrites.store(text)
		}

		for _, evt := range events {
			// Before onEvent, so a caller waiting on the start never depends
			// on how the host handles the frame.
			evt = s.start.observe(evt)
			if evt.Kind == provider.EventInit && evt.Meta != nil {
				var info provider.SessionInfo
				if json.Unmarshal(evt.Meta, &info) == nil {
					// `claude_code_version` is the only in-session
					// statement of which binary is actually serving this
					// process (the spawn-time `--version` probe answers
					// for the PATH, which a settings env block can
					// repoint). Absence is "unknown", never "old" —
					// every version gate treats unknown as too-old and
					// takes the restart path.
					s.noteCLIVersion(info.Version)
					// `system/init` is re-emitted before EVERY turn, so
					// this must be idempotent and must not re-fire
					// one-shot work — see noteCapabilities.
					s.noteCapabilities(info.Capabilities)
					// Empty means the envelope said nothing (older CLI),
					// never "no commands" — leave the set as-is so a
					// commands_changed replacement isn't undone.
					if len(info.SlashCommands) > 0 {
						s.replaceAdvertisedCommands(info.SlashCommands)
					}
				}
			}
			if evt.Kind == provider.EventCommandsChanged && evt.Meta != nil {
				var changed provider.CommandsChangedMeta
				if json.Unmarshal(evt.Meta, &changed) == nil {
					// Unlike init, an empty commands_changed list is a real
					// replacement (claude-wire.md: replace, never merge).
					names := make([]string, 0, len(changed.Commands))
					for _, cmd := range changed.Commands {
						names = append(names, cmd.Name)
					}
					s.replaceAdvertisedCommands(names)
				}
			}
			if evt.Kind == provider.EventPermissionModeChanged && !s.filterPermissionModeEvent(evt) {
				s.noteReadLoopProgress()
				continue
			}
			var initDrop *provider.ProviderEvent
			if evt.Kind == provider.EventInit {
				initDrop = s.initPermissionModeDrop(evt)
			}
			if evt.Kind == provider.EventApprovalRequest && evt.ItemID != "" {
				s.trackPendingApproval(evt.ItemID, provider.EventApprovalResolved)
			}
			if evt.Kind == provider.EventUserInputRequest && evt.ItemID != "" {
				var request provider.UserInputRequest
				if err := json.Unmarshal(evt.Meta, &request); err != nil {
					slog.Warn("internal/provider/claude: decode session_readloop JSON", "error", err)
				}
				s.trackPendingApprovalWithQuestions(evt.ItemID, provider.EventUserInputResolved, request.Questions)
			}
			s.onEvent(evt)
			if initDrop != nil {
				s.onEvent(*initDrop)
			}
			s.noteReadLoopProgress()
		}
	}
}

// replaceAdvertisedCommands swaps in a new provider-executed command name
// set. Callers hold no lock; the read loop is the only writer.
func (s *Session) replaceAdvertisedCommands(names []string) {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	s.advertisedCommandsMu.Lock()
	s.advertisedCommands = set
	s.advertisedCommandsMu.Unlock()
}

// supportsSlashCommand reports whether the session has advertised the named
// provider-executed command. False both for "advertised list lacks it" and
// for "no list has arrived yet" — callers treat either as "not available"
// and take the restart path, so a pre-init session is handled conservatively
// rather than optimistically.
func (s *Session) supportsSlashCommand(name string) bool {
	s.advertisedCommandsMu.Lock()
	defer s.advertisedCommandsMu.Unlock()
	_, ok := s.advertisedCommands[name]
	return ok
}

// noteCLIVersion records the `claude_code_version` string a `system/init`
// envelope carried. Called on the read loop at every session / resume
// boundary; an empty value is ignored so a resume envelope that omits the
// key cannot un-learn a version an earlier one stated.
func (s *Session) noteCLIVersion(version string) {
	version = strings.TrimSpace(version)
	if version == "" {
		return
	}
	s.liveStateMu.Lock()
	s.cliVersion = version
	s.liveStateMu.Unlock()
}

// CLIVersion is the version string this process reported on `system/init`,
// or "" when no init has landed yet (or the build predates the key).
func (s *Session) CLIVersion() string {
	s.liveStateMu.Lock()
	defer s.liveStateMu.Unlock()
	return s.cliVersion
}
