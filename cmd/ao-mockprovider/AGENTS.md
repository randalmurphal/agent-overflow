# Mock provider

This binary impersonates Claude Code and Codex for isolated harness tests. It
implements provider wire behavior, not application behavior. See
[agent-harness.md](../../docs/architecture/agent-harness.md) and
`internal/harness/scenario`.

## Invocation routing

Route exact provider invocation shapes before the general session sniff:

- Claude and Codex one-shot structured text generation;
- Claude sign-in and account probe;
- Codex `app-server`;
- provider version queries;
- `doctor` and `update` (CLI update); and
- Claude streaming sessions.

One-shot modes do not register with scenario control or enter turn lifecycle.
`update` installs the version the harness advertised, recording it under the
home directory and moving the executable's mtime forward, and changes nothing
when none is advertised; `--version` and `doctor` report the recorded version.
`updatefake.MockInstall` owns that state and its reset. Both providers share
the routes, so the report uses Claude's shape.
Codex writes structured output to `--output-last-message`; Claude emits the
last structured result line. Validate schemas with the provider-specific
`internal/providerschema` rules and generate answers from the requested schema.
Never relax schema checks to accommodate a broken caller.

Account sign-in may write credentials only inside an explicitly supplied
isolated `CLAUDE_CONFIG_DIR` or `CODEX_HOME`. Missing isolation means no write.
Keep Claude flow replacement and burn behavior, Codex's exact
`chatgptDeviceCode` discriminator, and login completion through the authenticated
control channel aligned with verified provider behavior.

## Session contracts

- Acquire scenarios from the authenticated control assignment, then an explicit
  scenario file, then the built-in provider fallback when neither names one.
  A named scenario that cannot run (unreadable, invalid, other provider)
  fails the start; it never runs the fallback in its place.
- The engine owns common step execution, interrupt state, gate buffering, and
  progress reports. Adapters own provider framing and terminal responses.
- The Claude adapter follows the background tasks the process announced off
  the frames it wrote (`claude_tasks.go`) and answers an interrupt with the
  kill frames the CLI writes for them. A scenario announces a task the way
  the CLI does (level set, `task_started`, the async ack) and never scripts
  the kill an interrupt causes.
- The Codex adapter follows the unified-exec terminals the process announced
  off the frames it wrote (`codex_terminals.go`) and answers
  `thread/backgroundTerminals/list`, `terminate` and `clean` with the
  captured responses and kill frames. A scenario announces a terminal with its
  `item/started` and never scripts the kill. `clean` writes its kill frames in
  the order the terminals started; upstream drains a hash map, so the real
  order is unspecified.
- Scope completion and buffered advances to a turn. An advance must never cross
  into the next turn; interruption discards remaining steps and advances.
- Claude emits `system/init` and replay user echo once per received user turn.
  Scenarios own assistant message framing. Each echo's `parentUuid` is the
  transcript leaf: the last main-chain user or assistant `uuid` this process
  wrote, scenario emits included, skipping sidechain rows (`parent_tool_use_id`
  or `isSidechain`) and status/result envelopes. AO verifies
  a user message against that leaf, so a turn that wrote tool rows must not
  chain the next echo past them.
- Claude answers `get_context_usage` with a `messageBreakdown` whose
  `userMessageTokens` counts the conversation's user rows: its transcript under
  `AO_HARNESS_TRANSCRIPT_HOME`, or this process's own without one. A workflow
  resume refuses a conversation that counts none.
- Codex reports a parseable app-server version. Queue mutation methods must return explicit errors: Agent Overflow owns
  mid-turn dispatch through `turn/steer`.
- Persist Codex thread history mode under `AO_HARNESS_TRANSCRIPT_HOME` so a new
  mock process resumes with the correct revert behavior.
- Hold the Codex writer lock for a thread `thread/fork` minted, under the same
  home, for the life of the process that answered; another process resuming it
  meanwhile gets `-32600` "already has an active writer". Fork ids are unique
  across processes. Ids no fork minted are shared and never contend.
- Refuse workspace mutations (`writeFile`) when the mock's cwd is outside
  `AO_HARNESS_WORKSPACE_ROOT`, and report the refusal as a step failure so the
  scenario keeps running.
