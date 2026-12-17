# Claude Code CLI: NDJSON wire reference

Authoritative reference for the JSON shapes the Claude Code CLI emits over
stdio in `stream-json` mode. Consulted by `internal/provider/claude/`
parser code. Do not rely on memory; if a shape is not listed here,
confirm against the Python SDK or captured samples before coding.

## Sources

**Shape-of-truth, in priority order:**

1. **Captured wire samples** (real NDJSON from live sessions) in
   `internal/provider/wirecaptures/claude/`. See
   [§Captured samples](#captured-samples). Host paths, device names and private service
   configuration use synthetic values; protocol structure and correlations are
   preserved.
2. **[Python SDK](https://github.com/anthropics/claude-agent-sdk-python)**.
   The dataclasses in `src/claude_agent_sdk/types.py` and the parser at
   `src/claude_agent_sdk/_internal/message_parser.py` describe every
   envelope the SDK models. Shapes NOT modeled there fall through to
   `SystemMessage(subtype, data)` and must be read raw (see
   [§task_updated](#systemtask_updated)).

**Capturing fresh samples**: run `make dev PROVIDER_DEBUG=1` (or
`make dev-wsl PROVIDER_DEBUG=1` on the WSL launcher path), or set
`AGENT_OVERFLOW_DEBUG=provider` directly before launching the app. Raw
stdio lines (pre-parse) land in
`<dbDir>/logs/provider-events-YYYY-MM-DD.ndjson` with RFC3339Nano
timestamps. See `internal/provider/process.go:303-316`.

## Envelope types

The CLI emits newline-delimited JSON. Every line has a top-level
`type` field dispatched in `parser.go:131-152`:

| `type` | Dispatch | Purpose |
|---|---|---|
| `system` | `parseSystem` | Init, task lifecycle, compact boundary, session status, the [model-fallback family](#system-model-fallback-family), and the [permission notices](#permission-notices-permission_denied-permission_retry). |
| `assistant` | `parseAssistant` | Text / thinking / tool_use blocks, token usage. |
| `user` | `parseUser` | `tool_result` blocks echoed back after tool execution, plus replayed user text (`--replay-user-messages`, `isReplay:true`). See [§Outbound user message](#outbound-user-message--client-supplied-uuid---replay-user-messages). |
| `stream_event` | `parseStreamEvent` | Incremental deltas (requires `include_partial_messages:true`). |
| `result` | `parseResult` | **Turn-complete signal.** One per CLI turn. |
| `control_request` | `parseControlRequest` | Bidirectional. Inbound: `can_use_tool`, `exit_plan_mode`. Outbound (client → CLI): `interrupt`, `stop_task`, `set_permission_mode`, `mcp_set_servers`, `mcp_authenticate`, `mcp_oauth_callback_url`, `mcp_status`. |
| `rate_limit_event` | ignored (`parser.go`) | Rate limit state changes. AO reads quota only from [`/api/oauth/usage`](#apioauthusage); see [`rate_limit_event`](#rate_limit_event) for why. |
| `command_lifecycle` | `parseCommandLifecycle` | Delivery ack for a user message written to stdin, keyed by the client-minted `uuid`. See [§command_lifecycle](#command_lifecycle-stdin-message-delivery-acks-verified-21219). |

Unknown `type` values are dropped silently by the dispatcher, logged
with the raw line for diagnosability. Every envelope carries
`session_id` and `uuid` at the top level (for observability / replay
correlation); those are not reproduced in the shape examples below.

---

## `result`: turn-complete signal

**Fires**: exactly once per CLI turn, after all tool round-trips and
the final assistant message have settled.
**Authoritative for**: turn-level token/cost accounting and
`terminal_reason`. The final `assistant_message_id` is derived from
the last in-stream assistant `message.id`; it is not carried on
`result`.

⚠ **Not the only turn-complete signal.** As of Claude Code 2.1.118, when
the parent assistant ends its message with `stop_reason="end_turn"`
while a `local_agent` (Task) subagent is still running in the
background, the CLI **withholds the `result` envelope** until the
subagent completes. The wire-typed parent-ended signal is therefore
`stream_event.message_delta.delta.stop_reason` (with
`parent_tool_use_id == null`). See
[§stream_event soft-round-close](#stream_event-streaming-deltas)
below. We treat that signal as authoritative for the round-end UI
(working indicator, Stop button, composer block) and turn settlement,
and absorb the late `result` envelope as a token-usage / cost /
`assistant_message_id` fold-in; an input the CLI acts on meanwhile
(each announced by `system/init`) starts a turn of its own
([turn-lifecycle.md §Rounds and turns](../architecture/turn-lifecycle.md#rounds-and-turns)).
Backed by fixtures
[`local_agent_outlives.ndjson`](../internal/provider/wirecaptures/claude/local_agent_outlives.ndjson)
and
[`local_agent_user_input_during_wait.ndjson`](../internal/provider/wirecaptures/claude/local_agent_user_input_during_wait.ndjson).

```json
{
  "type": "result",
  "subtype": "success",
  "is_error": false,
  "duration_ms": 31469,
  "duration_api_ms": 26359,
  "num_turns": 4,
  "stop_reason": "end_turn",
  "result": "The background command's output file contained exactly: `BGDONE-BASH`...",
  "total_cost_usd": 0.1103,
  "usage": {
    "input_tokens": 26,
    "cache_creation_input_tokens": 20835,
    "cache_read_input_tokens": 39828,
    "output_tokens": 1310,
    "server_tool_use": {"web_search_requests": 0, "web_fetch_requests": 0},
    "service_tier": "standard"
  },
  "modelUsage": {
    "claude-sonnet-4-6": {
      "inputTokens": 26, "outputTokens": 1310,
      "cacheReadInputTokens": 39828, "cacheCreationInputTokens": 20835,
      "costUSD": 0.10980765,
      "contextWindow": 200000, "maxOutputTokens": 32000
    }
  },
  "permission_denials": [],
  "terminal_reason": "completed",
  "api_error_status": null
}
```

### `subtype` values

Per the agent SDK's `SDKResultError` discriminated union the four
documented error subtypes are:

- `"success"`: turn ended normally (may still carry
  `is_error: true` when a prior `assistant.error` flagged the turn,
  described under Error envelope shapes below)
- `"error_during_execution"`: runtime error (see interrupted note)
- `"error_max_turns"`: auto-turn cap reached
- `"error_max_budget_usd"`: cost cap reached
- `"error_max_structured_output_retries"`: structured-output
  validator retry cap exhausted

### `stop_reason` values

Mirrors the Anthropic API. Observed: `"end_turn"`, `"max_tokens"`,
`"tool_use"`, `"stop_sequence"`, `"refusal"`, `"pause_turn"`.
**`"interrupted"` is NOT a value.** Interruption surfaces through the
`error_during_execution` envelope below. A success `result` can carry
`stop_reason: null` (observed for slash commands such as `/compact`);
`parse_result.go` records an empty stop reason and logs the envelope.

### Interrupted-turn `result` envelope (verified 2.1.170)

Captured 2026-06-10, 6/6 runs identical (3× interrupt mid-stream, 3×
interrupt before first output; spike per spike-policy):

```json
{
  "type": "result",
  "subtype": "error_during_execution",
  "duration_ms": 1183, "duration_api_ms": 0,
  "is_error": true,
  "num_turns": 2,
  "stop_reason": null,
  "total_cost_usd": 0,
  "usage": {"input_tokens": 0, "output_tokens": 0, "...": "..."},
  "modelUsage": {},
  "permission_denials": [],
  "terminal_reason": "aborted_streaming",
  "fast_mode_state": "off",
  "uuid": "9bab7771-...",
  "errors": ["[ede_diagnostic] result_type=user last_content_type=n/a stop_reason=null"]
}
```

Three observations that drive parser behavior:

- `errors[]` no longer contains "aborted"/"interrupted", only the
  `[ede_diagnostic] ...` marker. A legacy substring heuristic (the
  upstream Python SDK) misreads this
  envelope as a hard error. `is_error` is `true` (older docs claimed
  `false` for interrupts).
- `terminal_reason` is `"aborted_streaming"`, but it is a 12-value
  telemetry enum (see §terminal_reason) we deliberately keep out of the
  normalized payload. It is not a classification key.
- **The interrupt `control_response` ack is always written before the
  `result` line** (6/6, both timings). AO therefore classifies by ack
  correlation: the read loop flags the parser on a successful interrupt
  ack, and the next `error_during_execution` result is the interrupt's
  termination (`session.go handleControlResponseLine` →
  `Parser.MarkInterruptAcked` → `parse_result.go`). The substring
  heuristic stays as fallback for interrupts AO didn't originate.

### Fields the SDK exposes that we should capture
- `total_cost_usd` (NOT `cost_usd`): ⚠ SESSION-CUMULATIVE across turns
  within one CLI process, not per-turn (verified 2026-07-03 across a
  3-turn session: 0.0216 → 0.0253 → 0.0282; fixture
  `multiturn_cost_cumulative_20260703.ndjson`). Per-turn cost is the
  delta between consecutive envelopes.
- `usage`: per-turn token accounting, but PARENT-ONLY. Task-subagent
  (sidechain) tokens are excluded (fixture
  `subagent_usage_inclusion_20260703.ndjson`). Do not use its
  aggregate token counts as current context-window occupancy.
- `modelUsage`: per-model tokens + CLI-computed `costUSD`,
  subagent-INCLUSIVE, but session-cumulative like `total_cost_usd`.
  This is the preferred accounting source once snapshot-deltaed
  (`internal/provider/claude/usage_accounting.go`).
- `modelUsage[model].contextWindow`: authoritative max context, use
  this instead of assuming `200_000`
- `permission_denials: []` is the list of declined tool calls
- `errors: []` is present when `is_error` or on interrupt
- `fast_mode_state` / `fast_mode_disabled_reason`: see
  [§fast_mode_state](#fast_mode_state--fast_mode_disabled_reason-verified-21219)

### `fast_mode_state` / `fast_mode_disabled_reason` (verified 2.1.219)

Two OPTIONAL top-level fields the CLI restates on **every `result`
envelope** and on **`system/init`**. They report whether the running
session is actually serving turns in fast mode. That is not the same
question as whether the client asked for it.

```json
{"type":"result", …, "fast_mode_state":"off",
 "fast_mode_disabled_reason":"sdk_opt_in_required"}
```

`fast_mode_state` values seen: `on`, `off`, `cooldown` (paused after a
rate limit).

`fast_mode_disabled_reason` enum on the 2.1.219 binary:
`not_first_party`, `disabled_by_env`, `unknown`, `model_not_allowed`,
`sdk_opt_in_required`, `pending`, `free`, `preference`,
`extra_usage_disabled`, `network_error`.

⚠ **Version tolerance.** The reason field was added between 2.1.105 and
2.1.219. `internal/provider/claude/testdata/real_output.ndjson` (2.1.105)
carries `fast_mode_state` on `result` and no reason key anywhere. An
absent field is therefore **no signal**, never `off`. A parser or UI that
defaults absence to "off" reports a denial the binary never made.
`extractFastModeStatus` returns `(nil, false)` when neither key is
present, and the frontend treats "no report yet" as unknown.

**AO context.** AO passes `--settings {"fastMode":true}` on fast-mode
threads, which DOES satisfy the `sdk_opt_in_required` gate for real
sessions. Seeing `sdk_opt_in_required` on a live thread session is
therefore an AO bug worth surfacing, not a normal state. The one place it
is correct is the zero-token account probe, which never opts in. That is
why it appears in
`internal/provider/wirecaptures/claude/initialize_models_20260802.json`.

**AO handling.** Live session state, not history: it flows
`parse_result.go` / `parse_system.go` → `WireTurnCompleteMeta.FastMode` /
`SessionInfo.FastMode` → triage `provider:fast_mode` → the frontend's
per-thread `fastModeState` store, and is never persisted (Core Principle
2: don't duplicate provider state). The composer's fast-mode menu uses
it to qualify a toggle the provider is not honouring.

### Context-window usage

Claude exposes two distinct context-related surfaces:

- Passive stream usage on top-level assistant API responses:
  `assistant.message.usage` and, with partial messages enabled,
  `stream_event.event.type == "message_delta"` `usage`.
- Active `/context` parity via an inbound `control_request` with
  `request.subtype == "get_context_usage"`.

For the chat context meter, the verified Claude Code 2.1.139 signal is
the **top-level fields** on `message_delta.usage` (with no
`parent_tool_use_id`):

```text
input_tokens + cache_creation_input_tokens + cache_read_input_tokens
```

Do not include `output_tokens` for current context occupancy.

#### Top-level is cumulative, and that is what auto-compact tracks

`message_delta.usage` top-level is the cumulative parent-only sum
across every `type:"message"` iteration in the **same SSE message**.
For most tool-using turns (Bash, Task, etc.) that means a single
iteration and the top-level equals it. For an advisor turn, where
`server_tool_use(name="advisor")` runs a separate model call without
terminating the parent's SSE message, the SSE message contains N
parent API calls (`type:"message"`) interleaved with M advisor calls
(`type:"advisor_message"`), and the top-level is the SUM across all N
parent iterations.

That cumulative sum IS what the CLI's own auto-compact trigger uses.
Verified across five production compactions on Claude 2.1.139 (two
threads, four no-advisor turns, three advisor turns): the trailing
`message_delta.usage` top-level matched `compactMetadata.preTokens`
within 1-2% in every case. The last-iteration snapshot was ~2× off
on advisor turns: reading `iterations[-1]` lets compaction
trigger before the displayed meter crosses any user-visible threshold.

Wire-verified anchor data:

| Turn shape | iterations | top-level | last `type:"message"` iter | `compactMetadata.preTokens` |
| --- | --- | --- | --- | --- |
| no advisor (ef8fb8ee L573 → L578) | `[msg]` | 292,087 | 292,087 | 295,710 |
| single advisor (ef8fb8ee L1241 → L1247) | `[msg, adv, msg]` | 584,017 | 292,614 | 587,018 |
| no advisor (ef8fb8ee L1804 → L1812) | `[msg]` | 288,714 | 288,714 | 310,316 (+22k from next user prompt + nested CLAUDE.md injections) |
| single advisor (ef8fb8ee L2043 → L2050) | `[msg, adv, msg]` | 347,336 | 174,095 | 348,880 |
| single advisor (b951a768 L125 → L131) | `[msg, adv, msg]` | 289,917 | 143,750 | 294,675 |

Implementation: `internal/provider/claude/parse_stream.go` reads the
top-level fields directly into `assistantUsage` and emits one
`EventTokenUsage` per `message_delta`. No iteration extraction is
needed; the iterations array is informational only and useful for
diagnostics (e.g., separating advisor cost from parent cost).

History: an earlier iteration of the parser extracted
`iterations[-1].(type=message)` based on the May 22 spike under the
mistaken assumption that the 2× ratio on advisor turns was an
overcount. That fix (`1c1f9467`) was reverted after the production
`compactMetadata.preTokens` correlation made it clear the top-level
sum is the value Claude itself counts. The May 22 spike was on a
trivial prompt and didn't include a `compactMetadata` anchor; reading
the table above as an overcount instead of a real cumulative was the
specific mistake.

#### Other rules

Do not update the parent chat meter from Agent/Task side signals:
`system.task_notification.usage`, `user.tool_use_result.usage`, or any
assistant/stream event carrying `parent_tool_use_id`. Those belong to
the subagent's private context/cost accounting.

#### `get_context_usage` (verified 2.1.219)

`get_context_usage` is the canonical `/context` breakdown. The CLI
routes the slash command and this control subtype through one
`collectContextData` path, so the numbers are identical to what
`/context` prints. It returns `totalTokens`, `maxTokens`,
`rawMaxTokens`, `percentage`, `model`, `categories[]`, `gridRows[]`,
per-item drilldowns (`memoryFiles`, `mcpTools`, `agents`,
`slashCommands`, `skills`, `messageBreakdown`), the autocompact state
(`autocompactSource`, `autoCompactThreshold`, `isAutoCompactEnabled`),
and `apiUsage`. Use it when exact category parity is needed
(`totalTokens` matches top-level on non-advisor turns; advisor parity
is still pending an explicit capture); otherwise the passive
`message_delta.usage` top-level is enough for the live meter.

Three properties matter to any consumer:

- **It consumes no turn and makes no API call.** The stream-json input
  loop handles it out of band, so it answers on a session that has
  never received a user message and is safe to issue mid-turn.
- **Deferred categories are listed but NOT counted.** A row with
  `isDeferred:true` (unloaded tool definitions) is excluded from
  `totalTokens`. Summing every row overcounts by the deferred total;
  the non-deferred rows sum to exactly `rawMaxTokens`, with
  `Free space` as the remainder term.
- **`apiUsage` is `null` before the process's first API call**, so it is
  absent on exactly the fresh-session case. It carries the same
  quantity `message_delta.usage` already supplies.

⚠ **Version tolerance.** `autocompactSource` and `messageBreakdown`'s
`redirectedContextTokens` / `unattributedTokens` are newer than the
2.1.88 SDK schema; `deferredBuiltinTools`, `systemTools`, and
`systemPromptSections` are optional and were absent on the 2.1.219
capture. Category NAMES are not an enum, so decode them as data.

**AO handling.** On-demand only, and never persisted (Core Principle 2:
the reading describes the provider process right now). The session
method is `Session.GetContextUsage` /
`ParseContextUsage` (`internal/provider/claude/context_usage.go`),
surfaced through the `GetThreadContextUsage` binding and the
`ContextBreakdown.svelte` expansion inside the context meter's popover;
a thread with no live Claude session gets a typed "not available"
answer rather than a synthesized one. AO decodes only
`totalTokens` / `maxTokens` / `rawMaxTokens` / `percentage` / `model` /
`categories[]`. `gridRows` is a terminal-UI artifact, the drilldowns
are already summarised by their category row, and the per-category
`color` is a CLI theme token.

Captured references:
`internal/provider/wirecaptures/claude/context_usage_control_20260803.summary.json`
(2.1.219: the control_response shape, the deferred-exclusion
arithmetic, and the version drift above),
`internal/provider/wirecaptures/claude/context_usage_spike_20260429.summary.json`
(Bash + Agent subagent, single iteration on message_delta),
`internal/provider/wirecaptures/claude/advisor_context_usage_20260522.summary.json`
(control / single advisor / double advisor: wire shape only, no
ground-truth anchor), and
`internal/provider/wirecaptures/claude/advisor_pretokens_correlation_20260523.summary.json`
(authoritative: five production compactions correlating top-level
against `compactMetadata.preTokens`).

Other captured usage-adjacent signals worth preserving for future UI:

| Signal | Future use | Context-meter rule |
| --- | --- | --- |
| `assistant.message.usage` | Fallback if partial `message_delta` events are unavailable; useful for showing per-response usage once an assistant envelope arrives. | Top-level fields. On headless it carries no `iterations[]`, so it's a single-call snapshot scoped to the assistant frame. Prefer `message_delta` because assistant envelopes can be earlier snapshots. |
| `stream_event.event.type == "message_start"` `message.usage` | Early API-response usage snapshot, useful for diagnostics or "request started" telemetry. | Do not treat as settled context usage. |
| `stream_event.event.type == "message_delta"` `usage` | Best passive live/settled context signal. | Read top-level (`input_tokens + cache_creation_input_tokens + cache_read_input_tokens`), excluding `output_tokens`. The cumulative sum across iterations is what auto-compact uses. |
| `result.usage.iterations[]` | Per-call breakdown for the closing envelope. Useful for replay diagnostics or splitting advisor cost from parent cost. | Do not drive the live meter from `result`; the trailing message_delta already pushed the right value. |
| `result.usage` (flat) | Per-turn, PARENT-ONLY API-call accounting that excludes Task-subagent (sidechain) tokens (verified: `subagent_usage_inclusion_20260703.ndjson`, flat in=42/cc=22168 vs modelUsage in=52/cc=35397). Accounting fallback only, when `modelUsage` is absent (claudetui synthesized results). | Same shape as message_delta top-level, and both correlate with `compactMetadata.preTokens`. We drive the meter from the live stream, not the closing envelope. |
| `result.modelUsage` | THE turn-accounting source: per-model tokens + CLI-computed `costUSD`, subagent-inclusive. ⚠ SESSION-CUMULATIVE across turns within one process, like `total_cost_usd` (verified: `multiturn_cost_cumulative_20260703.ndjson`, in=10→20→30, cost monotonic). Per-turn truth is the delta between consecutive snapshots; `parse_result.go`/`usage_accounting.go` own that subtraction. `contextWindow` is a useful max-window hint. | Token totals are spend/accounting; meter is driven from the live stream. |
| `result.modelUsage[advisor_model]` | Advisor's own per-call usage (separate model run, separate context window). | Subagent-style private accounting; never updates the parent meter. |
| `usage.iterations[type=advisor_message].model` | The model that ran each advisor call, one entry per call in call order. It is the only per-call advisor model record: the advisor is configured separately (`advisorModel`) and routinely differs from the parent's `message.model`. Headless carries it on the closing `message_delta`, after the `server_tool_use` envelopes (verified 2.1.284: `testdata/advisor_redacted_2_1_284.ndjson`); claudetui's assembled envelope carries it too. `advisorMessageState` (`parse_assistant.go`) pairs calls with models and stamps `advisor_model`. | Informational; never feeds the meter. |
| `system.task_notification.usage` | Subagent/background-task progress or row-level token display. | Subagent-private accounting; do not update parent meter. |
| `user.tool_use_result.usage` and `tool_use_result.totalTokens` | Completed Agent/Task details and subagent cost display. | Subagent-private accounting; do not update parent meter. |
| `control_response` for `get_context_usage` | Canonical `/context` parity: exact `totalTokens`, `maxTokens`, category breakdown, and `apiUsage`. SHIPPED as the meter popover's "Show exact breakdown" expansion (`GetThreadContextUsage` → `ContextBreakdown.svelte`). It is user-initiated, live-session-only, never cached or polled. | Use `totalTokens` directly when actively requested. It does NOT drive the always-on meter: that stays on the passive `message_delta.usage` top-level, which costs nothing and updates every delta. |
| `system.compact_boundary` `compactMetadata.preTokens` | The CLI's own measurement of context at auto-compact time. | Read-only ground truth for validating the meter; correlates with message_delta top-level within 1-2%. Do not drive the meter from this: it only fires at compaction. |
| `context_management.applied_edits` | Potential future compaction/context-edit visualization; observed as empty in this spike. | Bookkeeping only. |

### ⚠ No `assistant_message_id` on this envelope

The `result` envelope **does not carry** the final assistant message's
id. Track it from the last `assistant` envelope's `message.id` seen
in-stream; the final text content is mirrored into `result.result` as
a convenience string only.

---

## `system/init`

**Fires**: before each model invocation the CLI starts on new input: a
turn for a stdin message or command, a wake on a background-task
notification, and each new input it acts on while it withholds `result`
behind a running `local_agent` (§`result`). A continuation of the same
invocation after a parent `end_turn` (a ToolSearch or ExitPlanMode
resume) has none. Also on model switch.

```json
{"type": "system", "subtype": "init",
 "cwd": "/private/tmp/...",
 "session_id": "ef86676d-...",
 "model": "claude-sonnet-4-6",
 "tools": ["Task", "Bash", "Edit", ...],
 "mcp_servers": [{"name": "playwright", "status": "connected"}],
 "permissionMode": "bypassPermissions",
 "slash_commands": [...],
 "claude_code_version": "2.1.112",
 "output_style": "daily-driver",
 "apiKeySource": "none",
 "fast_mode_state": "on",
 "mcp_server_errors": [{"name": "broken", "error": "invalid config: ..."}],
 "capabilities": ["interrupt_receipt_v1", "msg_lifecycle_v1"]}
```

Emits `EventInit`; what it opens in AO is
[turn-lifecycle.md §Turns the provider starts](../architecture/turn-lifecycle.md#turns-the-provider-starts).
Parser extracts model id for usage pricing, and the
optional fast-mode pair (same shape and same version caveat as on
`result`, described in
[§fast_mode_state](#fast_mode_state--fast_mode_disabled_reason-verified-21219)).
`system/init` is the only fast-mode report a thread gets before its first
turn ends, and the one that reflects a fresh session's spawn flags after
a resume.

### `mcp_server_errors` (2.1.237)

`mcp_servers[]` lists the servers the CLI ACCEPTED. A server whose config
entry it REFUSED is absent from that array entirely, which makes it
indistinguishable from a server that was never configured, so 2.1.237
added a second array naming the rejects with the CLI's own explanation:

```json
"mcp_server_errors": [{"name": "broken", "error": "invalid config: ..."}]
```

Both arrays are optional and the two never name the same server, so a
consumer can iterate both without a collision check. `error` is
provider-authored prose: bound it before it reaches user-facing state.
AO projects both onto the unified MCP status
(`claude/mcpstatus.go` → `internal/mcpstatus`), and every entry it
derives from this array carries a non-empty `Error`.

### `capabilities`

An array of opaque feature tokens the running build advertises
(`interrupt_receipt_v1`, `interrupt_cancel_queued_v1`, `msg_lifecycle_v1`,
`queued_notifications`). Two rules: prefer a token to CLI-version parsing
when one exists for the behaviour, and treat ABSENCE as no statement
rather than as a denial. 2.1.237's stream-json engine under-reports what
it actually implements. `system/init` is re-emitted before every turn, so
anything hung off it must be idempotent.

## `system/status` (verified 2.1.219)

**Fires**: on session-status transitions. Two families share the channel:

- `status:"requesting"`: per-API-request noise, emitted constantly
  during normal turns. Dropped by the parser; nothing may route on it.
- `status:"compacting"`: a compaction (manual `/compact` AND
  auto-compact; both route through the CLI's shared
  `compactConversation`) has started. The window then runs in near-total
wire silence (observed 108–184s across 17 production auto-compacts)
  and closes with a `status:null` frame carrying `compact_result`:

```json
{"type":"system","subtype":"status","status":"compacting",
 "session_id":"...","uuid":"..."}
{"type":"system","subtype":"status","status":null,
 "compact_result":"success","session_id":"...","uuid":"..."}
{"type":"system","subtype":"status","status":null,
 "compact_result":"failed",
 "compact_error":"API Error: Request was aborted.","session_id":"...","uuid":"..."}
```

On success the `system/compact_boundary` follows ~20ms after the close
frame; on failure/cancel no boundary follows. Auto-compact runs
MID-TURN (tool loop → compacting → silence → close → boundary → summary
user row → turn continues, with no `system/init` in the auto path). The
30s re-emit of the open frame is remote-session-only
(`isSessionActivityTrackingActive`); locally exactly one open frame
fires. Parser (`parseStatusEvent` in `parse_system.go`) maps
`compacting` → `EventCompactionStatus` Active and `compact_result` →
the inactive close (carrying the error string); `requesting` and
unknown statuses are dropped. Triage projects the window onto
`provider:compacting` (see `internal/triage/compaction_status.go`).

### Permission mode reports (2.1.300 bundle, not live-captured)

A third family reports every change of the session's permission mode,
whoever made it:

```json
{"type":"system","subtype":"status","status":null,
 "permissionMode":"default","uuid":"...","session_id":"..."}
```

The headless loop installs the reporter on the session state's
`onPermissionModeChanged`, which the app-state subscriber calls whenever
`toolPermissionContext.mode` changes. A `set_permission_mode` from the
client produces one too, written around its ack (the state update and the
ack share one updater, so the report can follow the ack). `system/init`
also carries `permissionMode`, but restates the startup resolution, which
for a spawn without `--permission-mode` includes the user's
`permissions.defaultMode`. Leaving plan (ExitPlanMode) can likewise land on
that `defaultMode`.

Since 2.1.299 the CLI changes mode on its own in one case AO must follow:
`set_model` to a model without auto mode, on a session running `auto`,
moves the session to `default` (logged `auto mode disabled: model X does
not support auto mode`) and reports it before the `set_model` ack. The
support check (`iD`) refuses auto for the 4.6 generation and older and for
every Haiku but 5.5. A later `set_permission_mode` `auto` on such a model
is refused with `auto mode unavailable for this model` and
`error_code:"auto_mode_model"`. In plan the switch changes nothing and
reports nothing: plan keeps auto as the mode to return to, so the refusal
is what leaving plan for auto meets. A process started with
`--permission-mode auto` on such a model goes through the startup gate,
and the bundle suggests it starts on `default`; only its `system/init`
would say so.

The parser emits `EventPermissionModeChanged` for every status report. The
session (`internal/provider/claude/permission_mode.go`) drops a report that
matches a `set_permission_mode` in flight or the mode it already runs, and
adopts only `default` while its base is `auto`, as both its current and
base mode, forwarding it. Any other report only updates the mode the
session believes the CLI runs, so the next turn restores the base. The
same drop is taken from a refused `auto` (`auto_mode_model`) and from an
init that says `default` while the session runs auto. The app
(`internal/app/app_claude_permission_mode.go`) moves the thread's runtime
mode to `approval-required` without a restart and posts a warning notice
naming the model. A later switch to a model whose remembered settings carry
Auto restores it with a notice of its own.

## SessionStart hooks (verified 2.1.283)

Spike 2026-10-18, claude 2.1.283 in print mode with Agent Overflow's
stream-json flags; limits read from the same version's bundle. Agent
Overflow uses a SessionStart and a UserPromptSubmit hook to deliver a
session's memory ([memory](../specs/memory.md#delivery)).

Hooks in the inline `--settings` JSON (the flag settings layer) merge
with the user's own and run beside them:

```json
{"hooks": {"SessionStart": [{"matcher": "startup|compact|clear",
  "hooks": [{"type": "command", "command": "...", "timeout": 60}]}]}}
```

- Sources: `startup`, `resume`, `clear`, `compact`, `fork`. A process
  started with `--resume` runs `resume`, and with `--fork-session` too,
  `fork` (read from the bundle).
- Each command runs through `/bin/sh -c` (Node's `spawn` with
  `shell: true`; Git Bash on Windows), with the hook input JSON on
  stdin.
- A fresh process runs its start's hooks before its first
  `system/init`. A compaction runs its hooks before its
  `system/compact_boundary`. A process started with `--resume` runs its
  `resume` or `fork` hooks while it loads the conversation, and awaits
  them before its first `system/init` (read from the bundle).
- At a resume or a fork, a hook's context whose text a SessionStart
  attachment of the loaded transcript already holds is left out of the
  model's context; its `hook_response` is written all the same (read
  from the bundle).
- Each run writes `system/hook_started` (`hook_id`, `hook_name`
  `SessionStart:<source>`, `hook_event` `SessionStart`, `uuid`,
  `session_id`) and then `system/hook_response`, which adds `output`
  (stdout then stderr), `stdout`, `stderr`, `exit_code` and `outcome`
  (`success` for exit 0, else `error`).
- Stdout that starts with `{` is read as hook JSON, and
  `hookSpecificOutput.additionalContext` is the context; other stdout
  is plain-text context.
- A context longer than 10,000 characters (JavaScript string length,
  UTF-16 units) is written to disk and replaced by its first 2,000
  characters and the file's path (read from the bundle). The limit is
  each hook's: several handlers of one group each have their own
  (2.1.325).
- `disableAllHooks` in the user's settings turns every hook off.
- An interactive session (claude-tui) writes no `hook_response`. A
  run's contexts reach the next main model request as one
  `<system-reminder>` block: `SessionStart hook additional context: `,
  with no source, then the contexts joined by newlines (2.1.261 to
  2.1.283, read from the bundle). The transcript keeps every earlier
  run's block, so a request after a resume carries the start's block too.
- A print-mode process runs its start's hooks before it answers any
  control request (2.1.88 awaits them inside its resume load; on 2.1.325
  a 5 s hook delays the first answer by 5 s); its first `system/init`
  comes with its first input
  ([§Start outcome](#start-outcome-before-the-first-input)). A print-mode
  resume adds its hooks' messages to the loaded conversation in memory,
  not to the transcript (read from the bundle).
- Each run also writes `attachment` rows to the session JSONL: a
  `hook_success` per hook (`hookName` `SessionStart:<source>`) and one
  `hook_additional_context` holding the contexts. They stay in the
  transcript, so a resume that runs the hooks adds a second set beside
  the start's until a compaction rebuilds the context.

UserPromptSubmit hooks take no matcher and run, from the same layers,
for each prompt the process takes: a stdin message, a queued one
included, before it reaches the model; a subagent's prompt runs none.
The input adds `prompt` to `session_id`, `cwd` and `hook_event_name`. A
run writes `system/hook_started` and `system/hook_response` with
`hook_event` `UserPromptSubmit`, and its context reaches the model with
the prompt; claude-tui's request carries it in a
`UserPromptSubmit hook additional context: ` block. Exit 2 blocks the
prompt; any other non-zero exit is a failed run that lets it through
(read from the bundle).

Agent Overflow registers its memory hook in groups of its own, timeout
60 (`claude.SessionStartHookGroup`, `claude.UserPromptSubmitHookGroup`;
claude-tui puts the same groups beside its relay), with one handler per
part of the delivery: SessionStart with the matcher
`startup|compact|clear`, so a resume runs none, and UserPromptSubmit
with each part's prompt command, which prints nothing when nothing
changed and never exits 2. Each SessionStart context carries its
delivery time under its part's heading
(`provider.SessionStartHook.Stamp`). The headless parser counts a
`hook_response` with exit code 0 whose context opens with a part's
heading as that part's delivery, and checks at `system/init` for a fresh
start and at its `compact_boundary` for a compaction that every part
arrived; a miss forgets the thread's records of what its
sessions were shown, so the next prompt delivers the whole memory
(`parse_session_start.go`). A failed UserPromptSubmit `hook_response` is
the hook's when its stderr opens with `__memory-context:`, and is a
non-fatal error row. claude-tui's gateway reads the first main model
request after the start or `PostCompact`: in the
`SessionStart hook additional context: ` blocks, read from the last, each
part's context runs from its heading to its ending, and counts only when
its stamp's time is not before that start or compaction
(`claudetui/session_start.go`). A claude-tui session closed before that
request forgets the records.

## MCP tool call order (verified 2.1.335)

An MCP `tools/call` names its tool call in `params._meta`
(`claudecode/toolUseId`,
`internal/provider/wirecaptures/claude/mcp_tool_call_meta_20261211.ndjson`).
The CLI writes the stdout frames that name that id before it sends the
request, measured on one clock:

| Caller | Frame | Before the request |
| --- | --- | --- |
| Main agent | `stream_event` `content_block_start` | 95 to 286 ms |
| Main agent | whole `assistant` message | 5 to 17 ms |
| Foreground subagent | whole `assistant` message with `parent_tool_use_id` | 13 ms |
| Background subagent | whole `assistant` message with `parent_tool_use_id` | 6 ms |

A subagent writes no partial-stream frames. The whole `assistant`
message is the frame that writes the call's tool row, and its
`parent_tool_use_id` says whether the main agent made the call. The
frame and the request reach the app on separate channels, so the request
can arrive first; a `thread_post` or `thread_quiet` waits until the app
has handled that frame (`triage.Router.admitPostsOutputLocked`), and when
the row was written, the post sorts below it. A frame that arrives after the
request still wakes the call; the risk is a provider that withholds the
frame until the tool result, and then the call waits until the turn or
the session ends, and the log line `never placed output call` names it.

## Stop hook (verified 2.1.335)

Captured on Linux, claude 2.1.335 in print mode with Agent Overflow's
stream-json flags, synthetic prompts. Agent Overflow uses a Stop hook as
a posts session's turn-end check (`internal/postshook`).

A Stop group in the inline `--settings` JSON takes no matcher; its
timeout is in seconds. A Stop group with a matcher was not captured.

```json
{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "...", "timeout": 3}]}]}}
```

- Input on stdin: `session_id`, `transcript_path`, `cwd`, `prompt_id`,
  `permission_mode`, `effort`, `hook_event_name` (`Stop`),
  `stop_hook_active`, `last_assistant_message`, `background_tasks` and
  `session_crons`. `stop_hook_active` is true on the run that follows a
  block. `prompt_id` changes with each invocation: a message, or a wake
  after a background task.
- A subagent's end runs SubagentStop, not Stop. Its input adds
  `agent_id`, `agent_type` and `agent_transcript_path`; `agent_id` names
  the subagent or in-process teammate a hook fires in (public hooks
  reference, code.claude.com/docs/en/hooks; not captured). The check lets
  an input that is not `Stop`, or names an `agent_id`, end
  (`claude.TurnEndCaller`).
- The hook runs 23 to 32 ms after the main agent's `message_delta`
  `end_turn` and before `result`. A block continues the same turn, and
  the hook runs again at its next end with `stop_hook_active` true. One
  `result` covers the invocation, continuation included. With a
  background agent running, the hook still runs and `result` follows
  the allow while the agent runs.
- `background_tasks` lists the work in flight, running or pending, that
  wakes the session when it ends, `[]` when none; each entry has `id`,
  `type` (`shell`, `subagent`, `monitor`, `workflow` or another task
  kind), `status` and `description` (the 2.1.335 bundle's Stop input
  schema; not captured). `session_crons` lists the session's scheduled
  wakes. The check reads a `subagent` entry as the main agent pausing for
  a background agent and lets that end happen without a reminder; no
  other entry or cron is a pause (`claude.TurnEndCaller`).
- Exit 0 with `{"decision":"block","reason":"<text>"}` on stdout blocks;
  exit 0 with no output allows; exit 2 blocks with stderr as the
  feedback, `Stop hook feedback:\n[<command>]: <text>\n`. Exit 1 lets
  the turn end with a `stop-hook-error` notification and no feedback
  frame. A run past its timeout lets the turn end about the timeout
  after the end, with no notification. Exit 0 with invalid JSON was not
  captured.
- A block writes a feedback frame and then a notification, even when
  the block succeeds; an allow writes no frame:

  ```json
  {"type":"user","message":{"role":"user","content":[{"type":"text","text":"Stop hook feedback:\n<text>"}]},"parent_tool_use_id":null,"isSynthetic":true}
  {"type":"system","subtype":"notification","key":"stop-hook-error","text":"stop hook problem · ctrl+o to see","priority":"immediate"}
  ```

- Whether an interrupt runs the hook was not captured.

The parser renders neither frame: a top-level user frame is not a
message (`parseUser`), and `system/notification` is skipped
(`TestATurnEndBlockRendersNothing`). Agent Overflow registers its check
as a group of its own, timeout 60 (`postshook.TimeoutSeconds`),
beside the SessionStart hook's groups (`inlineSettingsHooksForCLI`).

## Auto memory and additional directories (verified 2.1.283)

Source read in the decompiled 2.1.88 tree; each point checked in the
installed 2.1.283 bundle's strings, whose module exports name
`isAutoMemoryEnabled`. No spike. Agent Overflow relies on these for its
Claude memory setting and its writable memory folders
([memory](../specs/memory.md#settings)).

### Auto memory switch

`isAutoMemoryEnabled` (`src/memdir/paths.ts`) decides, first match
wins:

1. Off while the session has memory paused, in safe mode
   (`CLAUDE_CODE_SAFE_MODE`, `--safe-mode`) or in a restricted session
   (2.1.283; the bundle names the gate without the pause
   `isAutoMemoryEnabledIgnoringPause`).
2. `CLAUDE_CODE_DISABLE_AUTO_MEMORY` as `process.env` holds it: `1`,
   `true`, `yes` or `on` turns it off, and `0`, `false`, `no` or `off`
   turns it on, whatever the settings say.
3. Off under `--bare` (`CLAUDE_CODE_SIMPLE`), in a remote session
   without `CLAUDE_CODE_REMOTE_MEMORY_DIR`, and (2.1.283) for a main
   loop model the server excludes.
4. `autoMemoryEnabled` of the merged settings; on when no layer sets it.

Settings merge the user, project, local, flag and policy layers in that
order, each overriding the earlier ones (`loadSettingsFromDisk`,
`src/utils/settings/settings.ts`). Inline JSON passed to `--settings` is
written to a temporary file and read as the flag layer
(`loadSettingsFromFlag`, `src/main.tsx`). So `autoMemoryEnabled: false`
there outranks the user, project and local settings files, and policy
settings outrank it.

The spawn environment does not fix the variable. At startup the CLI
assigns onto `process.env` the `env` of `~/.claude.json`, then of the
user and flag settings, then of policy settings, and once the workspace
is trusted the `env` of every layer in merge order
(`applySafeConfigEnvironmentVariables` and
`applyConfigEnvironmentVariables`, `src/utils/managedEnv.ts`). In 2.1.283
only a desktop or `byoc` host keeps its spawn keys from this. A settings
`env` entry for `CLAUDE_CODE_DISABLE_AUTO_MEMORY` therefore replaces the
value the process was spawned with; the flag layer's own `env` entry
outranks the user, project and local layers' and yields only to policy.

### Additional directories

`permissions.additionalDirectories` of any settings layer, `--settings`
included, and `--add-dir` both become working directories: each is
validated and added by the same `addDirectories` permission update
(`src/utils/permissions/permissionSetup.ts`), so file tools and
permission checks treat them alike, and the sandbox's write allowlist
holds both. The layers' arrays join. A directory that does not exist is
skipped without a warning. In 2.1.283 the directories of a project or
local settings file count only once the workspace's trust is persisted;
the flag layer's always count.

Only directories passed with `--add-dir` or added during the session
join the list the CLI loads project configuration from
(`setAdditionalDirectoriesForClaudeMd`, `src/main.tsx`): each
directory's `.claude/skills` (`src/skills/loadSkillsDir.ts`), the
`enabledPlugins` and `extraKnownMarketplaces` of its
`.claude/settings.json` and `.claude/settings.local.json`
(`src/utils/plugins/addDirPluginSettings.ts`), and, when
`CLAUDE_CODE_ADDITIONAL_DIRECTORIES_CLAUDE_MD` is truthy, its
`CLAUDE.md`, `.claude/CLAUDE.md` and (2.1.283) `.claude/rules`
(`src/utils/claudemd.ts`). A directory granted only by
`permissions.additionalDirectories` loads none of them.

## `system` model-fallback family

Four subtypes, one shape, one meaning each: the model the user asked for
is not the model this request ran on. Three of them are NOTICES (the turn
continues on `fallback_model`) and one is an ERROR (the turn produced
nothing). All four spell their fields snake_case ON THE WIRE
(`fallback_model`, `original_model`, `api_refusal_category`, verified in
the 2.1.214 / 2.1.219 / 2.1.237 serializers) while the CLI's internal
object is camelCase; a reader that accepts only one spelling rejects every
real envelope from the other producer, so read both.

`fallback_model` is required on the three notices. Without it there is no
"now running as" to report.

| Subtype | Meaning | AO event |
|---|---|---|
| `model_refusal_fallback` | the API refused this request; retried elsewhere | `EventModelFallback` |
| `model_fallback` | the model was unavailable or blocked (`trigger`: `model_not_found`, `permission_denied`, `model_blocked`, …) | `EventModelFallback` |
| `model_consent_fallback` | a credits/consent choice moved the session | `EventModelFallback` |
| `model_refusal_no_fallback` | refused with NO fallback route, so the turn is dead | `EventError` |

`meta.kind` is the discriminator; the three notices are one event kind
because the user-visible consequence is identical and only the cause
differs.

### Row identity

`request_id` names the API REQUEST, not the notice, and one request can
produce more than one member of this family (a consent move and a refusal
fallback for the same request). AO's row id is therefore
`model-fallback:<subtype>:<request_id>`. Triage upserts on the item id,
so a subtype-less id would render two real events as one.

### `model_refusal_fallback`

**Fires**: when Fable's safety classifier refuses a request and Claude Code
retries it on Opus. The envelope is non-fatal: the turn continues on the
fallback model.

```json
{"type":"system","subtype":"model_refusal_fallback",
 "content":"Fable 5's safeguards flagged this message. ... Switched to Opus 4.8.",
 "trigger":"refusal","originalModel":"claude-fable-5",
 "fallbackModel":"claude-opus-4-8","apiRefusalCategory":"cyber",
 "apiRefusalExplanation":null,
 "refusedUserMessageUuid":"...","requestId":"req_..."}
```

The CLI also records an assistant snapshot for the same request whose sole
content block is `{"type":"fallback","from":...,"to":...}`. Treat the
system envelope as authoritative because it carries the user-facing reason,
classifier category, and refused-message identity. Emit `EventModelFallback`,
persist one warning notification, and project `fallbackModel` as live
session state. Do not overwrite `threads.model`: that is the user's requested
model and a later session may try it again. `GetThreadLiveState` hydrates the
effective model after a frontend refresh; session cleanup clears it.

### `model_consent_fallback`

**Fires**: when a credits/consent choice moves the session onto another
model. The user (or the CLI's stored default) answered a "you are out of
X, continue on Y?" prompt.

```json
{"type":"system","subtype":"model_consent_fallback",
 "content":"Continuing on Opus 4.8.",
 "choice":"continue_on_fallback",
 "original_model":"claude-fable-5","fallback_model":"claude-opus-4-8",
 "persisted_as_default":true,"request_id":"req_..."}
```

Two fields of its own. `choice` is which consent option was taken.
`persisted_as_default` answers whether the move was WRITTEN BACK as the
account default or applies to this session only. AO records it only when
true, because `false` is what the composed sentence already says.

### `model_refusal_no_fallback`

**Fires**: when a refusal has no fallback route. This is the one member
whose turn produces NOTHING, so it is an ERROR, not a notice.

```json
{"type":"system","subtype":"model_refusal_no_fallback",
 "content":"Fable 5's safeguards flagged this message and no fallback model is available.",
 "original_model":"claude-fable-5","api_refusal_category":"cyber",
 "refused_user_message_uuid":"...","request_id":"req_..."}
```

It carries no `fallback_model`, because there is none. AO emits `EventError` and
deliberately gives the meta NO top-level `fatal` bool and NO top-level
`error` string: those are how triage recognises a dead PROCESS and an SDK
error enum respectively, and only the TURN died here.

---

## `system/session_writes_lost`

**Fires**: at most once, as the CLI exits with status 0 after the last
result, when it could not save transcript lines, `~/.claude.json`
changes, or both, because the disk was full or over quota (2.1.317+;
schema read from the 2.1.321 bundle). A run that exits 1 reports this
only on stderr.

```json
{"type":"system","subtype":"session_writes_lost","error_code":"ENOSPC",
 "lost":["transcript","global_config"],"transcript_session_ids":["..."],
 "uuid":"...","session_id":"..."}
```

`error_code` is `ENOSPC` (disk full) or `EDQUOT` (quota used up); when
both kinds of write failed for different reasons it is the transcript's.
`lost` is never empty. `transcript_session_ids` is present only when
`transcript` is listed and names the sessions that lost lines, which after
`/clear` can be an earlier session. Both enums are documented as open.

AO keeps only an error text naming what was lost and why, plus a line
saying resuming may miss part of the conversation when a transcript lost
lines. An unknown code is named in the text; an unknown `lost` value reads
as "other session data". The code, list and session ids are not stored.

The envelope's usual cause of exit is AO closing the session, after which
triage drops the thread's wire events, so the parser emits no event. The
session holds the first text it saw (`Session.TakeLostWritesError`), and
the app puts it on the thread as one error row once the process has ended:
`closeProviderSession` after Close returns, and `unregisterSession` after a
self-exit's final `disconnected` status. The text is handed out once, so a
session that reaches both paths reports it once.

---

## Permission notices (`permission_denied`, `permission_retry`)

Two `system` subtypes that report a permission OUTCOME rather than asking
for one. Neither is an interactive request. The ask, when there is one,
rides `control_request/can_use_tool`.

**Live-wire only.** 2.1.237's two persistence paths BOTH drop these
envelopes (one returns `{type:"ignored"}`, the other a bare `continue`),
so neither ever appears in a session transcript. A resumed, imported, or
forked thread has no record of them and NOTHING may be inferred from their
absence.

### `permission_denied`

**Fires**: where the CLI auto-denies a tool call BEFORE it could ask (the
pre-ask gate). Without this envelope the timeline would show a tool that
silently never ran.

```json
{"type":"system","subtype":"permission_denied",
 "tool_name":"Bash","tool_use_id":"toolu_...",
 "decision_reason":"Bash command not in the allowed list",
 "decision_reason_type":"rule",
 "message":"Claude requested permissions to use Bash, but you haven't granted it yet.",
 "agent_id":"..."}
```

`decision_reason` is the deciding component's OWN sentence and is what to
display. The CLI's debug renderer prefers it over `message`.
`decision_reason_type` is the discriminator of the CLI's
`PermissionDecisionReason` union. The 2.1.237 set is `rule`, `mode`,
`subcommandResults`, `permissionPromptTool`, `hook`, `asyncAgent`,
`sandboxOverride`, `workingDir`, `safetyCheck`, `classifier`, `other`.
It is an OPEN SET: an unrecognised value must still compose a
sentence rather than drop the notice.

`workingDir` is the only workspace-boundary signal a denial carries, and
the distinction is load-bearing in the COPY: the CLI answers a boundary
refusal with `addDirectories` suggestions, never a `Bash(...)`-style tool
rule, so telling the user to add a permission rule would be advice that
fixes nothing. (`blocked_path` itself rides `can_use_tool`, not this
envelope.)

AO emits `EventNotification` with `meta.kind:"permission_denied"`, on the
model-fallback family's shape rather than a new event kind. Triage
attaches the notice to the tool call under the NAMESPACED row id
`permission-denied:<tool_use_id>` (the `tool_call` row's id is the bare
`tool_use_id`, so an un-namespaced id would collide) and annotates that
row with `Decision="declined"` plus a `permissionDenied` meta block. It
deliberately does NOT touch the row's Status: a row that has left
`statusRunning` makes `persistToolCallCompletion` drop the real
completion, so a denial must never pre-settle the row.

### `permission_retry`

**Fires**: from the interactive REPL's `onRetryDenials` dialog after a
permission-mode change. That dialog is its only 2.1.237 producer.

```json
{"type":"system","subtype":"permission_retry",
 "content":"Allowed Bash(npm test), Bash(npm run build)",
 "commands":["Bash(npm test)","Bash(npm run build)"],
 "level":"info","isMeta":false,"uuid":"...","session_id":"..."}
```

It carries NO `tool_use_id` and no attempt count: it reports by command
NAME. Parse it as a plain timeline notice with an optional bounded
`commands` list (`EventNotification`, `meta.kind:"permission_retry"`) and
do NOT build a tool correlation on it.

---

## `system/task_started`

**Fires**: for **every** Bash and Task invocation, backgrounded or
foreground. It's NOT a "backgrounded-only" signal.

```json
{"type": "system", "subtype": "task_started",
 "task_id": "bslbv9989",
 "tool_use_id": "toolu_015s9XtK1RXLBS1AtHF79Dyy",
 "description": "Background: sleep 4s then echo sentinel",
 "task_type": "local_bash"}
```

### `task_type` values (observed, open-ended)
- `"local_bash"`: Bash tool (backgrounded or foreground)
- `"local_agent"`: Task subagent tool
- `"background"`: generic (from SDK test fixture)

Don't branch on exact values; treat as a classification hint.

### `owned_by_subagent`

`owned_by_subagent: true` marks a task launched by a subagent rather
than the main agent (observed on 2.1.237; see §Background task
ownership). The envelope arrives on the main wire either way — and for
subagent-owned tasks it usually arrives BEFORE the owner's transcript
projection has persisted the launch row, which is why triage holds the
correlation rather than requiring the row to exist.

### Subagent extension

For `task_type: "local_agent"`, the envelope also carries:
- `prompt`: the subagent's initial prompt (non-SDK, observed on the wire)

### Wake shape

A third `task_started` shape, for `local_agent` only, is the CLI WAKING
a parked async agent (an agent that stopped while a backgrounded shell
it launched was still running; §E6b): same `task_id` as the launch,
`is_backgrounded:true`, `spawn_depth`, and a `prompt` holding the
shell's `<task-notification>` XML. Nothing rebinds; the lifecycle stays
on whichever tool_use it was last bound to (the launch, or a §E6
carrier). 2.1.261 sends it with NO `tool_use_id` (captured 2026-09-08);
2.1.280 names the tool_use the task is bound to (captured 2026-09-25).
The parser takes either as the wake: no `tool_use_id`, or the bound one
with a `<task-notification>` prompt. A re-announce of the bound tool_use
without one is not a wake. Neither records a transcript root.

### Parser action
The adapter emits a meta-update `EventToolStart` carrying
`task_id` in meta so triage can persist the
`task_id ↔ tool_use_id` mapping onto the existing `tool_call` row, which
is needed for reconnect correlation. A wake emits ONE
`EventUserText` (`parseTaskWakeEvent`), after that meta-update when it
names the bound tool_use: id
`user:subagent-wake:<waking shell tool_use_id>`, parent = the bound
tool_use, content = the notification `<summary>` text, meta
`subagent_wake_prompt` (never `subagent_resume_prompt`, which is the
§E6 round-cutting key). A wake for an unbound task, or one that names
a non-agent task type, is dropped.

---

## `system/task_updated`

**Fires**: when a task's status transitions, including terminal.
**Authoritative for**: `EventBackgroundTaskTerminal` (when status is
terminal).

⚠ This shape is **NOT modeled in the Python SDK**. It falls through
to the generic `SystemMessage(subtype, data)` path
(`message_parser.py:195-199`). Read `data["patch"]` yourself.

```json
{"type": "system", "subtype": "task_updated",
 "task_id": "bslbv9989",
 "patch": {
   "status": "completed",
   "end_time": 1776577311261
 }}
```

### Terminal `patch.status` values
`"completed"`, `"failed"`, `"killed"`. Map all three to terminal;
non-terminal statuses (`"pending"`, `"running"`) may appear in
intermediate patches and should be treated as no-ops.

### Optional `patch` fields
- `end_time` (ms epoch): completion timestamp
- `total_paused_ms`: total time the task was paused
- `is_backgrounded` (snake_case on wire): whether the task ran in
  background mode
- `error`: failure message when `status == "failed"`
- `description`: human-readable description, may change

### What `task_updated` does NOT carry

Fresh app-style spikes in `internal/provider/wirecaptures/claude/`
confirmed that terminal `task_updated` is only a lifecycle update for
ordinary background Bash tasks:

- successful background Bash: `patch.status="completed"`,
  `patch.end_time`, no `exitCode`, no `output`, no `output_file`
- failed background Bash: `patch.status="failed"`, `patch.end_time`,
  no exit code, no output text, no output file path
- `TaskOutput(block=true)` while the task is still running does NOT
  replace this signal; the observed order was `task_updated` first,
  then the TaskOutput `tool_result`

Use `task_updated` to decide that a background task reached terminal
state. Do not expect it to contain the command/subagent result body.

### `tool_use_id` resolution

The envelope **does not reliably carry `tool_use_id`**. Resolve it via
the per-parser `taskToolUses[task_id]` map populated from
`task_started`. On a fresh parser (reconnect), the map is empty; fall
back to `items.meta.task_id` lookup at the triage layer.

### Timing vs turn-complete

`task_updated` can arrive BEFORE, CONCURRENT WITH, or AFTER the
owning turn's `result` envelope. A backgrounded task that runs longer
than its launching turn will emit `task_updated` after `result`. See
[`turn-lifecycle.md`](../architecture/turn-lifecycle.md) for rules.

### Stash on `task_updated`: sibling on agent observation

For `patch.status` in `{completed, failed}`, triage stashes the
terminal in `pending_background_task_terminals` (PK
`(thread_id, task_id)`) and emits
`provider:background_task_state{state:"exited"}`. The chat-side
`tool_completion` sibling is **not** written here. It lands later
when the agent observes via `task_notification` or a TaskOutput
`tool_result` (the stash is drained at that point). This decouples
the tray ("process state: is it still running?") from the chat
("agent observation state: has the model seen it complete?"). See
[`turn-lifecycle.md §Tray decoupling`](../architecture/turn-lifecycle.md#tray-decoupling-process-state-vs-agent-observation-tray-a).

`patch.status="killed"` is the carve-out: no agent observation is
coming (the CLI killed the process — a user `stop_task`
control_request, a foreground agent exiting and taking its shells with
it, or session close; see §Background task ownership), so triage skips
the stash and writes the `tool_completion{status:"killed"}` sibling
immediately. When the launch row does not exist yet (a subagent-owned
shell killed before the transcript projection persisted its row), the
killed terminal is stashed instead so the late-arriving row can settle
against it.

---

## Background task ownership

Confirmed by live spikes against claude 2.1.237 (2026-08-31; the
months-old source mirror disagreed on the async case, the wire won):

- Every shell task has an OWNING agent (`task.agentId` in the CLI's
  registry). `system/task_started` marks subagent-owned shells with
  `owned_by_subagent: true`; the envelope still arrives on the MAIN
  wire regardless of the owner's nesting depth, typically before the
  owner's transcript projection has persisted the launch row (triage
  holds the correlation fields until the row lands —
  `pendingToolCorrelations`).
- A FOREGROUND (awaited) agent's exit kills its still-running shells
  (`killShellTasksForAgent` in the CLI's `runAgent` finally block).
  The orphaned shells' terminals — `task_updated{killed}` +
  `task_notification{stopped}` — are emitted on the main wire.
- An ASYNC (backgrounded) agent's stop does NOT kill its shells. They
  keep running (observed 125+s past the stop), their eventual
  terminals arrive on the main wire, and a tray row for such a shell
  showing "running" after its agent stopped is truthful. But the agent
  is not done either: the CLI PARKS it and WAKES it when the shell
  reports, and its stop is indistinguishable on the wire from a final
  stop (`task_updated{completed}` + `task_notification` fire at EVERY
  stop). See §E6b for the wake, the stop-of-a-parked-agent behaviors,
  and AO's park model. Confirmed on 2.1.261 (2026-09-08).
- A `control_request{interrupt}` kills EVERY running async agent,
  including one launched in an earlier turn whose turn already ended.
  Each gets `task_updated{killed}` + `task_notification{stopped}`
  within a few ms, BEFORE the interrupt's `control_response` (which
  carries `{"still_queued":[]}`); the turn's `result` then reports
  `subagent_stats.killed.system`. An agent's own background shells die
  with it (`task_updated{killed}` + `task_notification{stopped}`). The
  MAIN thread's own background Bash survives; when it finishes, the CLI
  starts a turn on its own (`system/init`, then a `result` with
  `origin.kind:"task-notification"`). A foreground Bash stopped by the
  interrupt gets only `task_notification{stopped}` with
  `output_file:""` and no `task_updated`. Verified on 2.1.280
  (2026-09-24, stream-json spike captures A: agent plus its shell plus
  a main-thread shell in the interrupted turn; B: agent from an earlier
  turn, foreground Bash in the interrupted one; D: an agent parked on
  its own shell in an earlier turn). A PARKED agent (§E6b) dies too and
  never wakes. It already sent `task_updated{completed}` +
  `task_notification` at its park; the interrupt sends a second
  `task_updated{killed}` with no notification, `background_tasks_changed`
  with `tasks:[]`, and `task_updated{killed}` +
  `task_notification{stopped}` for its owned shell, all within 3 ms and
  before the `control_response`. No wake `task_started` follows. The
  source mirror's "background agents should survive ESC"
  (`registerAsyncAgent`) does not hold for this path. Every kill frame
  precedes the ack, so a Stop of 100 agents with 3 shells each acks
  after 1,200 frames; AO's control-request timeout therefore counts
  silence from the CLI, not time since the request
  (`DefaultControlRequestTimeout`), under a 30 s ceiling on the
  whole wait (`DefaultControlRequestCeiling`). AO's Stop sends this
  interrupt (`interruptTurnAtIndex` in `internal/app/app_session.go`).
  While a running or parked agent is live, it refuses with
  `background_agents_running` until the caller confirms that agent by
  its transcript root; an agent launched after the question was asked
  is refused again (`internal/app/app_background_kill.go`).
- Session close kills every remaining shell and every async agent
  and, on a graceful stdin
  close, emits their killed terminals before exit. AO tears the thread
  down first, so those frames are dropped by design; the app-side
  settle (`SettleBackgroundLaunchesForSessionEnd`) writes the
  session_died siblings instead, on both intentional close and
  process death.
- A resumed session (`--resume`) does NOT revive background tasks —
  the shells died with the old process. Still-running launch rows from
  a previous session are provably orphans.

---

## `system/task_notification`

**Fires**: for every Bash/Task terminal (foreground AND background).
Fires even for trivial foreground commands with `output_file: ""`.

```json
{"type": "system", "subtype": "task_notification",
 "task_id": "bwh4ptwpo",
 "tool_use_id": "toolu_01NoZSorBGb7jSQMhNrs6qZj",
 "status": "completed",
 "output_file": "/private/tmp/ao-fixture/.../tasks/bwh4ptwpo.output",
 "summary": "Background command \"...\" completed (exit code 0)"}
```

### `status` values
`"completed"`, `"failed"`, `"stopped"` (per Python SDK
`TaskNotificationMessage`).

### ⚠ NOT a completion signal

Do not route `task_notification` through the task lifecycle.

**Rationale**: `task_updated` carries the authoritative task-terminal
signal (with richer `patch` content). `task_notification` is an
"attention signal" intended to nudge the next user turn's prompt with
a human-readable summary. Treating it as a completion source
introduces race conditions (dedupe against `task_updated`) and adds
state to the parser for no correctness benefit.

`task_notification` DOES carry useful notification material:

- `summary`: user-friendly completion text, often including exit code
- `output_file`: path to the full task output file
- `tool_use_id`: usually present inline

If the UI surfaces this, emit a distinct notification event/row. Do
not conflate it with `EventBackgroundTaskTerminal`, do not use it to
set completion state, and do not dedupe task lifecycle against it.

Fresh app-style spikes also showed that, when the CLI process stays
alive after the turn, `task_notification` can be followed by an
assistant message/result generated for the agent, e.g. "Background
task ... completed (exit code 0)." That follow-up text is agent-visible
conversation, not a replacement for the task lifecycle.

### Synthetic-XML delivery channel (concurrent-tool path)

When a backgrounded subagent (Task / Bash with `run_in_background:true`)
completes WHILE a concurrent foreground `tool_result` is in flight,
the CLI does NOT emit a structured `system/task_notification`
envelope for the backgrounded task. The completion observation is
delivered ONLY as inline XML inside the next `user{isReplay:true}`
envelope's content. `LocalShellTask.tsx:160-165` wraps the queued
attachment via `wrapCommandText('task-notification', ...)`:

```
A background agent completed a task:
<task-notification>
<task-id>...</task-id>
<tool-use-id>...</tool-use-id>
<status>completed</status>
<output-file>...</output-file>
<summary>...</summary>
</task-notification>
```

The 5s-subagent-alone scenario (no concurrent foreground tool) emits
the structured envelope as documented above and never the inline XML.
For a command the two channels are mutually exclusive in practice. An
agent's stop can arrive on both: the structured envelope first, then the
same XML on the `isReplay` echo (`origin:{kind:"task-notification"}`)
when the model consumes the queued notification at its next tool round.
For a parked stop that copy can arrive while the agent is still parked,
or after its shell reported but before the wake: the CLI wakes the agent
only once the main agent's turn ends (fixtures
`local_agent_parked_copy_20260925.ndjson`,
`local_agent_copy_before_wake_20260925.ndjson`). The copy's `<usage>`
matches the envelope's `usage` exactly, and every later stop reports a
longer `duration_ms` (it runs from the launch), so the usage names the
stop ([turn lifecycle](../architecture/turn-lifecycle.md#parking-an-async-agent-whose-owned-shell-outlives-its-stop)).

An agent's block (`enqueueAgentNotification`, 2.1.280) escapes every
child and adds sections after `<summary>`:

```
<summary>Agent "<description>" finished</summary>
<note>…</note>
<result>the agent's final report</result>
<usage><subagent_tokens>…</subagent_tokens><tool_uses>…</tool_uses><duration_ms>…</duration_ms></usage>
```

`<usage>` is the structured envelope's `usage`, with the agent's tokens
as `<subagent_tokens>` (`<total_tokens>` before 2.1.280). `<summary>` is
a status line, never the report: `finished`,
`failed: <error>`, `was stopped`, `was stopped by user`,
`was stopped by Claude`, `was stopped: <error>`, or
`stopped at its N-turn limit (…)`. The report is `<result>`, absent when
the agent produced none. The structured envelope carries the report as
its `summary`; the parser gives the XML path the same shape
(`TaskNotificationFields.EnvelopeSummary`). A stop the host makes (a
kill, a wind-down) sends the structured envelope with `status:"stopped"`
and the task's bare description as `summary`.

`internal/provider/claude/parse_user_replay.go` extracts the inner
fields out of the suppressed `isReplay` envelope before discarding it
and emits `EventBackgroundTaskNotification` with the same meta shape
the structured-envelope path produces, so triage's stash-drain ->
`tool_completion` sibling write runs in either case. Without this
parser fallback, the launch row stays `running` indefinitely. See
`internal/provider/claude/parse_user_replay.go` and its focused tests.

### Injected non-user content on the `isReplay` envelope (`<agent-message>`, …)

`task-notification` is not the only thing the CLI injects into user-role
content. Claude 2.1.x delivers a completed subagent's **final report**
into the PARENT conversation as a `queued_command` attachment, echoed on
the `user{isReplay:true}` envelope wrapped in
`<agent-message from="…">…</agent-message>` (confirmed in the 2.1.202
binary: the tag is `Uyr="agent-message"`, wrapped by the regexes
`^<agent-message[^>]*>\n` / `\n<\/agent-message>$`; it is NOT in the
local source copy). The 2.1.x binary defines several sibling injection
tags in the same table (`teammate-message`, `<channel source="…">`,
`cross-session-message`, `fork-boilerplate`) whose exact envelope shapes
are not yet spiked.

These are NOT user-authored. The canonical suppression set is
`sessionfork.InjectedUserContentWrappers` (one list, shared by the
live-wire parser `isClaudeInjectedReplayContent` and the fork-point
detector `hasInjectedUserContentTag`, so it can never drift). `agent-message`
is catalogued there and suppressed like `task-notification`/`system-reminder`.

Defense in depth: even an *uncatalogued* future wrapper can no longer
surface as a user message. Triage's `handleUserText` treats any top-level
`isReplay` echo that matches no pending send as provider-injected context
and persists it as a non-user `notification` row (`injected:wire:<uuid>`),
never a `user_text` bubble. Cataloguing a wrapper suppresses it entirely;
not cataloguing it makes it a visible-but-clearly-non-user row. Before
this, an uncatalogued `<agent-message>` shipped three subagent reports as
top-level `user:wire` user bubbles (incident 2026-07).

---

## `system/task_progress`

Per-subagent live progress, emitted after each of the agent's tool
rounds for `local_agent` tasks (never for a forked skill, §E9).
Captured 2.1.237, 2026-08-22:

```json
{"type":"system","subtype":"task_progress",
 "task_id":"a75a87231e749bff1","tool_use_id":"toolu_01LQR6...",
 "description":"Running Sleep for 40 seconds","subagent_type":"general-purpose",
 "usage":{"total_tokens":18227,"tool_uses":1,"duration_ms":2368},
 "last_tool_name":"Bash","uuid":"...","session_id":"..."}
```

Schema (bundle): `task_id`, optional `tool_use_id`, `description` (the
agent's CURRENT activity line, not the launch description), optional
`subagent_type`, `usage{total_tokens, tool_uses, duration_ms}`, optional
`last_tool_name`, optional `summary`. It is the one wire source of a
running agent's tool count / token spend / elapsed time, which is what
the compact agent card shows.

**AO emits `EventSubagentProgress`** (`parseTaskProgressEvent`). `ItemID`
is the LAUNCH tool_use (the envelope's own `tool_use_id` when present,
otherwise the parser's `task_id ↔ tool_use_id` binding), and
`ParentToolUseID` is that launch's own parent, so a depth-2 agent's tick
attributes to its parent card without a store lookup. The counters land
on `provider.SubagentProgressMeta` (`toolUses` / `totalTokens` /
`durationMs` / `activity` / `lastToolName` / `agentType` / `summary`),
which triage holds in memory per launch and persists only at the
launch's terminal. A tick is live UI state, never a timeline row.

Two rules the parser enforces:

- **An envelope carrying BOTH ids re-seeds the binding**, exactly as
  `task_started` and the §E5 ack do, so a parser that reconnected
  mid-agent can still resolve the later terminal. The CLI's own echo
  tracks its current binding (a §E6 resume rebinds `task_id` onto the
  resuming tool_use and the echoes follow), so the re-seed can never
  fight a rebind.
- **An unattributable tick is DROPPED with a log line**, never emitted
  with an empty `ItemID`. Progress routes by launch row id; a tick that
  names no launch has nothing to update.

Fixture:
[`task_progress_20260822.ndjson`](../internal/provider/wirecaptures/claude/task_progress_20260822.ndjson).

## `system/background_tasks_changed`

A LEVEL signal: the full set of live background tasks, emitted whenever
membership changes (start, completion, kill, a foreground task being
backgrounded). REPLACE semantics per the bundle's own description:
"swap your set for this payload rather than pairing edges, so a missed
bookend cannot wedge a stale running indicator". Ordering against the
`task_started` / `task_notification` edges for the same transition is
unspecified.

```json
{"type":"system","subtype":"background_tasks_changed",
 "tasks":[{"task_id":"b8tm4jomt","task_type":"local_bash","description":"Sleep for 40 seconds"}],
 "uuid":"...","session_id":"..."}
```

Foreground agents and forked skills are NOT in the set; async/backgrounded
agents and backgrounded Bash are.

**AO emits `EventBackgroundTasksChanged`**
(`parseBackgroundTasksChangedEvent`) with no payload. AO keeps no copy
of the set: the store's rows answer which tasks are live, and the tray's
rows move with the writes that record each task's launch and terminal.
Every envelope, whatever its `tasks` holds, says the set moved, and
triage forwards it as the `provider:background_tasks_changed` refetch
nudge.

Fixtures:
[`task_progress_20260822.ndjson`](../internal/provider/wirecaptures/claude/task_progress_20260822.ndjson)
(a nested backgrounded Bash moving the set to one member and back to
empty) and
[`background_tasks_control_20260822.ndjson`](../internal/provider/wirecaptures/claude/background_tasks_control_20260822.ndjson)
(a foreground agent entering the set).

---

## Outbound `user` message + client-supplied `uuid` (`--replay-user-messages`)

AO mints a uuidv4 at send time and sets it as the **top-level `uuid`** on
the outbound user envelope written to the CLI's stdin:

```json
{"type":"user","message":{"role":"user","content":[{"type":"text","text":"…"}]},"uuid":"<client-minted-uuidv4>"}
```

The CLI honors that id. This is the contract the revert / fork slice
relies on: AO can address a transcript entry by a uuid it knew *at send
time*, before any wire echo, so a fast send→escape revert takes the
UUID-keyed slice (`sessionfork.WriteForkFileForUserMessageUUID`) rather
than the synthetic-entry-sensitive ordinal walk. The app stamps the same
id onto the `user_text` row meta (`provider_item_id`) and the message
checkpoint (`ProviderUserMessageID`) before the optimistic persist.
See `internal/provider/claude/session.go` (`Send`) and `app_send.go`.

### ⚠ Verified behavior (claude 2.1.150, AO's exact flags): undocumented contract

Confirmed by isolated spike on 2026-05-27 against the installed binary
with the full base flag set (`--input-format stream-json --output-format
stream-json --verbose --permission-prompt-tool stdio
--include-partial-messages --replay-user-messages --thinking-display
summarized`), 3 turns in one persistent session:

- **Persisted verbatim.** The session JSONL
  (`~/.claude/projects/<proj>/<session_id>.jsonl`) gains a `type:"user"`
  entry whose `uuid` is *exactly* the value we sent, with no
  normalization and no reassignment.
- **Echoed verbatim.** The CLI echoes the message back on stdout as a
  `user` envelope with `isReplay:true` carrying the same top-level
  `uuid` (this is what `--replay-user-messages` adds; triage promotes it
  to `EventUserText` and folds in `parentUuid`, per
  `internal/triage/handle_user_text.go`).
- **`parentUuid` is CLI-assigned.** The client supplies only `uuid`; the
  CLI assigns `parentUuid` itself, threading the entry onto the transcript.

### ⚠ The echo of a turn-opening prompt is filtered (verified 2.1.284)

The echo is not unconditional. For a prompt that opens a turn, the CLI
echoes only what its replay filter (`Pae`) accepts, and the filter
rejects any user text that contains `<local-command-stdout>`,
`<local-command-stderr>`, `<bash-stdout>`, `<bash-stderr>`,
`<task-notification>` or `<tick>`, or starts with `<teammate-message `.
A user quoting one of those tags in a real prompt gets no echo. A prompt
drained into a running turn takes a different path and is echoed whatever
it says.

The transcript write is unconditional. With `--session-mirror` the
prompt's main-transcript entry arrives as a `transcript_mirror` frame
right after the turn's `system/init` and before its first output, under
the client-supplied `uuid`, with `promptSource:"sdk"`, the CLI-assigned
`parentUuid` and content byte-identical to the echo's. A drained prompt
has no user entry; the transcript records it as a `queued_command`
attachment carrying the uuid as `source_uuid`.

### A host-sent `!` record is read as a command the person ran (verified 2.1.321)

The TUI's `!` mode writes two user messages: `<bash-input>CMD</bash-input>`,
then `<bash-stdout>…</bash-stdout><bash-stderr>…</bash-stderr>`. On success
the merged output is in stdout with its trailing newline trimmed and stderr
is empty. On failure stdout is empty and stderr holds the merged output; no
exit code is recorded. Output is XML-escaped (`&lt;`, `&amp;`, `&gt;`) and
the command is not. `bashOutputMaxChars` defaults to 30000; past it the CLI
writes the output to a file and sends a preview with the path.

A stream-json host that sends one user message holding both tags gets the
same treatment as any prompt: it is written to the transcript under the
client `uuid`, the model answers it as output of a command the person ran,
and mid-turn it is drained into the running turn as a `queued_command`.
Because the text holds `<bash-stdout>`, a turn-opening send is subject to
the echo filter above, so its confirmation is the transcript mirror. Agent
Overflow's composer shell commands send this shape
(`internal/provider/claude/user_shell.go`) and add the exit code to stderr.
The CLI's internal `bash_command` stdin frame runs a command the model
never sees and is not used.

The TUI's two records are not prompts, so the fork-point walk
(`sessionfork.isRealUserPrompt`) skips them. The host's single record is
one: the walk recognizes it by `</bash-input>` followed directly by
`<bash-stdout>`, which the TUI never writes into one message.

Spike 2026-10-11 (haiku, AO's flag set), each case with its
`command_lifecycle` bracket:

| Case | Echo | Main-transcript user entry |
|---|---|---|
| Plain prompt, idle session | yes, at `message_start` | yes, ~0.2 s after init |
| Filtered prompt, idle session | none | yes |
| Filtered prompt, drained mid-turn | yes, at drain | none (`queued_command` attachment) |
| Filtered prompt, its turn interrupted | none | yes, before the interrupt |

AO confirms a send from whichever of the two names its uuid first: the
parser reports a main-transcript user entry under a uuid in the session's
issued ledger as a confirm-only `EventUserText`
(`provider.MetaUserTextTranscriptRecordedKey`, `recordedOwnPrompt`), and
triage consumes the pending send by identity only. The echo that follows
is a duplicate. The parser also never reclassifies an echo carrying an
issued uuid by its content, so a prompt quoting a balanced injected or
peer wrapper keeps its echo.

### Queued-message consumption: three flavors (claude 2.1.202 / 2.1.205 / 2.1.257)

A user envelope written to stdin **while a turn is running** honors the
client-supplied uuid in every case, but the CLI consumes it at one of
three points with **different transcript shapes**:

**At turn pickup** (spike 2026-07-09, 2.1.202: msg2 queued ~5 s into a
~20 s turn): the CLI holds the message until the running turn finishes,
then echoes it as `user{isReplay:true}` carrying the supplied uuid
**verbatim** and persists a real `type:"user"` JSONL entry under that
uuid, exactly like a direct send, just delayed.

**Mid-loop** (production transcripts, 2.1.205): the CLI's queue
processor drains the message into the RUNNING turn at the next API
iteration (query.ts:1547 in the local source copy). No `system/init`,
no new wire turn. The response continues on the same wire round, and
the transcript entry is NOT a user row:

```json
{"type":"attachment","uuid":"<CLI-minted>","parentUuid":"<prior entry>",
 "isSidechain":false,
 "attachment":{"type":"queued_command",
               "prompt":[{"type":"text","text":"<queued message>"}],
               "source_uuid":"<client-supplied uuid>",
               "commandMode":"prompt","timestamp":"…"}}
```

The client uuid survives only as `attachment.source_uuid`; the next
assistant entry parents to the attachment row's own uuid, so the row is
on the active branch. The stdout echo still carries the client uuid, so
AO's identity matching works the same in all three flavors. A mid-loop
drain of several messages yields one `queued_command` attachment per
message, each with its own `source_uuid`.

**Boundary drain of N ≥ 2 (verified in `src/cli/print.ts` ~:1934-2007,
2.1.257; trailing newline on merged-away blocks verified 2.1.336)**: when the CLI drains its command queue at a turn boundary and
finds N consecutive commands in prompt mode, it **merges them into ONE**
`type:"user"` JSONL entry. Its `message.content` is the flat
concatenation of every command's content blocks (string contents are
newline-joined; from 2.1.336, merged-away members' text blocks carry a
trailing `"\n"`), and the entry carries only the **LAST** command's uuid.
The other N-1 uuids are echoed on stdout as `user{isReplay:true}`
envelopes and are **never written to the session file**. `command_lifecycle`
`started`/`completed` still fire for every uuid, so acks are no guide to
how many transcript entries exist. To every ordinal walk and every
UUID-keyed slice the merged entry is **one** user prompt.

**The two stdout echoes have different shapes, and that is what makes a
merge detectable.** Both are `user{isReplay:true}`:

| | merged-away member (N-1 of them) | survivor (the last uuid) |
|---|---|---|
| when | at drain time, **before** `command_lifecycle` `started` | later, from `QueryEngine` (`messagesToAck` ~:735-750) |
| `uuid` | that member's own | the **last** member's |
| `message.content` | that member's **own** blocks | **every** member's blocks concatenated, in queue order |
| `timestamp` | absent | present |
| JSONL entry | none | this one |

A merged-away echo is byte-indistinguishable from an ordinary ack. The
**survivor's** echo is the discriminator: it carries strictly more blocks
than the client sent under that uuid, and the extra leading blocks equal
the content the client sent for the earlier message(s), in order.

Verified live 2026-09-16 on 2.1.257 (haiku, AO's flag set): with A and B
written 400 ms apart during a tool-free streaming turn, the merged-away
echo for A landed ~1 ms after that turn's `result`, before either
`command_lifecycle` `started`; the merged turn then emitted its own
`system/init`, and the survivor echo for B (both blocks, with a
`timestamp`) followed it. The session file held one `type:"user"` entry
under B's uuid with A's block first. `TestProviderSmokeClaudeCrossDrainMergeFold`
(`internal/app/providersmoke_merge_test.go`, part of `make provider-smoke`)
drives the same shape through AO's flush queue and asserts the fold and a
revert anchored on the survivor.

Consequences:

- A client that writes N envelopes at a boundary gets N-1 uuids that
  exist only on stdout. Rows stamped with those ids can never be sliced
  at: `sessionfork` returns `ErrMessageNotFound`, and an ordinal walk
  counts the merged entry once and so lands a turn (or more) too far
  back.
- AO therefore does the merge itself: a flush drain that hands the
  dispatcher N ≥ 2 items for a headless Claude session sends **one**
  stdin envelope with one uuid and records **one** `user_text` row
  carrying every member's text and send id (`app_flush_queue.go`
  `dispatchFlushGroup`, `app_flush_dispatch_join.go`). One AO message per
  transcript entry is what makes revert exact.
- A merge AO could not see coming — message A drained at one AO drain, B
  at a later one, and the CLI had not consumed A before its boundary
  drain — is folded when the survivor's echo arrives. Triage registers
  each flush send's outbound block sequence as a per-block digest, and on
  an echo whose block list is longer than expected and **ends** with the
  expected blocks it decomposes the leading blocks into the preceding
  flush sends' digests. An exact decomposition folds the rows into the
  survivor (`internal/triage/claude_merge_fold.go`); anything else is
  logged and left alone. One AO row per transcript entry holds in both
  directions, so the revert refusal below is never reached by a merge.
- Codex is unaffected (each queued item is its own `turn/steer` item),
  and so is claude-tui: its REPL queue processor drains a batch into one
  turn but keeps each command as its own user message with its own uuid
  (`src/utils/queueProcessor.ts`, `executeUserInput`).
- AO's flush-queue dispatch mints a uuid per outbound message exactly
  like a direct send, and triage's pending-send matching
  (`consumeMatchingPendingSend`) keys on it. No order-based fallback is
  needed for Claude.
- The echo can arrive an arbitrarily long time after the stdin write
  (the whole remaining turn), so any Claude-injected `user{isReplay}`
  envelope landing in that window (e.g. an `<agent-message>` subagent
  report) interleaves with pending queued sends. Identity matching,
  not FIFO position, is what keeps those from mispairing.
- The revert / fork slice must anchor on EITHER shape:
  `sessionfork.entryForUserMessageUUIDInTranscript` prefers the
  real user entry and falls back to the `queued_command` attachment's
  `source_uuid`. A user-uuid-only matcher silently misses every
  mid-loop-consumed queued message (`ErrMessageNotFound` → refused
  slice, since the ordinal walk cannot be trusted for a stamped id).
- Mid-turn slices resume cleanly: spike 2026-07-15 (2.1.205) resumed a
  session JSONL truncated immediately after a `tool_result` entry with
  full prior context retained. That is the contract behind reverting to a
  queued message that shares its turn with a running prompt.

### Timing: the fast send→escape race window

Same spike, each value measured from the stdin write of the envelope:

| Turn | user entry on disk | first assistant token | `result` |
|---|---|---|---|
| 0 (cold, and also creates the session file) | ~1856 ms | ~3415 ms | ~3702 ms |
| 1 (warm) | ~98 ms | ~1449 ms | ~1537 ms |
| 2 (warm) | ~102 ms | ~1468 ms | ~2711 ms |

The user entry lands on disk **before the first assistant token in every
case**: ~100 ms in steady state, up to ~1.9 s on the cold first turn
that also creates the session file. So the window in which AO has stamped
the uuid on its own rows but the CLI has not yet written it to the JSONL
is ~100 ms and closes *before the user sees the turn begin responding*.
A revert firing inside that sliver fails safe: the UUID-keyed slice
returns `ErrMessageNotFound`, and because the transcript ends before the
anchor's turn, `writeClaudeSessionSlice` clones the full transcript and
restores the composer draft. A stamped uuid that is missing while the
transcript continues PAST that turn names no transcript entry (a Claude
queue merge AO could not fold), and the slice refuses rather than guessing
an ordinal. See `app_conversation_rollback_claude.go`
(`writeClaudeSessionSlice`).

### Drift

This is an **undocumented binary contract** pinned to the observed CLI
version. If a future CLI stops honoring the supplied `uuid` (or starts
canonicalizing / reassigning it), revert-by-uuid fails loudly (the slice
refuses an id the transcript lacks rather than guessing an ordinal), and
pending-send identity matching degrades loudly too: the
echo matches no expected id, triage logs the mismatch and persists it as
an injected-context notification instead of confirming the send (the
queued-message overlay would then stay visible, a loud failure, not a
mispair). Re-spike per [`spike-policy.md`](spike-policy.md) before
assuming it still holds; `claude/session.go` rejects non-canonical input
up front so the row, checkpoint, envelope, and echoed JSONL `uuid` stay
byte-identical.

---

## `command_lifecycle`: stdin message delivery acks (verified 2.1.219)

**Fires**: for **every** user message written to the CLI's stdin, direct
sends included, not just mid-turn ones. Spiked 2026-08-02 on claude
2.1.219 with AO's exact flag set.

```json
{"type":"command_lifecycle","command_uuid":"<client-minted uuid>","state":"queued"}
```

`command_uuid` is the **client-minted top-level `uuid`** AO put on the
outbound envelope (see
[§Outbound user message](#outbound-user-message--client-supplied-uuid---replay-user-messages)),
so the ack correlates with no ordering assumptions.

| `state` | Meaning |
|---|---|
| `queued` | The CLI accepted the envelope and holds it. Written immediately on stdin write, before the message reaches the model. |
| `started` | The message reached the model. |
| `completed` | The turn the message drove has finished. |
| `cancelled` | Before `started`: removed from the queue and never delivered. After `started`: consumed into a turn that was aborted (an interrupt) or failed hard. |
| `discarded` | 2.1.224+: the session ended with the message still queued. |

The terminal meaning of `cancelled` comes from the 2.1.284 schema text and
was observed live: an interrupted turn's own prompt went `started`, then
the interrupt's `control_response`, the `error_during_execution` result
and `cancelled`, in that order. AO sends neither `cancel_queued` nor
`cancel_async_message`, so every `cancelled` it has observed follows
`started`; triage still handles one that does not (below).

### Why this is better than the `isReplay` echo

AO's existing confirmation for a queued send is the `user{isReplay:true}`
echo, which can arrive an arbitrarily long time after the stdin write,
across the whole remaining turn (documented above under
[§Queued-message consumption](#queued-message-consumption-three-flavors-claude-21202--21205--21257)).
The lifecycle frames are prompt and explicit. They do NOT replace the
transcript record or the echo, which confirm the message entered context
and stamp `provider_item_id` on the row. The acks answer the different
question of what is happening to a message that is still pending. One
exception: a terminal state settles a send that is still pending
(`settleTerminalSend`). After `started` it proves consumption, so triage
confirms the send and logs the drift. Without `started` the CLI retired the
message unrun, so it goes back to the composer: at once after `cancelled`
(`provider:queue_restored`, reason `not_delivered`), and with the session-end
queue restore after `discarded`
([user-message-ordering.md](../architecture/user-message-ordering.md#confirmation)).

### Reading the delivery flavour off the ordering

A user message written to stdin mid-turn is **never dropped**. Default
handling is a queue at priority `"next"`:

- During a turn that still has tool iterations, the CLI's queue processor
  drains it **mid-turn** (between a tool result and the next API round)
  and the running turn visibly changes course: one `result`, no second
  `system/init`.
- During pure text streaming with no further tool iterations, it degrades
  to running as the **next** turn after the current one completes.

`started` **before** the running turn's `result` ⇒ delivered mid-turn.
`started` **after** ⇒ it ran as a new turn. AO classifies this in triage
by comparing the wire round open when the `queued` ack landed against the
one open at `started` (`internal/triage/command_lifecycle.go`), because
the enqueue-time round is not recoverable after the fact.
A thread request's settlement is bound to the turn its message was
delivered into, read off the first of its `started` and its confirmation:
the turn open then, or, for a held message whose `started` precedes its
own `system/init`, the next turn to open. A message dispatched with no turn
running reserved its own turn, and a delivery for it inside another
message's round waits for that turn, which its echo opens when no init
does (`internal/triage/send_delivery.go`). On 2.1.284 the echo of a
mid-loop drain precedes its `started` (next section), so the echo is that
first signal. A confirmation that arrives with no turn open, for a
message a turn start took and ran, is delivered into that turn; a turn
that took a message whose `queued` ack is on record before its `started`
raced it and did not run it (`ranInTakingTurn`). A message whose turn
never echoes it is bound to the turn that took it when that turn's end is
read (`Router.PendingSendTurn`).

### Frame order per consumption path (verified 2.1.284)

Spike 2026-10-15, claude 2.1.284 (Sonnet), AO's flag set, three runs per
case; the order was identical in every run. Each fixture is run 1 under
`internal/provider/wirecaptures/claude/`;
`queued_delivery_orders_20261015.summary.json` has every run's order with
timings. Writes are the client's stdin writes; `queued` acks are left out.

| Case | Fixture | Order |
|---|---|---|
| M written during a cascade round's foreground Bash, drained mid-loop | `queued_midloop_after_cascade_20261015.ndjson` | turn 0 `result`, `task_notification`, cascade `system/init`, write M, `tool_result`, echo M, `started` M, `completed` M, `result` |
| A from idle; B written right after `started` A, drained mid-loop into A's round | `queued_deferred_pair_midloop_20261015.ndjson` | write A, `started` A, write B, `system/init`, echo A, `tool_result`, echo B, `started` B, `completed` B, `result`, `completed` A |
| A and B written 400 ms apart during a tool-free turn | `queued_boundary_merge_20261015.ndjson` | `result`, echo A (own block, no `timestamp`), `started` A, `started` B, `system/init`, echo B (both blocks, `timestamp`), `result`, `completed` A, `completed` B |
| The same, written during a tool-free cascade round after turn 0's `result` | `queued_boundary_merge_after_cascade_20261015.ndjson` | cascade `result`, echo A (no `timestamp`), `started` A, `started` B, `system/init`, echo B (both blocks), `result`, `completed` A, `completed` B |
| A and B in one stdin write at an idle session | `queued_idle_pair_split_20261015.ndjson` | `started` A, `system/init`, echo A, `result`, `completed` A, `started` B, `system/init`, echo B, `result`, `completed` B |

- A mid-loop drain writes the echo first and `started` 1 to 5 ms after it,
  with nothing between: `query.ts` yields the `queued_command` attachment
  (which the echo replays) and only then calls
  `notifyCommandLifecycle(uuid, 'started')`. This holds for a message AO
  wrote into a running turn and for one it dispatched as deferred.
- A boundary pickup (`print.ts` `drainCommandQueue`) writes every
  merged-away echo, then `started` for every member, then `system/init`,
  then the survivor's echo.
- Every turn the boundary drain opens has exactly one `system/init`. The
  2.1.284 bundle's `submitMessage` yields init once per `ask()`; the only
  condition (`orphanedPermission.initFirst` or `handedOffTurn`) moves it
  before input processing and never drops it. A boundary merge without an
  init does not occur on 2.1.284.
- A task-notification cascade round opens with its own `system/init` and
  no stdout echo for the notification (the replay filter drops
  `<task-notification>`). A message written during it drains mid-loop when
  the round still runs tools and is held to its boundary otherwise.
- Messages written together at an idle session never merge: the CLI
  dequeues the first as it is enqueued, and the second waits for a turn of
  its own.
- The round-opening message's `completed` follows the round's `result`; a
  mid-loop drained message's `completed` precedes it.

What these orders mean for the delivery code in
`internal/triage/send_delivery.go`, each checked by a replay of its
fixture through the parser and router (`send_delivery_capture_test.go`,
`TestReplayQueued<Fixture>20261015`):

- A mid-loop drain is delivered by its echo, which opens the message's own
  turn (`openQueuedEchoTurn`) when the message was deferred; its `started`
  finds the delivery already reported. Deferred pair.
- A message flushed while the turn a task notification woke the CLI for
  runs is delivered into that turn, as into any running turn. Midloop
  after cascade.
- `deliveryFloor` decides the boundary merge of deferred members: `started`
  B arrives while the turn A's merged-away echo opened is still open, and
  the floor holds B for its own turn. No capture holds it: the unit tests
  of the order below do.
- A turn start releases deliveries a `started` left waiting: the members of
  a merge after a running turn, the held second of an idle pair. Boundary
  merge, merge after cascade, idle pair split.
- Merge-fold rebind (`SendDelivery.Rebind`) moves A from the turn its
  merged-away echo opened to the survivor's, with the init before the
  survivor's echo. No capture holds it
  (`TestAMergeFoldedMemberEchoedIntoATurnOfItsOwnMovesToTheSurvivorsTurn`).

Two orders triage handles were not observed on 2.1.284. If a later CLI
writes one of them, these tests already cover it:

| Order not observed | Covering tests |
|---|---|
| `started` before the echo on a mid-loop drain | triage `TestSendDeliveryStartedBeforeAMidLoopEchoIsTheTurnTheEchoOpens`, `TestSendDeliveryOfASecondDeferredSendIsItsOwnTurn`, `TestSendDeliveryOfThreeDeferredSendsWaitsForEachOwnTurn`, `TestSendDeliveryOfADeferredSendBehindAPersonsMessageIsItsOwnTurn`; app `TestARequestDrainedIntoASelfWokenTurnSettlesWithThatTurn`, `TestASecondDeferredRequestSettlesWithItsOwnTurn` |
| A boundary merge with no `system/init` before the survivor's echo | triage `TestAMergeFoldedMemberEchoedIntoATurnOfItsOwnMovesToTheSurvivorsTurn/no_init`; app `TestAMergeFoldedRequestEchoedIntoATurnOfItsOwnSettlesWithTheSurvivor/no_init` |

### ⚠ The `priority` field is known and deliberately unused

The queue honours a `priority` on the outbound envelope, and
`priority:"now"` would force immediate mid-turn delivery rather than
"next drain point". **AO does not send any `priority` field.** Hard
steer is a separate, on-hold scope decision, not an oversight. Documented
here so the next reader does not re-derive it, and so adding it stays a
deliberate act. The same drift caveat as the client-supplied `uuid`
applies: this is an undocumented binary contract, spike before relying on
it.

### Version tolerance

Older CLIs emit no `command_lifecycle` frames at all. Absence must never
strand UI state: AO's queue events alone drive the pending overlay, the
`isReplay` echo remains the confirmation signal, and every lifecycle
detail is purely additive labelling. AO also drops any frame whose
`state` it does not recognise rather than forwarding an unhandled value.

### AO handling

`parse_command_lifecycle.go` → `EventCommandLifecycle` → triage
`handleCommandLifecycle`, which resolves the AO row id from the
pending-send registry and emits `provider:command_lifecycle`. Live UI
state, plus the terminal settlement above. The correlation is registered at
`queued` and survives the wire echo popping the pending-send FIFO, so
both arrival orders resolve.

### A `command_uuid` the client never minted (verified 2.1.237, 2.1.284)

Every `command_uuid` above is one AO stamped on an outbound envelope,
except for turns the CLI starts itself, and that is the whole tell for a
turn this app did not ask for. Two producers mint their own uuid: a
peer's accepted `SendMessage` (below) and a scheduled turn, a
`CronCreate` job's fire or a `ScheduleWakeup` wake (§E11). When
cross-session messaging is on and a peer's `SendMessage` is accepted,
the CLI mints its own uuid for the user row it injects and opens the
bracket with it:

```
command_lifecycle{state:"started", command_uuid:"<CLI-minted>"}
system/init                       <- the turn re-emits init
user{isReplay:true,isSynthetic:true,uuid:"<the same uuid>",origin:{kind:"peer",...}}
assistant …
result
command_lifecycle{state:"completed", command_uuid:"<CLI-minted>"}
```

`started` precedes even the `system/init`, so the bracket is the FIRST
observable of a foreign turn, and it does not say which producer
started it. AO keeps a ledger of the uuids it issued
(`internal/provider/claude/session_peer.go`); for a uuid the ledger
positively lacks, the bracket's frames carry `Meta.origin` only once the
turn's own user row names the cause under the same uuid: the peer echo
above (`peer-session`) or the scheduled mirror row (`scheduled`, §E11).
`started` therefore carries none, and the terminal frame carries the
proven origin. The classifier fails SAFE: an unknown session or an
overflowed ledger reads as ours, because labelling the user's own message
"from another Claude session" is the transcript lying about who asked for
what. The user rows, not the bracket, are what the timeline renders.

Observed states for a peer turn are `started` and `completed` only. No
`queued` and no `discarded` were seen for one in any spike run
(2026-08-21, /tmp/spike-xsession). A refused or held delivery produces
NOTHING on the receiver's stdout at all, not even a lifecycle frame, so
"a peer message expired" has no wire form to render.

---

## Cross-session messaging (harbor kite, 2.1.224+ / verified 2.1.237)

One Claude session on a host can discover (`ListAgents`) and address
(`SendMessage`) another. The pieces, all spike-verified against 2.1.237
under AO's own flag set:

**Gate.** The feature is behind a GrowthBook experiment with exactly one
environment override, `CLAUDE_CODE_HARBOR_KITE`, parsed as a boolean, so
`"0"` and `""` are off. With the gate open the session binds a unix
socket at `(XDG_RUNTIME_DIR || CLAUDE_CODE_TMPDIR || tmpdir)/cc-socks/<pid>.sock`
and `system/init` carries `messaging_socket_path`, with `ListAgents`
joining `tools[]` (`SendMessage` is present either way). Without the gate
the CLI logs "cross-session messaging gate off" and binds nothing, which
no settings key can undo. A hidden `--messaging-socket-path <path>` flag
overrides the socket location.

**Discovery** is keyed on a SHARED `CLAUDE_CONFIG_DIR`: the registry is
`<CLAUDE_CONFIG_DIR>/sessions/<pid>.json` plus a keyfile, deleted on
exit. AO's Claude sessions CLEAR that variable (the command line's
clears), so they land in the user's own `~/.claude` and can see, and
be seen by, sessions the user ran in a terminal.

**Name.** The peer-visible name comes from `--name` / `-n` at spawn or
`CLAUDE_CODE_SESSION_NAME`; the default is the cwd BASENAME, which would
name every AO thread of one project identically. The CLI's normalizer is
`trim` → collapse each run of `\p{Cc}\p{Cf}\u2028\u2029` to one space →
drop residual `\x00-\x1f\x7f-\x9f` → truncate to 200 CODE POINTS →
`trim` (mirrored by `claude.SanitizePeerSessionName`). Two rename paths
exist and only one moves the registry: the `rename_session` control
request changes the TITLE only, while `/rename <name>` sent as an
ordinary stdin user message moves the registered name. `/rename` is a
LOCAL command (`result` comes back `num_turns: 0` with cost unmoved, no
request reaches the model), so a live rename is free.

**Inbound policy** is the `crossSessionInbound` key in the `--settings`
block: `accept` / `hold` / `refuse`.

| Value | Behavior |
|---|---|
| `accept` | Delivered as a turn. The only value that produces anything on stdout. |
| `hold` | Parks awaiting approval with NO expiry timer; settled "expired" only at shutdown. Nothing on stdout. |
| `refuse` | Dropped silently. The SENDER still gets `success: true`. |
| absent | MODE PARITY, not "off". A sender asserting no permission-mode class holds with cause `no-mode-asserted`, which DOES arm `CLAUDE_CODE_USER_DIALOG_TIMEOUT_MS` (default 5m) and then drops the message. Mode attestation is behind a second flag, `tengu_harbor_kite_mode_emit`, with no environment override. |

Agent Overflow therefore never writes `hold` and never leaves the key
unset AT ALL. A headless session has no approval surface, so `hold` and
parity's hold both silently discard, and parity's DELIVERING outcome is
worse: `tengu_harbor_kite` can bind the inbox remotely for a user who
never enabled the feature in AO, and with `tengu_harbor_kite_mode_emit`
also live a class-matching peer would auto-deliver a turn into that
thread. Neither flag is something AO controls, and the environment
override cannot express "off" (it is checked for truthiness and falls
through to the flag when unset), so a disabled session spawns with an
explicit `"crossSessionInbound":"refuse"`.

**Delivery shape.** Because AO always spawns with
`--replay-user-messages`, the message itself reaches stdout. No
transcript read is needed:

```json
{"type":"user","isReplay":true,"isSynthetic":true,
 "uuid":"<== the bracket's command_uuid>",
 "message":{"role":"user","content":"Another Claude session sent a message:\n<cross-session-message from=\"uds:/tmp/cc-socks/3896836.sock\" from-name=\"BETA\">\nPEER PAYLOAD from BETA\n</cross-session-message>\n\n…"},
 "origin":{"kind":"peer","from":"uds:/tmp/cc-socks/3896836.sock",
           "verifiedPeerPid":3896836,"msg_id":"…","name":"BETA",
           "body":"PEER PAYLOAD from BETA"}}
```

The structured `origin` object is the better source, because it carries the
peer's registered NAME, which the wrapper's `from` (a socket path) does
not. The wrapper parse is the fallback for CLIs that predate it.
`origin.kind` is checked rather than assumed: `origin` is a general
envelope slot.

**`SendMessage` input** accepts `to` / `message` and echoes the CLI's own
canonical `recipient` / `content` alongside them.

**AO handling.** `parse_user_replay.go` lifts the message and flags it
`cross_session_message` / `cross_session_from` /
`cross_session_from_name` / `origin: "peer-session"`; triage
(`handle_user_text.go`) persists it as a `user_text` row under
`user:peer:<uuid>` rather than as injected context, because the
provenance is positively known. The wrapper stays in
`InjectedUserContentWrappers` for the fork-point detector, and the live
path deliberately branches on it BEFORE the wrapper suppression: the
peer's text is real conversation content.

### `SendMessage` ack (verified 2.1.257)

The `tool_result` block for a `SendMessage` is **never `is_error`**, and
its text is the CLI's `message`. The verdict is in the sibling
`tool_use_result`:

```json
{"success": false,
 "message": "No agent named \"A\".",
 "display": "No agent named \"A\" in this session. Use the agent's id, or /agents to list them."}
{"success": true,
 "message": "Message queued for delivery to ab487a02304913d06 at its next tool round.",
 "pin": {"id": "ab487a02304913d06", "name": "Frontend transitive suppression fix", "ref": "ab487a02304913d06"}}
```

- `success` is the only verdict. A refused send (no such agent, an
  ambiguous name, an agent the user stopped, no socket for a peer)
  arrives as an ordinary `is_error:false` result with `success:false`.
- `display`, when present, is the line the CLI's own TUI prints under
  the call; `message` is the terse form. `display` wins for rendering.
- `pin.id` names the agent the recipient RESOLVED to. It is present for
  a live agent of this session (queued for its next tool round) and
  for the resume forms; a peer session or the main agent carries no
  pin. `resumedAgentId` is the §E6 resume's spelling of the same id.
- **Queued IS delivered.** A queued message is handed to the agent as a
  hidden `agent_pending_messages` system-reminder attachment at its next
  tool round: it appears on no stdout envelope and in no sidechain
  transcript, so there is no pickup receipt to wait for. AO does not
  invent one.

**AO handling.** `claude.DecodeSendMessageAck` reads the three fields;
`triage.ApplySendMessageAck` (live completion and session import alike)
flips the row to errored on `success:false`, persists the reply line as
`meta.send_reply`, and resolves `pin.id` (or `input.to` when no pin)
against this thread's launches to stamp `meta.recipient_description`,
so the card reads "To <agent's description>" plus the CLI's own line,
red when refused. Fixture:
[`send_message_ack_20260904.ndjson`](../internal/provider/wirecaptures/claude/send_message_ack_20260904.ndjson).


---

## `user` message: `tool_result` blocks

`user`-type envelopes echo `tool_result` blocks keyed by the original
`tool_use_id`. Three distinct shapes.

### ⚠ Universal rule: always emit `EventToolComplete` for `tool_use_id`

Every `tool_result` on the wire must emit exactly one
`EventToolComplete` keyed by its own `tool_use_id`. This is the
universal **tool lifecycle invariant** (see
[`invariants.md`](../architecture/invariants.md)). Task-related
enrichments (below) layer on top. They do NOT replace the completion.

### E1: Standard inline tool (Read, Grep, etc.)

```json
{"type": "user",
 "message": {
   "role": "user",
   "content": [{
     "type": "tool_result",
     "tool_use_id": "toolu_01LCMPzpxsdsVULRDTztqNn4",
     "content": "1\tBGDONE-BASH\n2\t"
   }]
 },
 "parent_tool_use_id": null,
 "tool_use_result": {
   "type": "text",
   "file": {
     "filePath": "/.../bslbv9989.output",
     "content": "BGDONE-BASH\n",
     "numLines": 2, "startLine": 1, "totalLines": 2
   }
 }}
```

- `content` is `str | list[{type: "text", text} | {type: "image", ...}] | None`.
- `is_error: true` signals tool failure; absence means not an error.
- `tool_use_result` is an optional top-level sibling with richer
  structured data. Per-tool shape (Bash: `exit_code/stdout/stderr`,
  Edit: `filePath/oldString/newString/structuredPatch`). Can arrive as
  single object, object keyed by tool_use_id, or array. See
  `indexToolUseResults` in `parse_user.go` (see the function defined
  at line 382+).

### E2: Backgrounded Bash placeholder

**Fires ~instantly** once a Bash command starts running in the
background.

```json
{"type": "user",
 "message": {
   "role": "user",
   "content": [{
     "tool_use_id": "toolu_015s9XtK1RXLBS1AtHF79Dyy",
     "type": "tool_result",
     "content": "Command running in background with ID: bslbv9989. Output is being written to: /.../bslbv9989.output",
     "is_error": false
   }]
 },
 "tool_use_result": {
   "stdout": "", "stderr": "",
   "interrupted": false, "isImage": false,
   "noOutputExpected": false,
   "backgroundTaskId": "bslbv9989"
 }}
```

**Marker: `tool_use_result.backgroundTaskId` present.** This is the
authoritative signal and is set for ALL THREE ways a command ends up
backgrounded. Do NOT key off `input.run_in_background` alone:

1. **Explicit**: the tool_use input carried `run_in_background: true`.
   (The example above.)
2. **Timeout auto-background**: the CLI moves a *foreground* command to
   the background once it exceeds its Bash timeout. The tool_use input
   carries NO `run_in_background` flag (observed input keys: just
   `{command, description}`), so the launch-time hint is absent and
   `backgroundTaskId` is the only signal. The sibling additionally
   carries `"assistantAutoBackgrounded": false`. Captured 2026-06-20 from
   a real session (thread `d920dc89`, command `make check`). A subagent's
   moved command acks on the sidechain with no `tool_use_result`; see
   §E2b.
3. **Assistant-initiated**: the model backgrounds a running command
   mid-execution. The sibling's `assistantAutoBackgrounded` boolean is the
   field that distinguishes this trigger (captured = `false` in the timeout
   case above; the `true` variant is inferred from the field name, not yet
   captured). Either way `backgroundTaskId` is still present, so the parser
   needs no per-trigger branch.

`backgroundTaskId` equals the `task_id` carried by the
`system/task_started` + `system/task_updated` lifecycle, so the terminal
that writes the sibling `tool_completion` row is unaffected by which
trigger fired.

**Parser behavior**: DOES emit `EventToolComplete` for the tool's
own id (universal invariant), with `is_background: true` whenever the
marker is present (see `toolResultBackgrounded` in `parse_user.go`).
Per agent-overflow spec, triage keeps the `tool_call` row at
`status='running'` for backgrounded tools. The sibling
`tool_completion` row comes later via the task lifecycle. See
[`turn-lifecycle.md`](../architecture/turn-lifecycle.md).

The ack TEXT is the wire's one launch-time statement of the task's
output file: every wording ends in `Output is being written to:
<tasks dir>/<task_id>.output.` while the structured sibling carries only
`backgroundTaskId`. The parser reads the path up to that basename
(`sessionimport.BackgroundAckOutputFile`) into the completion's
`output_file` meta, and triage stamps it on the launch row when it keeps
the launch running, so the tray can follow the file before any
`task_notification` names it. A Monitor launch names no file; the tail
reads it off the task's newest notification row at watch time, and the
launch row is never rewritten.


**The launch flag is a hint, never a verdict.** A `run_in_background:
true` launch can be REFUSED: a PreToolUse hook deny, or "Permission to
use Bash has been denied because Claude Code is running in don't ask
mode", both answer with an ordinary `tool_result` (`is_error: true`, no
`backgroundTaskId`, and no `system/task_started` ever follows). Three
days of wire logs (2026-08-30 to 2026-09-02): 97 flagged launches, 91
started a task, 6 were refused; error results ∩ `task_started` = 0. The
parser therefore classifies from the RESULT (`backgroundTaskId`, or the
§E2b ack text), and triage settles a flagged launch whose completion
carries no marker in place, clearing the flag (`tool_lifecycle.go`).
Before 2026-09-02 the flag alone sufficed, and a refused launch stood in
the background tray as "running" with no task id to stop it by, blocking
the session reaper and the flush queue for the life of the thread.

### E2b: Sidechain Bash ack (text only)

A backgrounded Bash launched by a SUBAGENT acks on the sidechain
(`parent_tool_use_id` set) WITHOUT the `tool_use_result` envelope (0 of
25 sidechain acks in three weeks of wire logs carried one), so the
`backgroundTaskId` marker never appears. The text is the only evidence:

```json
{"type": "user", "parent_tool_use_id": "toolu_01Agent…",
 "message": {"role": "user", "content": [{
   "tool_use_id": "toolu_015…", "type": "tool_result",
   "content": "Command running in background with ID: bkulztq41. Output is being written to: /tmp/…/bkulztq41.output",
   "is_error": false}]}}
```

Every variant opens with `Command ` and names the task on its first
line, as ` with ID: <id>` or `(ID: <id>)`. One answers a launch flagged
`run_in_background: true`: "Command running in background with ID: …".
The others answer a FOREGROUND command the CLI moved to the background
while it ran (BashTool.tsx; the timeout wording is from 2.1.280):
"Command did not complete within its 300s timeout and was moved to the
background (ID: …)", "Command exceeded the assistant-mode blocking
budget (…) and was moved to the background with ID: …", "Command was
manually backgrounded by user with ID: …".

A moved sidechain command also gets `task_updated{is_backgrounded:true}`
about 60ms before its ack. The patch is not a verdict on the result: a
command that finishes as it is moved answers with its real output after
the patch (observed on the main thread, 2026-09-26, where the structured
result settled it).

**Parser behavior**: `sessionimport.BackgroundAckTaskID` (one rule,
shared by the live parser and the transcript converter, which serves
session import and the `transcript_mirror` projection of a backgrounded
agent's tail) recognises the ack from the text and recovers the id. It
is consulted only for a Bash tool_use with no `tool_use_result`, and it
matches a PREFIX on the first line, never a substring, so quoted output
cannot classify. The "running in background" ack classifies only a
flagged launch, so a refused launch (hook deny, permission denial) is
never read as running; the moved acks need no flag. On a hit the
completion carries `is_background: true` and `task_id: <id>`, and the
task map binds the id to the tool_use so the sidechain's
`task_updated` / `task_notification` terminal resolves and the tray row
has a Stop target. A miss settles the launch in place with whatever
result it got. Reading a moved ack as an ordinary result would settle a
command that still runs, drop its terminal, and end a background agent
that stops during it instead of parking it.

### E3: TaskOutput `tool_result`

TaskOutput is a regular tool. Its invocation emits a normal
`tool_use`, and its result arrives as a `tool_result` block keyed by
TaskOutput's `tool_use_id`. The `tool_use_result` sibling carries
terminal info about the task being polled.

```json
{"type": "user",
 "message": {"role": "user", "content": [{
   "tool_use_id": "<TaskOutput_tool_use_id>",
   "type": "tool_result",
   "content": "Task completed"
 }]},
 "tool_use_result": {
   "retrieval_status": "success",
   "task": {
     "task_id": "bazncp4aq",
     "task_type": "local_bash",
     "status": "completed",
     "description": "Sleep 20 seconds then print done",
     "output": "done\n",
     "exitCode": 0
   }
 }}
```

### ⚠ `exitCode` vs `exit_code`

TaskOutput's `task.exitCode` is **camelCase**. Regular Bash's
`tool_use_result.exit_code` is snake_case. `readIntAtAnyKey` in
`internal/provider/claude/json_helpers.go` already handles both.

### Parser behavior

1. **Always** emit `EventToolComplete` for TaskOutput's own
   `tool_use_id` (universal invariant).
2. **Additionally**, if `tool_use_result.task.status` is terminal,
   emit `EventBackgroundTaskTerminal` for the backgrounded task's
   original `tool_use_id` (resolved via
   `taskToolUses[task.task_id]`). Carries exit_code, output_file,
   output payload. This is the **richer enrichment** signal on top of
   whatever `task_updated` wrote.

Triage's sibling-row upsert is idempotent; task_updated + TaskOutput
for the same task is expected and handled by the store layer.

### Retention and ordering

TaskOutput is an explicit tool call made by the agent. It is not a
durable task-history lookup.

Fresh app-style spikes in `internal/provider/wirecaptures/claude/`
confirmed:

- If the agent calls `TaskOutput(block=true)` while the background task
  is still running, Claude emits terminal `task_updated` and then the
  TaskOutput `tool_result`.
- In those immediate TaskOutput cases, no `task_notification` was
  observed in the captured window; the TaskOutput result carried the
  output and exit code.
- If the task has already completed and its `task_notification` has
  been delivered, a later `TaskOutput` call can return
  `<tool_use_error>No task found with ID: ...</tool_use_error>` with
  `tool_use_result` as an error string.

So the lifecycle rule is:

- `task_updated` is enough to mark the background task done/failed.
- `TaskOutput` may add rich details because the agent explicitly asked
  for them.
- `task_notification.output_file` is the durable handle after task
  cleanup; TaskOutput cannot be assumed available later.

### E4: Orphan `tool_result`

A `tool_result` block whose `tool_use_id` has no corresponding
`tool_use` earlier in the stream. **Drop it silently.** We do not
fabricate a ghost tool_call row. In practice this only happens in
malformed replays.

### E5: Async `local_agent` launch (bare ack)

A THIRD launch shape for `local_agent` (Task/Agent subagent), distinct
from both E2 (backgrounded Bash placeholder) and an ordinary inline
completion. Fires when the `Agent`/`Task` tool_use's `input` carries NO
`run_in_background` flag AND the CLI still chooses to run the subagent
asynchronously. The tool_result arrives almost immediately (~ms) as a
bare acknowledgment rather than the subagent's actual result:

```json
{"type": "user",
 "message": {"role": "user", "content": [{
   "tool_use_id": "toolu_01DND5fS6nX3LnefKJuJeBzQ",
   "type": "tool_result",
   "content": [{"type": "text", "text": "Async agent launched successfully.\nagentId: a32408c956466d32c ..."}]
 }]},
 "tool_use_result": {
   "isAsync": true,
   "status": "async_launched",
   "agentId": "a32408c956466d32c",
   "description": "Review 4b: perf/memory lens",
   "resolvedModel": "claude-fable-5",
   "prompt": "...",
   "outputFile": "/tmp/.../tasks/a32408c956466d32c.output",
   "canReadOutputFile": true
 }}
```

**Marker: `isAsync: true` and/or `status: "async_launched"`.** No
`backgroundTaskId` anywhere on this shape. `agentId` is the id the
later task lifecycle addresses as `task_id`.

⚠ The envelope above is the TOP-LEVEL shape. A SIDECHAIN launch (a
subagent launching its own async agent) carries the same ack body with
**no `tool_use_result` at all**, so none of these markers exist on it.
See [§E5b](#e5b-sidechain-async-launch-tool_use_result-is-omitted).

### ⚠ Discriminator subtlety: inline completions ALSO carry `agentId`

An INLINE (awaited) `local_agent` result, the normal case where the
subagent's real output arrives as the `tool_result`, carries the SAME
`agentId` field, plus `status: "completed"` and richer totals
(`totalDurationMs`, `totalTokens`, `totalToolUseCount`, `toolStats`,
`usage`):

```json
{"agentId": "a0e27f56d74e34245", "agentType": "general-purpose",
 "content": [{"type": "text", "text": "…result text…"}],
 "resolvedModel": "claude-fable-5", "status": "completed",
 "totalDurationMs": 431917, "totalTokens": 129893,
 "totalToolUseCount": 29, "usage": {"...": "..."}}
```

`agentId` (or the mere presence of a `status` field) is **NOT** a valid
async discriminator by itself. Every inline agent's terminal result
also carries both. Key exclusively on `isAsync: true` /
`status: "async_launched"`; see `toolResultAsyncLaunch` in
`parse_user.go`.

### Terminal delivery: same task lifecycle as E2/E3

The async ack's `agentId` equals the `task_id` the later
`system/task_updated` + `system/task_notification` pair addresses, an
identical correlation to E2's `backgroundTaskId`. `system/task_started`
normally seeds the `task_id ↔ tool_use_id` map ~4ms before the ack
arrives, but the ack's own `tool_use_id` + `agentId` are enough for a
parser that reconnected and missed `task_started` to re-seed the same
mapping (see `rememberTaskToolUse` call inside `appendToolResultBlock`).

### ⚠ Inline agents emit the full task lifecycle too

`system/task_started` fires for EVERY `local_agent` launch, inline or
async (see §`system/task_started` above, which notes it is not a
backgrounded-only signal). Consequently an INLINE agent also gets a
`system/task_updated` terminal and a `system/task_notification` for the
SAME launch that already completed via its own real `tool_result`.
Triage must not treat that lifecycle signal as authorization to write a
second completion row for an already-completed inline launch. See
`internal/triage/tool_lifecycle.go`'s `writeBackgroundCompletionSibling`
foreground gate (`!launch.IsBackground`) and
[`turn-lifecycle.md §Task lifecycle`](../architecture/turn-lifecycle.md#2-task-lifecycle-claude-only).

### Parser behavior

1. **Always** emit `EventToolComplete` for the launch's own
   `tool_use_id` (universal invariant), with `is_background: true`
   whenever `isAsync`/`status: "async_launched"` is present. It is the same
   `is_background` meta shape E2 uses, so triage's existing
   "keep `status=running`, wait for the sibling" handling applies
   unchanged.
2. Re-seed `task_id ↔ tool_use_id` correlation from the ack (see
   above) so the terminal resolves even across a reconnect that missed
   `task_started`.

See
[`local_agent_async_launch.ndjson`](../internal/provider/wirecaptures/claude/local_agent_async_launch.ndjson)
for the full captured 7-line sequence (content_block_start,
assistant tool_use, task_started, the ack, one task_progress sample,
task_updated terminal, task_notification).

### E5b: Sidechain async launch: `tool_use_result` is OMITTED

**The E5 envelope above is the TOP-LEVEL shape only.** When the launch
comes from a SUBAGENT (a sidechain line, `parent_tool_use_id` set, i.e.
an async agent launching its own async agent at depth 2), Claude Code
emits the identical ack BODY but no `tool_use_result` object at all.

Verified from a live capture (2026-08-19,
`provider-events-2026-08-19.ndjson.1`, sessions `a36a622b` and
`ed8a5c81`; re-confirmed 2026-08-21). Across 17 async-launch acks in one
file the split is clean and by depth, not by build:

| Line | `parent_tool_use_id` | Top-level keys |
|---|---|---|
| top-level ack | `null` | message, parent_tool_use_id, session_id, timestamp, **tool_use_result**, type, uuid |
| sidechain ack | `toolu_…` | message, parent_tool_use_id, session_id, **subagent_type**, **task_description**, timestamp, type, uuid |

The sidechain ack replaces the structured sibling with two top-level
scalars (`subagent_type`, `task_description`) that carry none of the
E5 markers: no `isAsync`, no `status`, no `agentId`, no
`backgroundTaskId`. `message.content[0]` is a `tool_result` whose
`content` is a text-block array, and the text is byte-identical in shape
to the top-level ack's:

```
Async agent launched successfully. (This tool result is internal metadata — never quote or paste any part of it, including the agentId below, into a user-facing reply.)
agentId: a126ec31b78a8dfc6 (internal ID - do not mention to user. Use SendMessage with to: 'a126ec31b78a8dfc6', summary: '<5-10 word recap>' to continue this agent.)
The agent is working in the background. …
output_file: /tmp/…/tasks/a126ec31b78a8dfc6.output
…
```

#### Symptom before the fallback existed

All four background signals in `parse_user.go` miss, `is_background`
stays false, and the ack's `EventToolComplete` settles the launch row in
place, so a depth-2 async agent rendered as an instantly-DONE card
whose body was the internal ack metadata (the text that explicitly says
never to show it). Downstream, triage's foreground gates
(`writeBackgroundCompletionSibling`'s `!launch.IsBackground`) then
dropped every `task_updated` / `task_notification` for that agent, so
kills and completions vanished silently.

#### Terminal delivery is unaffected: promoting is safe

The same capture shows each sidechain-launched agent getting the full,
ordinary lifecycle on TOP-LEVEL `system` envelopes: `task_started`
(carrying the correct `task_id ↔ tool_use_id` binding),
`background_tasks_changed`, a `task_progress` stream, and terminal
`task_updated {patch:{status:"killed"}}` + `task_notification`. Only the
`user` ack envelope loses its structured half; nothing about the task
lifecycle is sidechain-specific.

#### Text fallback (the discriminator)

`asyncLaunchAckAgentID` in `parse_user.go` classifies from the ack TEXT,
under three CONJUNCTIVE conditions. All three must hold, and failing
any of them leaves the pre-fix behaviour rather than promoting:

1. **No `tool_use_result` on the block.** When the structured sibling
   exists it stays the sole authority; the text is never sniffed. This
   is what keeps an INLINE agent's real completion (`{agentId, status:
   "completed"}`, §E5 discriminator subtlety above) out of the path.
2. **The `tool_use_id` was observed as Claude's agent-launch tool**
   (`Agent`, or `Task` on older builds, via `isAgentLaunchToolName`). The
   marker is reliably in place: the assistant envelope carrying the
   launch precedes its ack on the same sequentially-parsed stream, and
   `local_agent` tasks die with their CLI process, so no pre-restart
   agent can ack onto a fresh parser.
3. **The text passes both halves of the ack test**: an EXACT PREFIX
   match on `Async agent launched successfully.` (a single literal in
   the 2.1.237 bundle, one occurrence, verified by binary grep) AND a
   line-anchored `agentId: <lowercase-hex>` from which an id is
   recoverable. The id's LENGTH is deliberately not asserted (17 chars
   observed).

Condition 3's two halves are both required because either alone is
reachable by non-acks: the sentence alone appears on the §E6 resume ack
(which has no `agentId` line) and in any agent's prose about this code
path, while `agentId:` lines appear in ordinary agent output. A prefix,
never a contains, is what keeps tool output that merely quotes the
sentence from classifying.

**No agentId ⇒ no promotion via the TEXT path, deliberately.** An ack
whose agent id cannot be recovered has nothing the text alone can
correlate its terminal against. When `system/task_started` was observed
for the tool_use, the liveness signal below still promotes it. That is
safe, because task_started already recorded the terminal's route; only when
BOTH paths miss does the launch settle as the instantly-done card.

Once promoted the two behaviours are the top-level ones verbatim:
`is_background: true` on the completion meta, and `rememberTaskToolUse`
re-seeding `agentId ↔ tool_use_id` (idempotent against the binding
`task_started` normally supplies a few ms earlier). Regression guards:
`TestAppendToolResultBlock_SidechainAsyncLaunchAckPromotesToBackground`
plus the three refusal tests beside it in `parse_user_test.go`.

#### Terminal-before-result ordering (the typed discriminator)

An awaited (inline) `local_agent` launch resolves its terminal
`task_updated` BEFORE its real `tool_result` arrives, by 0–45ms,
across all 34 awaited completions in three weeks of wire logs
(2026-07-31 → 2026-08-21, 247 `local_agent` task_starteds total). Every
tool_result that instead arrived while its task was still live was an
ack: 184 top-level §E5 launch acks, 10 sidechain §E5b acks, and 14 §E6
resume acks (whose wording differs, so a reason text matching alone is
not enough). Parser signal (5) (`liveAgentTaskToolUses`, parse_user.go)
encodes this: `task_started(task_type:"local_agent")` arms the
tool_use, the terminal `task_updated` disarms it, and a tool_result
carrying NO `tool_use_result` that lands while armed promotes to
background regardless of its text. `local_bash` never arms (a
foreground Bash result's ordering is not part of this contract), and a
present `tool_use_result` stays the sole authority. This is the signal
that survives an ack rewording and covers the no-`agentId` refusal
above; the §E5b text fallback in turn covers session-JSONL replay,
where no `system` envelopes exist. Guards:
`TestAppendToolResultBlock_LiveAgentTaskPromotesRewordedAck` and the
three tests beside it.

### E6: Resuming an idle async agent (`task_started` rebind)

An E5 async agent goes idle once it finishes and can be RESUMED. The
model calls the harness's resume tool (observed: `SendMessage`,
`input.to: <agentId>`) to send it a follow-up message. Verified from a
live capture (AO thread `9941d40f`, 2026-07-02; fixture
[`local_agent_async_resume.ndjson`](../internal/provider/wirecaptures/claude/local_agent_async_resume.ndjson)).

On resume the CLI emits a FRESH `system/task_started` with the SAME
`task_id` (the agentId) but `tool_use_id` = the resuming tool's OWN
call, carrying the ORIGINAL agent's `description` + `subagent_type` +
`task_type:"local_agent"`, not the resuming tool's own description:

```json
{"type": "system", "subtype": "task_started",
 "task_id": "a464e54e96a45cd0c",
 "tool_use_id": "toolu_01HNzp6MQbMMcTmoY7Yy1wdw",
 "description": "Frontend transitive suppression fix",
 "subagent_type": "general-purpose", "task_type": "local_agent",
 "prompt": "Apply the reviewer-synthesized single-forward-pass rework..."}
```

The resuming tool's own `tool_result` arrives right after with no
async markers at all: no `isAsync`, no `status`, no
`backgroundTaskId`:

```json
{"tool_use_result": {
   "success": true,
   "message": "Agent \"a464e54e96a45cd0c\" had no active task; resumed from transcript in the background with your message. You'll be notified when it finishes. Output: /tmp/.../a464e54e96a45cd0c.output",
   "resumedAgentId": "a464e54e96a45cd0c"
 }}
```

**Marker: `task_started` with `task_type:"local_agent"` binding a
task_id to a DIFFERENT `tool_use_id` than the one already on file for
it.** This is the resume signal. There is no marker on the ack itself
(`resumedAgentId` is present but arrives too late to gate on; the
rebind on `task_started` is the earlier, authoritative signal).

The resumed round's child envelopes (the agent's own tool calls)
observed on the wire stay parented to the ORIGINAL Agent launch's
`tool_use_id` via `parent_tool_use_id`, DB-verified (271 + 142
children across the two rounds, zero parented under the resuming
tool). Only the task LIFECYCLE (`task_started`/`task_updated`/
`task_notification`) rebinds; the agent's actual conversation tree
does not move.

Round-2 `task_updated` carries no `tool_use_id` on the wire at all
(matching `task_updated`'s general behavior, per
[§task_updated](#systemtask_updated)); round-2 `task_notification`
DOES carry the resuming tool's `tool_use_id` inline, matching whichever
tool_use is currently bound.

#### AO's carrier normalization

AO embraces the rebind rather than fighting it: the resuming tool's
own `tool_use_id` becomes the resumed round's **background carrier**.
`rememberTaskToolUse` lets the map move to the new id (no
first-binding-wins). That IS what correctly routes round-2's
`task_updated`/`task_notification` through the map-first resolution
both handlers already use. The parser additionally:

1. Marks the resuming tool_use backgrounded with a WIRE-BACKED origin
   (`backgroundFromTaskStarted`, distinct from the `run_in_background`
   input hint, which is never a verdict on its own: §E2), so its
   `EventToolComplete` (the ack above) carries `is_background:true`
   even though the ack itself has no async marker.
2. Enriches the meta-only `EventToolStart` the rebind `task_started`
   emits with `resumes_tool_use_id` (the previously-bound tool_use, which is
   the PREVIOUS binding — on a third round that is round two's carrier,
   not the launch) and the wire's `description` + `subagent_type`. The
   last two are wire-sourced, so they survive a resume of an agent an
   earlier process launched (below), where the previous binding is
   unknown and `resumes_tool_use_id` names the launch the thread's
   history holds, if any.
3. Stamps `transcript_root_id`: the FIRST tool_use the task ever bound
   to, held write-once per `task_id` in `taskTranscriptRoots` so a
   rebind can never overwrite it. That is the row the agent's whole
   conversation tree is parented to — see "The carrier is a lifecycle
   row" below.
4. Emits ONE `EventUserText` for the rebind's `prompt` (see
   "The resume message" below).

Triage's keep-running flip then marks the carrier row backgrounded +
running and resolves the transcript ROOT (the resolution order is under
"The carrier is a lifecycle row" below; `FindOriginalAgentLaunchByTaskID`
is its last arm — oldest row with the task_id, the carrier's own row
excluded since the rebind stamped the same id there — and the flip
stamps `transcript_root_id` onto the carrier when the parser could not).
It rewrites the carrier's Summary to the
original launch's own Summary (or `"Agent: " + description` as a
fallback), so the carrier reads "Agent: Frontend transitive
suppression fix" instead of "SendMessage: …", and copies the
original's `subagent_model` (the Subn stamp, else the launch's resolved
`requested_model`, else its `input.model` alias) plus any missing `subagent_type`/`description`,
and the effort the original launch named as `subagent_effort` (without
one the round runs at the carrier's own `inherited_effort`,
[§Agent effort](#agent-effort)), onto the carrier meta — which is
what lets the frontend render the
carrier row, tray entry and completion card with the resumed agent's
own type, model and effort (`claudeResumeCarrierIdentity`,
frontend `utils/subagentLaunch.ts`) instead of the raw recipient id
and the parent thread's model. Round 2's
`task_updated`/`task_notification` then write a NEW
`tool_completion` sibling under the carrier (`complete:<carrierID>`,
distinct from round 1's `complete:<originalLaunchID>`), which
`buildBackgroundTerminalSummary` renders as "Agent: Frontend
transitive suppression fix -> done", indistinguishable from any other
backgrounded agent completion. See
[`turn-lifecycle.md §Task lifecycle`](../architecture/turn-lifecycle.md#2-task-lifecycle-claude-only)
and `internal/triage/tool_lifecycle.go`'s `resumeCarrierIdentity`.

#### The carrier is a lifecycle row, never a transcript root

Only the task LIFECYCLE rebinds. The CLI persists the ORIGINAL launch's
`toolUseId` in the agent's own metadata and keeps stamping it as
`parent_tool_use_id` on every sidechain row of every later round, so the
agent's conversation tree never moves. DB-verified on one live thread
(`7b07fd56`, 2026-09-03): 670 rows under the original launch, zero under
the carrier.

AO reads that as an ontology rather than a special case. The ORIGINAL
launch is the **transcript root**; a carrier is a lifecycle row, and
nothing is ever parented to one. Three mechanisms hold it
(`internal/triage/transcript_root.go`):

- the carrier row carries `transcript_root_id`, so the fact is durable
  and answerable from one row, by this process, a restarted one, and the
  frontend;
- `Router.Handle` rewrites a live event whose `parent_tool_use_id` names
  a known carrier onto the root before dispatch, which makes "a row
  parented to a carrier" unrepresentable regardless of which parser path
  emitted it;
- every scope-resolving path (the identity flip, the parked-children
  check, the resume prompt row, the mirror compaction tap) resolves
  through `transcriptRoot`, whose evidence order is the
  `transcript_root_id` stamp, then the `resumes_tool_use_id` chain walked
  to its END, then `FindOriginalAgentLaunchByTaskID`.

#### The resume message

The rebind `task_started` is the ONLY envelope carrying the message that
opened the resumed round: `prompt` is the resuming tool's `message` text
verbatim, and no later envelope repeats it. Without a row for it the
resumed round opens with the agent's answer and no question.

The parser emits one `EventUserText` for it. Its IDENTITY is the
CARRIER's scope (`user:subagent-prompt:<carrierID>`), so it cannot
collide with the agent's round-1 opening prompt, which is the ROOT's
scope; its PLACEMENT is the root's, carried on the event meta as
`transcript_root_id` so triage needs no lookup and does not depend on
the carrier's own row having been written yet. It is provisional like
the launch-input opening prompt: the session mirror later delivers
the same text WITH its provider uuid, and
`persistWireOnlySubagentPrompt` binds that uuid onto the standing row
(`FindProvisionalSubagentPrompt`) rather than minting a second
`user:wire:<uuid>` copy below the answer it asked for.

Why this matters operationally: AO's idle-session reaper closes a
quiet session unless `CountLiveRunningBackgroundToolCalls` is above zero.
Without the carrier, the ORIGINAL launch already has its round-1
sibling (it left the live set), so nothing keeps
the predicate satisfied during round 2, and a quiet resumed agent would
get the whole session reaped mid-run. The carrier (backgrounded,
running, no sibling until round-2 terminal) is what keeps the
predicate true.

**A resume of an agent an earlier process launched**: if the session
was restarted between the launch and its resume (a fresh process
`--resume`d the session and the model re-resumed the agent from its
transcript), the parser holds no binding for the task_id. A
`local_agent` `task_started` that binds an observed call starting no
agent (not `Agent`, `Task` or `Skill`) is still a resume: a fresh
launch's call is one of those, and `local_agent` tasks die with their
CLI process, so no pre-restart agent re-announces itself. The parser
asks the thread's history for the launch (`claude.Config.AgentLaunchByTask`,
the oldest agent launch row carrying the task id, with the effort it named and
its model; see [§Agent effort](#agent-effort)) and stamps it as
`resumes_tool_use_id` and `transcript_root_id`; when the history has
none, both are omitted and triage resolves the launch through the
persisted `items.meta.task_id`. Task bindings and roots rotate
through two generations of `parserTaskMapCap`, so a long session's
Bash tasks do not evict them, and the history covers what rotates out.

**A resume the session mirror delivers**: a call inside a typed fork
(§E9) reaches the parser only through the mirror, after its
`task_started` (2.1.300's stdout replay of the finished fork is
dropped, §E9). The parser binds the task and holds the classification
until the mirror projects the call; the call's name or the task's
earlier binding then decides launch or resume, and the resume's meta
and prompt row follow the call's row as they do on stdout (triage
keeps only a row's task correlation ahead of the row). The projected
ack is the carrier's background ack, as on stdout. A resumed awaited
agent, which has a launching tool_use, streams its resumed rounds on
stdout; a resumed typed fork, which has none, reaches only the mirror,
and its rows project under its command row
(`local_agent_resumed_by_typed_fork_20261014.ndjson`). No capture shows
a resumed agent that was backgrounded or parked.

See
[`local_agent_async_resume.ndjson`](../internal/provider/wirecaptures/claude/local_agent_async_resume.ndjson)
for the full captured 10-line two-round sequence (assistant tool_use /
task_started / ack / task_updated / task_notification, twice, where the
second round's `task_started` and `tool_use_id`s are the resuming
tool's own).

### E6b: Waking a parked async agent (`task_started` with no new `tool_use_id`)

Confirmed by five live spikes against claude 2.1.261 (2026-09-08),
each checked in under `internal/provider/wirecaptures/claude/local_agent_*_20260908.ndjson`
(the README names which is which), and by two against 2.1.280
(2026-09-25, `local_agent_*_20260925.ndjson`), where the wake names the
bound tool_use (§Wake shape).

**The wire.** An async agent (§E5) that launches a backgrounded Bash
(`owned_by_subagent:true` on the shell's `task_started`) and then
stops gets the ordinary stop pair, exactly as if it were done:

```json
{"type":"system","subtype":"task_updated","task_id":"ac1bb517c3154d44b","tool_use_id":"toolu_01RBwwkzBxziR7C1gV2rGxPp","patch":{"status":"completed"}}
{"type":"system","subtype":"task_notification","task_id":"ac1bb517c3154d44b","tool_use_id":"toolu_01RBwwkzBxziR7C1gV2rGxPp","status":"completed","output_file":".../tasks/ac1bb517c3154d44b.output","summary":"WAITING","usage":{"total_tokens":30873,"tool_uses":2,"duration_ms":2951},"uuid":"d7dfe1ad-…"}
```

`background_tasks_changed` drops the agent from the level set. Then,
when the owned shell reports (its own `task_updated` +
`task_notification`), the CLI resumes the agent from its transcript
with the shell's notification as the prompt:

```json
{"type":"system","subtype":"task_started","task_id":"ac1bb517c3154d44b","description":"Spike A","subagent_type":"general-purpose","is_backgrounded":true,"spawn_depth":1,"task_type":"local_agent","prompt":"<task-notification>\n<task-id>b2ken8z52</task-id>\n<tool-use-id>toolu_01C1sBpMABwBJ4cT5J1PhGqR</tool-use-id>\n<output-file>…/tasks/b2ken8z52.output</output-file>\n<status>completed</status>\n<summary>Background command \"sleep 12; echo ONE\" completed (exit code 0)</summary>\n</task-notification>","uuid":"19b80e0f-…"}
```

No `tool_use_id` (2.1.280: the bound one). The level set re-adds the agent. The woken round's
sidechain rows carry `parent_tool_use_id` = the ORIGINAL launch (the
transcript root, as in §E6), its `task_progress` ticks name the
launch, and its closing `task_updated` / `task_notification` name no
`tool_use_id`: the parser binds them to the bound tool_use through its
task map, and triage resolves them by `task_id`
(`Store.FindToolCallItemByTaskID`) when a fresh parser has lost that
map. This repeats for every owned shell that
outlives a stop: fixture A wakes twice. The sidechain JSONL records
the wake as a `type:user, isMeta:true, origin:{kind:"task-notification"}`
row whose content is `[SYSTEM NOTIFICATION - NOT USER INPUT]` plus the
same XML; the importer drops isMeta user rows, so no transcript row
ever binds the wake prompt.

**Variants, all captured:**

- `stop_task` on the SHELL (fixture B): the shell settles
  `killed` + `task_notification{stopped}`, and the agent still wakes,
  the prompt carrying `<status>stopped</status>` and the summary
  `Task "…" was stopped by main session`.
- `SendMessage` to a PARKED agent (fixture C): the §E6 rebind fires
  immediately on the SendMessage tool_use, that carrier round parks in
  turn if the shell is still live, and the later wake `task_started`
  binds to the carrier (whichever call the lifecycle last named).
- A nested ASYNC AGENT child (fixture D) does NOT park its parent. The
  child's `task_started` carries no `owned_by_subagent` (only
  `local_bash` ever does): it is a top-level task of its own, and the
  parent's stop is final.
- `stop_task` on the PARKED AGENT (fixture E): the agent gets
  `task_updated{killed}` and nothing else (no notification), the level
  set empties, and its owned shells are killed with it (`killed` +
  `task_notification{stopped}`). Nothing wakes.
- A `control_request{interrupt}` on a later turn kills a parked agent
  the same way (§Background task ownership).
- A FOREGROUND agent is unchanged: its exit kills its shells (§Background
  task ownership), so there is nothing to park. So is one moved to the
  background mid-run with `background_tasks`: at its stop its shell is
  killed and nothing wakes it (2.1.284,
  `local_agent_backgrounded_midrun_20261014.ndjson`). Only an agent
  launched async parks.

**Dropped wake.** Captured live against claude 2.1.284 (2026-10-14,
`local_agent_dropped_wake_20261014.ndjson`; the delivered counterpart is
`local_agent_mirror_wake_20261014.ndjson`). When the owned shell reports
and the CLI cannot resume the parked agent (the capture removes the
agent's `isolation:"worktree"` worktree while it is parked), the shell's
own `task_updated` + `task_notification` arrive as usual and then
nothing else on stdout: no `task_started`, no `task_updated` for the
agent, no level-set change. The only record is in the session file,
which `--session-mirror` streams (§`--session-mirror`): the wake prompt
is enqueued and then removed with a reason.

```json
{"type":"transcript_mirror","filePath":"…/<session>.jsonl","entries":[{"type":"queue-operation","operation":"enqueue","content":"<task-notification>\n<task-id>bn191xeyo</task-id>\n<tool-use-id>toolu_01KiGqDdgbxy144W69pHVtUK</tool-use-id>…"},{"type":"queue-operation","operation":"remove","reason":"agent_stopped","content":"<task-notification>…"}]}
```

The 2.1.284 bundle's wake router removes a queued wake with
`agent_stopped` when the resume is refused or the agent was stopped by
the user, and with `resume_failed` after five failed resumes; both drop
the wake for good. `delivered_to_agent` and `absorbed_mid_turn` mark a
wake that reached the agent. Nothing retries a dropped wake, so the
agent never runs again. A later `stop_task` naming it acks `success`
with no frames, as it does for any task the CLI no longer has.

The parser (`parse_queue_operation.go`) strips every `queue-operation`
entry from a mirror batch and emits `agent_wake_dropped` for each
`<task-notification>` a drop reason removes, naming the command's task
and tool_use. Triage (`agent_wake_dropped.go`) resolves the command's
agent and, once no other owned command of that agent is still live, ends
each of its parked runs with an `errored` sibling, `status_source:
wake_dropped`. The dropped command counts as finished even when its own
terminal has not been written yet, so the order of the two records does
not matter. A later wake would still run the agent, so a drop while
another owned command runs leaves it parked.

**Stop of a task the CLI no longer has.** Because that ack carries no
frames, the parser emits `background_task_stop_acked` from the
`control_response` of a successful `stop_task`, on the read loop after
every frame before it. Triage (`background_stop_ack.go`) settles any
named run still open at that point as `killed`, `status_source:
stop_acked`. When the CLI did stop the task, its kill frames came first
and already settled it, so the ack writes nothing.

**AO's park model (triage, `agent_stops.go`).** Every stop of a
background agent's run writes a completion-shaped `tool_completion`
sibling at the write head, `completion_of` = the row that started the
run: the launch, or a §E6 resume carrier. A stop is PARKED when the
agent's transcript root has a live backgrounded direct child that is a
shell or a watch task (`launchParkedOn` counts them, over
`Store.CountParkingCommands`) and its typed status is not a
kill or a failure (`taskStatusEnds`). A parked stop keeps the stash
(`pending_background_task_terminals`) for the wake and writes a sibling
with `items.status = 'parked'` (`complete:<launch>:parked:<uuid>`). The
sibling carries the report head as its payload's `preview`, the stop's
usage, and in `meta` the run it closes: `parked_commands` (N),
`parked_report_item_id` (the newest direct `assistant_text` under the
root written since the run began, when there is one), `run_started_at`
and `run_woke`. `internal/constgen` generates the keys for
`frontend/src/lib/utils/parkedStop.ts`. A parked sibling settles
nothing and ends nothing: the settle triggers pass over it and the
agent end (`agent_end.go`) fires only for the ending sibling.

The wake drops the stash and persists the parser's wake row under the
ROOT on the launch's turn, opening the next run. The ending sibling is
written on the first stop with no live owned shell, on
`task_updated{killed}`, on a dropped wake, on a `stop_task` ack that
found the run still open, and on session end; a `TaskOutput` observation
of a parked agent writes nothing. A §E6 rebind of a parked agent
retires the rows it was bound to (`RetireParkedAgentLaunches`): their
parked sibling already records the run, and the carrier's runs write
their own stops. A wake is written in a later millisecond than the stop
it follows, and a stop in a later millisecond than the wake before it
(`writeWakePromptRow`, `writeParkedStop`), since the tray and the cards
order the two by creation time. No agent stop writes a `notification`
row. Timeline rows therefore stay immutable (each stop's card reads the
same after later runs), the tray keeps the agent for as long as the
CLI's level set does, and every woken run's rows land under the launch
that is still open.

**Served run state.** `ListLiveBackgroundTasks` serves each background
agent launch it returns with its run state, read by the same statement
(`serveAgentRunStates`), as `subagentRunState`: `done` or `ended` (an
ending sibling exists; `ended` when its `status_source` is
`session_died` or `wake_dropped`), else `parked` when the launch's newest stop is a parked
sibling no wake has followed (the predicate `Store.CurrentParkedStop`
reads), else `running`. A parked launch also carries what that sibling
recorded: `subagentParkedCommands` (N) and, when the run wrote a report,
`subagentParkedReportId` and `subagentParkedReportPreview` (the
sibling's payload `preview`). These keys are never stored and never
pushed on the launch row, so a park or a wake does not move its `rev`;
the parked sibling write and the wake each emit a
`provider:background_tray` delta carrying the launch's served row
instead. Parked siblings never enter the live list themselves.

### E7: Monitor watch-task launch ack

The harness's `Monitor` tool runs a Bash command as a **background
`local_bash` task** that notifies the model on each output event
(`persistent: true` runs until `TaskStop` or session end;
`persistent: false` runs until its first matching event or `timeoutMs`).
Like E5, the launch input carries NO `run_in_background` flag and the
ack carries NO `backgroundTaskId`, a fourth background-launch shape.
Captured live 2026-07-28 (AO thread `b44a738d`, session `d946175f`;
shape summary:
[`monitor_wakeup_20260728.summary.json`](../internal/provider/wirecaptures/claude/monitor_wakeup_20260728.summary.json)):

```json
{"type": "user",
 "message": {"role": "user", "content": [{
   "tool_use_id": "toolu_015DPAp7hi8LaywoMtec4c3Y",
   "type": "tool_result",
   "content": "Monitor started (task bpzc8uiti, persistent — runs until TaskStop or session end). You will be notified on each event. ..."
 }]},
 "tool_use_result": {"taskId": "bpzc8uiti", "timeoutMs": 0, "persistent": true}}
```

Non-persistent variant (same keys, different values):
`{"persistent": false, "taskId": "bmh73qh8o", "timeoutMs": 600000}`.
Input-validation failures ack with a STRING `tool_use_result`
(`"InputValidationError: …"`), which decodes to zero signals.

**Marker: `taskId` + presence of `persistent` / `timeoutMs`.**
`taskId` ALONE is **NOT** a valid discriminator. The task-list tools'
acks (`TaskCreate`/`TaskUpdate`: `{success, taskId, updatedFields,
statusChange?}`) carry a top-level `taskId` too and describe a
bookkeeping row, not a process. `TaskStop` acks (`{message, command}`)
and `TaskOutput` acks (task nested under `task`) carry no top-level
`taskId` at all. Surveyed across every `toolUseResult` shape in the
capture session, the Monitor ack is the only shape pairing `taskId`
with `persistent`/`timeoutMs`; `toolResultMonitorLaunch` in
`parse_user.go` accepts either sibling key so a future CLI dropping one
still classifies.

**A subagent's Monitor acks with text only.** Like every sidechain
result (§E2b), its ack carries no `tool_use_result`, so the marker above
never appears (5 of 5 sidechain Monitor acks in the wire logs,
2026-09-14 to 2026-09-19). Every wording opens with the task id:
"Monitor started (task <id>, timeout 1800000ms)", "(task <id>, expires
in 30m unless the source ends first; …)", "(task <id>, persistent — …)".
For a Monitor tool_use with no structured sibling, the live parser and
the session converter read the id from that prefix
(`sessionimport.MonitorAckTaskID`). A refused launch answers with other
text and settles in place.

Lifecycle correlation is standard: `system/task_started` fires with
`task_type: "local_bash"` binding `taskId ↔ tool_use_id` (~ms before
the ack), each Monitor event arrives via `system/task_notification` (or
the queued `<task-notification>` user-turn injection), and terminal
delivery is the same `system/task_updated` channel E2 uses (`TaskStop`
→ `status:"killed"`). Parser behavior mirrors E5: the completion emits
`is_background: true` so triage's keep-running flip holds the launch
row at `status=running` (reaper protection), and the ack re-seeds
`rememberTaskToolUse` for reconnected parsers.

The completion additionally carries `watch_task: true`, which the
keep-running flip copies onto the launch row's meta. A Monitor
OBSERVES. It never produces the result a queued user send could be
waiting on, and a persistent one runs until session end, so the
flush-queue drain uses the store's watch-excluding predicate
(`HasQueueBlockingBackgroundToolCall`) and dispatches queued sends
past a running watch, while the reaper and revert consumers still
count the watch as live background work (closing or restarting the
session WOULD kill it).

Missing this signal was found the hard way: a session whose only live
work was a persistent Monitor read as fully idle to the reaper, and
closing it would have killed the watched multi-hour job (2026-07-28,
thread `b44a738d`).

**Idle-wake delivery is INVISIBLE on stream-json (2.1.237, live
2026-08-22, session `3a8bf2a1`).** When a Monitor event fires while the
session is idle (the previous turn's `result` already emitted), the CLI
wakes the model by writing a `queue-operation` row plus a plain `user`
row carrying `<task-notification>` XML into the transcript FILE and
starting the next API iteration. Stdout carries `system/init` +
`system/status` + `message_start` and NOTHING else. No
`system/task_notification`, no user replay echo (despite
`--replay-user-messages`, because the injected row has no
`isReplay`/`isSynthetic` flags), no `command_lifecycle` bracket. A
stream-json client therefore cannot render what woke the model or what
it was told; the transcript file is the only record. The
`system/task_notification` delivery above holds for events that land
while a turn is open.

On 2.1.280 and 2.1.284 (AO provider-events logs, 2026-09 to 2026-10) the
woken turn is visible: after `system/init` and `system/status` comes a
main-transcript `transcript_mirror` user row with
`turnOrigin:"task_notification"`, `promptSource:"system"` and
`origin:{kind:"task-notification", producer:"session-task"}`, whose
content is the `<task-notification>` block. A terminal completion
(Bash, agent stop) also sends `task_updated` and a structured
`system/task_notification` first; a Monitor event sends neither. There
is no `command_lifecycle` bracket and no user replay echo. The block's
`<summary>` names the task (`Background command "…" completed (exit
code 0)`, `Agent "…" finished`, `Monitor event: "…"`), an agent stop adds
`<result>` and a Monitor event adds `<event>`:

```xml
<task-notification>
<task-id>bwatch002</task-id>
<summary>Monitor event: "deploy log errors"</summary>
<event>ERROR deploy step 3 failed: connection refused</event>
</task-notification>
```

The parser (`parse_turn_origin.go`) turns a Monitor event's row (a block
with no `<status>`) into one `background_wake` notification (summary, plus
the `<event>` text bounded to 2,000 runes) when the session is between
turns: after a top-level `result` and before the next turn's first
top-level assistant frame or `command_lifecycle` start. A terminal
completion's row adds nothing: its `system/task_notification` already put
the completion notice above the turn. A row injected mid-turn also reaches
the `isReplay` echo, which reports it already. The timeline shows the row
ahead of the reply it caused. The rest of what the model read stays in
the transcript file; a transcript-tail backfill is not built.

### E8: ScheduleWakeup ack (pending in-process wakeup, NO task lifecycle)

The harness's `ScheduleWakeup` tool arms an **in-process timer** (delay
clamped to [60s, 3600s]); when it fires, the CLI injects the stored
prompt as a fresh user turn. There is NO task behind it: no
`task_started`, no `task_updated`, no wire traffic of any kind between
the ack and the fire, so a session waiting on a wakeup is
indistinguishable from an abandoned one by every other signal. Captured
live 2026-07-24 (session `d946175f`; same summary fixture as E7):

```json
{"tool_use_result": {"clampedDelaySeconds": 1500, "scheduledFor": 1784917860000, "wasClamped": false}}
```

`scheduledFor` is the absolute fire time in epoch **milliseconds**. The
`{stop: true}` input ends the loop and acks with:

```json
{"tool_use_result": {"scheduledFor": 0, "clampedDelaySeconds": 0, "wasClamped": false, "stopped": true}}
```

**Marker: `scheduledFor` corroborated by `clampedDelaySeconds` /
`stopped`** (`toolResultScheduledWakeup` in `parse_user.go` requires a
sibling key so an unrelated future shape reusing `scheduledFor` alone
does not classify). The parser emits `EventSessionWakeup`
(`SessionWakeupMeta.ScheduledForUnixMs`; `<= 0` clears) alongside the
normal `EventToolComplete`. The ack is NOT a background launch and
carries no `is_background`.

Operationally: triage records the fire time per thread
(`internal/triage/session_wakeup.go`) and the idle-session reaper
refuses to close a session whose wakeup is still in the future (plus a
firing-latency grace), because closing the process would silently kill the
timer. The update admission check and the conversation transfer guard
wait for it the same way. The record ends with the CLI process: the host
drops it when the session's read loop reports `disconnected`, which
follows the process's own exit (clean, crash or signal) and every host
stop (idle reap, transfer, explicit stop, replacement start).
When the wakeup fires, the injected turn's own wire activity takes over
protection; observed delays run 240–1800s, so a wakeup can legally
exceed the idle-reap threshold on its own. The wake is a scheduled turn
with the §E11 fire shape: its stored prompt renders as the turn's
badged user row.

### E9: Forked skill (`Skill` tool, `context: fork`)

A skill whose frontmatter forks (the built-in `code-review`,
`post-task-review`, `brainstorm`, ...) runs as a SUBAGENT whose context
is a copy of the parent conversation at the call, plus the skill body
as its first user message. It is an awaited agent: the main turn is
blocked until it returns. Its task shape changed in 2.1.284; both
shapes reach AO, and the parser handles both.

**2.1.284+: a local_agent task bound to the Skill call.** Verified live
2026-10-14 with haiku probes (fixtures below):

- **`system/task_started` binds the Skill call** right after its
  tool_use: `task_type:"local_agent"`, `tool_use_id` = the Skill's id,
  `description:"/<skill>"`, `subagent_type:"general-purpose"`,
  `is_backgrounded:false`, `spawn_depth:1`, and the skill body as
  `prompt`. It is a launch, never a §E6 resume: the parser's resume
  rule for an unbound task excludes a Skill call (`isTaskResumeTool`).
- **A fork that finishes gets no `task_progress`, no `task_updated`,
  and no entry in `background_tasks_changed`.** Its run ends with
  `system/task_notification` alone (`status:"completed"`,
  `skip_transcript:true`, `ambient:true`), just before the forked
  result. A terminal notification releases the parser's live-agent
  flag, as a `task_updated` terminal does: a fork launched inside an
  agent ends the same way, and its result on the agent's sidechain
  carries no `tool_use_result`
  (`forked_skill_in_agent_20261014.ndjson`).
- **`stop_task` stops it** as it stops an awaited Agent:
  `task_updated{killed}` and `task_notification{stopped}` before the
  ack; after it, the `[Request interrupted by user]` row on the
  agent's sidechain, the kill of the background shells it owns (level
  set, `task_updated{killed}`, `task_notification{stopped}`), and the
  launch's `is_error` tool_result (`tool_use_result:"Error: [Request
  interrupted by user for tool use]"`). The main turn goes on
  (`forked_skill_stop_task_20261014.ndjson`,
  `local_agent_foreground_stop_task_20261014.ndjson`).
- **`interrupt` stops it with the turn.** After the ack, an awaited
  Agent's background shells are killed, then the Agent
  (`task_updated{killed}`, `task_notification{stopped}`); a fork gets
  the notification alone. The launch answers "User rejected tool use"
  and the turn ends with `error_during_execution`
  (`local_agent_foreground_interrupt_20261014.ndjson`,
  `forked_skill_interrupt_20261014.ndjson`).
- **`background_tasks` refuses it**: `{backgrounded:false}`, and the
  fork runs on in the foreground. The same request backgrounds an
  awaited Agent mid-run. AO offers no background action on a fork.
- **What a fork leaves behind follows the Agent rule.** At its stop its
  background shells are killed (`task_notification{stopped}`), and an
  async agent it launched outlives it as a task of the main session
  that wakes the main agent when it finishes. A fork does not park.
- **A directly entered forked command** (`/code-review high`) gets the
  same `task_started` with NO `tool_use_id`, and its terminal
  notification names none either. While it runs, its rows arrive only
  through the session mirror. AO records the task the running command announces
  and stamps it on the row when the mirror proves the fork with that
  agentId (§transcript_mirror). The Agent the fork launches is
  announced by `task_started` before the mirror delivers its tool_use,
  and the child's `agent_metadata`, naming that tool_use, can arrive
  first too; the child's batches wait for the launch and then project
  under it. Every projected agent's last message reaches the mirror
  after its task terminal, so a terminal keeps the agent's projection
  open (`forked_skill_direct_command_20261014.ndjson`).
- **2.1.300 also replays a finished typed fork on stdout.** After the
  fork's `task_notification` (and a repeated `system/init`), the CLI
  writes every row of the fork and of the agents it launched as ordinary
  `user`/`assistant` envelopes carrying `agent_id`. The fork's own rows
  name `parent_tool_use_id: "forked-command-<skill>"`, which no tool_use
  has; its agents' rows name their launch. The fork's last message
  reaches stdout here before the mirror delivers it. The parser drops a
  stdout row whose `agent_id` names an agent the mirror projects under a
  direct command (`mirrorProjectsStdoutRow`); the projection already
  carries it. 2.1.284 sends no such replay and no `agent_id`
  (`forked_skill_direct_command_stdout_replay_20261016.ndjson`).
- **A typed fork can be resumed** by `SendMessage` to its agentId. The
  resumed fork's `agent_metadata` again names no tool_use and its rows
  reach only the mirror; they project under the command row the fork
  first ran under (§E6,
  `local_agent_resumed_by_typed_fork_20261014.ndjson`). No capture shows
  a resumed agent that a typed fork launched; AO treats its resumed
  rounds as streaming on stdout, as an Agent's do.
- **A typed fork stopped by `stop_task` or `interrupt`** gets its kill
  frames, but no tool call exists to answer and the turn ends with a
  successful result. The fork's terminal notification is what settles
  its row as failed
  (`forked_skill_direct_command_stop_task_20261014.ndjson`,
  `forked_skill_direct_command_interrupt_20261014.ndjson`).

**2.1.237: no task at all.** Verified across 12 Skill launches in AO
provider-events logs (2026-08-20 → 08-22) and the `85f7aa3d` review
thread: no `system/task_started`, no `task_id`, no `task_progress`, no
entry in `background_tasks_changed`, and killing a fork was
`interrupt`-only. The fork's identity comes only from attribution and
its completion, which both CLIs still send:

- **The launch signal is attribution.** The fork's rows land on the
  parent stream as ordinary sidechain envelopes with
  `parent_tool_use_id` = the `Skill` tool_use's id (2–45 rows per fork,
  first one ~2.5s after the tool_use). A skill that did NOT fork gets
  zero attributed rows and its tool_result arrives immediately as
  `Launching skill: <name>` with `tool_use_result: {success,
  commandName}`. So "did this Skill fork" is answered by the first
  attributed row, never by a skill-name list.
- **The completion carries the fork's identity.** The Skill
  tool_result text is `Skill "<name>" completed (forked execution).\n\n
  Result:\n<agent's final text>` and `tool_use_result` is
  `{success:true, commandName, status:"forked", agentId, result}`.
  `agentId` is the fork's sidechain id (`subagents/agent-<id>.jsonl`
  on disk, `meta.json` `{agentType:"general-purpose", spawnDepth:1}`)
  and, on 2.1.284, its task id.

  **AO stamps this onto the Skill's `EventToolComplete` meta** as
  `skillFork: {agentId, commandName}` (`toolResultSkillFork`,
  `parse_user.go`) and binds `agentId → the Skill tool_use` in the
  parser's task map, so a later `can_use_tool.agent_id` from inside the
  fork resolves to the Skill row. `status:"forked"` is the whole
  discriminator: the `local_agent` family spells its statuses
  `async_launched` / `completed` / `failed` / `killed`, and an INLINE
  (non-forking) skill answers `{success, commandName}` with no `status`
  at all and is deliberately left unstamped. A `forked` result carrying
  no `agentId` is also left unstamped: the id is what the stamp is
  FOR. The completion is never marked `is_background`: the main turn
  was blocked for the whole fork, so a background row would sit at
  `status=running` with no terminal ever coming.

  Fixture:
  [`forked_skill_20260822.ndjson`](../internal/provider/wirecaptures/claude/forked_skill_20260822.ndjson),
  containing the Skill tool_use, four attributed sidechain rows, a
  `tool_progress` heartbeat, and the forked completion. Top-level
  `tool_progress` updates session liveness only; it creates no history row
  or turn transition. Tool completion remains authoritative. Lifted from an
  AO provider-events log (thread `e84f5c04`, 2.1.237, captured
  2026-08-22T03:58Z, log file `provider-events-2026-08-21.ndjson.2`,
  whose date stamp is the rotation day rather than the capture day).
  The only edit is CONTENT: string values longer than 320 characters
  are truncated with a `…[trimmed for fixture]` marker. No key was
  added, removed, or renamed.
- **The main turn is BLOCKED for the whole fork.** Order observed:
  Skill tool_use 04:01:53 → first sidechain row 04:01:56 → Skill
  tool_result 04:04:48 → `result` 04:04:56. The interactive TUI's
  "Running in the background as @<skill>" freedom is TUI-only; over
  stream-json nothing else runs until the fork returns, and
  `background_tasks` cannot free it (2.1.284 refuses).
- **Agents a fork spawns are ordinary.** Its depth-2 `Agent` launches
  get `task_started`, acks, and terminals exactly as §E5/§E5b describe,
  and their rows carry the depth-2 launch (not the Skill) as
  `parent_tool_use_id`: immediate-parent semantics, 280 such rows in
  the same logs, so the agent tree is reconstructible from
  `parent_tool_use_id` alone.

Whether the forked agent gets the `Agent` tool is the CLI's depth gate
(`rfS` in 2.1.237: keep `Agent` iff `agentDepth < limit`, limit from
`CLAUDE_CODE_MAX_SUBAGENT_SPAWN_DEPTH`, default 1). On 2.1.284 a fork
launched an Agent at `spawn_depth:2` with no override set. The
code-review skill's prompt silently degrades to a solo pass when the
tool is absent ("If the Agent tool is not available ... perform each
angle yourself") and says nothing about it in its output.

2.1.284 fixtures, from live haiku probes of a throwaway forked skill
(README lists each): `forked_skill_task_started`,
`forked_skill_background_children`, `forked_skill_stop_task`,
`forked_skill_interrupt`, `forked_skill_background_refused`,
`forked_skill_in_agent`, `forked_skill_direct_command`,
`forked_skill_direct_command_stop_task`,
`forked_skill_direct_command_interrupt`,
`local_agent_foreground_stop_task` and
`local_agent_foreground_interrupt`, all `_20261014.ndjson`.

### E10: `EnterWorktree` / `ExitWorktree` (the CLI moves its own cwd)

`EnterWorktree` (2.1.257 bundle strings; 2.1.88 source for the
mechanism) creates or reuses `<repoRoot>/.claude/worktrees/<name>` on
branch `worktree-<name>` (nested names flatten with `+`), then
`process.chdir`s the CLI into it and records the move as a
`{"type":"worktree-state", ..., "worktreeSession":{...}}` transcript
row. The `path` variant enters an existing worktree of the same
repository (it must appear in `git worktree list`). `ExitWorktree`
chdirs back to the launch directory, writes `worktreeSession: null`,
and with `action: "remove"` deletes the directory and the branch (from
2.1.336, `action: "remove"` returns `is_error: true` when another live
Claude Code process is running in the same worktree). The
worktree is LOCKED while entered (`git worktree list --porcelain` shows a
bare `locked` line), so a plain `git worktree remove --force` refuses it;
AO's removal lifts the lock first (`gitops.Core.RemoveWorktreeForce`).
Resuming a session whose recorded worktree no longer exists prints a
notice on stderr, clears the binding and continues in the launch cwd
(verified 2.1.257).

The structured result rides the `user` envelope's `tool_use_result`
sibling exactly as E1 describes, beside a prose `tool_result` whose
wording varies (Created / Entered / Resumed / Reused):

```json
{"type":"user","message":{"role":"user","content":[
  {"type":"tool_result","tool_use_id":"toolu_1",
   "content":"Created worktree at /repo/.claude/worktrees/x on branch worktree-x"}]},
 "tool_use_result":{"worktreePath":"/repo/.claude/worktrees/x",
   "worktreeBranch":"worktree-x","message":"Created worktree ..."}}
```

`ExitWorktree` returns `{action:"keep"|"remove", originalCwd,
worktreePath, worktreeBranch?, tmuxSessionName?, discardedFiles (count),
discardedCommits (count), message}`.

No later envelope restates the cwd: `system/init` is the only
envelope that carries one, and it is emitted once. A subagent's
`EnterWorktree` (including an `Agent` launched with `isolation:
"worktree"`) is agent-scoped and its `user` row omits
`tool_use_result` like every sidechain result (§E2b).

AO handling (`internal/provider/claude/parse_worktree.go`,
`internal/app/app_worktree_follow.go`): the parser reads the
`tool_use_result` of a top-level, non-error result into
`EventWorkspaceChanged`; a top-level result without the structured
sibling is an `EventError` on the thread, never a guess from the prose.
The app moves the thread row to the reported directory when it is the
project root or a registered worktree of the thread's project, without
restarting the session (the process already lives there) and without
the idle gate that user-driven moves have. `action: "remove"` also
reattaches other threads on the deleted worktree to the project root the
way an outside removal does (their sessions stop, each is told why).
The CLI deletes the worktree before it writes the result, so from a
top-level `ExitWorktree` tool_use (any `action` but `keep`) until its
result, turn end or session end, the registry sweep leaves the calling
thread's session alone; a call that ends without a followed removal
sweeps the project again.
The CLI moves the transcript itself: on enter the file leaves the launch
cwd's slug dir (which keeps only `memory/`) for the worktree's slug dir,
with a `{"type":"relocated","relocatedCwd":...}` row and the
`worktree-state` row appended; on exit (`remove` verified) it moves back and the emptied
worktree slug dir is left behind. `--resume` from either directory finds
it and restores the recorded worktree cwd (`system/init.cwd` reports the
worktree; verified 2.1.257 in `-p` mode). The app's start-time
`settleClaudeTranscriptForWorkspace` is therefore a no-op after a followed
move and only acts when row and file disagree. The claude-tui provider's
PostToolUse hook carries the same
`tool_response`, so both providers share this path.

### E11: `CronCreate` / `CronList` / `CronDelete` and scheduled turns

The CLI's cron tools arm jobs that live only in its process and fire as
turns it starts itself. Like §E8 there is no task lifecycle and no wire
traffic between the ack and a fire, so an armed job is invisible to
every other "is this session busy" signal. Captured on 2.1.284
(2026-10-10, isolated spike):
[`cron_create_fire_20261010.ndjson`](../internal/provider/wirecaptures/claude/cron_create_fire_20261010.ndjson),
[`cron_loop_midturn_20261010.ndjson`](../internal/provider/wirecaptures/claude/cron_loop_midturn_20261010.ndjson)
and [`cron_spike_20261010.summary.json`](../internal/provider/wirecaptures/claude/cron_spike_20261010.summary.json).

Acks (`tool_use_result`):

| Tool | Input | Ack |
|---|---|---|
| `CronCreate` | `{cron, prompt, recurring?, durable?}` | `{id, humanSchedule, recurring, durable}` |
| `CronList` | `{}` | `{jobs: [{id, cron, humanSchedule, prompt, recurring, durable}]}` |
| `CronDelete` | `{id}` | `{id}` |

The `CronCreate` ack carries no cron expression; only the input and a
later `CronList` do. `CronDelete` of an unknown id answers `is_error:true`
with a string `tool_use_result` (`"Error: No scheduled job with id
'…'"`). `/loop` arms through the same `CronCreate`, runs its prompt once
in the same turn, and acks the same way. No key overlaps the §E2, §E5,
§E7 or §E8 markers.

The parser classifies by tool name, checks the ack shape, and keeps the
session's job table (`parse_cron.go`): an ack it cannot prove (an error,
a missing `id`, `recurring` or `jobs`) changes nothing. Every change
emits `EventScheduledJobs`, the full list with each job's latest
possible next fire. Triage keeps the list per thread beside the §E8
wakeup. The idle-session reaper treats a session as scheduled to resume
until the latest deadline of the wakeup and every job, plus the wakeup
grace. The update admission check and the conversation transfer guard
wait only for the wakeup and one-shot jobs: a recurring job never
counts as unfinished work, because the update restarts the backend and
the transfer stops the session, ending the job either way. The transfer
dialog names the recurring jobs it ends (`ListThreadRecurringJobs`).
The table dies with the parser, which lives exactly as long as the CLI
process; triage drops its copy whenever the process ends, as for the
wakeup.

**Fire shape.** A fire is a `command_lifecycle` bracket with a
CLI-minted uuid and no `queued` state: `started`, `system/status` (a
ScheduleWakeup wake also re-emits `system/init`), then a main-transcript
`transcript_mirror` batch holding a `queue-operation` enqueue (content =
the prompt), its dequeue, and the user row
`{type:"user", isSidechain:false, isMeta:true, promptSource:"system",
turnOrigin:"scheduled", uuid:<command_uuid>, message.content:<prompt>}`,
then the reply, `result` and `completed`. No user envelope reaches
stdout and no task lifecycle runs. A fire due during a busy turn is
held and runs once right after that turn's `result`. ScheduleWakeup
wakes share the shape and the `turnOrigin`. The parser emits the row as
an `EventUserText` with `origin:"scheduled"` under the fire's uuid
(triage persists `user:scheduled:<uuid>`, badged "Scheduled") and moves
the job table past the fire. History import keeps the same row
(`sessionimport.ScheduledTurnOrigin`).

**Deadlines.** Grammar and matching mirror the 2.1.284 bundle
(`cron_schedule.go`): five fields, each a comma list of `*`, `*/n`,
`a-b`, `a-b/n` or `n`, weekday 7 = 0, no names; local time; day of month
and day of week are ORed when both are restricted, where a field whose
set covers its whole range counts as unrestricted. The search sets the
wall clock as JavaScript's `Date` does, so a repeated hour matches at its
first occurrence; from inside its second occurrence, where those setters
name an instant already past, the parser keeps the anchor's instant and
takes its next minute, assuming the CLI fires such a past match at once.
Every match is strictly after its anchor. The CLI fires a
recurring job at its next match `i` plus a per-job delay of
`frac(id) x recurringFrac x o` capped at `recurringCapMs` (`o` is the gap
to the following match; a `*/n` minute job may instead fire up to
`cacheLeadMs` early) and a one-shot at its match or up to `oneShotMaxMs`
early. The `tengu_kairos_cron_config` flag may replace those constants at
runtime within a schema capping `recurringFrac` at 1 and
`recurringCapMs` at 30 minutes, so the parser bounds a recurring fire by
`i + min(o, 30m)` and a one-shot by `i`, which holds under every
permitted config. A fire's row names no job, so a fire at `t` re-anchors
every recurring job whose match is at or before `t` (its deadline only
moves later) and releases every such one-shot. A deadline that passes
with no fire leaves the job inert rather than protecting the session
forever; that also covers the CLI's age-out of recurring jobs.

### Subagent approvals carry `agent_id`

A subagent's tool ask reaches the client through the SAME
`control_request/can_use_tool` as the main agent's, with
`request.agent_id` set and NO `parent_tool_use_id` anywhere on the
envelope (spiked 2026-08-22 on 2.1.237, `--permission-mode default
--permission-prompt-tool stdio`: a haiku subagent's `Write` asked with
`tool_use_id`, `agent_id:"a40feadb631d41a04"`, `permission_suggestions:
[{type:"setMode", mode:"acceptEdits"}]`; a `deny` answer came back to
the subagent as an ordinary refusal). `agent_id` equals the task id that
`task_started` bound to the launching tool_use, which is how the ask
resolves to its launch scope. Under `read-only` (`dontAsk`) the same
ask is auto-denied and surfaces as `system/permission_denied` instead.

**AO resolves it in the parser** (`(*Parser).parseControlRequest` is a
method precisely because the task map is the only state that can answer
"which agent asked"). The resolved launch tool_use
lands on BOTH `ApprovalRequest.ParentToolUseID` and the
`ProviderEvent.ParentToolUseID`, which is what nests the approval row
under the agent's card and lights its "needs approval" pill; the prompt
itself is still presented by the thread's normal approval UI. The same
resolution applies to the `AskUserQuestion` branch, whose
`UserInputRequest` carries the identically-named field.

An `agent_id` this parser cannot resolve (it reconnected mid-agent)
leaves the scope EMPTY rather than guessing. Triage owns the fallback,
looking the requested tool's own persisted row scope up. A main-agent
ask carries no `agent_id` at all and stays unscoped.

Fixture:
[`can_use_tool_agent_id_20260822.ndjson`](../internal/provider/wirecaptures/claude/can_use_tool_agent_id_20260822.ndjson).

### Steering a running subagent from a client

There is NO stdin path that addresses a subagent (spiked 2026-08-22 on
2.1.237, `/tmp/spike-steer`). The outbound `user` envelope schema
accepts `parent_tool_use_id`, but the CLI's stdin consumer never reads
it for routing: two user envelopes sent while an agent ran (one with
the Agent's `tool_use_id`, one with its agent id) were both queued for
the MAIN agent and answered as its next turn once the subagent
finished; the sidechain never saw them. The TUI's steer is in-process
(`pendingMessages` on the task registry, drained at the agent's next
tool round) and has exactly three callers: the TUI's agent-view input,
the model's `SendMessage` tool, and the observer-report tool.

What a client CAN do is relay through the model, verified end to end:

1. `control_request {subtype:"background_tasks", tool_use_id}`, the
   Ctrl+B equivalent; see §control_request below. Unnecessary when the
   agent was launched async (§E5), because the main turn is already free.
2. Send the main agent a user message asking it to
   `SendMessage(to: <agentId>, message: ...)`. The tool answers
   `Message queued for delivery to <agentId> at its next tool round.`
   (ack shape: §"`SendMessage` ack").
3. The agent receives it before its next tool call as a hidden
   `agent_pending_messages` system-reminder attachment and can act on
   it (the spike agent quoted it back verbatim in its final summary).
   The delivery is on no stdout envelope and in no sidechain transcript
   (verified 2.1.257 against a live capture), so nothing observable
   marks the pickup: queued is the last thing the wire says.

Costs one short main turn per steer, and the steer lands only if the
agent makes at least one more tool call. A mid-flight `background_tasks`
has a visibility price, below.

---

## `assistant` envelope

### Top-level fields (outside `message`)

```json
{"type": "assistant",
 "message": { /* Anthropic Messages API message shape */ },
 "parent_tool_use_id": null,
 "error": null,
 "session_id": "...", "uuid": "..."}
```

### `parent_tool_use_id`: subagent streams

When a `Task` subagent is running, its assistant messages land on
the **parent session's** NDJSON stream. They're distinguished by
`parent_tool_use_id` (top-level) pointing at the parent Task's
`tool_use_id`. `session_id` stays the PARENT's id. There is no
per-subagent session multiplexing at the wire layer.

This applies to `user` (subagent tool_results) and `stream_event`
envelopes as well. `parent_tool_use_id` is always top-level.

### `message` sub-object

Standard Anthropic Messages API shape:
- `id`: message id. **Track this** to resolve
  `latest_turn.assistant_message_id` in the `turns` row (see
  [`turn-lifecycle.md`](../architecture/turn-lifecycle.md)).
- `role: "assistant"`, `model`, `type: "message"`
- `content: []` is an array of blocks:
  - `{type: "text", text}`
  - `{type: "thinking", thinking, signature}`
  - `{type: "tool_use", id, name, input, caller}`
  - `{type: "exit_plan_mode", ...}`: plan tool invocation
- `stop_reason`, `stop_sequence`, `stop_details`: per-assistant-message
  (distinct from turn-level `result.stop_reason`)
- `usage: {input_tokens, output_tokens, cache_*_tokens, ...}`
- `error: AssistantMessageError | null`: top-level envelope field, NOT
  inside `message`. Literal set:
  `authentication_failed | billing_error | rate_limit | invalid_request | server_error | unknown`

### Input streaming (`run_in_background: true` hint)

`input` on a tool_use block is the final assembled JSON. To see the
input being streamed token-by-token, enable
`CLAUDE_CODE_ENABLE_FINE_GRAINED_TOOL_STREAMING`, which causes
`stream_event` envelopes with `input_json_delta` deltas. Not
currently handled in our parser.

---

## Subagent stream forwarding (`--forward-subagent-text`)

**Verified 2.1.237, live spike 2026-08-23.** Which of a subagent's
content blocks reach the parent stream depends on HOW the agent was
launched, and one CLI flag lifts the difference.

### Two launch paths

The CLI decides asynchrony at the launch site, not from the tool input's
absence:

```js
// 2.1.237 bundle, Agent/Task launch
const runAsync = !isTeammate && input.run_in_background !== false;
```

So an Agent/Task call is **async unless `run_in_background: false` is
explicitly passed**. An async agent's progress emitter forwards EVERY
assistant and user message it produces, parented to the launch. A
synchronous (inline, awaited) agent goes through the Task tool's own
`onMessage`, which filters:

```js
// 2.1.237 bundle, Task tool onMessage
if (!forwardSubagentText && block.type !== "tool_use" && block.type !== "tool_result") continue;
```

Its text, thinking, and final answer therefore never leave the CLI. They
exist only in the agent's own sidechain JSONL. From the outside this
looks like a starved agent: a wall of tool rows with no prose, no
reasoning, and no report, while agents that defaulted to background on
the same session stream normally.

### The flag

```
--forward-subagent-text   Forward subagent text and thinking blocks as
                          assistant/user messages with parent_tool_use_id
                          set (only works with --print and
                          --output-format=stream-json)
```

It sets `forwardSubagentText`, which lifts the filter above and also
stops the subagent's thinking display being forced to `omitted`. It only
RELAXES a filter (an agent that already forwards everything is
unaffected), so AO passes it unconditionally (`session_spawn.go`).

**Version floor: 2.1.211.** Bisected against published linux-x64 builds:
absent in 2.1.209 and 2.1.210, present in 2.1.211, 2.1.212, 2.1.213,
2.1.214 and 2.1.237.

Live A/B on 2.1.237 with one inline (`run_in_background: false`) Explore
agent: without the flag the parent stream carries the agent's Bash
`tool_use`/`tool_result` pairs and nothing else; with it, the same run
additionally carries `assistant`/`thinking` and `assistant`/`text`
envelopes parented to the launch.

### What neither path forwards: subagent compaction

A subagent's `system/compact_boundary` and its `isCompactSummary` user
row never reach parent stdout on either launch path, flag or no flag
(observed live 2026-09-01, two auto-compacts in one async agent: zero
stdout envelopes for either row). They exist only in the agent's
sidechain JSONL — and in the sidechain `transcript_mirror` feed, which
carried each pair within ~0.5s of the compaction, boundary and summary
in one batch (2.1.257). The rows chain as they do on disk
([compact_boundary ordering](#session-jsonl-compact_boundary-ordering));
how 2.1.280 batches its attachment layout is unobserved, and nothing
depends on it. AO's mirror handling deliberately drops batches for
stdout-streaming agents to avoid duplicating their deltas; the
compaction tap (`parse_transcript_mirror.go`) is the carve-out that
forwards these two row shapes, plus attachment rows while a boundary
waits for its summary, so the divider lands at its real position.
Nothing else delivers them: completion never reads the transcript.

### The subagent's opening prompt

The inline path ALSO echoes the task prompt the CLI handed the agent, as
a parented `user` envelope. The async path does not. An async agent's
prompt is on the wire nowhere at all.

```json
{"type": "user",
 "uuid": "16630705-4c37-4ca6-8308-61d136289247",
 "parent_tool_use_id": "toolu_01SjD…",
 "subagent_type": "Explore",
 "task_description": "map surfaces",
 "session_id": "…",
 "timestamp": "…",
 "message": {"role": "user", "content": [{"type": "text", "text": "…"}]}}
```

No `isReplay`, no `isMeta`. The `uuid` equals the FIRST user row's uuid
in the agent's `subagents/agent-<id>.jsonl`. AO does not wait for that
row to order the prompt. The Agent/Task launch input creates
`user:subagent-prompt:<launchID>` immediately, before child output. The
inline echo or transcript projection stamps this uuid onto that row in
place. An async agent therefore has its opening prompt while it runs,
even though ordinary stdout never carries the echo.

Content is usually a one-element text block array; a bare string is the
same fact in the other shape. The `isMeta` / `isCompactSummary` /
`isVisibleInTranscriptOnly` rows that ride the same envelope shape are
CLI machinery and are not prompts.

---

## Agent effort

Source-read from the 2.1.321 bundle. The `Agent` tool takes an optional
`effort` input. A subagent runs at the first of:

1. the `CLAUDE_CODE_EFFORT_LEVEL` environment override;
2. the launch's `input.effort` (ignored for `subagent_type: "fork"`);
3. the agent definition's frontmatter `effort`;
4. the nearest effort layer above it: an effort an enclosing agent's launch
   named (or took from rule 3 or 5), whatever the subagent's model;
5. `CLAUDE_CODE_SUBAGENT_EFFORT` (2.1.316+), when it names a tier;
6. the session's effort, if the subagent runs on the model it was picked
   for (`pickedEffortModel`: the main loop's model when the outermost launch
   ran, carried to nested launches); else (2.1.317+) the subagent model's
   effort from the user's Claude settings (`modelSettings.<model>.effortLevel`,
   else a settings-wide effort), else that model's default. Before 2.1.317
   the session's effort applied whatever the model.

Models compare as one ID with or without the `[1m]` marker. A fork runs on
its launcher's model with its launcher's layers, so at its launcher's
effort. The result is clamped to the subagent's model: `xhigh` or `max` the
model does not offer becomes `high`, and a model with no effort tiers runs
with none. With no explicit effort, an experiment may lower it. Behind
another experiment the input also takes `"lower"` or `"higher"`, a one-tier
step from the computed effort; with the experiment off the CLI drops it.

The `model` input is an alias (`sonnet`, `opus`, `haiku`, `fable`). An alias
naming the launcher's own model family keeps the launcher's model; any other
takes the alias's target, the `resolvedModel` of its `initialize` models row.
A fork ignores it. With no input the agent definition's model applies, which
AO does not see.

A §E6 resume runs at the effort the launch named, which the agent's
`.meta.json` records, else through the same rules with the session's effort
at resume time and the `pickedEffortModel` the metadata recorded at launch.
`SendMessage` takes no effort.

`/effort` replies that move the session's effort: `Set effort level to
<tier>…`; `Effort '<x>' exceeds the cap for <model> set by your settings or
organization; set to '<y>' instead…` (sets `<y>`); and `Effort level set to
auto…`, `Effort set to auto for this session, but CLAUDE_CODE_EFFORT_LEVEL=…`
and `Cleared effort from settings, but CLAUDE_CODE_EFFORT_LEVEL=…`, after
which the session runs at an effort AO cannot name.

What reports the effort a subagent ran at:

- `agent_metadata.effort` does not: it is the launch's named input only
  (`...zt&&{effort:zt}`, `zt=fork?void 0:step??input`), beside
  `pickedEffortModel`.
- `task_started` and the stdout assistant envelopes carry no effort.
- Each session-mirror `assistant` row carries `effort`, the
  `output_config.effort` its API request sent
  (`KS=typeof zy==="string"&&Yk(zy)?zy:void 0` with
  `zy=Ac.output_config?.effort`), absent when the request named none. A
  subagent's rows are in its `subagents/agent-<id>.jsonl` mirror.
- claude-tui sees each subagent request's `output_config.effort` at the
  gateway.

AO (`internal/provider/claude/subagent_effort.go`):

- `meta.run_effort` is the effort the agent's request ran at: from the
  first mirrored row of the agent that names a tier, or claude-tui's first
  subagent request (`""` when it named none). It lands on the row the
  agent's task is bound to, so a §E6 resumed round records its own on the
  carrier. Each mirrored row counts once by `uuid`, so a row delivered
  again after a resume does not label the later round. Rows that arrive
  before `task_started` bind the agent wait for it unless
  `agent_metadata.toolUseId` names the launch, and an effort whose launch
  the mirror has not delivered yet rides that launch's tool start;
  ownerless metadata (a forked skill) records nothing. A resumed round's
  row that precedes its own `task_started` is not attributed.
- `meta.inherited_effort` is the effort shown until then: what the agent
  runs at when its launch names none, stamped only where rules 4 and 6 prove
  it. Under a named effort, and for a fork, it is the launcher's effort,
  stamped at launch. Otherwise it is the session's effort at launch, stamped
  when the agent's first envelope reports a model equal to the picked one
  (the main loop's latest response model) and never for another model. A
  CLI before 2.1.317 (`system/init.claude_code_version`, seeded from the
  installed version; unknown takes the 2.1.317 rule) gets it at launch. A
  §E6 resume carrier gets it on the same terms with the session's effort at
  resume time.
- `meta.requested_model` is the model the launch's alias resolves to
  through the CLI's alias map.
- The session's effort starts at the resolved `--effort` and follows the
  `/effort` replies above. claude-tui never sees the terminal's `/effort`, so
  its reconstructor stamps each assistant envelope with the request's
  `output_config.effort` (`ao_request_effort`, `""` when absent); the
  parser takes a main-loop one as the session's effort. The CLI clamps it to
  the main model, so a `high` request on a model without `xhigh` or `max` may
  stand for one of them: stamps under it also get
  `meta.inherited_effort_alternatives`, the tiers that model lacks (both
  when the catalog does not know it). A `/effort` reply clears them.
- A resume of an agent an earlier process launched restores the effort the
  launch named and its model from the thread's history
  (`claude.Config.AgentLaunchByTask`), so launches nested in the resumed
  round inherit it. One that named none has no recorded picked model, so its
  carrier gets no `inherited_effort`.
- A relative `"lower"`/`"higher"` names no effort AO can reproduce, so the
  row shows none until `run_effort` arrives, and launches nested inside it
  inherit none.
- A row's stamps are written once: triage keeps an existing row's stamp state
  when its tool start is delivered again, adds a stamp only through a
  meta-only update to a row without one, and holds a report that arrives
  before its row (`internal/triage/launch_effort.go`). An effort and its
  alternatives settle as one stamp.

The row shows `run_effort`, else `input.effort`, else `inherited_effort`; a
resume carrier shows its `run_effort`, else the launch's named effort, else
its own `inherited_effort`. The effort is clamped against the catalog entry
of the subagent's model, else its requested model; an alias the parser could
not resolve shows an effort only when every catalog model of its family
agrees on it (`frontend/src/lib/stores/subagentEffort.ts`). With
alternatives, it shows one only when the effort and every alternative clamp
to the same tier on that model.
Until `run_effort` arrives, frontmatter effort, `CLAUDE_CODE_EFFORT_LEVEL`,
`CLAUDE_CODE_SUBAGENT_EFFORT` and the experiments are not visible to AO, so
an `inherited_effort` can differ from the effort the CLI used.

---

## Error envelope shapes

API failures land on three loosely-coupled shapes. Both providers
must emit them in roughly this order; the parser pins the surfaces
so a future SDK schema change is a visible code change rather than a
silent UI freeze.

### `system.api_retry` - retry progress

While Claude retries an overloaded or transiently-failed provider
request, it emits `system` envelopes with `subtype:"api_retry"`.
Current Claude Code builds put retry fields at the top level:
`attempt`, `max_retries`, `retry_delay_ms`, `error_status`, `error`,
`session_id`, and `uuid`. Older/alternate builds wrapped equivalent
fields under `data`. Agent Overflow normalizes both shapes into
`EventAPIRetry` metadata so the timeline row can render the latest
retry attempt and status.

⚠ Retries that recover leave NO wire trace beyond these envelopes,
but they DO leave deferred `system/api_error` rows in the session
JSONL, written **at the next user send** with a **stale parentUuid**.
That file-side artifact (not a wire shape) breaks resume topology; see
[§Session JSONL: deferred `system/api_error` rows](#session-jsonl-deferred-systemapi_error-rows-stale-parents).

### `system.api_error`: the live-wire twin of `api_retry` (2.1.237)

One retryable API failure produces BOTH envelopes. `api_retry` is the
flattened SDK message; `api_error` is the plain-data snapshot the REPL's
own retry banner renders, and it is the richer half:

```json
{"type":"system","subtype":"api_error",
 "error":{"message":"...","status":529,"request_id":"req_...",
          "formatted":"...","connection":null,"is_network_down":false,
          "rate_limits":null},
 "retryAttempt":1,"maxRetries":10,"retryInMs":1000}
```

Read both, and normalize them onto ONE `EventAPIRetry`. Triage upserts a
single per-turn row keyed `retry:<turnIndex>`, so the pair collapses onto
one row instead of double-rendering one failure, and a build that emits
only one of the two produces the same surface either way.

Every counter is spelled differently across the two, and `api_error`
itself has two spellings (SDK schema vs the internal object the
passthrough serializer emits), so each counter accepts its whole alias
set:

| Meaning | `api_retry` | `api_error` (schema / internal) |
|---|---|---|
| attempt number (1-indexed) | `attempt` | `retry_attempt` / `retryAttempt` |
| retry ceiling | `max_retries` | `max_retries` / `maxRetries` |
| backoff | `retry_delay_ms` | `retry_in_ms` / `retryInMs` |
| HTTP status | `error_status` (flat) | `error.status` (nested) |
| display copy | `error.message` | `error.formatted`, preferred over `.message` |

`error.formatted` is the CLI's own display string, so prefer it. Reading
only `error.status` (or only the flat `error_status`) loses the transient
classification for an overloaded-upstream 529 that arrived on the other
envelope.

### `assistant.error`: closed-set enum on the assistant envelope

When the API rejects a prompt mid-turn, the SDK populates the
top-level `error` field on the `assistant` envelope (alongside the
existing `message` content). The string is a closed enum from the
agent SDK:

| Enum | Meaning |
|---|---|
| `authentication_failed` | OAuth/key invalid; user needs to `/login` |
| `billing_error` | Payment / org-level billing problem |
| `rate_limit` | Quota exhausted on the request's model |
| `invalid_request` | Malformed request, usually a prompt-too-long carve-out |
| `server_error` | 5xx from the Anthropic API |
| `max_output_tokens` | The model emitted enough tokens to hit the cap |
| `unknown` | SDK fallback for anything outside the closed set |

Older/alternate SDK shapes may put the same enum under
`message.error`; the parser treats that as a compatibility fallback
while preferring the documented top-level field.

Per the agent SDK source, `assistant.error` is followed by a
`result{is_error:true}` envelope that closes the turn through the
normal wire path. Parser emits the assistant.error as a fatal
`EventError` tagged `expect_turn_complete:true` so triage waits for
the wire turn-complete instead of synthesizing a duplicate.

### `result` error subtypes: `SDKResultError`

The Python agent SDK's `SDKResultError` discriminator names four
subtypes the result envelope can carry:

- `error_during_execution`: runtime error (also the carrier for
  user-aborted turns; see `interrupted` heuristic below)
- `error_max_turns`: auto-turn cap reached
- `error_max_budget_usd`: cost cap reached
- `error_max_structured_output_retries`: structured-output
  validator retry cap exhausted

`subtype:"success"` with `is_error:true` is the carve-out for "the
API call succeeded as a transport but the assistant flagged the
turn". The assistant.error path produces this exact shape.

### `terminal_reason`: telemetry-only enum (12 values)

Some result envelopes carry an additional `terminal_reason` field
naming the precise wire-level reason the SDK terminated the turn:

`end_turn`, `max_tokens`, `tool_use`, `stop_sequence`, `pause_turn`,
`refusal`, `cancelled`, `interrupted`, `aborted`, `timeout`,
`network_error`, `unknown`.

The parser keeps this on the raw line for replay/debug. It is not
carried into normalized turn-complete metadata, and triage does NOT
branch on it. The actionable signals are `subtype` and `is_error`.

---

## `stream_event`: streaming deltas

**Only emitted when** `include_partial_messages: true` is set on the
session options. Passes through the Anthropic Messages API SSE payload
verbatim.

```json
{"type": "stream_event",
 "parent_tool_use_id": null,
 "event": {
   "type": "content_block_delta",
   "index": 0,
   "delta": {"type": "text_delta", "text": "hello"}
 }}
```

### Inner `event.type` values
- `message_start`: opens an assistant message
- `content_block_start`: `{index, content_block: {type: "text"|"thinking"|"tool_use", ...}}`
- `content_block_delta`: `{index, delta: {type: ..., ...}}`
- `content_block_stop`: `{index}`
- `message_delta`: mid-message `stop_reason` / `usage` updates
- `message_stop`: closes an assistant message; one the CLI produced itself
  for a response it stopped reading carries `abandoned_blocks` on the
  envelope (§`abandoned_blocks` below)

### Delta types
- `text_delta: {text}`: ✅ handled
- `thinking_delta: {thinking}`: ✅ handled
- `signature_delta: {signature}`: ✅ read for its tag, never emitted. It
  arrives after a thinking block's `thinking_delta`s and before its
  `content_block_stop`, and flows even when the `thinking` text is
  redacted. The parser keeps it until the block stops
  (§The signature tag).
- `input_json_delta: {partial_json}`: ❌ unhandled (fine-grained tool streaming)

### `message_stop` vs `result`

`message_stop` is per-assistant-message (one per assistant turn in
the API stream). `result` is per-CLI-turn (fires after the final
`message_stop` and any trailing tool round-trips settle). `result`
remains authoritative for the cumulative turn payload (token usage,
cost, terminal_reason). But it is
**not** the only signal that the round has ended; see soft-round-close
below.

### `abandoned_blocks`: a response cut short (2.1.300+)

When the byte watchdog stops reading a response (no bytes for
`CLAUDE_BYTE_STREAM_IDLE_TIMEOUT_MS`, default 180 s, clamped to 10 s
through 30 min), the CLI closes it itself: a `content_block_stop` for any
open block, then a `message_stop` whose ENVELOPE (not the inner event)
carries `abandoned_blocks`:

```json
{"type": "stream_event", "event": {"type": "message_stop"},
 "parent_tool_use_id": null, "api_message_id": "msg_01",
 "abandoned_blocks": {"api_message_id": "msg_01", "from_block_index": 1}}
```

Every content block of that response at `from_block_index` and above was
streamed but has no assistant message and never will: it is not in the
transcript. `from_block_index` is the count of blocks whose assistant
message was already emitted, so 0 means the whole response; it can exceed
every index seen, in which case nothing visible was lost. What follows is
unspecified by the key: in captures, a synthetic `isSynthetic:true` user
nudge, then a continuation `message_start` when at least one block had
finished, or a non-streamed retry (`assistant` under a new id, no
`message_start`) when the stall was inside block 0. 2.1.284 does not send
the key. The CLI's close events hardcode `parent_tool_use_id: null`, and
subagent output never streams, so there is no scoped signal; a subagent's
stall delivers its partial message whole and a retry under a new id.

`api_message_id` (2.1.300+) sits on every stream_event envelope of a
response, `message_start` through `message_stop`, and on the CLI's own
close events; absent from older CLIs and from plugin-rewritten events.

AO: the parser names each block's response on its `content_block_start` /
`content_block_stop` meta (`apiMessageId`, from the envelope key or the
scope's `message_start`) and turns the `message_stop` into
`EventBlocksAbandoned`. Triage never rewrites the rows the blocks streamed
into; it writes one `notification` row (`meta.kind: abandoned_blocks`,
`meta.item_ids`) after them. The store serves each named row with the
record's id (`Item.discardedBy`, `decorateDiscardedRows`) and stamps the
rows when the record is written, so the muted marking holds whether or
not the record is in the loaded window
([decisions](../decisions.md#streaming-and-reveal)).

### Soft round close: `message_delta.stop_reason`

The wire-typed signal that the parent assistant has stopped emitting
content for the current round is
`stream_event.message_delta.delta.stop_reason`, **gated on
`parent_tool_use_id == null`** to exclude subagent messages. Treat
the following stop_reasons as round-end:

- `"end_turn"`: model decided it was done
- `"stop_sequence"`: model emitted a configured stop sequence
- `"refusal"`: content policy refusal

Do **not** treat these as round-end:

- `"tool_use"`: model paused to call a tool; more text follows the
  tool_results in the same round
- `"pause_turn"`: model explicitly asked for more time
- `"max_tokens"`: model truncated; the harness may auto-continue

Why this matters: with a `local_agent` subagent in flight, the CLI
withholds `result` until the subagent completes. Without consuming
the message_delta signal, the working indicator stays on for the
duration of the subagent runtime even though the parent is idle.

The top-level `assistant` envelope's `message.stop_reason` is `null`
in both partial and final snapshots. Only the partial-messages
`message_delta` event carries the actual model stop_reason. Without
`--include-partial-messages`, this signal is unreachable; the
adapter always sets that flag (see `parse_stream.go`).

See [`docs/architecture/turn-lifecycle.md`](../architecture/turn-lifecycle.md)
for how triage absorbs the soft signal and the trailing `result`
envelope idempotently.

---

## Extended thinking: opting in via `--thinking-display`

Captured against `claude --version` 2.1.132, OAuth-subscription auth.
The investigation log lives in
[`internal/provider/wirecaptures/claude/opus47_thinking_summary.json`](../internal/provider/wirecaptures/claude/opus47_thinking_summary.json)
and the two raw NDJSON fixtures
[`opus47_thinking_redacted.ndjson`](../internal/provider/wirecaptures/claude/opus47_thinking_redacted.ndjson)
and
[`opus47_thinking_summarized.ndjson`](../internal/provider/wirecaptures/claude/opus47_thinking_summarized.ndjson).

### Two independent knobs

The Anthropic API treats these as **orthogonal**:

- `thinking.type`: whether and how the model thinks
  (`adaptive` / `enabled` / `disabled`). CLI flag: `--thinking`.
- `thinking.display`: how the resulting thinking is surfaced on the
  wire (`summarized` / `omitted`). CLI flag: `--thinking-display`.

The CLI flags map 1:1 to those API fields. Both are **hidden from
`claude --help`** but the binary validates the choice set. The
display knob is the one that controls whether `thinking` text reaches
the parser; the mode knob controls the underlying reasoning behavior.

### Default behavior per model

Same prompt, same flags as `session.go#buildArgs`, only the model differs:

| Model | API default for `thinking.display` | `thinking` text on wire | `thinking_delta` events |
|---|---|---|---|
| `sonnet` / `claude-sonnet-4-6` | `summarized` | populated | yes |
| `claude-opus-4-6` | `summarized` | populated | yes |
| `claude-opus-4-7` (current Opus) | **`omitted`** | **empty** (signature only) | **none** |

Opus 4.7 still emits a `thinking` content block (the block boundary
and `signature` come through normally), but the `thinking` field is an
empty string and no `thinking_delta` events fire. Anthropic documents
this change explicitly on
[the Opus 4.7 release notes](https://platform.claude.com/docs/en/about-claude/models/whats-new-claude-4-7#thinking-content-omitted-by-default):
display defaults to `omitted` for Opus 4.7 and the caller must
explicitly set `display: "summarized"` to restore text.

### The opt-in flag

Adding `--thinking-display summarized` to the existing invocation
restores the thinking flow on Opus 4.7. It's a no-op for Sonnet 4.6
and Opus 4.6 (those already default to `summarized`).

With the flag set:

- `assistant.message.content[].thinking` is populated.
- `stream_event` emits `thinking_delta` deltas alongside the existing
  `signature_delta`. `parse_stream.go` maps `thinking_delta` to
  `EventThinking`.
- The `signature` is identical regardless of display mode; it carries
  the encrypted full thinking and is required for multi-turn
  continuity. Switching `display` between turns is supported.

What "summarized" means is intentionally fuzzy. The Anthropic public
docs describe it as a *summary* of the model's full thinking, processed
by a different model from the target, and note that for Claude 4 the
raw chain of thought is not returned via the public API (sales-team
contact required). Empirically though, the surfaced text reads as
first-person reasoning with self-corrections, planning, and
uncertainty. See Sonnet 4.6's thinking block in
[`ndjson_bash.log`](../internal/provider/wirecaptures/claude/ndjson_bash.log). Treat the
output as legitimate thinking content for UX purposes; treat the
"summary" framing as the documented API contract, not as evidence
that the text is lossy. Anthropic notes that "the first few lines of
thinking output are more verbose, providing detailed reasoning that's
particularly helpful for prompt engineering purposes."

Billing: you're charged for the FULL underlying thinking tokens, not
the visible characters. `summarized` vs `omitted` only changes what
the wire surfaces, not what you pay.

`--thinking-display omitted` keeps the redacted shape. Setting
`--thinking enabled|adaptive` without a display flag does NOT flip
display; the display knob is the load-bearing one.

### The signature tag: narration blocks

A thinking block's `signature` is base64 of a protobuf message. Field 2
of that message holds a message whose field 1 is a header, and the
header's field 8 is a short UTF-8 tag. Every other field is opaque.
Observed tags:

| Tag | Block |
|---|---|
| `thinking` | Reasoning. |
| `narration` | Prose the model wrote for the user: a status note or a summary of what it found. |

The tag is present on 2.1.302 and 2.1.321. A 2.1.132 signature
(`opus47_thinking_summarized.ndjson`) carries none. A reader keeps the
last occurrence of each field, as a protobuf reader does for a
non-repeated field.

The tag is known only once the signature has arrived, which is at the
block's end on every path:

| Path | Where the signature is |
|---|---|
| Streamed block | `signature_delta`, after the last `thinking_delta`. `content_block_start` carries `signature: ""`. |
| `assistant` envelope (a never-streamed message, every subagent block) | `content[].signature` |
| Session JSONL and `transcript_mirror` rows | `message.content[].signature` |

`sessionimport.ThinkingTag` decodes it. A signature that is empty, not
base64, not a well-formed message, over 256 KiB, or without the tag is
untagged, and the block is handled exactly as before.

For a `narration` block the adapter sets `provider.MetaNarrationKey`
(`"narration": true`) on the event that settles the block:

- the streamed block's `EventContentBlockStop`;
- the recovered block's content-bearing `EventContentBlockStop`;
- the transcript reader's `EventThinking`, which the mirror forwards
  with its snapshot marker.

Triage and the import writer store that block as an `assistant_text` row
carrying `"narration": true` in its meta, under the thinking item id and
payload id it would otherwise have had. A streamed block is a `thinking`
row until its stop. A block that never stops (interrupt, error, a
boundary settle) stays one. Compaction reasoning is never converted.

The parser holds a streamed block's signature from its first
`signature_delta` to its stop, and releases it at the scope's
`message_stop`, the next block start on the same index, the turn
boundary and session close.

### Empirical (same prompt, claude-opus-4-7)

| Extra flags | `thinking` chars | `thinking_delta` events |
|---|---|---|
| none | 0 | 0 |
| `--effort max` | 0 | 0 |
| `--thinking adaptive` | 0 | 0 |
| `--thinking-display omitted` | 0 | 0 |
| `--thinking-display summarized` | 343 | 6 |
| `--thinking adaptive --thinking-display summarized` | 233 | 5 |
| `--thinking enabled --thinking-display summarized` | 326 | 4 |

`--effort` (low / medium / high / xhigh / max) scales the thinking
budget. On Opus 4.7 with display=summarized: low → ~650 chars,
high/max → ~1180 chars on a "prove infinitude of primes" prompt.

### Caveats

- Both flags are **undocumented** in CLI help. They map cleanly to
  the documented API fields, but the CLI surface isn't part of any
  stability contract, so they may change or disappear.
- `--betas interleaved-thinking-2025-05-14` (and any other custom
  beta) is rejected with `Custom betas are only available for API key
  users. Ignoring provided betas.` under OAuth auth. The
  `--thinking-display` flag is the only opt-in path on the
  subscription tier.
- This had a regression window: on CLI 2.1.128 the flag was no-op for
  Opus 4.7 (anthropics/claude-code#56356). On 2.1.132 it works as
  documented. Older binaries in the wild may still no-op.

### Adapter implications

Adding `--thinking-display summarized` to `buildArgs` is a one-line
change that unlocks Opus 4.7 thinking while staying a no-op for
Sonnet 4.6 and Opus 4.6 (already default). No parser changes are
required. `parse_stream.go` already routes `thinking_delta` to
`EventThinking`, and `parse_assistant.go` already extracts the
`thinking` content block from the assistant envelope.

---

## `control_request`

Bidirectional control channel shared by the CLI and the client. The CLI
emits inbound control_requests for approval (`CanUseTool`) and
`exit_plan_mode`; the client can emit outbound control_requests to
interrupt a turn or stop a backgrounded task. Responses use
`control_response` envelopes keyed by `request_id`.

### Inbound (CLI → client)

Handled by `parse_control.go`, gated behind a `bytes.HasPrefix` check in
`session.readLoop` so streaming text/thinking lines don't pay a second
`json.Unmarshal`.

- `subtype: "can_use_tool"`: approval for a tool invocation. Includes
  `tool_name`, `input`, optional `permission_suggestions`,
  `updatedInput` / `updatedPermissions` for the approval round-trip.
- `subtype: "exit_plan_mode"`: plan-mode exit signal with proposed
  plan markdown.

### Outbound (client → CLI)

The CLI accepts several control_request subtypes on the stdio
`--input-format stream-json` channel. The full schema list lives in the
CLI binary; the subtypes we use or plan to use:

- `subtype: "interrupt"`: abort the current turn. No additional params.
- `subtype: "stop_task"`: kill a specific backgrounded task (Bash with
  `run_in_background:true` OR Task subagent). Takes `task_id` (the id
  from `system/task_started`). See [§stop_task](#stop_task) below.
- `subtype: "background_tasks"`: background an in-flight FOREGROUND
  task (Bash or subagent), the control-request form of Ctrl+B. Optional
  `tool_use_id` targets the one task started by that tool_use block;
  omitted, it backgrounds every foreground task, a shape AO never
  sends, because the button that reaches it names a single row
  (`Session.BackgroundTask` refuses a blank id). Verified 2.1.237
  (2026-08-22 spike) on a foreground `local_agent`: reply
  `{subtype:"success", response:{backgrounded:true}}`; the CLI then
  emits `system/task_updated {patch:{is_backgrounded:true}}` (a
  non-terminal patch, and `NormalizeTaskTerminalStatus` must keep ignoring
  it), `system/background_tasks_changed` listing the agent, the Agent's
  tool_result arrives in the §E5 async-ack shape
  (`tool_use_result.{isAsync, status:"async_launched", agentId}`), and
  the blocked turn ends with a normal `result`; completion later
  arrives as `task_updated`/`task_notification` as for any async agent.

  **`response.backgrounded` is checked, not assumed.** The CLI answers
  `subtype:"success"` for any well-formed request, including one whose
  `tool_use_id` matched no live foreground task, so success alone would
  flip a still-streaming row to "backgrounded" in the UI. AO returns a
  descriptive error when the flag is false or absent. A running forked
  Skill is always refused this way (2.1.284, §E9).

  **AO turns the non-terminal patch into
  `EventSubagentBackgrounded`** (`parseTaskBackgroundedPatch`), keyed on
  the launch tool_use, with `SubagentBackgroundedMeta{taskId}`. It is
  the earliest typed statement that ordinary sidechain forwarding stopped,
  so the parser binds subsequent `transcript_mirror` rows to the same launch.
  The branch
  deliberately does NOT clear the parser's liveness flag: signal (5)
  must stay armed so the §E5 ack that follows ~40ms later still reads
  as an ack rather than the agent's real result (regression:
  `TestParseTaskUpdated_BackgroundedPatchKeepsLiveAgentTask`, alongside
  commit 230cd078's `running`-patch twin). A patch carrying BOTH a
  terminal status and `is_backgrounded` stays a terminal.

  Fixture:
  [`background_tasks_control_20260822.ndjson`](../internal/provider/wirecaptures/claude/background_tasks_control_20260822.ndjson),
  covering the full round trip including our outbound control_request and the
  CLI's control_response, neither of which produces an event.
  **Ordinary-stdout visibility price:** an agent backgrounded mid-flight
  streams NOTHING further through `--forward-subagent-text`: zero sidechain
  envelopes after the ack (only
  `system/task_progress` counters and its Bash calls' own
  `task_started`/`task_notification` bookends leak through), whereas
  an agent launched async streams its sidechain fully (92 of 92 §E5
  launches in AO logs 2026-08-15 → 08-22 have rows after their ack).
  With `--session-mirror`, the same sidechain rows continue live as
  `transcript_mirror` frames. Its full transcript also remains in the
  `task_notification.output_file` (sidechain JSONL, `isSidechain:true`,
  including `attachment` rows), which AO never reads: completion takes
  the agent's report from the notification `summary`.
- `subtype: "set_permission_mode"`: switch the live session's permission
  mode (Plan ↔ chat ↔ accept-edits ↔ bypass). Takes `mode`. Escalating to
  `bypassPermissions` is REJECTED unless the process was launched with
  `--allow-dangerously-skip-permissions` / `--dangerously-skip-permissions`
  (error: "Cannot set permission mode to bypassPermissions because the
  session was not launched with --dangerously-skip-permissions"; verified
  2.1.205). AO restarts the session for that transition instead.
- `subtype: "set_model"`: switch the live session's active model. Takes
  `model` (the same string `--model` accepts) and optionally
  `system_prompt`. Those two are the subtype's whole parameter set in
  the 2.1.219 dispatcher (binary disassembly, 2026-08-12). Verified on
  2.1.205: the CLI acks immediately even mid-turn, the in-flight turn
  finishes on the previous model, and the next turn (plus the fresh
  `system/init` it emits) runs on the new one. A `[1m]`-suffixed model
  string is accepted and switches the CONTEXT TIER live too: the
  `context-1m-2025-08-07` beta header appears on (or disappears from)
  the next API request (verified 2.1.219 via a local
  `ANTHROPIC_BASE_URL` capture sink, 2026-08-12). Used by AO's config
  reconciler (`app_session_config.go`) so a model or context-window
  change never kills a working session. The CLI also echoes a replayed
  user envelope containing
  `<local-command-stdout>Set model to ...</local-command-stdout>`.

  From 2.1.307 the ack can wait up to 15 s while the API confirms the
  model (changelog; not observed on the wire), so AO gives `set_model` a
  20 s silence budget (`SetModelControlRequestTimeout`) instead of
  `DefaultControlRequestTimeout`. `controlRequestTimeoutFor` in
  `session_control.go` chooses every request's budget.

  Models without effort need no process reset when switching: the CLI's
  request builder suppresses `output_config.effort` for unsupported models,
  even if the session retains an effort preference. Source:
  `src/services/api/claude.ts#configureEffortParams`; installed bundle checked
  2026-09-08 (`if(!lh(d)){delete t.effort;return}`). Switching back applies
  the selected tier through `/effort`. Reselecting a preferred model after a
  fallback likewise uses `set_model`, not session teardown.

  **`system_prompt` (bundle-read 2.1.214 / 2.1.219 / 2.1.237, NOT
  spiked against a live CLI).** The field is `@internal` and appears in
  no changelog entry, so everything here is `rg -a -o -N` over the
  shipped bundles:

  - **Validation is up front and strict.** `system_prompt` must be a
    non-empty string when present: `{ok:false, error:"set_model:
    system_prompt must be a non-empty string when present"}` otherwise.
    There is therefore **no revert-to-built-in form**: a session that
    started with `--system-prompt-file` can only get the CLI's own
    prompt back by respawning without the flag.
  - **The model gates the prompt.** The handler resolves and validates
    the model FIRST; an unrecognized or disallowed model answers
    `{ok:false}` with the prompt untouched, and marks telemetry
    `system_prompt_switch: "model_switch_rejected"`. A rejected
    `set_model` means **neither** axis applied, never "the model failed
    but the prompt landed".
  - **The setter is an unguarded assignment.**
    `setSystemPrompt:(v)=>{p.systemPrompt=v}` onto the same slot
    `--system-prompt-file` fills at spawn (the flag is read into that
    string before the query starts). So populating an EMPTY slot is not
    a special case: turning an override on live is as valid as swapping
    one for another.
  - **Old builds and other transports ack without applying.** The
    field's own schema doc says so. That is the one failure mode with no
    wire signal at all.
  - **Success says nothing.** The payload is a bare `{ok:true}`, with no
    applied model, no confirmation the prompt landed. A family-alias
    step-down also answers ok (telemetry `model_switch:
    "family_alias_stepped_down"`), so `get_settings` is the only channel
    that reports what is actually running.

  AO never sends `system_prompt`: a prompt change applies at the
  thread's next session start
  ([prompt-tool-overrides.md §Reconcile semantics](../specs/prompt-tool-overrides.md#reconcile-semantics-what-a-settings-edit-does-to-a-live-session)).
- `subtype: "set_max_thinking_tokens"`: set the live session's thinking
  budget and/or display. Takes `max_thinking_tokens` (int or null) and
  `thinking_display` (`"summarized"` / `"omitted"` / null); both are
  optional and either alone is a legal request. AO sends it for the
  settings-level thinking axis (`internal/provider/claude/live_update.go`,
  `LiveUpdate.Thinking`). Verified accepted on 2.1.205; behavior
  spike-proven on 2.1.237 against an isolated config + a local API sink:

  ```json
  {"type":"control_request","request_id":"…",
   "request":{"subtype":"set_max_thinking_tokens",
              "max_thinking_tokens":2048,"thinking_display":"omitted"}}
  ```

  answered `{"type":"control_response","response":{"subtype":"success",
  "request_id":"…"}}`, and the NEXT turn's `/v1/messages` request carried
  `thinking: {"budget_tokens":2048,"type":"enabled","display":"omitted"}`.
  Four facts that decide how it can be used:

  - **The budget only binds on models that take an explicit budget.**
    sonnet-4-5 went 31999 → 2048; on an adaptive-thinking model only
    `display` changes. (`CLAUDE_CODE_DISABLE_ADAPTIVE_THINKING=1` is what
    makes the budget matter everywhere.)
  - **`max_thinking_tokens: 0` is DISABLE**, not "unset": the request
    becomes `thinking: {"type":"disabled"}` and `display` is dropped. AO
    never sends it and offers no thinking-off setting: the 2.1.300 model
    catalog marks every current model (Fable 5 and 5.1, Opus, Sonnet and
    Haiku 5.5) `rejects_disabled_thinking`, and for those the CLI runs
    adaptive thinking in place of `--thinking disabled`.
  - **`max_thinking_tokens: null` is a NO-OP.** It is accepted and
    changes nothing. There is no reset-to-default form, so returning a
    session to the CLI's own choice requires a respawn.
  - **Bad types are refused with a single message**:
    `set_max_thinking_tokens: max_thinking_tokens must be an integer or
    null and thinking_display must be "summarized", "omitted", or null`.

  There is still no
  `set_effort` or `set_fast_mode` control_request as of 2.1.219 (the
  dispatcher's full subtype list: `interrupt`, `stop_task`, `set_model`,
  `set_permission_mode`, `set_max_thinking_tokens`, `set_cwd`,
  `get_context_usage`, `get_usage`, `rename_session`,
  `file_suggestions`, the four `mcp_*` subtypes), but effort and fast
  mode ARE live-settable through the provider-executed `/effort` and
  `/fast` slash commands; see
  [§Live config commands](#live-config-commands-effort-and-fast).
- `subtype: "get_settings"`: read the effective merged settings and the
  raw per-source ones. Takes no parameters. Present in 2.1.237 and absent
  from the 2.1.219 subtype list above; it appears in no changelog entry,
  so AO does not version-gate it. It sends once and remembers an
  "Unsupported control request subtype" error response as unsupported for
  the life of the session. The response spreads the effective/source
  merge and adds (bundle-read 2.1.237):

  ```
  {
    ...effective+sources merge,   // per-source raw settings, keyed
                                  // userSettings / projectSettings /
                                  // localSettings / policySettings / ...
    applied: {
      model:     string,          // what is ACTUALLY running
      effort:    string | null,   // null when the model has no effort axis
      advisor:   string | null,
      ultracode: ...
    },
    errors?: [{file, path, message}]   // severity !== "warning" only
  }
  ```

  `applied.model` is the only wire channel that reports a family-alias
  step-down, and `applied.effort` is the authoritative confirmation of an
  `/effort` apply. AO uses both instead of parsing the command's reply
  text (`app_claude_live_config.go`). A `projectSettings` /
  `localSettings` source carrying a `model` or `effortLevel` that differs
  from what AO asked for is recorded as a
  `claude.SettingsOverrideNotice`.
- `subtype: "mcp_set_servers"`: takes `servers`, a name-keyed map of
  server configs, and reconciles the session's PUSHED set against it.
  Returns `{added, removed, errors}`. A name pushed earlier and absent
  now is disconnected and removed; a new or changed one is connected.
  Servers from `--mcp-config` and the user's own configuration are not
  in that set and stay unless `servers` names one, in which case the
  pushed entry replaces it and a later push without it removes it.
  Verified on 2.1.339 (2026-12-08 spike, offline, empty config root):
  pushing `{dyn}` kept a `--mcp-config` server and a user-scope server;
  pushing `{}` removed only `dyn`. A pushed server answers
  `mcp_reconnect` and reports scope `dynamic` in `mcp_status`, as
  `--mcp-config` servers do. AO pushes only `ao-remote-tools`, to a
  session started without it (`claude.Session.SetMCPServers`,
  `reconcileClaudeRemoteTools`), and never names a spawn server.
- `subtype: "mcp_authenticate"`: start the OAuth handshake for an
  http/sse MCP server. Takes `serverName` (plus an optional
  `redirectUri`; a custom one the authorization server rejects falls
  back to localhost). Returns either
  `{authUrl, requiresUserAction: true, callbackExpected,
  redirectScheme, state, callbackPort}` when a browser hop is needed,
  or a bare `{requiresUserAction: false}` when the flow settled
  without one. The second form carries NO `authUrl` and is a
  success, not a malformed body.
- `subtype: "mcp_oauth_callback_url"`: post the captured callback
  URL back to the CLI to finish OAuth when the browser landed
  somewhere other than the CLI's loopback listener. Takes
  `serverName` and `callbackUrl`. Only resolves against a flow the
  SAME session started via `mcp_authenticate`; otherwise
  `No active OAuth flow for server: <name>`.

> ⚠ **Key spelling is per-handler and unguessable.** The CLI
> destructures the fields it wants off `request` and validates
> nothing, so a wrong key is not an error: the field reads
> `undefined` and the handler fails on the value. `mcp_authenticate`
> and `mcp_oauth_callback_url` are camelCase (`serverName`,
> `callbackUrl`); `stop_task` is snake (`task_id`); `set_model` mixes
> both (`model`, `system_prompt`). AO sent `server_name` to
> `mcp_authenticate` until 2026-08-21 and got
> `Server not found: undefined` for every server, which read as an
> MCP-plugin bug because plugin servers were the only ones that ever
> needed OAuth. Re-derive spellings from the installed binary and pin
> them in `TestControlRequestWireKeys`
> (`internal/provider/claude/control_request_wire_test.go`).
- `subtype: "mcp_status"`: read-only snapshot of current MCP server
  state. No additional params. See [§mcp_status](#mcp_status) below.

Plugin MCP servers participate in all of these under their qualified
`plugin:<plugin>:<server>` name, and only that name. The bare server
name is refused with `Server not found: <name>`. They report
`scope: "dynamic"` in `mcp_status`, never `"plugin"`. `mcp_reconnect`
refuses a server sitting in needs-auth with `Server status:
needs-auth`; that refusal comes from inside the reconnect
implementation, AFTER name resolution, so it is not a name problem and
reconnect can never substitute for sign-in. All verified against
2.1.237 (2026-08-21 spike).

### Response envelope

Both directions share the same response shape:

```json
{
  "type": "control_response",
  "response": {
    "subtype": "success",
    "request_id": "<id from the request>",
    "response": { ... optional subtype-specific payload ... }
  }
}
```

Error form:

```json
{
  "type": "control_response",
  "response": {
    "subtype": "error",
    "request_id": "<id>",
    "error": "<human message>"
  }
}
```

### stop_task

**Wire shape (request):**

```json
{
  "type": "control_request",
  "request_id": "caller-unique-id",
  "request": {
    "subtype": "stop_task",
    "task_id": "<id from system/task_started>"
  }
}
```

**Wire shape (response):**

```json
{"type":"control_response",
 "response":{"subtype":"success","request_id":"caller-unique-id","response":{}}}
```

**Follow-up notification:** the CLI fires `system/task_updated` with
`patch.status: "killed"` for that `task_id`:

```json
{"type":"system","subtype":"task_updated",
 "task_id":"<same id>",
 "patch":{"status":"killed","end_time":<unix ms>}}
```

An AWAITED agent or forked Skill (2.1.284) also gets
`task_notification{stopped}` naming its output file before the ack and,
after it, the `[Request interrupted by user]` row on its sidechain, the
kill of the background shells it owns, and its launch's `is_error`
tool_result; the main turn goes on
(`local_agent_foreground_stop_task_20261014.ndjson`, §E9).

A `stop_task` for a task the CLI no longer holds (it ended earlier) also
answers `success` with an empty response, and nothing follows (2.1.280,
2026-09-26). Success is not evidence that anything stopped, so
`App.StopClaudeTask` sends no stop for a task whose end the store
records; it reports that no stop was sent and announces the task's
launches to the background tray.

Unifies across task types. `task_started.task_type` is `local_bash`
for a backgrounded Bash, `local_agent` for a Task subagent, but
`stop_task` accepts any of them because they share the same task
registry. The deprecated `shell_id` parameter is aliased to `task_id`
in the CLI; use `task_id` only.

**Verified via spike on Claude CLI 2.1.112.** Spawn with
`--print --input-format stream-json --output-format stream-json
--permission-mode bypassPermissions`, send a user message prompting a
backgrounded `sleep`, capture the `task_started.task_id`, write the
request above to stdin. Response lands immediately; `task_updated`
with `status:killed` follows within a few ms. This is the primitive
that powers per-item stop and "Stop all" for Claude background
tasks in the [BackgroundTaskTray](../architecture/chat-rewrite.md).

### mcp_status

Read-only snapshot of every MCP server the live session has loaded.
No state mutation, no API call, no token cost: the CLI just walks
its three in-memory client pools (`currentMcpClients`, `sdkClients`,
`dynamicMcpState.clients`) and returns each entry's status / config /
tools.

**Wire shape (request):**

```json
{
  "type": "control_request",
  "request_id": "caller-unique-id",
  "request": {
    "subtype": "mcp_status"
  }
}
```

**Wire shape (response):**

```json
{
  "type": "control_response",
  "response": {
    "subtype": "success",
    "request_id": "caller-unique-id",
    "response": {
      "mcpServers": [
        {
          "name": "github",
          "status": "connected",
          "serverInfo": {"name": "github", "version": "1.0"},
          "config": {"type": "stdio", "command": "npx", "args": ["..."]},
          "scope": "user",
          "tools": [{"name": "get_repo", "annotations": {"readOnly": true}}]
        },
        {
          "name": "sentry",
          "status": "needs-auth",
          "config": {"type": "http", "url": "https://example/mcp"},
          "scope": "user"
        },
        {
          "name": "broken",
          "status": "failed",
          "error": "connection refused"
        }
      ]
    }
  }
}
```

`status` is one of `connected | failed | needs-auth | pending | disabled`.
The five-value enum matches `mcpstatus.Status` projection via
`MCPStatusFromRaw` in `internal/provider/claude/mcpstatus.go`.

**Important caveat:** the response is built from in-memory client
pools only. A server that's configured (e.g., in `~/.claude.json`)
but the CLI has never attempted to connect to may be missing from
the array. Polling callers should treat "missing entry" as
"keep retrying," not as a terminal state.

**Used by AO** in the OAuth-completion poller at
`internal/mcpapp/auth.go:pollClaudeMCPAfterOAuth`. Claude emits no
spontaneous post-OAuth wire envelope (`reconnectMcpServerImpl`
runs inline in `print.ts` and updates state in-process), so AO
polls `mcp_status` after `TriggerMcpAuth` with a 1+2+3+5+8+13s
backoff to detect the `needs-auth → {connected, failed}` flip.
Codex provides the equivalent signal via the
`mcpServer/oauthLogin/completed` notification on its own
session channel. The AO surface (`mcp:oauth-completed` event)
is identical between providers.

**Verified via spike on Claude CLI 2.1.139.** Spawn with
`--print --input-format stream-json --output-format stream-json`,
send the request above on stdin BEFORE any user message. The
control_response lands directly without spinning up a turn (no
API call billed). Response shape per the example above.

---

## The sign-in control channel

Account sign-in runs on this same `control_request` channel, in a process
spawned for nothing else. `claude auth login` is deliberately not used: that
command owns the browser and the URL, and reports completion only by exiting,
so on a host with no browser the URL is unreachable and on a remote device it
opens on a machine nobody is looking at. Driving the control channel puts both
URLs in AO's hands, which is what lets the same flow finish at the machine or
on a phone. Client: `internal/provider/claude/login.go`.

**The invocation is `-p --input-format stream-json --output-format stream-json
--verbose`, and every flag is load-bearing.** stream-json in BOTH directions is
what makes `control_request` a thing the client can send; `--verbose` is
mandatory under that combination — without it the CLI exits 1 before reading a
byte of stdin. No prompt is ever sent, so the process emits nothing at all and
waits. **Stdin must stay open for the whole flow**: EOF ends the process in
about a second and takes the loopback listener with it.

`CLAUDE_CONFIG_DIR` points at an isolated directory and
`CLAUDE_SECURESTORAGE_CONFIG_DIR` is cleared, for the reasons
`internal/provider/envtable.go` gives for every other temporary-home spawn: a
sign-in must not land in the canonical home before the adoption epilogue has
decided which slot it belongs in. The rest of the environment is the user's
configured one, because `ANTHROPIC_BASE_URL` decides which backend the person
is authenticating to.

### `claude_authenticate`

```json
{"type":"control_request","request_id":"ao-login-1",
 "request":{"subtype":"claude_authenticate","loginWithClaudeAi":true}}
```

Answers with two URLs carrying the SAME PKCE challenge and state, differing
only in `redirect_uri`:

```json
{"type":"control_response","response":{"subtype":"success","request_id":"ao-login-1",
 "response":{"manualUrl":"https://claude.ai/oauth/authorize?...&redirect_uri=…manual",
             "automaticUrl":"https://claude.ai/oauth/authorize?...&redirect_uri=http://localhost:PORT/callback"}}}
```

- `manualUrl` redirects to a page showing a `code#state` string to paste back.
  It is the only form that reaches a person who is not at this machine, so a
  response without it is not a usable flow.
- `automaticUrl` redirects to a loopback listener the CLI binds BEFORE it
  answers. Opening it on this host completes with nothing to paste.

**Calling it again supersedes the live flow.** The CLI keeps one slot; the
previous challenge is dead the moment a new one is minted, and the CLI never
answers the superseded flow's outstanding wait.

**`loginWithClaudeAi` may be refused by managed settings.** The refusal is
prose naming `forceLoginMethod`, with no machine-readable code beside it. It is
raised BEFORE anything starts — no listener, no challenge, no state — so
retrying the other account type is free and cannot strand a half-open flow.

### `claude_oauth_callback`

```json
{"type":"control_request","request_id":"ao-login-2",
 "request":{"subtype":"claude_oauth_callback","authorizationCode":"…","state":"…"}}
```

Success answers `{"account":{…}}`. **One failure BURNS the flow**: the CLI
closes its listener and clears its slot, so every later request on it answers
`No active claude_authenticate flow`. The recovery is a fresh
`claude_authenticate` and a fresh link — never a retry of the same one, and
never a re-prompt against the same URL.

Both halves are required. An absent one is forwarded into the token request as
`undefined` and comes back as the opaque `Request failed with status code 400`,
which burns the flow and tells the user nothing — so the client refuses an
incomplete paste before writing it.

### `claude_oauth_wait_for_completion`

```json
{"type":"control_request","request_id":"ao-login-3",
 "request":{"subtype":"claude_oauth_wait_for_completion"}}
```

Resolves when the CLI's own loopback listener sees the browser come back. It is
the `automaticUrl` path's completion signal, and the `manualUrl` path does not
use it — that one completes on `claude_oauth_callback`'s own response.

**It pends unbounded with no keepalive**, and a superseded flow's wait is never
answered at all, so the client's deadline is the only bound and a supersede
must abandon the outstanding wait rather than leave a goroutine on it.

### Errors are prose, and only one string is matched

There is no machine-readable code anywhere on this wire. The one sentence
matched is `No active claude_authenticate flow` (the burned flow, above);
everything else is surfaced verbatim, bounded and single-lined, because these
refusals are hand-written sentences naming a setting or an HTTP status and
replacing them with "sign-in failed" leaves the user nothing to act on.

---

## `initialize` control_response: `models[]`

The `initialize` control_response AO already sends on every account probe
carries a `models` array alongside `account`. The separate `list_models`
control_request returns the **same array**, verified byte-identical on 2.1.219,
so AO reads it off `initialize` and never spends a second subprocess on it.

Captured fixture:
[`internal/provider/wirecaptures/claude/initialize_models_20260802.json`](../internal/provider/wirecaptures/claude/initialize_models_20260802.json)
(2.1.219, trimmed to `models` + `account` + the fast-mode keys, identity
anonymised).

```json
{"type":"control_response","response":{"subtype":"success","request_id":"ao-probe-init",
 "response":{"models":[
   {"value":"default","resolvedModel":"claude-opus-5[1m]",
    "displayName":"Default (recommended)",
    "description":"Opus 5 with 1M context · Best for everyday, complex tasks",
    "supportsEffort":true,"supportedEffortLevels":["low","medium","high","xhigh","max"],
    "supportsAdaptiveThinking":true,"supportsFastMode":true,"supportsAutoMode":true},
   {"value":"opus[1m]","resolvedModel":"claude-opus-5[1m]","displayName":"Opus (1M context)", …},
   {"value":"claude-fable-5[1m]","resolvedModel":"claude-fable-5","displayName":"Fable", …},
   {"value":"sonnet","resolvedModel":"claude-sonnet-5","displayName":"Sonnet", …},
   {"value":"haiku","resolvedModel":"claude-haiku-4-5-20251001","displayName":"Haiku",
    "description":"Haiku 4.5 · Fastest for quick answers"}
 ], "account":{…}}}}
```

Fields (the descriptions are the CLI's own zod `.describe()` strings):

| Field | Meaning |
|---|---|
| `value` | Identifier to use in API calls: an alias, the `default` pointer, or a canonical id. |
| `resolvedModel` | Canonical wire id `value` resolves to. Optional. |
| `displayName` | Human-readable name **of the row**. |
| `description` | Picker prose. Content varies by auth mode: the API-key capture carries `$2/$10 per Mtok` pricing the subscription capture omits. |
| `supportsEffort` / `supportedEffortLevels` | Effort support; levels are `low`/`medium`/`high`/`xhigh`/`max`. |
| `supportsAdaptiveThinking` | Claude decides when and how much to think. |
| `supportsFastMode` | Fast-mode capable. |
| `supportsAutoMode` | Can run under `--permission-mode auto`. |
| `disabled` | Visible but not selectable (an org's Zero Data Retention setting excluding it); the reason is folded into `description`. **Never observed in a capture.** |
| `promoListPrice` | Struck-through pre-promo price (`"$3/$15"`) for a model on a launch promo. |

### ⚠ It is a picker shortlist, not a catalog

Four properties that decide how it can be used:

1. **Five rows, aliases included.** `default`, `opus[1m]`, `claude-fable-5[1m]`,
   `sonnet`, `haiku`. An alias space and an id space share one `value` field.
2. **No context windows.** The array says nothing about 200k vs 1M.
3. **Older models are absent.** opus-4.x and sonnet-4-6 do not appear on
   2.1.219 and still run. Absence means the CLI does not offer the model, not
   that it stopped running: AO leaves it out of pickers and keeps it for
   threads already on it.
4. **`[1m]` is baked into id strings, inconsistently.** `opus[1m]` resolves to
   `claude-opus-5[1m]` (marker kept) while `claude-fable-5[1m]` resolves to
   `claude-fable-5` (marker dropped). Consumers must strip it from both sides.

AO's consumer is `internal/claudemodels`, which merges the array into the
hand-maintained catalog under those constraints (`internal/claudemodels/AGENTS.md`
carries the policy). The rows are also AO's only source for what an alias
means (`claude.ModelAliases`), used to read an alias the CLI reports back,
such as a project `settings.json` naming `opus`. They are also AO's only
source for fast mode: the shipped catalog states it for no model, because
Claude withdraws fast mode from older models (Opus 4.7 already, Opus 4.8 on
2026-11-30) and a fast request on such a model fails. A model the array has
never marked `supportsFastMode` is therefore not fast, including an older
model the shortlist omits. One real discrepancy the array settled: **Haiku
reports no effort support at all**, under both subscription and API-key auth, while AO's
catalog declared low/medium/high, and the catalog was corrected.

---

## `initialize` control_response: `account` and the dedicated login check

The same answer's `account` object names the login the CLI resolved. AO
reads `email`, `organization`, `subscriptionType`, `apiProvider`,
`tokenSource` and `apiKeySource` (`decodeInitAccount`). What real runs
show:

- A Claude Max subscription login on 2.1.219 reports `email`,
  `organization`, `subscriptionType` and `apiProvider:"firstParty"`, with
  no `tokenSource` or `apiKeySource`
  (`initialize_models_20260802.json`).
- `email` and `organization` are read from the config's `oauthAccount`
  record, not from the token: with that record absent, a healthy Max login
  on 2.1.234 reports only `subscriptionType` and `apiProvider`, and a login
  whose tokens were blanked on 2.1.219 reports `tokenSource:"none"`
  (`providerstatus.ClaudeUnauthenticated`).
- The answer reports a project `.claude/settings.json` `env` block before
  any prompt (spike, 2.1.335, 2026-12-16: a headless start in a new config
  directory with no login, in a project whose settings set the variable,
  sent only `initialize`):

  | Project `env` | `account` |
  |---|---|
  | none | `{"tokenSource":"none","apiProvider":"firstParty"}` |
  | `ANTHROPIC_API_KEY` | `{"tokenSource":"none","apiKeySource":"ANTHROPIC_API_KEY","apiProvider":"firstParty"}` |
  | `ANTHROPIC_AUTH_TOKEN` | `{"tokenSource":"ANTHROPIC_AUTH_TOKEN","apiProvider":"firstParty"}` |

- `system/init` reports `apiKeySource:"none"` under a subscription login
  (2.1.112 to 2.1.300 captures). AO reads `"none"` on the account object
  the same way.

A session in a dedicated home sends `{"subtype":"initialize"}` as its first
line, before NewDedicatedSession returns, and is closed unless the answer passes
`claude.CheckDedicatedLogin`: `apiProvider` is `firstParty`, no
`tokenSource`, no `apiKeySource` other than `"none"`, and a reported
`email` is the account's. `subscriptionType` is not checked: the runs
above show it for a Max login only. An exit before the answer, an answer
without an account (an error answer included), an unreadable `account` and
no answer within `DedicatedLoginWait` each refuse the session with their
own text; an exit keeps the start's own failure, such as a conversation to
resume that is gone, as the cause. The start's caller and shutdown end the
wait too. What the process writes before the answer is held until AO has
registered the session (`PublishEvents`), and nothing of a refused session
reaches AO. A session closed before that delivers nothing; a Close during
the publication returns once it has ended. A dedicated
sign-in applies the same check, without the email, before it installs the
login. A pooled session never sends `initialize`.

The check sees only what the answer reports. It does not catch:

- `ANTHROPIC_BASE_URL`, `ANTHROPIC_CUSTOM_HEADERS` or
  `CLAUDE_CODE_API_BASE_URL` set by a settings file or managed policy: the
  requests go elsewhere on the account's own login, and the answer is
  unchanged.
- A login or provider setting a later CLI adds whose effect the answer
  does not show.
- On 2.1.232 and later, a login whose refresh failed reports `firstParty`
  with no `tokenSource`, passes the check, and fails its first turn with
  the CLI's own error.

---

## Slash commands (provider-executed)

Verified on **claude 2.1.219** by a 2026-08-03 live probe using AO's exact
flag set (`--output-format stream-json --input-format stream-json --verbose`).
Every command exercised was a zero-token local one.

The CLI executes a whole class of commands itself: built-ins (`/usage`,
`/context`, `/cost`), skills, user/project commands, plugin commands, and MCP
prompts. None of them make an API call.

### ⚠ The CLI routes stdin user messages, and a routed message never reaches the model

A `user` message whose text starts with `/` goes to the CLI's own command
router. Three verified consequences:

1. **It executes.** `{"type":"user","message":{"role":"user","content":[
   {"type":"text","text":"/usage"}]}}` runs `/usage` CLI-side, `num_turns: 0`,
   no API call. **Routing happens for the array-of-content-blocks shape too.**
   AO's wire shape from `buildUserMessageBlocks` is not a hiding place.
2. **An unknown name swallows the WHOLE message.**
   `"/workflow run nightly\n\n[appended block]"` produces the assistant text
   "Unknown command: /workflow" and `result{subtype:"success", num_turns:0}`.
   The model never sees any of it, and the swallow is silent: a `success`
   result, not an error.
3. **First-word shape decides.** Command-shaped words (`/workflow`,
   `/zzz-not-a-real-command`) are routed; a word with an INTERIOR slash
   (`/etc/hosts on this box …`) is passed to the model as prose.

AO reserves that leading command shape for Claude's native router by default.
This removes command-discovery timing from correctness: a known, newly
installed, aliased, or unknown `/name` has the same routing before and after
`system/init` advertises commands. `internal/provider/claude/slash_guard.go`
prefixes `"\n"` only when `provider.SendOptions.GuardClaudeSlashCommand` is
explicitly set for an Agent Overflow composer command whose expanded context
must reach the model.

### `--session-mirror`: live transcript rows absent from normal stdout

Verified on **2.1.237** with AO's full stream-json flag set and an isolated
local fake API. `--session-mirror` emits:

```json
{"type":"transcript_mirror","filePath":".../subagents/agent-<id>.jsonl",
 "entries":[{/* complete transcript row */}]}
```

The entries arrive after successful local transcript writes. They are complete
JSON rows, not byte fragments. Repeated delivery is safe to dedupe by the
transcript row's `uuid`.

Two gaps make this surface necessary:

- A directly entered forked command such as `/code-review high` produces only
  its outer `<synthetic>` command result on ordinary stdout. Its fork-root
  prompt, tool calls, results, and final assistant row arrive live in the
  mirrored sidechain (2.1.300 also replays them on stdout once the fork
  ends; §E9 says how AO drops that replay). The file starts with
  `agent_metadata {agentType:"general-purpose"}` and no `toolUseId`; root
  assistant rows carry `isSidechain:true`, `attributionSkill`, and `agentId`.
  Those facts dynamically prove a Skill fork without a command-name list.
  `attributionSkill` alone is insufficient because Claude also stamps it on
  `isSidechain:false` main-agent work after an inline skill injects context.
  It is also inherited by ordinary Agent children launched after that inline
  skill. Their metadata instead carries the owning launch as
  `toolUseId:"toolu_…"`. The `command_lifecycle` uuid identifies the outer
  command. AO shows a provisional running Command row on the lifecycle's
  `started` frame, then changes that same row to Skill after ownerless metadata
  and sidechain attribution confirm the fork. A long first model step no longer
  looks like a command that failed to start. The change binds the fork's
  `agentId` to the row in the parser's task map, so its terminal
  notification, which names no tool_use (2.1.284, §E9), finds the row.
  When the command announced that task (a `task_started` naming no
  tool_use, 2.1.284), the change also stamps it as the row's `task_id`,
  the id the pane's Stop sends; an older CLI's fork has no task and no
  Stop.
- A foreground agent moved through `background_tasks` stops ordinary
  sidechain forwarding at the acknowledgement. Its later rows continue in
  the mirror. An agent launched async normally still forwards its sidechain,
  so AO ignores that duplicate mirror unless the launch belongs below an
  already mirrored scope.

AO always enables the flag on new Claude processes. It incrementally projects
received entries through the session-import converter's stateful
`SidechainProjector`, then sends ordinary provider events through triage. It
never tails transcript files for live updates, and completion never reads or
replays the transcript file (ruling 2026-09-23).

Rows whose scope or attribution is not known stay in a bounded buffer. An
ordinary Agent's `agent_metadata.toolUseId` classifies the mirror as that
Agent's duplicate even if the metadata beats `system/task_started`; ordinary
stdout remains its live source. AO opens a projector only if
`background_tasks` stopped that feed or the launch belongs below an already
mirrored scope. A launch below a mirrored scope can be named by its child's
metadata before the mirror delivers it; while its `task_started` has bound a
call not delivered yet, the child's batches stay buffered, and they project
once the launch does. Ownerless `agent_metadata` plus `isSidechain:true` and
`attributionSkill` claim a forked Skill, unless its agent is already bound to
a call (a resumed fork, or a forked Skill call inside the fork). An explicit
`isSidechain:false` clears the buffer and leaves the command unprojected.
Main-transcript rows are never projected: `mainTranscriptEvents` reads their
user rows, in order, for the two facts stdout lacks. A row under an issued
uuid confirms AO's own send (the filtered-echo section above); any other row
with a `turnOrigin` is a turn the CLI started itself, a scheduled fire (§E11)
or an idle background wake. If the file, entry, or byte bound drops any
prefix data, AO persists a warning beneath the command row instead of
leaving the gap silent.

The main session file's mirror also carries its uuid-less
`queue-operation` rows (enqueue, dequeue, remove with a `reason`). The
parser reads them before any routing or buffering and never projects
them; a `remove` with a drop reason is the only signal of a dropped
wake (§E6b).

An agent's last message reaches the mirror after its task terminal
(2.1.284, every typed fork and projected child in the §E9 captures), so
a final or `killed` terminal keeps the projection open for it
(`finishMirroredTask`). It closes when its command ends, when the agent
is resumed (a typed fork's projection is reused under its command row;
an agent with a launching tool_use streams its resumed rounds on
stdout, captured for an awaited agent), when the session closes, or
when 64 later terminals retire it.

No capture yet shows a moved agent that parks (§E6b) and later wakes.
The code assumes its woken rounds continue in the same mirrored file:
a parked stop is not a terminal for its projection while the agent's
scope owns a live background shell or watch task.

### Local command envelope sequence

Captured fixture:
[`internal/provider/wirecaptures/claude/local_command_20260803.ndjson`](../internal/provider/wirecaptures/claude/local_command_20260803.ndjson)
(hand-written from the probe's shapes).

```
command_lifecycle{state:"queued"}
command_lifecycle{state:"started"}
system/init                          ← re-fires per command turn
assistant                            ← the command output (see below)
user{isReplay:true}                  ← the <command-name> metadata echo
result{subtype:"success",num_turns:0,total_cost_usd:0,result:<same text>}
command_lifecycle{state:"completed"}
```

The ordering of the final two frames is a persistence boundary, not incidental
timing. AO settles the visible Command or Skill row and releases its held
synthetic output when `result` arrives, then emits `EventTurnComplete`. The
later lifecycle frame only closes delivery bookkeeping. Waiting for that frame
would let triage's turn-complete orphan guard mark the still-running command as
failed and reject its real completion as late. A lifecycle terminal without a
result remains the fallback for a command cancelled before it opens a turn.

**The output rides an `assistant` envelope stamped `<synthetic>`:**

```json
{"type":"assistant","message":{
  "id":"…","model":"<synthetic>","role":"assistant",
  "stop_reason":"stop_sequence","stop_sequence":"","type":"message",
  "usage":{"input_tokens":0,"output_tokens":0,
           "cache_read_input_tokens":0,"cache_creation_input_tokens":0},
  "content":[{"type":"text","text":"<command output>"}]},
 "parent_tool_use_id":null,"session_id":"…","uuid":"…"}
```

`<synthetic>` is upstream's `SYNTHETIC_MODEL`
(`claude-code-source-code/src/utils/messages.ts:300`), and
`localCommandOutputToSDKAssistantMessage`
(`src/utils/messages/mappers.ts:196`) is what builds this envelope. It strips
ANSI and unwraps `<local-command-stdout>` / `<local-command-stderr>` before
handing the body over. The comment there records why it is an `assistant`
envelope rather than the dedicated `system/local_command_output` subtype:
mobile clients and session-ingress have no handler for that subtype.

**⚠ `<synthetic>` is not exclusive to command output.** The same sentinel is on
the CLI's own synthesized API-error message
(`createAssistantAPIErrorMessage`), which additionally carries the
`assistant.error` enum. The enum therefore takes precedence in AO's parser: a
`<synthetic>` envelope WITH an error enum is an error, one WITHOUT is command
output. No content matching is involved either way.

Older CLIs (the 2.1.88 source copy) delivered the same body as a
`user{isReplay:true}` envelope wrapped in `<local-command-stdout>`; that wrapper
is in `sessionfork.InjectedUserContentWrappers` and stays suppressed.

**The `<command-name>` metadata echo** rides a `user{isReplay:true}` envelope
on the LIVE wire (not only on resume), preserving the CLIENT-minted uuid:

```json
{"type":"user","message":{"role":"user","content":
  "<command-name>/usage</command-name>\n            <command-message>usage</command-message>\n            <command-args></command-args>"},
 "uuid":"<the uuid AO stamped>","isReplay":true}
```

Aliases echo the CANONICAL name: `/cost` echoes `<command-name>/usage`. The
2.1.88 source filtered this shape out of the SDK stream ("command input
metadata … must not leak", `mappers.ts:160-165`); 2.1.219 emits it. AO
suppresses it through `sessionfork.InjectedUserContentWrappers`
(`<command-name>` … `</command-name>`), which covers both the live
`parse_user_replay.go` path and the fork-point detector.

`result.result` repeats the command output verbatim. `parse_result.go` reads
that field only when building an error message, so it produces no second row.

**No `stream_event` deltas were observed for command output.** The assistant
envelope is a complete snapshot, and AO persists it as one completed
`command_result` row.

For a directly entered forked command, AO holds that outer synthetic answer
until the lifecycle closes. It then emits one top-level `command_result` with
typed `agentResult` source metadata pointing at the Skill launch. The row
remains system-authored history, but the timeline renders its body as settled
Markdown under a `<skill name> · skill result` label. It is deliberately not
parented beneath the Skill, so collapsing the activity cannot hide the answer.
When that result is present, the mirrored final assistant row stays available
in the agent pane and is omitted from the Skill card's inline digest. If the
CLI returns no synthetic answer, the digest keeps the mirrored final row.

### Discovery surfaces (three, none subsuming another)

| Surface | Shape | Notes |
|---|---|---|
| `initialize` control_response `commands[]` | `{name, description, argumentHint}` | The RICH list. 52 entries on a real 2.1.219 install: built-ins, skills, user/project commands, plugin commands. Rides the zero-token account probe. **Omits MCP prompt commands.** |
| `system/init` `slash_commands[]` | `string[]` | Names only. The ONLY surface that includes MCP prompts (`mcp__server__prompt`). Restated per session/resume. |
| `system/commands_changed` | `{commands:[{name, description, argumentHint}]}` | Spontaneous push; contract is **REPLACE your cached list**. |

`name` carries **no leading slash** on every surface (the CLI's zod:
"Skill name (without the leading slash)"). `description` carries provenance
suffixes the CLI renders in its own picker (`"… (user)"`, `"… (project)"`),
passed through as prose, never parsed.

`system/init` also carries two sibling lists AO decodes onto
`provider.SessionInfo`:

```json
{"skills":["ship-it"],
 "plugins":[{"name":"release-tools","path":"/…/plugins/release-tools","source":"local"}]}
```

All three init lists are optional and version-dependent: **absence is no
signal**, never "this session has no commands".

`system/commands_changed` is undocumented and absent from the 2.1.88 source
copy; it was observed on 2.1.219 firing after mid-session skill discovery and
after `reload_plugins` (whose control_response carries the same
`commands`/`agents`/`plugins` triple). AO treats an envelope with a `commands`
key as a replacement (including `"commands": []`) and drops one without the
key, because the two are different statements.

AO consumers: `internal/provider/claude/commands_wire.go` (decode),
`internal/claudecommands` (per-probe-identity cache, replace-only),
`internal/triage/provider_commands.go` (`provider:commands` live projection).

### Live config commands: `/effort` and `/fast`

Verified on **claude 2.1.219** by a 2026-08-12 spike (AO's exact flag set;
every command zero-token, plus one minimal real turn through a local
`ANTHROPIC_BASE_URL` capture sink to prove the request-level effect).
Sanitized fixture:
[`internal/provider/wirecaptures/claude/effort_live_20260812.ndjson`](../internal/provider/wirecaptures/claude/effort_live_20260812.ndjson).
These are the live path for two axes that have no control_request subtype.

**`/effort <low|medium|high|xhigh|max|ultracode|auto>`** sets the
session's reasoning effort, effective from the NEXT API request
(`output_config.effort` in the captured request body tracks it exactly).
Facts a client depends on:

- **Session-only.** The success text says so explicitly: `Set effort
  level to <tier> (this session only): <tier blurb>`. Settings files and
  the spawn `--effort` flag are untouched; a restart reverts to spawn
  config.
- **Survives the rest of the session.** Later turns, and a `set_model`
  control_request, keep the override.
- **Works mid-turn** like any stdin user message: drained into the
  running turn per §command_lifecycle's mid-turn semantics (spike run 3
  wrote it against an active turn). Either way the in-flight API request
  finishes on the old tier and the next one carries the new tier.
- **Rejection is not a wire error.** A bad argument answers
  `is_error:false`, `num_turns:0` with the text `Invalid argument:
  <arg>. Valid options are: low, medium, high, xhigh, max, ultracode,
  auto`; bare `/effort` answers `Usage: /effort <…>`; `/effort current`
  answers `Current effort level: <tier> (<blurb>)`. Only the `Set effort
  level to ` prefix means a change happened.
- **Availability gate:** `effort` present in `system/init.slash_commands`
  (and the other discovery surfaces).

**`/fast [on|off]`** (bare form toggles) enables/disables fast mode
live. The failure replies arrive IMMEDIATELY in the command's own result,
not at the next turn boundary.

The handler has four return sites (2.1.237 `Ksw`, and the toggle `eFi` it
tails into), so the reply is always one of five shapes and never anything
else:

| Reply | Meaning | Restart helps? |
|---|---|---|
| `<glyph> Fast mode ON[ · model set to <m>] · <plan>[ (this session only)]` | enabled | n/a |
| `Fast mode OFF[ (this session only)]` | disabled | n/a |
| `Fast mode unavailable: <reason>` | an availability gate, reason from the table below | only for the SDK reason |
| `<reason>`, bare | fast mode is off for the WHOLE process, because `Ksw` short-circuits before the toggle | no |
| `Unknown argument "<x>". Use: /fast [on|off]` | the CLI did not parse the command | yes (it never ran) |

The bare form is the one worth knowing about, because it has no
`Fast mode unavailable: ` in front of it and a prefix-shaped matcher
misses it entirely. Its guard is the same `!Ru()` the reason table
branches on first, so only two reasons reach it:
`Fast mode is not available` (`disabled_by_env`) and `Fast mode is only
available when using the Anthropic API directly` (`not_first_party`).

Gate reasons, and whether a restart is the recovery:

- `Fast mode is not available in the Agent SDK`: the process was spawned
  without the fast-mode settings opt-in (`sdk_opt_in_required`). A
  restart WITH the opt-in fixes this. It is the one fast-mode
  transition that stays on the restart path. ⚠ It CONTAINS the
  `disabled_by_env` reason above as a substring while meaning the
  opposite thing about restarts, so any matcher for the shorter string
  has to carve this one out explicitly.
- `Fast mode requires usage credits · /usage-credits to turn them on`
  (`extra_usage_disabled`), `Fast mode has been disabled by your
  organization` (`preference`), `Fast mode requires a paid subscription`
  (`free`), `Fast mode unavailable due to network connectivity issues`
  (`network_error`), `Fast mode is currently unavailable` (`unknown`),
  `<model> is not in your organization's allowed models`
  (`model_not_allowed`), `Checking fast mode availability` (`pending`).
  A restart hits the identical gate; never restart for these.

⚠ Provenance: the success texts come from binary strings (2.1.219,
re-read at 2.1.237), not a wire capture. The spike account had no fast
access, so the fixture holds only the failure replies. Enabling can
IMPLICITLY switch the model (the reply appends `model set to
<fast-capable model>`), which is why ON is a containment match, and why
a client applying model + fast changes together must send `set_model`
BEFORE `/fast`. The ON line also leads with a glyph, so NO arm of this
vocabulary can be matched by prefix.

AO consumers: `internal/provider/claude/live_update.go` sends both
commands (uuid-stamped, slash-guard-exempt);
`parse_command_lifecycle.go` + `parse_assistant.go` correlate the command
output back to the send (`CommandResultMeta.CommandUUID`, valid only
inside the `started`→`completed` lifecycle window);
`app_claude_live_config.go` confirms the answer text or falls back to a
restart.

---

## `rate_limit_event`

```json
// Warning-band envelope — carries a usable `utilization`.
{"type": "rate_limit_event",
 "rate_limit_info": {
   "status": "allowed_warning",
   "resetsAt": 1776981600,
   "rateLimitType": "seven_day",
   "utilization": 0.51,
   "isUsingOverage": false
 }}

// Steady-state envelope during normal usage — `utilization` is OMITTED.
// Claude only populates that field once you cross the warning band.
{"type": "rate_limit_event",
 "rate_limit_info": {
   "status": "allowed",
   "resetsAt": 1777920000,
   "rateLimitType": "five_hour",
   "isUsingOverage": false
 }}
```

camelCase wire fields (`resetsAt`, `rateLimitType`, etc.).

**AO ignores this envelope.** It reports the quota of whichever credential
sent the request it answers, and nothing in it names the account. After an
account switch, responses to requests sent before the switch still arrive,
so attributing the event to the session's current account files one
account's usage under another. The CLI's warning band makes this visible
early in a week: `seven_day` carries `utilization` once 25% is used in the
first 15% of the window (thresholds 0.25/0.15, 0.5/0.35, 0.75/0.6; 2.1.284).
A refused turn is typed by the `assistant` envelope's `error: "rate_limit"`,
not by this event.

### `unifiedWindows` (claude 2.1.257, observed 2026-09-01)

The steady-state envelope now carries every window in one object, and
still has no top-level `utilization`:

```json
{"type": "rate_limit_event",
 "rate_limit_info": {
   "status": "allowed",
   "resetsAt": 1788316200,
   "rateLimitType": "five_hour",
   "overageStatus": "rejected",
   "overageDisabledReason": "org_level_disabled",
   "isUsingOverage": false,
   "unifiedWindows": {
     "five_hour": {"utilization": 0.12, "resetsAt": 1788316200},
     "seven_day": {"utilization": 0.02, "resetsAt": 1788782400},
     "seven_day_overage_included": {"utilization": 0.04, "resetsAt": 1788782400}
   }
 }}
```

Utilization is a FRACTION here (0.12 = 12%), matching the top-level field.
Each of the three windows is optional: the installed binary builds this
object by spreading only the windows the usage response returned, so
`seven_day_overage_included` comes and goes between consecutive events.

---

## `/api/oauth/usage`

Not a stdio message: the HTTPS endpoint `ProbeRateLimits` reads with the
OAuth bearer from `~/.claude/.credentials.json`. It is the only source of
model-scoped quota, so it backs every ring AO renders. Observed on
2026-09-01:

```json
{"limits": [
  {"kind": "session", "group": "session", "percent": 12,
   "resets_at": "2026-09-02T02:29:59.946269+00:00", "is_active": true,
   "scope": null},
  {"kind": "weekly_all", "group": "weekly", "percent": 3,
   "resets_at": "2026-09-07T11:59:59.946290+00:00", "is_active": false,
   "scope": null},
  {"kind": "weekly_scoped", "group": "weekly", "percent": 4,
   "resets_at": "2026-09-07T11:59:59.946466+00:00", "is_active": false,
   "scope": {"model": {"id": null, "display_name": "Fable"}, "surface": null}}
]}
```

`percent` is 0-100 here, unlike the wire's 0-1 `utilization`. `group` gives
the window (`session` 5h, `weekly` 7d, plus `daily` / `monthly`), `kind` plus
the scope's model or surface gives the limit id (`weekly_scoped:fable`), and
`resets_at` drifts by a second or two between reads — hence the merge's
one-minute boundary tolerance. `scope.model.id` is currently null, so the id
falls back to the slugged display name.

**A window starts at the account's first request after the previous one
ends.** Logged `unifiedWindows` (2026-09-18 to 10-08) show each new 5h window
ending 5h after its first request, floored to 10 minutes (a window that ended
07:10 and resumed at 09:37 reset at 14:30, not 12:10). Weekly boundaries fall
on the hour, exactly 7 days apart while the account stays in use. The Fable
bucket shares the weekly window; every saved account reports the same
`resets_at` for `weekly_all` and `weekly_scoped:fable`. A passed boundary
therefore says nothing about the next one, so AO shows an expired window as
0% with no reset time until a reading reports the new boundary.

**A bucket is absent when it has nothing to report.** The array lists the
limits that apply right now, and an older release of the same endpoint
modelled every window as optional-and-nullable
(`Utilization.seven_day_opus?: RateLimit | null` in the CLI's
`src/services/api/usage.ts`), with the CLI skipping the row rather than
rendering a zero. A mid-window reset therefore does not produce
`weekly_scoped: 0` — it produces no `weekly_scoped` entry at all.

Consumers must treat absence as "no such limit right now", never as "keep the
last value": on 2026-09-01 an additive merge left a Fable weekly row reading
90% while session and all-models correctly showed the post-reset 0%, and it
would have stayed there until Fable usage resumed. `RateLimitsSnapshot.Complete`
marks this reading as the whole answer so the merge can drop what it omits;
the header fallback below never sets it.

The response also carries the legacy `Anthropic-Ratelimit-Unified-{5h,7d}-*`
headers, which `parseRateLimitsFromHeaders` reads only when the body fails to
parse. Those headers cover the two unified windows and nothing else, so a
snapshot built from them is never complete.

---

## Permission modes for read-only sessions

Spike-verified on **claude 2.1.219** (2026-07-25). Consumed by
`internal/provider/claude/options.go`
(`claudeBasePermissionMode` / `claudeDisallowedTools`) to implement the
workflow `access: read-only` mapping (spec §9, decision D22).

`--permission-mode` accepts `acceptEdits | auto | bypassPermissions | manual |
dontAsk | plan` on this release. There is no `--sandbox` flag.

### `dontAsk` denies; it does not auto-approve, and it does not prompt

The name is ambiguous. It could mean "don't ask, just do it". It means the
opposite. One turn under
`claude -p --output-format stream-json --input-format stream-json --verbose
--permission-mode dontAsk`, asked to read a file, write a file, run `ls -1`,
and run `touch mutated.txt`:

| Action | Result |
|---|---|
| `Read readme.txt` | succeeded |
| `Write written.txt` | denied: `tool_result` with `is_error: true` |
| `Bash ls -1` | succeeded |
| `Bash touch mutated.txt` | denied: `tool_result` with `is_error: true` |

Denial text (verbatim prefix):

```
Permission to use Write has been denied because Claude Code is running in
don't ask mode.
```

The properties that matter for unattended work, all observed:

- **No `control_request` was emitted at all.** The denial is synthesised
  in-process, so nothing waits on a `CanUseTool` response that no human will
  send.
- **The turn completed normally**: `result{subtype:"success",
  is_error:false}`, process exit 0. The model reads the error `tool_result`
  and keeps going.
- **The working tree was untouched**: neither file was created,
  `git status` clean.
- Bash is judged **per command**, not wholesale: `ls -1` ran, `touch` did not.

Mechanically, `dontAsk` is applied at the very end of the permission pipeline
as an `ask → deny` rewrite (`hasPermissionsToUseTool`, claude-code source
`src/utils/permissions/permissions.ts`), which is exactly why the next section
matters.

### ⚠ `dontAsk` alone is NOT enforcement: an allow rule defeats it

Because the rewrite only converts `ask`, anything a settings source already
resolves to `allow` never becomes an ask and is permitted. Re-running the same
turn with `--settings '{"permissions":{"allow":["Write","Edit","Bash(touch:*)"]}}'`:
**every step succeeded** and the repo was dirtied (`written.txt` and
`mutated.txt` both created). A user's own
`~/.claude/settings.json` `permissions.allow` would do the same thing to a
session AO intended to be read-only.

Adding `--disallowedTools "Write,Edit,NotebookEdit"` to that same pre-allowed
run removed the write tools from the session entirely (the model reported
"the Write tool isn't currently loaded" and could not call it), while `Read`
and `ls -1` still worked. Tool removal is a deny that outranks any allow rule,
so **both flags are required**; neither is redundant.

**Residual, deliberately not closed here:** a pre-existing allow rule for a
*mutating Bash command* (e.g. `Bash(touch:*)`) is still honoured under
`dontAsk`, because Bash stays available and that specific command resolves to
`allow`. Closing it completely would need either `--setting-sources ""` (which
also drops the project's `CLAUDE.md`, since `isSettingSourceEnabled('projectSettings')`
gates memory loading) or Claude's `sandbox.filesystem.denyWrite` settings block
(OS-level, platform-dependent, and silently falls back to unsandboxed unless
`sandbox.failIfUnavailable` is set). Both are behaviour changes beyond a
permission mapping. Codex's read-only sandbox has no equivalent gap, so the two
providers' read-only tiers are not exactly equal in strength.

### Flag form: repeated is accepted

`--help` documents `--disallowedTools <tools...>` as "comma or space-separated".
The **repeated-flag** form AO emits (`--disallowedTools Write --disallowedTools
Edit --disallowedTools NotebookEdit`, matching how `--allowedTools` is already
rendered in `buildArgs`) was verified equivalent: with
`permissions.allow: ["Write","Edit"]` also in play, all three tools were still
removed and the working tree stayed clean.

### Spawn-time only

`--disallowedTools` is applied when the process starts and there is no
`control_request` that adds or removes a tool mid-session. A live
runtime-mode change into or out of read-only therefore requires a session
restart, not a `set_permission_mode`, enforced by
`claude.PlanLiveUpdate` comparing `Config.DisallowedTools`. The restart is
deferred while a turn runs; a fresh prompt to a quiet thread whose session
still runs wider than the thread's mode restarts it first
(`moveSessionForAccessLocked`, `internal/app/app_runtime_mode.go`).

### `set_permission_mode` accepts `dontAsk`

`dontAsk` must be listed in `normalizeClaudePermissionMode`
(`internal/provider/claude/session.go`); values it does not recognise collapse
to `"default"`, which would silently restore a *prompting* base mode after a
plan turn, a hang rather than a refusal for an unattended run.

---

## `auto` permission mode (AI-reviewed approvals)

Spike-verified on **claude 2.1.219** (2026-08-02), captures under the Claude
spike named in `t3-improvements.md` §Decision log. Consumed by
`internal/provider/claude/options.go` (`claudeAutoPermissionMode`) as the
`auto` RuntimeMode tier.

### It functions on a normal install, and the flag bypasses the feature gates

`claude --input-format stream-json --output-format stream-json --verbose
--permission-mode auto` starts and `system/init` echoes
`permissionMode:"auto"`. The CLI does carry statsig gates for auto
(`tengu_harbor_willow`, `tengu_moss_anchor`) plus a settings-source rule
("only policy/user/flag settings may grant auto mode — projectSettings and
localSettings are repo-controllable") and a cached circuit breaker, but all
three sit on the branch that picks a mode when the client asked for none. An
explicit request never reaches them.

`set_permission_mode` accepts it too. The mode set on this release is
`acceptEdits | auto | bypassPermissions | default | dontAsk | plan`; sending
`{"subtype":"set_permission_mode","mode":"auto"}` returned
`control_response{subtype:"success", response:{"mode":"auto"}}` and an
unrecognised value returned the enumerated error. Only `bypassPermissions` is
additionally gated on how the process was spawned, so `auto` ↔ any other
non-`read-only` tier is a live transition.

> There is a SECOND `set_permission_mode` handler in the binary, an
> `[engine] set_permission_mode:auto rejected — gate not enabled` path guarded
> by a feature check. It belongs to the internal engine message loop, not to
> the stream-json control protocol (it logs instead of writing a
> `control_response`). The stream-json handler above is the one AO talks to,
> and it was observed succeeding.

### Decision path

acceptEdits-would-allow → allow (fast path, no classifier call); safe-tool
allowlist → allow; otherwise a two-stage **Haiku** classifier that allows or
**denies**. Fails closed when the classifier is unavailable.

### It falls back to a real ask: the CanUseTool responder stays load-bearing

`tengu_auto_mode_fallback_to_ask` fires with reason `safety_check`,
`ask_rule`, `plan_mode_floor`, `org_ask_ceiling`,
`requires_user_interaction`, `workflow_usage_consent`, or
`mode_changed_while_queued`. The fallback is an ordinary
`control_request{subtype:"can_use_tool"}` on the same channel
`--permission-prompt-tool stdio` installs. A client without a responder hangs.

### ⚠ Headless posture turns the fallback into a deny, and a streak into an abort

Every one of those fallbacks is preceded by
`if (toolPermissionContext.shouldAvoidPermissionPrompts) return deny(...)`, and
the denial-limit check throws `Agent aborted: too many classifier denials in
headless mode` on the same flag rather than reverting to prompting.

That flag has exactly two producers in 2.1.219, both nested-loop constructors:
the `avoid_prompts` permission layer pushed when a tool-use context is forked
for a subagent that does not share the parent's app state, and the subagent
context builder keyed on `agentType` / `requestDialog`. **A top-level
stream-json session is neither.** AO spawns exactly that and supplies a
CanUseTool responder, so it takes the "Classifier denial limit exceeded,
falling back to prompting" path.

### `result.modelUsage` gains a classifier row

An auto turn that ran one Bash call reported two models: the thread's model and
`claude-haiku-4-5-20251001` (530 in / 12 out / `costUSD` 0.00059). AO's
accounting is keyed by wire model name and cumulative-delta based, so the row
is billed correctly and attributed as its own model, so a Fable thread will show
a Haiku row. Regression:
`TestParseResult_AutoModeClassifierRowIsAccountedNotDropped`.

### Per-model support flag exists but is not consumed

`initialize`'s `models[]` carries `supportsAutoMode` (true on opus/fable/sonnet,
absent on haiku). AO decodes it (`claude.WireModel`) but does not gate the tier
on it: the flag only exists for the five models the array lists, so consuming
it would read as "auto unsupported" for every model the shortlist omits. See
[§`models[]` on the `initialize` control_response](#initialize-control_response-models)
and `internal/claudemodels/AGENTS.md`. Follow-up, not a shipped behaviour.

---

## Resume does not re-emit assistant content (stdout)

Spike-verified on 2.1.170 (2026-06-24), fixture
[`internal/provider/wirecaptures/claude/resume_no_assistant_replay_20260624.summary.json`](../internal/provider/wirecaptures/claude/resume_no_assistant_replay_20260624.summary.json).

`claude --resume <id>` loads prior turns into the model's context
**silently**. It does **not** re-emit historical `assistant` content
(text / thinking) on stdout. A resumed process streams only the **new**
turn, with the same envelope shape a fresh turn produces
(`stream_event:message_start` → `content_block_*` deltas → coalesced
`assistant` snapshot → `result`). Two back-to-back turns sharing one
session emit identical top-level envelope counts on resume (one
`assistant`, one `user`); turn 2's stdout contains none of turn 1's
assistant text.

The only replayed envelope is the **user** message the client just
sent, echoed with `isReplay:true` by `--replay-user-messages` (routed
through `parse_user_replay.go`). Assistant envelopes never carry
`isReplay`.

This is the safety anchor for the snapshot-recovery path
(`parse_assistant.go` → the `streamedMessageIDs` discriminator in
`parser.go`): because resume never delivers a historical `assistant`
snapshot, a bare snapshot with no in-process `message_start` is
**always** an in-turn CLI-internal retry (thread fc24607e), never
replayed history. Recovering it cannot duplicate the assistant history
on reopen. The discriminator being process-local (empty on a fresh
resume) is therefore not a hazard.

> Design notes elsewhere say `--resume` "replays the full session log
> including tool_results". This spike did **not** exercise that path.
> It verified only that assistant text/thinking is not re-emitted and
> that the just-sent user message is echoed `isReplay:true`. Whether
> historical user-role `tool_result`s re-fire on resume is a separate,
> unverified-here mechanism (it would route through `parse_user_replay.go`,
> not the assistant path) and is irrelevant either way to the
> snapshot-recovery path this section anchors.

---

## Start outcome before the first input

Spike-verified on 2.1.325 (2026-11-19, throwaway home, no credentials, no
prompt sent) unless a line says it is read from the 2.1.88 source or the
2.1.325 bundle.

- A print-mode `--resume` writes no `system/init` before its first
  input. Source: 2.1.88 yields init only inside `submitMessage`
  (`QueryEngine.ts:540`), once per input; the 2.1.325 bundle yields it
  before input processing only for an orphaned permission or a
  handed-off turn.
- The CLI answers control requests only once its resume load returned.
  An `mcp_status` written at start is answered 0.75 to 5.2 s after
  start, and 5.2 to 12.2 s with a 200 MB transcript, whose reads always
  ended before the answer. A SessionStart hook that sleeps 5 s delays the
  answer by its whole run; a slow MCP server does not (the answer arrives
  with that server pending). Source: 2.1.88 awaits `loadInitialMessages`
  (`cli/print.ts:686`) before `runHeadlessStreaming` (`:864`) starts the
  structured-input loop (`:2816`).
- A load that finds no conversation writes a stderr line and
  `result{subtype:"error_during_execution", is_error:true, num_turns:0,
  errors:["No conversation found with session ID: <id>"]}`, then closes
  stdout and stderr and exits 1 about 0.17 s later, with no input. An
  `mcp_status` written at start is never answered. 2.1.88 exits the same
  way (source: `gracefulShutdownSync(1)`, `cli/print.ts:5100`).
- `get_context_usage` is answered before any input, about 0.7 s after it
  is written, without an API call. Its `messageBreakdown` counts the
  loaded conversation by kind; the table gives the counts. A chain that
  ends on a user-side row counts 12 assistant tokens, probably a
  synthetic reply the CLI appends (not verified). `messageBreakdown` is
  optional in the 2.1.88 schema, and a CLI that lacks a subtype answers
  an error, `Unsupported control request subtype: <subtype>` (source:
  `cli/print.ts:4022`).

| Transcript | CLI behavior | `messageBreakdown` | AO outcome |
|---|---|---|---|
| No file, an empty file, or furniture rows only (`custom-title`, `mode`, `last-prompt`, `queue-operation`) | `No conversation found`, then exit 1 | none | Unavailable |
| An id that is no session id | `--resume requires a valid session ID or session title ...` (source, not spiked) | none | Unavailable |
| `system` and `attachment` rows only | Loads and answers | attachment 61, assistant 12, user 0 | Unavailable |
| One whitespace-only assistant row, no user row | Loads and answers | all 0 | Unavailable |
| Crash tail: a user prompt, then an assistant row with a dangling `tool_use` | Loads; the `tool_use` is kept | user 4, tool call 23, tool result 68, assistant 12 | Reusable |
| A compact boundary and its summary row | Loads | user 29, assistant 12 | Reusable |
| The deferred `api_error` fixture shape | Loads | user 13, tool call 21, tool result 18, assistant 12 (assistant count medium confidence) | Reusable |

AO enforcement: `Session.AwaitStart` resolves from the read loop. A
`system/init` on the session `--resume` named, or the CLI's answer to an
`mcp_status` control request it sends, proves the load. A pre-init error
`result` is a startup failure, which the read loop marks
`FailureReasonStartup` for the App to reap the session; only the two "not
found" messages are `ErrSessionNotFound`. The frame decides, not the exit
after it: the read loop drains stdout to EOF before it ends. A resume the
probe answer proved is then read once with `get_context_usage`: only a
nonzero `userMessageTokens` proves it, zero is `ErrConversationEmpty`, and
an error answer, an answer without `messageBreakdown` or the count, and an
unreadable one are `ErrContentUnproven`. The count is the resumed
conversation's only before the first input, so the caller holds every input
off the process until the proof returns (the App holds the thread action
lock). What was written to stdin decides before the count does: a prompt
write in flight or failed is `ErrContentUnproven` (a failed write may have
reached stdin in part); a completed prompt write is proven only by the
CLI's acceptance, the first `system/init` read after the write began, and
the process ending before it is an error; a start an init resolved with
nothing written is proven without the count. A command AO writes on its
own (`/effort`, `/fast`, `/rename`) without that lock, with no completed
prompt, before the count or while it is out, may be counted (not verified)
and is `ErrContentUnproven`. `AwaitStart`'s contract is the rule.
Every wait is bounded only by its caller's context; the workflow runner's
start deadline bounds it there.

---

## Session JSONL: active-branch semantics (`--resume` / `--resume-session-at`)

Not a wire shape, but the on-disk contract for
`~/.claude/projects/<slug>/<sessionID>.jsonl` that resume flags are
validated against. Verified by spike on 2.1.170 (2026-06-10) plus the
2026-06-10 incident empirics (2.1.167/168/170).

**The active branch** is the chain Claude reconstructs by walking
`parentUuid` back from the file's **last uuid-bearing transcript row**.
Resumed context = that chain only; rows off the chain stay in the file
but contribute nothing.

**`--resume-session-at <uuid>` is validated against the active branch
only**, eagerly at startup (pre-init, pre-API, so a rejected cursor costs
no tokens). An off-branch uuid hard-fails:
`result{subtype:"error_during_execution", is_error:true, num_turns:0,
errors:["No message found with message.uuid of: <uuid>"]}`, and the
process then **lingers** instead of exiting (AO reaps it; see
`teardownDeadPreInitSession`).

Row types that define the walk (spike-verified per type):

| Row type | Considered by claude's walk? | Evidence |
|---|---|---|
| `user`, `assistant` | yes | incident + spike A1 |
| `attachment` | **yes** | spike A2: an attachment tail chained mid-branch made the file-order content leaf off-branch (rejected) |
| `system` (incl. `api_error`) | **yes** | incident: the deferred api_error rows WERE the branch tip |
| `custom-title` (uuid-bearing) | no | spike A3: trailing uuid-bearing title row did not move the tip |
| `mode`, `last-prompt`, `queue-operation` | no (uuid-less) | inventory of production files |
| sidechain rows (`isSidechain:true`) | no | separate graphs |

More spike-verified behavior (A1, B):

- **Interior on-branch cursor**: accepted. The turn runs with context
  ending at the cursor; rows past it remain in the file (abandoned
  branch) and the new user row's `parentUuid` is the cursor: in-file
  branching, no truncation.
- **System rows as explicit cursors**: accepted by the CLI (spike B).
  AO still only ever passes user/assistant rows (the branch index's
  surviving-cursor set excludes system rows by design, because resuming
  at an error row would end context on furniture).
- Plain `--resume` with no cursor uses the CLI's own default leaf, so
  omitting `--resume-session-at` is always safe, never wrong-branch.

AO enforcement: an ordinary resume passes `--resume` alone and reads
nothing from the transcript, so the CLI's own default leaf decides. Only
a pinned fork start passes a cursor, which `ResolveForkResumeCursor`
validates against a branch index and repairs when the CLI would reject
it (off-branch OR filter-dropped, next section). `ScanSessionLeaf`
applies the same repair to the leaf it reports for a mid-turn fork cut.
`sessionfork` re-chains deferred
api_error tails so fork output keeps its writable tail on-branch.
`internal/provider/claude/sessionleaf_branch.go` mirrors the row table
above via `sessionfork.TranscriptTypes`.

## Session JSONL: resume deserialization filters (crash tails)

Being on the active branch is necessary but NOT sufficient for a
`--resume-session-at` cursor: the CLI validates the cursor against the
branch chain **after** running `deserializeMessages`
(`conversationRecovery.ts`) over it, so a row the filters drop
hard-fails resume with the same pre-init
`No message found with message.uuid of: <uuid>` error even when it is
physically the file's branch tip. Incident 2026-08-03: a Windows BSOD
killed a 34-minute Bash mid-run; the transcript ended at the assistant
`tool_use` row (its `tool_result` was never written), AO's scan picked
that row (correctly, by file order and branch) and every resume of
the thread failed until the row was repaired.

The filters, in order (source: `utils/messages.ts`, 2.1.219):

1. **`filterUnresolvedToolUses`** drops every assistant message with
   ≥1 client `tool_use` block where ALL of them lack a matching
   `tool_result` anywhere in the chain. Text in the same message does
   not save it. This is the crash-mid-tool shape.
2. **`filterOrphanedThinkingOnlyMessages`** drops assistant messages
   whose blocks are all `thinking`/`redacted_thinking` unless another
   *remaining* assistant message with the same `message.id` has
   non-thinking content. Streaming persists one row per content block,
   so dropping a turn-final `tool_use` row (rule 1) usually takes its
   thinking sibling with it.
3. **`filterWhitespaceOnlyAssistantMessages`** drops assistant
   messages whose blocks are all whitespace-only text ("\n\n" then
   cancel). If ANY row was dropped here, every adjacent user-row run
   is additionally merged into its first row (`mergeUserMessages`),
   erasing the later rows' uuids (the survivor is the run head's uuid
   when the head is non-meta; meta-headed runs depend on the
   HISTORY_SNIP feature flag).

AO enforcement: an ordinary resume passes no cursor, so these filters
cannot fail it. For a pinned fork start's cursor and a scanned leaf,
`sessionleaf_resumefilters.go` mirrors the three filters over the
active chain and the repair substitutes the deepest surviving row
(`repairLeafForActiveBranch`, `ResolveForkResumeCursor`). The mirror is
deliberately conservative. See the file header for the containment
argument around `recoverOrphanedParallelToolResults`.

## Orphaned server-side tool calls (`server_tool_use` without a result)

Spike-verified on 2.1.284. When the model emits a client `tool_use` and
an advisor `server_tool_use` in one response, the API never runs the
advisor: no `advisor_tool_result` arrives, the `server_tool_use` row
stays in the transcript as a dead side branch, and the CLI chains the
`tool_result` onto the `tool_use` row. The turn continues and ends
normally.

The CLI repairs this itself. `ensureToolResultPairing`
(`services/api/claude.ts`) strips every `server_tool_use` or
`mcp_tool_use` block without a matching result from each API request,
live or resumed, so the next request and a later live user send both
succeed, and an ordinary resume, which passes no cursor, needs nothing
from AO. AO keeps these rows out of fork cursors and scanned leaves
(`UnresolvedServerToolUUIDs`); a live session needs no restart. An
interrupt cannot split an advisor call from its result in practice:
both reach stdout within milliseconds of each other.

A call that runs always has its `advisor_tool_result` as the next block
of its message, before any client `tool_use` (665 of 665 distinct calls
in local transcripts, 2.1.284). The parser (`advisorMessageState`) applies the
rule per `parent_tool_use_id` scope and message id:

| Block order in the message | Advisor row |
|---|---|
| client `tool_use` before the advisor block, or after it in the same envelope (claudetui) | none |
| advisor block, then a client `tool_use` in a later envelope | settles `declined` when the `tool_use` arrives; `AdvisorRow` shows "Not run" |
| advisor block, `advisor_tool_result`, then client `tool_use` blocks | normal |

A failed call answers `{type:"advisor_tool_result_error",
error_code:"overloaded"|"too_many_requests"}`; the completion is an
error carrying `advisor_error_code`.

The `isReplay` echo of a sent user message carries no `parentUuid` on
2.1.284, so the echo cannot confirm where the CLI attached the message.

## Session JSONL: deferred `system/api_error` rows (stale parents)

**Upstream bug** (2.1.167–2.1.170, report draft:
[`claude-api-error-upstream-report.md`](claude-api-error-upstream-report.md)).
When an API request inside a turn fails and is retried (the wire shows
`system/api_retry`, the turn completes normally), the CLI buffers the
error rows and writes them to the session JSONL **at the next user
send**, with `parentUuid` pointing at the **mid-turn leaf from
retry time**, bypassing the rest of the turn in the parent graph:

```json
{"type":"system","subtype":"api_error","level":"error","uuid":"<err1>",
 "parentUuid":"<MID-TURN row, not the turn's final assistant>",
 "retryAttempt":1,"retryInMs":1000,"maxRetries":10,
 "error":{"message":"Connection error.","connection":{"code":"ECONNRESET"}},
 "content":"API error"}
```

Consequences (because system rows define the active branch, per the
section above): every cold `--resume` silently drops the prior turn's
tail from context, and `--resume-session-at` any tail row hard-fails.
The next user row chains onto the api_error rows, entrenching the
bypass. Fixture:
[`internal/provider/wirecaptures/claude/session_api_error_offbranch.jsonl`](../internal/provider/wirecaptures/claude/session_api_error_offbranch.jsonl)
(sanitized incident replica).

AO countermeasures: `sessionfork/rechain.go` forces each deferred
api_error row's fork parent to its file predecessor (subtype-scoped, since
compact-boundary system rows are legitimate `parentUuid:null` roots and
are never touched). An ordinary resume of an unforked file passes no
cursor, so it starts; it still resumes the CLI's active branch, which
omits the bypassed tail. A pinned fork start's cursor and a scanned leaf
are repaired onto the active branch by the branch-aware scan.

## Session JSONL: compact_boundary ordering

`system/compact_boundary` rows are `parentUuid:null` chain **roots**
carrying `logicalParentUuid` (the pre-compact leaf). The
`isCompactSummary:true` user row lands in the same write, in one of two
layouts (local transcripts surveyed 2026-09-25, main and sidechain
alike):

- **Summary as the boundary's child.** Every compaction through 2.1.257,
  and a manual `/compact` on 2.1.280: boundary, summary, `isMeta`
  caveat, `/compact` echo, command stdout, then the re-injected
  attachments.
- **Summary below re-injected context.** Auto-compact on 2.1.280 (511
  samples): boundary, then `instructions` (CLAUDE.md and memory
  contents), `session_context` and `date` attachment rows, each the
  previous row's child, then the summary as the last attachment's child.
  One sample had no `instructions` row. The summary's `timestamp` is
  ~1ms before the boundary's.

AO pairs a summary with the boundary its `parentUuid` chain reaches
through attachment rows only (`sessionimport` `indexCompactSummaries`;
`SidechainProjector` applies it incrementally). Attachments render
nothing, so skipping them hides no content. Either way the active-branch
tip after a compact is the summary row (or later), never the bare
boundary.
A file-trailing boundary has not been observed (an idle-`/compact`
synthesis attempt on a tiny session didn't trigger compaction at all);
if one ever occurs, AO's branch walk finds no content row and resumes
with no cursor, the safe degenerate.

## Transcript cleanup (`cleanupPeriodDays`, verified 2.1.321)

The CLI deletes session transcripts under `<config home>/projects` whose
mtime is older than `cleanupPeriodDays` (default 30, minimum 1). The sweep
covers the whole config home and runs inside ordinary CLI processes, with
the period that process resolved.

Spike, in an isolated config home holding 60- and 200-day-old transcripts
and no `.last-cleanup`, each process held open 20 seconds:

| Launch | Result |
|---|---|
| `-p` stream-json, no period | Both deleted |
| `--settings '{"cleanupPeriodDays":90}'` | 60-day kept, 200-day deleted |
| `--settings '{"cleanupPeriodDays":36500}'` | Both kept |
| `--safe-mode --max-turns 0` (the account probe), no period | Both deleted |
| `--safe-mode --max-turns 0` with period 90 | 60-day kept |
| `--no-session-persistence`, no period | 60-day deleted (only file seeded) |
| `claude mcp list`, 30 seconds | 60-day kept (only file seeded), no `.last-cleanup` written |

Spike 2026-11-15 against 2.1.325, same seeding, no credentials, no
terminal, stdin `/dev/null`:

| Launch | Result |
|---|---|
| `claude doctor` | Exits 0 in about 0.5 seconds, prints `Auto-update channel: latest`, both kept, no `.last-cleanup` written; the same in 0.9 seconds with every HTTPS call stalled |
| `claude --settings '{"cleanupPeriodDays":90}' doctor` | Flag accepted ahead of the subcommand, exits 0, same output |
| `-p` stream-json held 25 seconds (control) | Both deleted, `.last-cleanup` written |
| `claude mcp list`, `claude --version` | Both kept |

Without credentials `doctor` exits before the 5-second sweep delay. Its
output says it fetches managed settings and organization policy when
credentials exist ("Managed settings (remote): not fetched: no usable
credentials"), so a signed-in `doctor` on a slow network may live past
that delay; unobserved. `claude update` was not run.

The period a process resolves follows settings precedence, user below
project below local, read from the process's working directory only. Same
home and seeded files, `-p` stream-json with and without `--safe-mode`:

| Settings files | Result |
|---|---|
| `<cwd>/.claude/settings.json` 100 | 60-day kept, 200-day deleted |
| `<cwd>/.claude/settings.local.json` 100 | 60-day kept, 200-day deleted |
| User 365, project 100 | 200-day deleted |
| User 100, project 365 | Both kept |
| Project 100 in the parent directory or git root, cwd a subdirectory (no `--safe-mode` run) | Both deleted |
| cwd is the home directory, `~/.claude/settings.local.json` 100 over user 365 (no `--safe-mode` run) | 200-day deleted |

The interactive TUI ran no sweep in any spike: 45 seconds at onboarding in
a new home, and 12 minutes idle at the prompt past onboarding, trusted and
untrusted folder, with an unreachable API endpoint. Which period its sweep
uses is therefore unobserved; the bundle resolves it through the same
merged settings.

From the bundle, not run: a process schedules the sweep 5 seconds after
its startup work goes idle, runs it then when `<config home>/.last-cleanup`
is absent or older than 24 hours, and otherwise runs it 10 minutes later.
An interactive session defers while the user was active in the last
minute. `--bare` skips it. A period set by managed policy outranks the
`--settings` value.

**AO context.** The shortest period among the processes that sweep is the
home's effective retention, so every Claude process AO starts against the
user's home carries a `--settings` period, measured against what that
process resolves from the user, project and local files for its working
directory. `doctor` and `update` carry it too, since a signed-in run is
unobserved. Every Claude command line is built by `claude.NewCommandLine`,
which refuses a launch with no retention answer; the rule and its two
exemptions (`mcp list`, `--version`) are in
`internal/provider/claude/retention.go`.

## Captured samples

Every entry below is real wire output from a `stream-json` session; the
CLI version is named per entry (the three oldest, `ndjson_bash.log`,
`ndjson_task.log` and `ndjson_outlives.log`, are 2.1.112 / Sonnet 4.6).
They ARE the authoritative test fixtures for parser refactor work, so do
not fabricate shapes when these samples cover the scenario. Where an
entry says a value was truncated, that is the ONLY edit: no key is ever
added, removed, or renamed.

### `internal/provider/wirecaptures/claude/ndjson_bash.log`
**Scenario**: one `run_in_background:true` Bash + one foreground
`sleep 6` + one `Read` of the output file.

**Shapes covered**: `system/init`, `assistant` (thinking + tool_use
with `run_in_background`), `system/task_started` (backgrounded +
foreground), `user` backgrounded placeholder (E2), `system/task_updated`
terminal, `system/task_notification`, `user` inline tool_result (E1),
`result` envelope.

### `internal/provider/wirecaptures/claude/stream_abandoned_{midblock,twoblock,afterblock}_20261016.ndjson`
**Scenario**: Claude Code 2.1.300 against a fake API on loopback with
`CLAUDE_BYTE_STREAM_IDLE_TIMEOUT_MS` at its 10 s floor and
`--include-partial-messages`; the fake stalls inside block 0 (midblock:
`from_block_index` 0, retry as a bare `assistant` snapshot under
`msg_fake_02`), inside block 1 after block 0 finished (twoblock:
`from_block_index` 1, continuation streamed under `msg_fake_02`), or
between blocks (afterblock: `from_block_index` 1 with no block 1 seen).
Paths rewritten to `/home/user/spike`; nothing else edited.

**Shapes covered**: `stream_event` envelopes with `api_message_id`, the
CLI's own `content_block_stop` + `message_stop` with `abandoned_blocks`,
the `isSynthetic:true` user nudge, `transcript_mirror`.

### `internal/provider/wirecaptures/claude/ndjson_task.log`
**Scenario**: `Task` subagent with `run_in_background: true` + `TaskOutput`
retrieval.

**Shapes covered**: `system/task_started` with `task_type: "local_agent"`
and `prompt`, `user` TaskOutput tool_result (E3),
`assistant` streams with `parent_tool_use_id` for the subagent.

### `internal/provider/wirecaptures/claude/local_agent_async_launch.ndjson`
**Scenario**: a `local_agent` (`Agent` tool) launch whose input carries
NO `run_in_background`, launched asynchronously anyway: the bare
"Async agent launched successfully." ack (E5), then the real terminal
via `system/task_updated` + `system/task_notification`.

**Shapes covered**: `stream_event` content_block_start for the launch
tool_use, `assistant` tool_use, `system/task_started`, the async ack
`user` tool_result (E5), `system/task_progress`, `system/task_updated`
terminal, `system/task_notification`. 7 real wire lines; the three long
`prompt` values (assistant `input.prompt`, `task_started.prompt`, ack
`tool_use_result.prompt`) are truncated to a placeholder sentence, and
every other key/value is byte-identical to the capture.

### `internal/provider/wirecaptures/claude/local_agent_async_resume.ndjson`
**Scenario**: an E5 async agent resumed via the harness's SendMessage
tool (E6). The CLI rebinds `system/task_started` onto SendMessage's
own `tool_use_id` carrying the ORIGINAL agent's description, and the
SendMessage `tool_result` ack has no async markers at all.

**Shapes covered**: two full rounds back to back. Round 1 is an
ordinary E5 async launch + terminal + notification (assistant tool_use
/ `task_started` / ack / `task_updated` / `task_notification`); round 2
is the SendMessage resume with the same 5-envelope shape, `task_id`
unchanged, `tool_use_id` rebound to the SendMessage call. 10 real wire
lines; only the long free-text values (assistant `input.prompt`,
`task_started.prompt`, SendMessage `input.message`/`input.content`)
are truncated to placeholders, and every other key/value, including the
`description`/`subagent_type` echoed on the round-2 `task_started` and
the ack's `resumedAgentId`, is byte-identical to the capture (AO
thread `9941d40f`, 2026-07-02).

### `internal/provider/wirecaptures/claude/task_progress_20260822.ndjson`
**Scenario**: one `local_agent` (`Agent` tool, foreground/awaited) that
runs a backgrounded Bash of its own, the agent-visibility happy path.

**Shapes covered**: `assistant` tool_use, `system/task_started`, the
agent's first sidechain prompt, two `system/task_progress` ticks, the
agent's own sidechain Bash rounds, two `system/background_tasks_changed`
frames (one member, then the empty set), both tasks'
`system/task_updated` terminals and `system/task_notification`s (the
agent's carrying `usage{total_tokens, tool_uses, duration_ms}`), and the
agent's inline `tool_result`. 17 real wire lines, byte-identical to the
capture apart from the two OUTBOUND steer probes the steering spike sent
(they belong to §"Steering a running subagent from a client", not to
this sequence, and the CLI never routed them to the subagent). Replayed
by `TestReplay_TaskProgressFixture` (2.1.237, 2026-08-22,
`/tmp/spike-steer/wire.ndjson`).

### `internal/provider/wirecaptures/claude/background_tasks_control_20260822.ndjson`
**Scenario**: AO backgrounds a running FOREGROUND `local_agent`
mid-flight with the `background_tasks` control_request, the Ctrl+B
equivalent.

**Shapes covered**: `assistant` tool_use, `system/task_started`, our
OUTBOUND `control_request {subtype:"background_tasks", tool_use_id}`,
the agent's first sidechain prompt, `system/background_tasks_changed`
listing the agent, the non-terminal
`system/task_updated {patch:{is_backgrounded:true}}`, the
`control_response {backgrounded:true}`, the §E5 async-ack `tool_result`
the freed turn receives, and the `result` closing it. 9 real wire lines,
byte-identical to the capture. The two control envelopes are inert
through `ParseLine` (an outbound request and its reply); they are in the
fixture because the round trip is the point. Replayed by
`TestReplay_BackgroundTasksControlFixture` (2.1.237, 2026-08-22,
`/tmp/spike-steer/wire2.ndjson`).

### `internal/provider/wirecaptures/claude/can_use_tool_agent_id_20260822.ndjson`
**Scenario**: a subagent asks for permission (`control_request
/can_use_tool` with `agent_id` and NO `parent_tool_use_id` anywhere on
the envelope) and is denied.

**Shapes covered**: `assistant` tool_use (Agent),
`system/background_tasks_changed`, `system/task_started`, the async ack,
the subagent's sidechain `Write` tool_use, a `system/task_progress`
tick, the `can_use_tool` carrying `agent_id` +
`permission_suggestions:[{type:"setMode",mode:"acceptEdits"}]`, our
outbound `deny` control_response, the subagent's error `tool_result`,
and the agent's terminal + notification. 11 real wire lines,
byte-identical to the capture. Replayed by
`TestReplay_CanUseToolAgentIDFixture` (2.1.237, 2026-08-22,
`/tmp/spike-steer/wire3.ndjson`).

### `internal/provider/wirecaptures/claude/forked_skill_20260822.ndjson`
**Scenario**: a forked skill (§E9), the `code-review` skill running as
a subagent with NO task lifecycle of any kind.

**Shapes covered**: the `Skill` `assistant` tool_use, four sidechain
rows attributed to it by `parent_tool_use_id`, a
`tool_progress` heartbeat (`<skill tool_use_id>-heartbeat-0`), and the
completion whose `tool_use_result` is
`{success:true, commandName, status:"forked", agentId, result}`. 7 real
wire lines. Deliberately contains ZERO `system/task_started`,
`task_progress`, `task_updated` or `background_tasks_changed` envelopes.
That absence is what the replay test asserts. The only edit is
CONTENT: string values longer than 320 characters carry a
`…[trimmed for fixture]` marker; no key was added, removed or renamed.
Replayed by `TestReplay_ForkedSkillFixture` (2.1.237, AO thread
`e84f5c04`, captured 2026-08-22T03:58Z out of
`provider-events-2026-08-21.ndjson.2`, whose name is the rotation day
rather than the capture day).

### `internal/provider/wirecaptures/claude/ndjson_outlives.log` + `ndjson_outlives_turn2.log`
**Scenario**: backgrounded Bash that outlives its launching turn. The
first turn's `result` arrives BEFORE the task's `task_updated`.

**Critical for**: the "turn completes with tasks still running"
invariant. The turn closes normally; terminal signals for the
backgrounded task land afterward on the stream (they address the same
`thread_id` via `session_id` correlation).

### `internal/provider/wirecaptures/claude/local_agent_plus_bg_bash.ndjson`
**Scenario**: a backgrounded Bash and a backgrounded `local_agent`
running together across one turn boundary.

**Critical for**: proving the withheld-`result` delay is keyed on
`local_agent` specifically, not on background work in general. Read
alongside
[`local_agent_outlives.ndjson`](../internal/provider/wirecaptures/claude/local_agent_outlives.ndjson),
which is the same delay with no Bash in the mix.

### `internal/provider/wirecaptures/claude/taskoutput_multi.ndjson`
**Scenario**: two parallel `run_in_background:true` Bashes + one
blocking `TaskOutput` on the longer one.

**Shapes covered**: two independent `task_started` envelopes,
two `task_updated` terminals for different `task_id`s, single
TaskOutput `tool_result` enrichment for one of them.

### `internal/provider/wirecaptures/claude/interactive_outlives_taskoutput_monitor.ndjson`
**Scenario**: app-style long-lived CLI process. Turn 1 launches a
background Bash and ends immediately. The process stays alive long
enough to receive `task_updated` + `task_notification`. A later turn
tries `TaskOutput` for the completed task. Another turn launches a
second background Bash, then a later turn uses `Monitor` against the
notification output file.

**Shapes covered**: `task_updated` after `result`,
`task_notification` carrying `output_file`, later `TaskOutput` failure
for an already-cleaned task, and `Monitor` as a separate background
task that reads the output file.

**Critical for**: TaskOutput retention. Once the completed task has
been notified/cleaned, TaskOutput can return "No task found"; do not
rely on TaskOutput as durable history.

### `internal/provider/wirecaptures/claude/blocking_taskoutput.ndjson`
**Scenario**: background Bash sleeps for 10 seconds, then the agent
immediately calls `TaskOutput(block=true)` while it is still running.

**Shapes covered**: `task_updated` fires before the TaskOutput
`tool_result`; TaskOutput carries `task.output` and `task.exitCode`.

### `internal/provider/wirecaptures/claude/blocking_taskoutput_failure.ndjson`
**Scenario**: same as above, but the background Bash exits with code 7.

**Shapes covered**: failed `task_updated` has only
`patch.status="failed"` + `end_time`; TaskOutput carries `exitCode: 7`
and merged stdout/stderr in `task.output`.

### `internal/provider/wirecaptures/claude/plain_failure_outlives.ndjson`
**Scenario**: failed background Bash without TaskOutput retrieval.

**Shapes covered**: `task_updated` terminal plus
`task_notification.summary` containing exit code and
`task_notification.output_file` containing the durable output path.

### Using samples in tests

```go
// Suggested helper — each fixture line becomes one ParseLine call
func loadCapturedFixture(t *testing.T, path string) []string {
    data, err := os.ReadFile(path)
    if err != nil { t.Fatalf("fixture: %v", err) }
    return strings.Split(strings.TrimSpace(string(data)), "\n")
}
```

Replay the lines through `(*Parser).ParseLine(threadID, line)` and
assert the emitted `ProviderEvent` sequence. These fixtures live in the
repo because the parser/tests/docs depend on them. Refresh them from a
new `AGENT_OVERFLOW_DEBUG=provider` capture when upstream wire behavior
changes, then update the checked-in fixture and this doc together.

---

## Contradictions and ambiguities

**Tracked for future resolution. Don't code against these assumptions
without a fresh spike.**

1. `task_updated.patch.status` closed set. Observed captures treat
   `{completed, failed, killed}` as terminal; `stopped`, `pending`,
   `running` only seen on `task_notification` or intermediate patches.
   Our adapter should keep non-terminal as no-op.
2. `task_type` is open-ended. `local_bash`, `local_agent`,
   `background` confirmed; don't branch on exact values.
3. TaskOutput `task.output_file` is speculative. Recorded
   fixtures show durable output paths on `task_notification`, not
   reliably on TaskOutput. Reading it from both is harmless.
4. `exitCode` vs `exit_code` inconsistency. TaskOutput uses
   camelCase on `task`, Bash uses snake_case on `tool_use_result`.
5. `interrupted` is not a `stop_reason`. RESOLVED 2026-06-10 (2.1.170
   spike, 6/6 runs): the interrupt result is
   `subtype == "error_during_execution"` + `is_error == true` +
   `errors[] == ["[ede_diagnostic] ..."]`. The old aborted/interrupted
   substrings are GONE, and `is_error` flipped from the previously
   documented `false`. Classification keys on interrupt-ack correlation
   (the ack always precedes the result line); the substring check is
   fallback only. See §"Interrupted-turn result envelope".
6. `assistant_message_id` must be tracked from the last `assistant`
   envelope's `message.id`. Not carried on `result`.

---

## System prompt assembly + `--system-prompt` replacement (verified 2.1.234)

Captured via a local `ANTHROPIC_BASE_URL` sink with an isolated fake
`HOME` and a dummy `ANTHROPIC_API_KEY`, running the CLI with AO's exact
spawn flags and env (`CLAUDE_CODE_ENTRYPOINT=agent-overflow`,
`CLAUDE_CODE_ENABLE_TODO_TOOLS=true`, stream-json in/out). The sink
returns a non-retryable 400, so the capture spends zero tokens and
never touches real credentials.

### Request shape

The `/v1/messages` request carries `system` as three text blocks:

1. **Billing header** (~81 chars): `x-anthropic-billing-header:
   cc_version=…; cc_entrypoint=…;`. Internal, immutable.
2. **Identity line**: fixed and **not replaceable**; survives
   `--system-prompt` verbatim. On 2.1.284 headless sends `"You are
   Claude Code, Anthropic's official CLI for Claude."` (57 chars), or
   `"You are Claude Code, Anthropic's official CLI for Claude, running
   within the Claude Agent SDK."` (94 chars) when any append flag is
   passed. The interactive TUI sends the 57-char line either way.
3. **The body** (~10.5k chars / ~2.6k tokens on Fable 5). This is the
   entire surface `--system-prompt` replaces: with the flag, block 3
   is exactly the given text and nothing else.

The body is **assembled conditionally per model and mode**. Observed on
2.1.234: Fable 5 gets "Communicating with the user", the Fable/Mythos
identity paragraph, and an "operating autonomously" section; Opus 5
under plain `-p` instead gets "Delivering work", "Corrections", and
"Do not call the AgentTool unless the user requested it" lines.
Dynamic sections include Environment (cwd, git flag, platform, model
id, cutoff), the Memory path, a gitStatus snapshot when cwd is a repo,
and a feature-gated Scratchpad section. Any pinned replacement is a
snapshot of one (model, mode) variant.

### What survives replacement (verified with a marker prompt)

- **The `tools` array** is untouched. This is the real context mass
  (~92KB of schemas with AO's flag set; the `Workflow` description
  alone is ~5k tokens).
- **Agent-types + skills listing**: injected as a separate
  `role: "system"` message in the `messages` array, not in `system`.
- **CLAUDE.md contents, auto-memory `MEMORY.md` index, current date**:
  all arrive inside the `<system-reminder>` block of the first user
  message.
- Hooks, the `can_use_tool` control protocol, and mid-conversation
  system reminders.

### What replacement kills (memory feature, dynamic sections)

- The Memory *instructions* section and the CLI's mkdir of
  `~/.claude/projects/<slug>/memory/`, verified with a fresh cwd:
  under `--system-prompt` the project dir gets only the transcript
  jsonl, no `memory/`. Memory **recall** still works (a seeded
  sentinel `MEMORY.md` was injected into the first-user-message
  system-reminder identically with and without the flag), and memory
  bodies are read on demand via the Read tool. A client that wants
  the write side must mkdir the directory itself and carry its own
  instructions text. The slug is the workdir with non-alphanumerics
  mapped to `-` (same layout `internal/sessionimport` walks).
- The Environment block: the model no longer knows cwd/platform/git
  state unless the replacement prompt carries them.

### Related flags (verified 2.1.234)

- `--exclude-dynamic-system-prompt-sections` is genuinely **ignored**
  when combined with `--system-prompt` (help says so, and the wire confirms
  it: no dynamic sections appear anywhere in the request).
- `--append-system-prompt` appends **after the entire default body**,
  including the CLI-injected `<total_tokens>` footer. It cannot remove
  default behavioral text, only argue with it. Composition with a
  replacement, the file form and the TUI: §"Appended prompt and prompt
  snapshot".
- `--system-prompt-file` / `--append-system-prompt-file` exist as
  file-based variants. **`--system-prompt-file <path>` is wire-identical
  to `--system-prompt <text>`**: the same capture run both ways
  produced byte-identical `/v1/messages` requests (same three `system`
  blocks, block 3 exactly the file's content). AO spawns with the FILE
  form for two reasons that have nothing to do with the wire:
  - **`MAX_ARG_STRLEN`.** Linux caps a single argv string at 128KB and
    the limit is not tunable. A rendered system-prompt override
    (`docs/specs/prompt-tool-overrides.md`, where `{{GIT_BLOCK}}` expands to
    a repository snapshot) can cross it, and then EVERY spawn fails with
    E2BIG, which the user sees as a session that refuses to start.
  - **`/proc` exposure.** argv is world-readable via
    `/proc/<pid>/cmdline`; the prompt file is 0600. A system prompt
    carries workspace paths, git state, and whatever the user wrote.

  `internal/provider/claude/session.go` writes the file at spawn
  (`WriteSystemPromptFile`) and removes it in `Close` and on every
  failed-spawn path. The file is in the app data directory's
  `claude-prompts/`, not the shared temp directory, and boot empties that
  directory, so a backend killed with sessions open leaves nothing behind
  past its next start.

  **The INTERACTIVE TUI honors the flag too** (verified 2.1.234 by
  running the real TUI under a PTY against the same sink). The
  replacement is total exactly as it is headless, so the TUI's `system`
  array under the flag is [billing header, the TUI's identity line
  (§"Request shape"), the file's content].
  `internal/provider/claudetui/launch.go` passes
  `--system-prompt-file` on the PTY launch and shares the headless
  writer and directory.
- `--disallowedTools <name>` removes the tool's schema from the
  request `tools` array entirely (verified: `Workflow`,
  `EnterPlanMode`, `ExitPlanMode` absent from the capture) and
  composes with `--system-prompt`. Consistent with §"Permission modes
  for read-only sessions": removal is spawn-only; no control_request
  adds or drops a tool mid-session. **The interactive TUI honors
  repeated `--disallowedTools` identically** (same 2.1.234 PTY spike);
  `claudetui` passes one flag per settings entry. One aliasing quirk:
  the CLI treats `Task` and `Agent` as the same tool, so disallowing
  `Task` removes `Agent` from the request too.

### Appended prompt and prompt snapshot (verified 2.1.284)

Same sink method, run headless and against the interactive TUI under a
PTY. Each point holds on both transports unless it names one.

- **`--append-system-prompt-file <path>`** lands where
  `--append-system-prompt` text does: after the whole default body, in
  the same final `system` block, joined by `\n\n`. With
  `--system-prompt-file S --append-system-prompt-file A` that block is
  exactly `S\n\nA`. The composition rule is the same on both
  transports; the default bodies differ (5890 chars headless and 6240
  TUI in this capture), and any append flag also switches the headless
  identity line to its 94-char form (§"Request shape").
- **Prompt snapshot, the CLI default.** The first request's rendered
  system prompt is written to the transcript as an `attachment` row with
  `type: "prompt_snapshot"` and reused on every `--resume` of that
  session. A resume launched with a changed append or replacement file
  still sends the snapshotted prompt, and a live
  `set_model.system_prompt` is masked by it. The bundle's guard is
  `systemPromptSnapshot !== false && (...)`.
- **`--system-prompt-snapshot off`** writes no snapshot row and renders
  the prompt fresh on every start, so a resume sends the current append
  and replacement files. A resume passed `off` also ignores a
  snapshot row an earlier launch without the flag wrote (verified: first
  launch without the flag, resume with it and a changed append file; the
  resumed request carried the new append and the earlier turn), so
  existing conversations pick up the current prompt too. The default body stays byte-identical across
  turns, resumes and workspace git changes on one build (git status and
  the Environment system message are replayed from the transcript, not
  re-rendered), so the prompt-cache prefix does not move; only a
  feature-flag change between launches or a CLI upgrade changes it.
- The flag first shipped in 2.1.267. An older build answers it with
  `error: unknown option` and exits 1.

AO passes the append file on both transports for its app guide, and the
snapshot opt-out only when the binary is known to be 2.1.267 or newer, so a
restarted session picks up an edited override or guide
([prompt-tool-overrides.md §Claude prompt snapshot](../specs/prompt-tool-overrides.md#claude-prompt-snapshot)).

---

## When this doc is wrong

Capture fresh NDJSON (`AGENT_OVERFLOW_DEBUG=provider`), compare
against these shapes, and update this file before writing parser
code against a new assumption. This doc is the single source of
truth for parser behavior; if it's stale, code written against it
will be too.