- Echo Codex steer input and `clientUserMessageId`; pending-send reconciliation
  depends on that ID.
- Answer Codex `thread/inject_items` for the loaded thread only, and report
  its message items as `injected_items` before the answer.
- Run the SessionStart hooks of Claude's `--settings` and of Codex's
  `config.hooks` where each CLI runs them (`session_start_hooks.go`): Claude
  before a process's first init, with source `startup`, `resume` or `fork`
  from its launch flags, and before a scenario's `compact_boundary`; Codex
  at the turn start after `thread/start` or `thread/resume` and right after
  a scenario's compaction, and only hooks whose trust hash matches. Run
  their UserPromptSubmit hooks for each prompt: Claude after init for each
  user envelope, a held one included; Codex at each turn start after the
  SessionStart hooks, and for each steer. Report each run as
  `session_start_context`, a prompt's with source `prompt`, before the
  frames of its outcome (`hook_response`, `hook/completed`), and run none
  under the scenario's `sessionStartHooksOff`. A scenario writes the turn
  start and the compaction and never scripts the hook frames.
- Run the Stop hooks of Claude's `--settings` and Codex's trusted
  `config.hooks` at the end of a turn the model ended
  (`claude_stop_hook.go`, `codex_stop_hook.go`): Claude after a main-agent
  `message_delta` with stop_reason `end_turn` or `stop_sequence`, before
  the `result` that follows it, so a command's result runs none; Codex
  before a `turn/completed` with status `completed` and no error, for the
  turn that frame names. A block writes the CLI's block frames, then the
  turn's `continuation` steps once (the model's next message, without the
  terminal frame), and the hooks run again with `stop_hook_active` true
  until every one allows; with no continuation left the model writes
  nothing. Report each run as `stop_hook` before its frames.
  `sessionStartHooksOff` does not turn them off. A Claude prompt that
  arrives after the running turn's model ended is held, hold option or
  not, as the CLI runs one with no tool iteration left as the next turn
  after the `result`; the app settles the turn at the model's end and may
  send then. A block's continuation that runs tools can drain it inside
  the invocation, scripted with `drainQueuedInput` under `holdQueuedInput`.
- An adapter acts around a scenario frame through the action
  `scenarioFrameActor` returns; a coalesced emit is split where it acts,
  so a turn start written with its completion lands before the hooks.
- Unknown JSON-RPC methods return `-32601`. Implement real minimal responses for
  methods used during ordinary startup; optional unsupported methods stay
  unsupported so fallback paths remain exercised.
- Session launch evidence may retain MCP server names, never URLs, headers,
  tokens, or credentials.
- An `mcpCall` step makes this process a real MCP client against the server
  the app configured for the session. The endpoint, its per-thread token and
  its headers stay inside the process: they reach no report, log line or wire
  frame. A call that fails for any reason is framed as an error tool result
  and reported as `mcp_result`, never as a scenario failure. `mcpList`
  runs the same session's `tools/list` and reports `mcp_tools`, writing
  no wire frame: a CLI reads a tool list at handshake, off the
  transcript. A call carries the `_meta` its provider's client sends
  (`claudecode/toolUseId`, Codex's `callId`, `threadId` and turn
  metadata, agy's conversation id), which is how the app tells the main agent's call
  from a subagent's. A call without `toolUseId` is numbered per process
  (`mcp-<turn>-<seq>`), so a test that calls tools from two processes of
  one thread gives the later calls their own `toolUseId`; otherwise a
  repeated id overwrites the earlier call's timeline row.
- A `capture` step binds a `${VAR}` from a regex over already-spellable
  text, for the rest of the process, so a scenario can name a value the
  app minted after the scenario was installed. A pattern that matches
  nothing binds nothing and reports `fixture_error`.

Provider wire shapes must come from current provider fixtures, upstream source,
or an isolated spike. Do not infer them from application code. Preserve
provider-specific spelling and error envelopes.

Binary tests build and drive the real mock process over pipes. Put protocol
behavior in those tests and validate Claude output with the application's real
parser. Run `go test ./cmd/ao-mockprovider`; changes to shared scenario/control
contracts also require `go test ./internal/harness/...` and `make e2e`.
