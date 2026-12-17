# Codex `app-server`: JSON-RPC wire reference

Authoritative reference for the JSON-RPC 2.0 notifications Codex
emits over stdio. Consulted by `internal/provider/codex/`
parser code.

Multi-agent behavior is source-verified against `rust-v0.153.4`
(`3d2ee51ca2d5db578f328aa75e20aa22c0197c9a`). Current Rust definitions in
`app-server-protocol/src/protocol/v2/` include experimental fields omitted
from the checked-in public TypeScript schema.

Child-profile resolution was re-verified on 2026-08-29 against
`rust-v0.150.1`, when the public V2 `SubAgentActivity` had no model or effort.
`thread/resume` returns both from the effective child `ThreadConfigSnapshot`.
At `rust-v0.162.1` a `started` activity carries the child's effective `model`
and `reasoningEffort` (`multi_agents_v2/spawn.rs`; rollout keys `model` and
`reasoning_effort`).

## Sources

**Shape-of-truth, in priority order:**

1. **[Codex source](https://github.com/openai/codex)**, the
   upstream Codex CLI (`codex-rs/`). Typed wire definitions live in
   `codex-rs/app-server-protocol/` (Rust source +
   generated TypeScript under
   `codex-rs/app-server-protocol/schema/typescript/`).
2. **CodexMonitor** (https://github.com/Dimillian/CodexMonitor), a Tauri
   client for codex app-server, authoritative for how to render the
   events we receive. See `src/features/threads/hooks/useAppServerEvents.ts`
   and `src/utils/threadItems.*.ts`.

**Capturing fresh samples**: run `make dev PROVIDER_DEBUG=1` (or
`make dev-wsl PROVIDER_DEBUG=1` on the WSL launcher path), or set
`AGENT_OVERFLOW_DEBUG=provider` directly before launching the app. Raw
stdio lines (pre-parse, JSON-RPC framing included) land in
`<dbDir>/logs/provider-events-YYYY-MM-DD.ndjson` with RFC3339Nano
timestamps.

## The two critical differences from Claude

### 1. Codex has no `run_in_background` flag

Unlike Claude's `Bash` + `run_in_background: true` pattern, **Codex
has no per-tool backgrounding flag**. Every tool is either:

- **Synchronous**: blocks the agent until `item/completed`.
- **Parallel**: multiple tools dispatched in one agent response run
  concurrently (for tools registered with
  `supports_parallel_tool_calls = true`, notably `shell`). The agent
  still waits for all of them to return before continuing.
- **Agent-spawning**: `spawn_agent` creates a child thread that runs
  on its own `thread_id`; the parent's `spawn_agent` tool_call
  completes immediately with `status: completed` while the child
  executes independently. This is the closest Codex analog to
  "backgrounded," but the lifecycle model is fundamentally different
  (see §Collab agent lifecycle below).

**But Codex does have background terminals**, just not via a flag on
items. `exec_command` (`source: "unifiedExecStartup"`) yields to the
model after `yield_time_ms` (default 10s) with whatever output
accumulated, and the PTY keeps running in `UnifiedExecProcessManager`.
The item stays `status: inProgress` until `spawn_exit_watcher` fires
`ExecCommandEnd`, potentially across multiple turns, up to
`background_terminal_max_timeout` (1h default). See
`codex-rs/core/src/tools/handlers/unified_exec.rs`,
`codex-rs/core/src/unified_exec/async_watcher.rs`.

**Implication for agent-overflow**:
`source: "unifiedExecStartup"` is the wire-typed signal that an item may
become a background terminal. Typed `item/completed` for a command AO still
tracks clears the transient live tracker and is the history source for the
command row, using the same item id:
on the agent's turn for an agent's command, and for a top-level one only while
a Codex wire round is active. Typed
`TerminalInteractionNotification` is the history source for the separate
waited/interacted marker rows. Raw `exec_command` function-call output is
model-facing text; it can enrich live metadata but must not gate or fabricate
chat history. Per
[turn-lifecycle.md § Codex background projection](../architecture/turn-lifecycle.md#codex-background-projection),
heuristic classifiers (event-ordering, etc.) are forbidden because that's
what produced ghost rows in the former `BackgroundClassifier` (previously at
`internal/provider/codex/background.go`, retired).

On the wire, Codex items close via `item/completed` using the same
`item_id`. The status flips in place, no sibling row is emitted.
Agent Overflow follows that shape for Codex command executions when they are
persisted: no `tool_completion` sibling is synthesized for unified exec command completion.
See
[`codex.md §Background terminals`](codex.md#background-terminals)
for the per-row stop RPCs.

### 2. Items carry their own status on the wire

Each `item/*` notification includes a `status` field on the item
object directly (`inProgress | completed | failed | ...`). Unlike
Claude's "tool_use then tool_result" split, most Codex items are
one-shot upserts: `item/started` creates the row, `item/completed`
updates it. `unifiedExecStartup` command executions are the important
exception in Agent Overflow: starts are transient tray state, and completion
history is gated on an active Codex wire round.

This is the pattern CodexMonitor uses
(`useAppServerEvents.ts:467-495`). It dispatches on `method` but
always calls the same upsert handler. Adopting this pattern would
collapse half our Codex handling.

---

## Notification taxonomy

Every server → client envelope comes in two flavours. **Notifications**
(`{"jsonrpc":"2.0","method":"<method>","params":{...}}`) carry no
`id` and expect no response. **Server requests** carry a JSON-RPC `id`
and require a response. Approvals and MCP elicitation arrive this way,
not as notifications. Dispatched in
`internal/provider/codex/session.go` via the top-level read loop;
`handleServerRequest` handles the request flavour, `handleNotification`
handles the notification flavour.

### Notifications

Authoritative method list from
[`codex-rs/app-server-protocol/schema/typescript/ServerNotification.ts`](https://github.com/openai/codex/blob/main/codex-rs/app-server-protocol/schema/typescript/ServerNotification.ts).

| `method` | Destination / purpose |
|---|---|
| `turn/started` | Turn lifecycle. `EventTurnStart`. |
| `turn/completed` | Turn lifecycle. `EventTurnComplete`. |
| `turn/diff/updated` | Per-turn unified-diff snapshot. |
| `turn/plan/updated` | Per-turn plan updates (markdown). |
| `item/started` | Tool/item lifecycle. `classifyItemNotification` → `EventToolStart` (or drop). |
| `item/completed` | Tool/item lifecycle. `classifyItemCompleted` → `EventToolComplete` (or drop). |
| `item/agentMessage/delta` | Streaming assistant text. |
| `item/reasoning/textDelta`, `.../summaryTextDelta` | Streaming reasoning (raw and summarized; a model emits one channel, never both). Both become `EventThinking` deltas. |
| `item/reasoning/summaryPartAdded` | Section boundary between reasoning-summary parts. Emitted by codex for EVERY part; AO turns it into a `"\n\n"` thinking delta only when `summaryIndex > 0`. See §Reasoning. |
| `item/plan/delta` | Buffered by `appendPlanDelta`; surfaces on the completed plan item, never on the delta. Consumed INLINE, not by a classifier. |
| `item/commandExecution/outputDelta` | Streaming command output. |
| `item/commandExecution/terminalInteraction` | The wire-typed background-terminal signal (waited / interacted marker rows). See §Background terminals and [turn-lifecycle.md § Codex background projection](../architecture/turn-lifecycle.md#codex-background-projection). |
| `item/fileChange/outputDelta`, `item/fileChange/patchUpdated` | Streaming patch progress. |
| `rawResponseItem/completed` | Raw response items: `spawn_agent` / `wait_agent` / `write_stdin` enrichment and the live mailbox carrier. Only available on a fresh `thread/start` with `experimentalRawEvents`. See §`<subagent_notification>`. |
| `item/mcpToolCall/progress`, `item/autoApprovalReview/started`, `item/autoApprovalReview/completed` | Recognised and dropped (consumed, so never opted out). |
| `autoApprovalReview/strictReviewRequired` | 0.149. Reachable only in the `auto` runtime mode: strict review replaced the cheap in-line assessment, so tool calls slow down. One warning row; the payload carries no reason. |
| `hook/started`, `hook/completed` | Hook lifecycle; one notification row each, except the runs of the thread's own SessionStart and UserPromptSubmit hooks and of a posts session's Stop hook (`source` `sessionFlags`), which render none. `run.eventName` and `run.status` are camelCase (`HookEventName`, `HookRunStatus`: `running`, `completed`, `failed`, `blocked`, `stopped`). `preModelRequest` and `postModelRequest` (0.164) fire around every model request, so they get no row on `hook/started` and a row on `hook/completed` only when the status is not `completed`. Codex does not write hook runs to the rollout. See §SessionStart hooks and §Stop hook. |
| `thread/started` | Session-level. First notification on a new thread; emits `EventSessionInit`. |
| `thread/status/changed` | Session-level. Thread status transitions; emits `EventSessionStatus`. |
| `thread/archived`, `thread/unarchived`, `thread/closed` | Recognised, no event. |
| `thread/reverted` | The echo `thread/revert` waits on. Releases the RPC's bounded wait; an UNSOLICITED one is logged and never acted on (it carries a thread id and no boundary). See §History truncation below. |
| `thread/queue/changed` | 0.148. The thread's provider-side queue changed. `{threadId}` and nothing else: no depth, no item id, no text. Below 0.148 the classifier's own notice is the answer; on a queue-native session the session layer replaces it with a `thread/queue/list` diffed against AO's own client ids. See §Externally queued turns in the package guide. |
| `thread/compacted` | Thread housekeeping. Compaction boundary event (deprecated upstream in favour of the `contextCompaction` item; both feed `EventCompactBoundary`). |
| `thread/name/updated` | Thread housekeeping. Thread name/title changed. |
| `thread/tokenUsage/updated` | Thread housekeeping. Rolling CUMULATIVE token-usage snapshot; per-turn deltas are derived (`usage_accounting.go`). On a SPAWNED CHILD thread it is the one thread-wide notification not suppressed. It is re-scoped onto that spawn's live background projection as `EventSubagentProgress` and never meters the parent. See below. |
| `thread/settings/updated` | Codex's authoritative config echo. Reconciled into the session's observed snapshot; emits nothing. |
| `skills/changed` | Side channel. An EMPTY struct upstream (no cwd, no scope, no name), so the whole `internal/codexskills` cache is dropped rather than narrowed. |
| `account/rateLimits/updated` | Account-wide quota snapshot. Surfaced as `EventRateLimits` / `provider:usage action:"rate_limits"`. |
| `account/updated`, `account/login/completed` | Recognised, no event. A SESSION never signs in, so neither is acted on there; the sign-in connection is a separate process that opts out of everything except `account/login/completed` and settles on it. See §Account sign-in. |
| `model/rerouted` | Model reroute notice (Codex fell back to a different model). |
| `model/verification` | Model-verification warning row. |
| `model/safetyBuffering/updated` | OpenAI held a response for review. Repeats on every stream frame of that response; one notification row per turn. |
| `mcpServer/startupStatus/updated` | Per-server MCP startup delta. Side channel to the App's status cache, not a transcript event. |
| `mcpServer/oauthLogin/completed` | Side channel: an MCP server finished its OAuth login. |
| `serverRequest/resolved` | A previously-sent server request (approval / elicitation) was resolved. `EventApprovalResolved`. |
| `error` | User-facing error state, not a log entry. |
| `warning`, `guardianWarning`, `configWarning`, `deprecationNotice` | Session-level notices surfaced to the user. |

Everything catalogued and NOT in this table is opted out at `initialize`
(see below). The split is derived, so this table is documentation of a
decision made in code, never its source.

**Opting out.** `initialize` accepts
`capabilities.optOutNotificationMethods: string[]`; Codex drops those
methods for that connection before serializing them
(`codex-rs/app-server/src/transport.rs`
`should_skip_notification_for_connection`). Matching is exact-string, so
an unrecognized entry is inert. Agent Overflow sends the complement of
what it consumes. See `internal/provider/codex/notification_catalog.go`,
whose catalogue is the `server_notification_definitions!` block at
`codex-rs/app-server-protocol/src/protocol/common.rs` @ **rust-v0.168.0**
(88 entries). A method upstream adds and the catalogue has not listed is
never opted out: it arrives, no classifier claims it, and the per-session
drift log names it once.

⚠ **Wire-name gotchas.**

- It's `thread/started` (NOT `thread/created`).
- It's `thread/status/changed` (NOT `thread/status_changed`).
- It's `account/rateLimits/updated` (NOT `rate_limit/warning`).
- There is no `item/updated` method. Any code that dispatches for
  `item/updated` is dispatching on a phantom method; the two item
  notifications on the wire are `item/started` and `item/completed`.

Detailed param shapes live in
`codex-rs/app-server-protocol/schema/typescript/v2/`. Read that when
adding handlers; the TypeScript schema is the canonical shape
reference.

### `thread/tokenUsage/updated`

This is the Codex context-meter signal. Treat `tokenUsage.last` as the
current context-window occupancy and `tokenUsage.modelContextWindow` as
the max window:

```json
{
  "tokenUsage": {
    "last": {"inputTokens": 100, "outputTokens": 20, "cachedInputTokens": 6, "totalTokens": 126},
    "total": {"inputTokens": 9000, "outputTokens": 2000, "cachedInputTokens": 839, "totalTokens": 11839},
    "modelContextWindow": 258400
  }
}
```

`total.totalTokens` is the CUMULATIVE spend for that thread; `last` is
the current context occupancy. The two are not interchangeable: the
context meter reads `last`, and anything reporting "how much has this
cost" reads `total`.

**On a spawned child thread.** Every other thread-wide notification from
a collab child is suppressed so a subagent cannot overwrite the parent's
meter, title, or compact state (ADR-002). This one is not: Agent
Overflow intercepts it and emits a `EventSubagentProgress` scoped to the
spawn's `parentToolUseID`, carrying the child's provider thread id as
`taskId` and, as the progress total, `total.inputTokens -
total.cachedInputTokens + total.cacheWriteInputTokens +
total.outputTokens`, the child's cumulative spend with every token
counted once, monotonic because each term is a provider cumulative. Not
`total.totalTokens`: that re-counts the cached prompt on every round,
which on a long child is an order of magnitude above the agent's own
spend and grows with round count rather than with work. It never reaches
the parent's usage accounting and is never emitted as `EventTokenUsage`.
This is the only channel through which a child's usage is visible on the
parent thread. AO's suppression and carve-out rules are in
[`internal/provider/codex/AGENTS.md` §Routing and collaboration](../../internal/provider/codex/AGENTS.md#routing-and-collaboration).

### `account/read`

`{account, requiresOpenaiAuth}`; `account` is tagged by `type`. The `chatgpt`
variant carries `email` (nullable), `planType` and, from 0.166,
`workspaceName`: the display name of the selected ChatGPT workspace, `null`
when unknown and absent on older versions. AO reads it as
`AccountInfo.OrgName`. Codex has no other source for the name, so a
successful `chatgpt` answer with an email is marked `OrgNameReported` and its
blank clears the saved name (`provideraccounts.mergeOrgFields`); a failed
read, a missing email or another account type leaves it. Every attributed
answer, including an inactive account's usage refresh, records its name and
plan on that account (`accountIDForObservedIdentity`). AO takes the workspace
id from `auth.json` (`CredentialOrgID`), not from this response.

### `account/rateLimits/updated` and `account/rateLimits/read`

Re-verified against the installed `codex-cli 0.144.0`: the canonical quota
shape is unchanged. `rateLimits.primary` is the 300-minute window and
`rateLimits.secondary` is the 10,080-minute window; each carries
`usedPercent`, `windowDurationMins`, and Unix-seconds `resetsAt`.
`account/rateLimits/read` additionally returns `rateLimitsByLimitId`. Agent
Overflow keeps EVERY bucket in that map, keyed by `(limitId, windowMins)`, so
a provider-added quota renders without a client release.

That map is also the only Codex reading that speaks for the whole account, so
it is the only one marked `complete` on the snapshot. An
`account/rateLimits/updated` notification carrying the single top-level
`rateLimits` envelope is ONE quota's update and stays partial: marking it
complete would let one bucket's notification delete every other bucket from
the cache.

The backend retains the last normalized snapshot per account, merging by
limit and `windowDurationMins` because a partial notification carries one
bucket. The cache rejects a partial reading with an older reset boundary and
stabilizes same-window boundary jitter, like the frontend store; within a
window the NEWEST reading wins even when it is lower, because a server-side
limit increase or usage reset is the current answer (2026-09-01). A reading
marked `complete` replaces every bucket it names whatever the cached boundary
says, and DROPS cached buckets it omits; see
[claude-wire.md](claude-wire.md#apioauthusage) for the reset case the drop
exists for.
Frontends call `GetRateLimitsSnapshots` after installing the live
`provider:usage` listener and again when that channel reports a transport gap.
This is necessary because a startup account probe can complete before the
first websocket connection has a prior channel sequence to replay, and a
long-lived client can reconnect after the event ring has rolled over.

`last.totalTokens` is what occupies the visible context window. The
rolling `total.totalTokens` value is aggregate processed/spend-style
accounting across messages and must not be shown as context used in the
meter. Keep that aggregate out of the context-meter payload.

That aggregate IS the turn-accounting source, though. Codex has no
per-turn usage signal (`turn/completed` carries no token fields) and no
USD cost anywhere on the wire, so per-turn usage is the delta of
`total` between turn boundaries. Verified in codex-rs source: `total`
accumulates via `TokenUsageInfo::append_last_usage` `add_assign` and
never resets: compaction's `recompute_token_usage` rewrites only
`last`, and resume seeds `total` from the rollout's last TokenCount.
The one exception is `fill_to_context_window` (the
ContextWindowExceeded sentinel), which pegs `total.totalTokens` to the
window and zeroes the components, so deltas across that event are
garbage. Also note wire `inputTokens` INCLUDES `cachedInputTokens`
(`TokenUsage::non_cached_input` subtracts). All of this is owned by
`internal/provider/codex/usage_accounting.go`.

`TokenUsageBreakdown` grew a sixth component after 0.142.5:
`cacheWriteInputTokens`, verified 2026-08-02 in the installed
`codex-cli 0.146.0` (its embedded `TokenUsageBreakdown.ts` binding lists
`totalTokens`, `inputTokens`, `cachedInputTokens`,
`cacheWriteInputTokens`, `outputTokens`, `reasoningOutputTokens`) and in
`codex-rs/protocol/src/protocol.rs` at tag `rust-v0.146.0`, where
`TokenUsage::add_assign` accumulates it like every other component and
`non_cached_input` does NOT subtract it. It is a billed class of its own
and maps onto the shared `TokenUsage.CacheCreationInputTokens`. The
reference checkout is pinned at 0.142.5 and
predates the field. Check the installed binary before concluding a
field does not exist.

Live-verified 2026-07-03 against `codex-cli 0.142.5` (three turns across
a fresh thread + a `thread/resume`, spike per spike-policy; raw capture
not checked in per the rule below):

- The final `thread/tokenUsage/updated` of a turn arrives BEFORE
  `turn/completed` (3/3 turns), so the accounting snapshot at
  turn-complete is complete, no rollover needed in practice.
- `turn/completed.turn` carries exactly `{completedAt, durationMs,
  error, id, items, itemsView, startedAt, status}`, with no usage fields.
- `total` grew 12044 → 24106 → 36186 across turns and the resumed
  process's first reading matched the prior process's final total
  exactly (cumulative persists across resume, as the source promised).
- After `thread/resume`, a seed `thread/tokenUsage/updated` carrying
  the historical cumulative arrives BEFORE any turn (between
  `thread/status/changed` and `thread/goal/cleared`), so the
  accounting's pre-turn baseline path is the live path and the
  skip-first-resumed-turn fallback is a backstop only.
- No cost / USD / dollar field appears in any notification.
- `inputTokens` includes `cachedInputTokens` on the live wire
  (in=12039, cached=9600, out=5, total=12044).

### Rate-limit reset credits

Source: the codex-rs app-server README (rate-limit reset credits) and its
protocol types. Not yet captured from an installed CLI: an account with
credits is needed for that, and spending one to prove the shape is ruled out.

`account/rateLimits/read` carries `rateLimitResetCredits`, null or absent
when the backend gave none (an older CLI, an API-key login, a failed
lookup). Otherwise it is `{availableCount, credits}`: `availableCount` is
authoritative, and `credits` is `null` when only the count is known, or a
list the backend may cap. Each credit is `{id, resetType, status,
grantedAt, expiresAt, title, description}`; `status` is `available`,
`redeeming`, `redeemed` or `unknown`, times are Unix seconds, and
`expiresAt`, `title` and `description` may be null.

`account/rateLimitResetCredit/consume {idempotencyKey, creditId?}` spends
one. Without `creditId` the backend picks the next available credit. It
answers `{outcome}`: `reset`, `alreadyRedeemed` (this key's redemption
completed earlier), `nothingToReset` or `noCredit`; only `reset` and
`alreadyRedeemed` mean a reset happened. A `-32600`, `-32601` or `-32602`
error spends nothing. `-32603` (the app-server's own 10-second bound on the
backend call, among others) leaves the outcome unknown, so a retry must
send the same `idempotencyKey`. The app-server does not refresh the
rate-limit cache after a consume; the caller reads again.

`codex.SpendReset` runs in a one-shot probe: `account/read` first, the
consume only with the key and credit the caller admits for that login
(`ProbeConfig.BeforeConsume`), then `account/rateLimits/read` after the
consume's answer, so the reading describes the account after the spend.
Every step before the consume ends by the spend's cutoff (`SendBy`): the
probe checks it last before the write, with nothing that can wait between
them, and a spend past it is not written (`ErrResetLate`). The steps after
the write have `ResetSettleTimeout`. `OnConsumeWritten` runs once the write
was attempted, and `OnConsumeAnswer` with the outcome on receipt, before the
reading after it.

AO always names the credit, so a key sent again cannot take another one. The
admission confirms the login is the chosen saved account: the same email,
and the same workspace on both sides (`account/read` names none, so it is the
one the credential carries); a workspace unknown on either side is refused,
and the person is asked to refresh the account. It then records the spend
with its key and credit (`provideraccounts.PendingReset`) immediately before
the consume is written, and publishes the record once the write was
attempted; a spend past its cutoff deletes its record and sends nothing. The
record stays until Codex answers a request under that key, and the answer
ends it on receipt, apart from the reading after it, which can't keep it
from settling. While it stands the account offers Finish, which sends the
same key and credit again, and no other spend. Neither the README nor the
protocol types say how long the backend remembers a key. The card lists each
listed credit under its `resetType` and counts the available credits beyond
a capped list, or with no list at all, without offering them. After a
spend, a reading that still lists the credit the answer says is gone does
not offer it again. The card's options and the record are in
`internal/provideraccountapp/usage_resets.go` and
`internal/provideraccounts/usage_resets.go`.

### Asynchronous questions

Codex 0.153.1 `request_user_input_async` emits an `agentMessage` with
`delivery: "async"` and `questions: [{title, options?: string[]}]`. Both
`item/started` and `item/completed` contain the full question list, with the
call ID as the item ID. AO creates the structured question card on the start
and deduplicates completion. The tool immediately returns `{"accepted":true}`;
answers are new user messages through AO's durable send queue, using
`turn/steer` while active and a new turn after completion. They are not replies
to a JSON-RPC server request. Plain async prose has no `questions` field and
keeps its existing interim presentation.

Pending questions persist independently of turn and provider lifetime.
Imported history renders question cards without assuming they remain pending;
the user can explicitly reopen them. The picker combines pending questions,
retains drafts by question identity, and submits a fixed answered subset. An
answer remains recoverable until a stable user-message echo confirms delivery.
Legacy rollout `agent_message` mirrors carry the questions but omit the call ID;
AO reconstructs their one card from the accepted raw call and skips that mirror.

The blocking `item/tool/requestUserInput` request remains a separate protocol.
AO imposes no question timeout, including when `isBlocking:false`. It waits
for user input or explicit provider/session cancellation. A frontend reload or
connection loss does not cancel the provider's request.

Sources at rust-v0.153.1: [`request_user_input_async.rs`](https://github.com/openai/codex/blob/rust-v0.153.1/codex-rs/core/src/tools/handlers/request_user_input_async.rs),
[`legacy_events.rs`](https://github.com/openai/codex/blob/rust-v0.153.1/codex-rs/protocol/src/legacy_events.rs),
and [rollout persistence policy](https://github.com/openai/codex/blob/rust-v0.153.1/codex-rs/rollout/src/policy.rs).

### Server requests (approvals, tool-user-input, elicitation)

Approvals arrive as **server requests** (with a JSON-RPC `id`), not as
notifications. The client is expected to respond with a matching
`id`. Authoritative list from
[`codex-rs/app-server-protocol/schema/typescript/ServerRequest.ts`](https://github.com/openai/codex/blob/main/codex-rs/app-server-protocol/schema/typescript/ServerRequest.ts):

| `method` | Purpose |
|---|---|
| `item/commandExecution/requestApproval` | Approve/deny a shell command execution. |
| `item/fileChange/requestApproval` | Approve/deny a write/apply_patch. |
| `item/permissions/requestApproval` | Approve/deny a permission grant. |
| `item/tool/requestUserInput` | Tool is requesting structured user input. |
| `item/tool/call` | Dynamic tool-call request. |
| `mcpServer/elicitation/request` | MCP server-side elicitation. |
| `account/chatgptAuthTokens/refresh` | ChatGPT auth token refresh request. |
| `applyPatchApproval` | Legacy apply-patch approval. |
| `execCommandApproval` | Legacy exec-command approval. |

Dispatch lives in `handleServerRequest` in
`internal/provider/codex/session.go`. Once the client responds, Codex
fires a `serverRequest/resolved` notification so the original request
can be garbage-collected on both sides.

---

## `item/started` and `item/completed`

Every `ThreadItem` subtype has its own shape
(`v2.rs:4443+` in codex-source). The envelope wrapper:

```json
{"method": "item/started",
 "params": {
   "threadId": "<thread_id>",
   "turnId": "<turn_id>",
   "item": { "type": "<itemType>", "id": "<call_id>", "status": "inProgress", ... }
 }}
```

### Item types handled by `classifyCodexItemTypeFromItem` (protocol_item.go)

| Wire `type` | Item kind | Notes |
|---|---|---|
| `userMessage` | `user_text` | User-submitted message. |
| `agentMessage` | `assistant_text` | Assistant text response. |
| `assistantMessage` | `assistant_text` | Alias. |
| `reasoning` | `thinking` | Model reasoning block. |
| `commandExecution` | `tool_call` | `shell` / `local_shell` bash. |
| `mcpToolCall` | `tool_call` | MCP-provided tool. |
| `webSearch` | `tool_call` | Built-in web search. |
| `fileChange` | `tool_call` | `write` / `apply_patch`. |
| `plan` | `plan` | Plan updates (markdown). |
| `todoList` | `todo_list` | Todo list updates. |
| `collabAgentToolCall` | `collab_agent` | Subagent spawn/wait/control. |
| `error` | `error` | Runtime error row. |

### `mcpToolCall` and its MCP request's `_meta`

An MCP `tools/call` that Codex sends names its `mcpToolCall` item in
`params._meta.callId`, beside `threadId` and `x-codex-turn-metadata`
(`turn_id`, and `parent_thread_id` on a spawned child's call;
`internal/provider/wirecaptures/codex/mcp_tool_call_meta_20261211.ndjson`).
In Codex source (`main` at `34eea345e066522630127a1fa7ce9e2fa549871e`),
`handle_mcp_tool_call` in `codex-rs/core/src/mcp_tool_call.rs` takes one
`call_id`: `build_mcp_tool_call_request_meta` writes it as `callId`, and
`notify_mcp_tool_call_started` builds the item with `id: call_id` before
the request is sent. The app server passes the id through unchanged
(`codex-rs/app-server-protocol/src/protocol/v2/item.rs`). A call made from
code mode's `exec` gets a fresh `exec-<uuid>` id
(`codex-rs/core/src/tools/code_mode/delegate.rs`), still one value for both.
`codex.MCPToolCaller` reads `callId` as the call's tool call; a call
without it does not name its caller.

### `imageGeneration`: the picture is a top-level row

`imageGeneration` (also spelled `image_generation`) is not in the table
above: it falls through `classifyCodexItemTypeFromItem` unchanged and
becomes an ordinary `tool_call`. Its completed item carries:

| Field | Use |
|---|---|
| `savedPath` / `saved_path` | Absolute path Codex wrote the file to. |
| `revisedPrompt` / `revised_prompt` | The model's rewritten prompt. |
| `status` | `completed` for a picture that exists. |
| `result` | Base64 image bytes. **Never read.** |

`imageGenerationMetaExtras` (`protocol_meta.go`) copies only the first
two onto the item meta as `input.path` and `input.prompt`. `result`
never leaves this package: the bytes are already on disk, a base64 copy
of a multi-megabyte PNG would be cloned through every event hop and
logged wherever an event is dumped, and nothing downstream could use it
that the path does not already give.

The tool row itself stays on the activity rail with its lifecycle chip.
The PICTURE is assistant output, so
`internal/triage/codex_generated_image.go` writes a second row for it at
prose level, immediately after the tool row settles:

- Deterministic id `image:<tool item id>`, which is also the dedupe key:
  a replayed `item/completed` upserts the same row and imports nothing.
  A row left `errored` is retried.
- Kind `assistant_text` with `meta.attachments` — the shape a user
  message carries for its images, so serving, the lightbox, transfer
  rewriting and export work on it unchanged. `meta.generatedImage`
  carries `sourceItemId`, `provider`, the prompt, and the failure
  reason.
- `summary` is the revised prompt (fallback `Generated image`), because
  every summary-reading surface reads that column.
- The bytes are imported by `attachment.Store.ImportImageFromDir`: the
  path must canonicalize under `<codex home>/.codex/generated_images`,
  be a regular file within the store's own image cap
  (`MaxSizeFor("image")`, checked from the stat before the file is
  opened, so an import has no second cap), and carry a PNG/JPEG/WebP/GIF
  signature. A refusal writes the row in `errored` status with the
  reason rather than a broken image.

Nothing happens when `image_generation` is off in `disabled_tools.go`:
Codex emits no such item.

### Dropped `item/*` events (intentional)

`protocol_item.go`'s `classifyItemNotification` claims and drops these
explicitly (claimed, so they are never opted out at `initialize`):

- `item/mcpToolCall/progress`
- `item/autoApprovalReview/started` and `/completed`
- `item/fileChange/outputDelta`, `item/fileChange/patchUpdated`

They're progress/transient signals that would bloat the item
timeline. Card-level updates come through `item/started` +
`item/completed` upserts.

`item/commandExecution/terminalInteraction` is NOT dropped — it is the
wire-typed background-terminal signal and becomes an
`EventTerminalInteraction` (§Background terminals). Neither is
`item/reasoning/summaryPartAdded`; see below.

### Reasoning: the delta stream and the completed item must agree

Reasoning arrives on one of two mutually exclusive delta channels and
settles on one `item/completed`. All three have to produce the SAME
bytes: the frontend keeps the row it already rendered only while the
settle text equals the received text
(`frontend/src/lib/stores/threadRevealRouting.ts`
`summaryRepresentsReceived`), and any difference snaps the row to the
authoritative text and visibly re-wraps it.

**`item/reasoning/summaryPartAdded` is a BREAK BETWEEN parts, and AO
places it.** Codex emits the notification for EVERY summary part, the
first one included — the streaming path forwards
`ResponseEvent::ReasoningSummaryPartAdded` with no index guard
(`codex-rs/core/src/session/turn.rs:2672`) and the SSE mapping forwards
every `response.reasoning_summary_part.added`
(`codex-rs/codex-api/src/sse/responses.rs:490`). So the rule is AO's:
emit a `"\n\n"` thinking delta only when `summaryIndex > 0`, which is
what upstream's own sequential-cutoff path does (`turn.rs:2707`,
`if summary_index > 0`). Emitting it unconditionally opened every Codex
thinking row with a blank paragraph. `summaryIndex` is a required `i64`
on `ReasoningSummaryPartAddedNotification`
(`codex-rs/app-server-protocol/src/protocol/v2/item.rs:1434`); a missing
or unreadable one is treated as 0 and emits nothing, because a dropped
break is invisible where a spurious leading one is not.

There is NO section-break notification for RAW reasoning.
`AgentReasoningSectionBreak` is produced only from the two summary paths
above, and `ReasoningRawContentDelta` maps to `item/reasoning/textDelta`
carrying only a `content_index`
(`codex-rs/app-server-protocol/src/protocol/event_mapping.rs:387`).

**The completed `reasoning` item's text fields are arrays of PLAIN
STRINGS**, not `{text}` objects:

```rust
// codex-rs/app-server-protocol/src/protocol/v2/item.rs:268 (rust-v0.150.1)
Reasoning {
    id: String,
    #[serde(default)] summary: Vec<String>,
    #[serde(default)] content: Vec<String>,
}
```

so the wire is `"summary": ["part one", "part two"]`. It is built from
`ReasoningItem { summary_text, raw_content }`
(`codex-rs/protocol/src/items.rs:168`): one `summary` element per
summary PART, one `content` element per content INDEX. AO takes the
first NON-EMPTY of `summary` then `content` — a model emits one channel
or the other, and `summary: []` beside a populated `content` (raw
reasoning) is a real shape, so bailing on the first key PRESENT answers
`""` with content-present true and blanks the row. Summary parts join
with `"\n\n"` (the break above); content parts join with `""` (no
break exists). `extractCodexReasoningText` owns both rules.

The ROLLOUT file's `response_item/reasoning` is a different shape and
keeps its own reader: there `summary` / `content` are arrays of tagged
objects, `ReasoningItemReasoningSummary::SummaryText { text }` and
`ReasoningItemContent::{ReasoningText,Text} { text }`
(`codex-rs/protocol/src/models.rs:1909`), handled by
`rollout/dispatch.go#reasoningText`.

### `userMessage` is promoted, not dropped

`userMessage` lives in the `nonToolItemTypes` deny-list because we
must NOT settle a tool_call row for it, but it is no longer silently
dropped on `item/completed`. The classifier promotes the wire echo
to `EventUserText` carrying `meta.provider_item_id = item.id`, so
triage's pending-send correlator can stamp the AO-owned
user-message row when an AO-initiated send round-trips,
or when a future cascade injection (the Codex equivalent of
Claude's `task_notification` echo, e.g. an MCP-injected user
input) lands. The `item/started userMessage` half is still
dropped: there is no UI signal for the in-flight envelope.
Mirrors the Claude side's `isReplay:true` promotion in
`internal/provider/claude/parse_user.go`.

### `thread/shellCommand` and the user shell record (verified 0.163.0)

`thread/shellCommand` runs a command for the person and records it in the
rollout, but never starts a model reply. The record's text is:

```
<user_shell_command>
<command>
{command}
</command>
<result>
Exit code: {n}
Duration: {seconds:.4f} seconds
Output:
{output}
</result>
</user_shell_command>
```

The same text sent as an ordinary `turn/start` or `turn/steer` input is
read by the model the same way and gets a reply; it is stored as a plain
`userMessage`. Agent Overflow's composer shell commands run the command
themselves and send this text (`internal/provider/codex/user_shell.go`), so
both providers answer a command. A timeout is exit code 124.

### `status` values (per ItemType)

Each ItemType has its own status enum:
- `CommandExecutionStatus`: `inProgress | completed | failed`
- `McpToolCallStatus`: `inProgress | completed | failed`
- `CollabAgentToolCallStatus`: `inProgress | completed | failed`
- `CollabAgentStatus` (child-agent state): `pendingInit | running | interrupted | completed | errored | shutdown | notFound`

Enum values are `camelCase` on the wire (`#[serde(rename_all =
"camelCase")]` in Rust).

---

## Collab agent lifecycle (MultiAgentV1 and MultiAgentV2)

The closest Codex analog to Claude's backgrounded tools, but
structurally different: **a spawn creates a child thread**, not a
backgrounded process inside the parent tool call. Agent Overflow
projects this into the shared background UI when that child is still
non-terminal after the parent turn closes.

### Versioned wire shapes

Codex currently has two collaboration transports. Agent Overflow accepts both
and normalizes them before triage:

| Operation | MultiAgentV1 typed item | MultiAgentV2 typed item |
|---|---|---|
| spawn | `collabAgentToolCall`, `tool:"spawnAgent"`, start + complete | `subAgentActivity`, `kind:"started"`, where the completed leg is the signal |
| send/follow-up | `collabAgentToolCall`, `tool:"sendInput"` | `subAgentActivity`, `kind:"interacted"`, where the completed leg is the signal |
| interrupt/close | `collabAgentToolCall`, `tool:"closeAgent"` | `subAgentActivity`, `kind:"interrupted"`, where the completed leg is the signal |
| wait | `collabAgentToolCall`, `tool:"wait"`, receivers/statuses | `collabAgentToolCall`, `tool:"wait"`, empty receiver/status maps |
| list | model-facing raw function call only (no item) | model-facing raw function call only (no item) |

### Client-side child stop

Verified against `rust-v0.150.1`. App-server has no client `close_agent` or
`interrupt_agent` RPC. Those names are model collaboration tools. A client
stops live child work with the existing `turn/interrupt` request:

```json
{"threadId":"<child provider thread id>","turnId":"<active child turn id>"}
```

An empty `turnId` is the typed startup-interrupt form. App-server submits the
same core interrupt but responds immediately because no `TurnAborted` event
exists to await before startup finishes. Agent Overflow therefore records the
active child turn id from child-scoped `turn/started`, resolves the UI launch
id through typed ownership, and emits an interrupted child status after a
successful request. It never accepts a provider thread id from the UI.

Closing the app-server aborts its active tasks, including child tasks. The
child thread identity and persisted history remain resumable. A client restart
must clear the old live-work projection without deleting spawn ownership or
fabricating a child completion result.

⚠ **V2's two messaging verbs are indistinguishable on the typed wire.**
`send_message` (QueueOnly: usually queues without starting an idle turn, but
can wake durable sleep) and `followup_task` (TriggerTurn: may start an idle
child or queue input into an active child) share one handler path
(`core/src/tools/handlers/multi_agents_v2/message_tool.rs`) and both end in a
single `kind:"interacted"` item with no verb field. The ONLY signal is the raw
function-call `name` on `rawResponseItem/completed`, which is live-only: a
resumed session never sees it. Agent Overflow persists it on the standalone
`send_input` activity row as `input.activityTool`, and labels the operation
neutrally when it is absent. It must never be inferred from whether a child
turn followed. That is
exactly the ordering heuristic
[turn-lifecycle.md § Codex background projection](../architecture/turn-lifecycle.md#codex-background-projection)
forbids.

Namespacing (`features.multi_agent_v2.tool_namespace`, default
`"collaboration"`) does not change the name: the raw function call carries the
bare name plus a separate `namespace` field
(`{"name":"send_message","namespace":"collaboration"}`).

Every V2 activity item arrives as a started/completed pair on the wire (see
[§MultiAgentV2 spawn normalization](#multiagentv2-spawn-normalization)); the
started leg is dropped, so the completed leg is the only one that produces
events.

The V2 item is:

```json
{
  "id": "call_spawn",
  "type": "subAgentActivity",
  "kind": "started",
  "agentThreadId": "<child-thread-id>",
  "agentPath": "/root/reviewer",
  "model": "gpt-5.6-sol",
  "reasoningEffort": "high"
}
```

`model` and `reasoningEffort` appear on `started` only, from codex 0.162.1
(see the header); earlier activities omit them.

`kind` is `started | interacted | interrupted | completed`. The first three
use the function call id. `started` establishes the stable spawn id.
`completed` uses `subagent-completed-<child-turn-id>` and reaches the initiating
agent, which can differ from the structural parent receiving FINAL_ANSWER. `agentThreadId` is the routing
identity and `agentPath` is the canonical task path. V2 spawn output normally
returns `{"task_name":"/root/reviewer"}` and may intentionally hide nickname
metadata; the activity item, not the raw output, is the ownership source.

The spawn handler emits `subAgentActivity started` before it returns, so the
activity always precedes the spawn's `function_call_output` response item
(`core/src/tools/handlers/multi_agents_v2/spawn.rs`). A collaboration output
with no typed activity behind it is therefore a refusal or error, and the
session renders it as its own result row; mock fixtures must keep that order.
V2 core creates and starts the child before emitting `subAgentActivity`, so
the child's `turn/started` or transcript deltas can arrive first. The
app-server sends no `thread/started` for a spawned child: it announces only a
`thread/start`, a `thread/fork`, and (before 0.169) a detached `review/start`
(`app-server/src/request_processors/thread_processor.rs` and
`turn_processor.rs`, read at `rust-v0.143.0`, `rust-v0.162.1` and
`rust-v0.169.0`). A child's frames therefore carry only its `threadId`, which
names no root.

The shared connection (`internal/provider/codex/conn.go`) holds every frame
of a non-root provider thread it does not route, and replays it to the session
whose typed ownership edge claims the thread. A session routes a child only
after its spawn row was emitted. A frame a session receives for a thread it
does not route goes to the session that routes it, or back to the hold.
A V1 `close_agent` removes the child's route and keeps its spawn identity, so
the closed child's frames are held and expire. A `resume_agent` item that
completes with `status:"completed"` restores the route after the resume row,
under the original spawn card, and the frames held since the close are
delivered then. A `"failed"` resume restores nothing. V2 has no close or
resume.
Falling through to the AO root is forbidden: child turn starts reset root
stream counters, and child turn completions falsely close the root round. The
holds have per-thread, total-count, byte, and thread-id bounds, shared by every
session on the connection. If typed ownership does not arrive within ten
seconds, held approvals are rejected, the held notifications are dropped, and
the connection logs the thread, both counts, the frames its full queue
refused, and how many sessions are on the connection. Nothing is shown on a
thread, since a held frame does not name its root. Frames refused for a full
queue are counted on the thread's hold and logged when it is claimed or
expires. Frames refused for the full connection budget are counted on the
connection and logged once at the next claim of any thread, the next expiry,
or teardown, whichever comes first.

`thread/started` includes a `sessionId` shared by a root and its descendants.
The connection routes a `thread/started` by that `sessionId` or by its
`parentThreadId` to the session that owns either.

This rule is recursive. A `subAgentActivity kind:"started"` received on a
known child thread creates a nested edge from that child's spawn item to the
grandchild provider thread. Grandchild output is scoped to the nested spawn
card; if its edge is late, it remains quarantined and never reaches the root.

### The MultiAgentV1 `CollabAgentTool` enum

Defined at `codex-rs/app-server-protocol/src/protocol/v2.rs:4977`:

```
CollabAgentTool = "spawnAgent" | "sendInput" | "resumeAgent" | "wait" | "closeAgent"
```

⚠ **The wire value for "wait" is `"wait"`, NOT `"waitAgent"`.**
`protocol.go` normalizes that to `wait_agent` and routes it as a distinct
itemType; keep accepting the older `"waitAgent"` spelling only as a
defensive alias.

### MultiAgentV1 spawn flow (parent thread)

1. Agent emits a `FunctionCall` for `spawn_agent`.
2. `item/started` fires with `type: "collabAgentToolCall"`,
   `tool: "spawnAgent"`, `status: "inProgress"`.
3. **The child thread is created** (new `thread_id`).
4. `item/completed` fires **immediately** with `status: "completed"`,
   carrying `receiverThreadIds: ["<child_thread_id>"]` and
   `agentsStates: {"<child_thread_id>": "running"}`.

**The parent's `spawn_agent` tool_call is CLOSED at this point.**
The agent work on the child thread continues independently,
emitting its own `turn/started`, `item/*`, `turn/completed`
notifications on a separate `thread_id`.

The child thread metadata, not the parent `CollabAgentToolCall`, is the
authoritative source for display labels. Codex core's spawn-end event
knows `new_agent_nickname` and `new_agent_role`, but app-server's
`ThreadItem::CollabAgentToolCall` does not currently expose those fields.
After the typed spawn completion gives Agent Overflow the
`receiverThreadIds`, the provider adapter reads the child with
`thread/read` and merges `thread.agentNickname` / `thread.agentRole` back
onto the parent spawn row as a metadata-only update. Wait rows then reuse
that receiver-thread label map.

With `thread/start.experimentalRawEvents=true`, app-server builds also
emit `rawResponseItem/completed` for the model-facing function call and its
tool output. These raw items can carry the same label metadata:

```json
{"type":"function_call","name":"spawn_agent","call_id":"call_spawn","arguments":"{\"agent_type\":\"explorer\",\"message\":\"Inspect parser\"}"}
{"type":"function_call_output","call_id":"call_spawn","output":"{\"agent_id\":\"child-thread\",\"nickname\":\"Boyle\"}"}
```

Agent Overflow treats the typed `item/*` lifecycle as authoritative for the
visible tool row. `thread/read` is the primary label source. A metadata-only
child `thread/resume` is the profile source, except for a V2 child whose
`started` activity carried its profile. Raw response items are only an
additional typed signal when present, not a prerequisite.

### MultiAgentV2 spawn normalization

Core's `emit_sub_agent_activity`
(`codex-rs/core/src/tools/handlers/multi_agents_v2.rs`) fires BOTH
`item/started` and `item/completed` for every `subAgentActivity` item, since
codex 0.146 for all three kinds. (Read at tag `rust-v0.146.0` via `git show`;
the local reference checkout's working tree may sit on an older tag, and 0.142.5
has no `emit_sub_agent_activity` and emits only `ItemCompleted` from
`event_mapping.rs`, which is also why dropping the started leg is a no-op
below 0.146.) Only the completed leg carries meaning here:
Agent Overflow drops the started leg outright and expands a canonical
`kind:"started"` completion into the normalized spawn start +
completion pair used by the existing projector. Routing the started leg as a
tool row instead would mint a raw `subAgentActivity` tool_call, transient for
`started` / `interacted` (the completion upserts the same item id) but
incorrect for automatic status signals. `interrupted` produces a scoped
status and a separate activity for the actual interrupt operation. The normalized completion
contains the authoritative receiver thread and a running `agentsStates`
entry, because successful emission occurs only after core has spawned the
child. This is a typed authorization signal, not an ordering heuristic.

MultiAgentV2 marks `spawn_agent.message`, `send_message.message`, and
`followup_task.message` as encrypted tool parameters. Raw response items carry
opaque model-service ciphertext in those fields; clients cannot decrypt it and
must never normalize it as a plaintext prompt. Safe raw fields such as target
and explicit role may enrich the row. Raw model and effort are requested
values, not the effective child profile, so they must not populate the model
badge. On codex 0.149.0 a V2
`spawn_agent` in practice carries only `{task_name, fork_turns, message}` and
its output only `{task_name}`, with no nickname and no agent_type, so the
model-chosen `task_name` is the whole plaintext statement of what the child
was asked to do, and a display label derived from it is the same string
twice. The canonical activity,
cached `thread/started`, and `thread/read` metadata provide path and display
label. A codex 0.162.1+ `started` activity also carries the effective model
and effort: the spawn row records them and AO makes no profile read for that
child, live, on resume from a V2 row that recorded a model, or on recovery
from `thread/items/list`. For any other child, Agent Overflow sends
`thread/resume {threadId, excludeTurns:true}` with no overrides after typed
ownership arrives. The response's top-level `model` and `reasoningEffort`
describe the child after Codex has applied explicit requests, defaults, and
role configuration. Each nested child is queried independently. No child
inherits a displayed profile from its parent. On resume, raw events are
unavailable, so the same response repairs active child profiles without
replaying turns.
Recovery starts from AO's compact persisted launches. On 0.153.4+, a
version-gated `thread/list {ancestorThreadId, sourceKinds:["subAgent"]}`
discovers missing descendants. Metadata verifies their parent chain; bounded
`thread/items/list` pages locate the original started activity. The adapter
projects only that ownership record, with unrelated history excluded.
`thread/read {includeTurns:false}` and a latest-turn metadata query reconcile
runtime. Lifecycle revisions reject snapshots superseded by live observations.

Child `turn/started`, `turn/completed`, and `thread/status/changed` own current
execution, including approval/input flags. Child turn IDs fence stale endings.
A separate session projection supplies current state and elapsed time for the
pane and tray. Completion cards retain their own execution snapshots; delivered
answers cannot stop a newer execution or update an earlier card.
Child status never changes the root turn. Client Stop uses owned
`turn/interrupt`; effective profile stays unknown until the child reports it.

### Parent learning the child finished

Two paths:

**(a) Explicit `wait` tool**: in V1 the parent agent calls `wait` with a list
of child `thread_id`s. V2 `wait_agent` instead waits for any mailbox/input
queue activity and accepts only `timeout_ms`. Both emit
`CollabWaitingBegin` → `CollabWaitingEnd` (which surface as
`item/started` + `item/completed` for `tool: "wait"`,
`receiverThreadIds` on the item, and in V1 `agentsStates` populated
with per-agent terminal status on the end event).

The raw `wait_agent` function call is the most stable source for the
target list, especially when the wait times out and the typed
`item/completed` envelope comes back with empty `receiverThreadIds`:

```json
{"type":"function_call","name":"wait_agent","call_id":"call_wait","arguments":"{\"targets\":[\"child-thread\"],\"timeout_ms\":10000}"}
{"type":"function_call_output","call_id":"call_wait","output":"{\"status\":{},\"timed_out\":true}"}
```

When the wait observes completion, the raw output has
`"timed_out":false` and `status` carries the terminal child result.
The typed `item/completed` usually also carries `agentsStates`, and that typed
state remains the V1 source used to synthesize its completion row. V2 completes
with empty `receiverThreadIds` and `agentsStates`; child `turn/completed`
updates only the launch's live status. Its result does not enter parent history
until the mailbox is drained into parent context.

MultiAgentV2 persists that delivery in the parent rollout. **On codex 0.147 it
is TWO consecutive records, not one.** A bare `inter_agent_communication`
record carrying `author` / `recipient` / `content` is a legacy/replay shape and
is still accepted, but it is not what a current rollout contains:

```json
{"type": "inter_agent_communication_metadata", "payload": {"trigger_turn": false}}
{"type": "response_item",
 "payload": {
   "type": "agent_message",
   "id": "amsg_01a020e3-...",
   "author": "/root/reviewer",
   "recipient": "/root",
   "content": [{"type": "input_text",
                "text": "Message Type: FINAL_ANSWER\nTask name: /root\nSender: /root/reviewer\nPayload:\n<child result>"}],
   "internal_chat_message_metadata_passthrough": {"turn_id": "<RECEIVING PARENT TURN ID>"}}}
```

The metadata record carries only `trigger_turn`; the envelope itself is the
`response_item`, and the two are matched by adjacency, not by an id.

#### `Message Type:` is the classifier, and it has three values

The envelope header names sender, recipient, and message type. `NEW_TASK`
assigns work; `MESSAGE` conveys communication; `FINAL_ANSWER` delivers a
terminal answer to the structural parent. All can target nested scopes.
A receipt is evidence of insertion into model context, not proof that the
sender is still running or that the recipient acted on it. FINAL_ANSWER alone
also does not prove success: errors and shutdown can produce that envelope.

Use native `agent_message.id` for delivery identity. The receiving
`internal_chat_message_metadata_passthrough.turn_id` is neither a delivery id
nor the originating child turn. Older records without id use a content digest;
that fallback cannot distinguish identical deliveries within one execution.

Encrypted deliveries have a readable header and an `encrypted_content` block.
Show a user-style, sender-attributed placeholder in the receiving agent scope.
Preserve readable bodies, with bounded previews and payload hydration for
activity rows. Outbound interactions stay in the sender scope; the child's own
final answer stays a normal assistant message. Codex core renders
FINAL_ANSWER from the child's terminal status, so it always follows the
child's `turn/completed` and reaches the parent when its model next samples.
Inside the open parent turn the pending execution completion is written at
that delivery with the answer as its payload; a delivery in a later turn is
its own answer-received activity. Neither governs current execution.

Fresh roots and their children receive raw mailbox items. Cold resumes lack
raw-event opt-in, so AO observes appended native records for known reusable
children as well as the root. One child-reader worker uses file notifications
to wake idle recipients, with bounded reads and partial-record retention.

**(b) Legacy implicit via `<subagent_notification>`**: When a detached
child finishes and the parent has NO `wait` outstanding, Codex core
enqueues a mailbox notification for the parent. The parent sees it when
the mailbox item is accepted into pending input for a later parent turn.
Current Codex renders this as contextual user state; with
`thread/start.experimentalRawEvents=true`, app-server exposes that
boundary as a `rawResponseItem/completed` message item with `role:
"user"` and a single `input_text` block:

```json
{
  "type": "message",
  "role": "user",
  "content": [{
    "type": "input_text",
    "text": "<subagent_notification>{...}</subagent_notification>"
  }]
}
```

`thread/resume` does not currently expose an `experimentalRawEvents`
opt-in. After Agent Overflow restarts onto an existing Codex thread, the
same parent-observation boundary is therefore read from the active
rollout JSONL instead: an appended `response_item` record whose
`payload` is the message item above. The observer starts at EOF during
session construction, so old notifications in history are not replayed.

Some traces and rollout tooling can also expose the same parent-mailbox
delivery as a serialized `InterAgentCommunication` in an
assistant/commentary raw message:

```json
{
  "type": "message",
  "role": "assistant",
  "phase": "commentary",
  "content": [{
    "type": "output_text",
    "text": "{\"author\":\"/root/researcher\",\"recipient\":\"/root\",\"other_recipients\":[],\"content\":\"<subagent_notification>{...}</subagent_notification>\",\"trigger_turn\":false}"
  }]
}
```

The wrapper's `content` field includes:

```
<subagent_notification>
{"agent_path":"<child_thread_reference>","status":"completed"}
</subagent_notification>
```

Older/replay paths may also expose the same fragment inside a
`userMessage` `item/completed` carrier. Agent Overflow handles these
observed carriers, but the raw mailbox / rollout response-item carrier
is the preferred signal because it corresponds to the parent accepting
the context, not merely the child reaching terminal state.

Test coverage:
`codex-rs/core/tests/suite/subagent_notifications.rs:274-296`.

### Parent turn vs child lifecycle

The parent's `turn/completed` fires **without waiting** for spawned
children. The spawn item's `agentsStates` tells us whether the child
was still running when spawn completed; Agent Overflow stamps the
parent's spawn row `is_background=true` at parent turn completion if
that state is still non-terminal. Child runs independently on its own
thread id, producing its own `turn/completed` stream relayed through
the session's child/parent map.

### Child thread rejoining

When events arrive on a known child `thread_id`, our session maps
them back to the parent's `spawn_agent` card via `childParentByThread`.
Child `turn/started` is suppressed. Child `turn/completed` becomes only
`EventSubagentStatus`; it never becomes a parent turn boundary. Child
thread-wide state (token usage, name, status, model reroutes, plans, user
message echoes) is suppressed so it cannot overwrite the root projection.
Transcript-bearing child events are relayed via `ParentToolUseID`. Fatal child
errors are downgraded to scoped, non-fatal error rows and terminal child
status; they cannot close the root turn.

### `agentsStates` field on spawn/wait cards

The parent's `spawn_agent` item carries `agentsStates`, a map of
`thread_id → CollabAgentStatus`. Updated on the item envelope as
state changes. Surfaced by `enrichItemMetaFromItem` in `protocol_meta.go` (the
`collabAgentToolCall` branch copies it into `extras.input.agentsStates`
alongside `tool` / `prompt` / `receiverThreadIds`) for launch correlation and
background projection. The immutable timeline spawn row does not render that
live child state. See
`CodexMonitor/src/utils/threadItems.collab.ts:299-369` for the
reference rendering.

---

## `turn/started`

```json
{"method": "turn/started",
 "params": {
   "threadId": "...",
   "turn": {
     "id": "...",
     "items": [],
     "status": "inProgress",
     "error": null,
     "startedAt": 1777926299,
     "completedAt": null,
     "durationMs": null
   }
 }}
```

Emits `EventTurnStart`. `session.go` dedupes on `turn.id` via
`seenTurnStarts`, which is safe for reconnect replay.

---

## `turn/completed`

```json
{"method": "turn/completed",
 "params": {
   "threadId": "...",
   "turn": {
     "id": "...",
     "items": [],
     "status": "completed",
     "error": null,
     "startedAt": 1777926299,
     "completedAt": 1777926306,
     "durationMs": 6637
   }
 }}
```

### `turn.status` values
`completed | interrupted | failed | inProgress` (per
`v2/TurnStatus.ts`).

### No assistant message id

`turn/completed` does **not** carry `lastAssistantMessageId`. The current
`codex-cli 0.128.0` wire and upstream schema both define the payload as
`{threadId, turn}` only:

- [Rust protocol at `rust-v0.128.0`](https://github.com/openai/codex/blob/rust-v0.128.0/codex-rs/app-server-protocol/src/protocol/v2.rs)
  `TurnCompletedNotification`
- [`TurnCompletedNotification.ts`](https://github.com/openai/codex/blob/main/codex-rs/app-server-protocol/schema/typescript/v2/TurnCompletedNotification.ts)

The adapter therefore leaves `WireTurnCompleteMeta.AssistantMessageID`
empty for Codex turn completion.

### Emission

`classifyTurnCompleted` emits `EventTurnComplete` with a typed
`provider.WireTurnCompleteMeta`. The adapter normalizes Codex's
`turn.status` before it crosses the provider boundary:
`completed -> stop_reason=end_turn`, `failed -> stop_reason=error`,
and `interrupted -> stop_reason=interrupted, aborted=true`.

---

## `turn/steer` and client message identity

`turn/start` and `turn/steer` both take `clientUserMessageId`
(`Option<String>` on both params structs since 0.136, below AO's minimum
Codex, so no version gate). The `userMessage` ThreadItem the turn produces
echoes it back as `clientId` (`ThreadItem::UserMessage`,
`codex-rs/app-server-protocol/src/protocol/v2/item.rs:236` @ rust-v0.149.0),
which is how a caller matches an echo to the row that produced it without
relying on ordering. Send no key rather than an empty one: upstream mints its
own uuid for a producer that supplies none, so an explicit empty string is a
value no echo can ever match.

`turn/steer` takes no config fields, so an in-flight turn cannot be
reconfigured. It requires a non-empty `expectedTurnId`, which
`turn_processor.rs` checks before the request reaches the session.

**AO pins `features.instant_interrupt = false`.** The feature is on by
default from 0.162 (`codex-rs/features/src/lib.rs`, commit `a028250541`).
With it on, steered input cancels the sampling request in flight
(`StepContext.preempt`, `core/src/session/mod.rs`): the cut `agentMessage`
gets `item/started` and deltas but never `item/completed`. AO's steer
contract is that the model finishes its current output and then reads the
message, so `threadFeatureOverrides` (`session_helpers.go`) sends the key
in the `config` map of every `thread/start`, `thread/resume` (including the
reconcile reload in `Session.Resume`) and `thread/fork`. Older builds log
it as an unknown feature key and continue.

**Three refusals share one JSON-RPC code.** All arrive as -32600
`invalid_request`, so the code discriminates nothing and the payload has to
be read (`classifySteerRejection`, `session_turn.go`).

| upstream `SteerInputError` | recognised by | meaning |
|---|---|---|
| `NoActiveTurn` | message `no active turn to steer` | race: the turn ended |
| `ExpectedTurnMismatch` | message ``expected active turn id `X` but found `Y` `` | race: a new turn started |
| `ActiveTurnNotSteerable` | `error.data`'s `codexErrorInfo` is `{"activeTurnNotSteerable":{turnKind}}` | state: a review or compaction turn is running |

The first two are the same race between reading the active-turn registry and
the steer arriving, and the recovery is to open a fresh turn. The mismatch
message names the turn id upstream found, but retrying against it is worse
than a fresh turn: by the time the answer is read that id can have rolled
again, and the message was not written for it.

The third is a different state and must never be folded into the race. A turn
IS running (`review/start` or `thread/compact/start`) and simply cannot take
input, so the message waits for the next turn boundary rather than opening a
second turn that would interleave with the review. It is also the only one of
the three upstream attaches structured data to, which is why a client must
keep `error.data` verbatim: without it, "not steerable" is separable from the
two races only by its English sentence.

## Session / thread state

### `thread/started`

First notification on a session. Carries the thread id and initial
metadata.

### `thread/status/changed`

```json
{"method": "thread/status/changed",
 "params": {
   "threadId": "...",
   "status": {"type": "active"},
   "activeFlags": ["runningBackground", "waitingForUser"]
 }}
```

### `Thread.status.type` values
`notLoaded | idle | active | systemError`.

### `activeFlags` values (observed)
`runningBackground`, `waitingForUser`. Currently read by
`Session.Probe` but not surfaced as turn-state signals (correct, per
see [`turn-lifecycle.md`](../architecture/turn-lifecycle.md) on why
we don't infer turn activity from session status).

### `approvalsReviewer` (who answers an approval request)

Thread-level state deciding whether an escalation (sandbox escape,
blocked network, MCP approval, ARC escalation) is routed to the client
as an approval request or adjudicated by a Codex-side subagent.

```
ApprovalsReviewer = "user" | "auto_review"
```

`"guardian_subagent"` is a serde alias for `auto_review`, kept for
compatibility (`codex-rs/protocol/src/config_types.rs`); Codex only ever
*serializes* `auto_review`, so a client that accepts one spelling on the
way out is enough. The Rust enum is `#[default] User`.

It appears in three places, with different optionality on each:

| Shape | Field | Type |
|---|---|---|
| `ThreadStartParams` / `ThreadResumeParams` / `ThreadForkParams` | `approvalsReviewer` | `Option`, where omitted means "config default" |
| `ThreadStartResponse` / `ThreadResumeResponse` / `ThreadForkResponse` | `approvalsReviewer` | **non-`Option`**, always present |
| `TurnStartParams` | `approvalsReviewer` | `Option`, a per-turn override, same slot as `approvalPolicy` / `sandboxPolicy` |

**The silent-drop hazard.** `ThreadStartParams` has no
`#[serde(deny_unknown_fields)]`, so a codex predating the field accepts
the request, discards it, and starts a `user`-reviewer thread with a
success response. There is no capability handshake to gate on:
`initialize` carries no version or capability list for this, and
`thread/started` does not carry the reviewer. The versions:

- pre-0.115: field unknown, **silently dropped**.
- 0.115–0.123: field known, value rejected: `-32600`, unknown variant.
- 0.143+: accepted. AO's minimum (`internal/provider/codex_version.go`) is
  above it.

So the start/resume **response** is the only probe. AO reads
`approvalsReviewer` back off it (`verifyApprovalsReviewerEcho`,
`session_helpers.go`) and fails the session when the echo differs from
what was asked. An *absent* echo is read as `"user"`: the field is
non-`Option` upstream, so silence can only come from a build that does
not have it, which is exactly the dropped case.

A mismatch is not only a version problem. `allowed_approvals_reviewers`
in the config requirements (`config_requirements.rs`) can forbid
`auto_review` by policy, which is the same observable: a successful
start running a reviewer the client did not ask for.

**Resume is asymmetric, and it matters.** Resuming an already-loaded
thread that a connection still subscribes to, or that is not idle,
**ignores every override in the request**.
`collect_resume_override_mismatches` collects the divergences and
`tracing::warn!`s them server-side, then rejoins the live config
unchanged (`thread_processor.rs`). A cold resume applies them normally;
a loaded idle thread with no subscriber is shut down and cold-resumed by
the same request ([Thread unload and cold resume](#thread-unload-and-cold-resume-verified-01621)).
So a bare `thread/resume {threadId}` against a loaded thread cannot
disturb the reviewer, while the same call against an evicted thread
would reset every unspecified axis to the config default. AO's mid-life
reconcile resumes (`session_probe.go` `Resume`,
`collab_rehydrate.go` `attachActiveChildWithRetry`) target loaded
threads and deliberately send no overrides, because sending one that diverged
is what arms the shutdown-and-cold-resume branch. The handshake resume
in `NewSession` names the reviewer because it is the one that can be
cold, and every `turn/start` re-asserts it regardless.

`turn/start` applying it per turn is what makes runtime-mode transitions
live on Codex: `build_thread_settings_overrides` (`turn_processor.rs`)
treats `approvalsReviewer` like the other axes, so no tier change needs
a process restart.

### `thread/settings/updated`

`#[experimental]`, so it requires `capabilities.experimentalApi`. Fires
whenever the thread's live configuration changes, including as a result
of the per-turn overrides on `turn/start`. Captured verbatim from
codex-cli 0.146.0:

```json
{"method": "thread/settings/updated",
 "params": {
   "threadId": "019fc2ff-9050-7971-ac4e-b902cc3b9f00",
   "threadSettings": {
     "cwd": "/tmp/work",
     "approvalPolicy": "on-request",
     "approvalsReviewer": "auto_review",
     "sandboxPolicy": {"type": "workspaceWrite", "writableRoots": [],
                       "networkAccess": false, "excludeTmpdirEnvVar": false,
                       "excludeSlashTmp": false},
     "activePermissionProfile": null,
     "model": "gpt-5.6-sol", "modelProvider": "openai",
     "serviceTier": "priority", "effort": "high", "summary": null,
     "collaborationMode": {"mode": "default", "settings": {...}},
     "multiAgentMode": "explicitRequestOnly", "personality": "pragmatic"
   }}}
```

`effort`, `serviceTier`, `summary`, `personality` and
`activePermissionProfile` are nullable: null means "no override in
force", never a literal value. `sandboxPolicy.type` is camelCase
(`readOnly | workspaceWrite | dangerFullAccess`), the inverse of AO's
hyphenated vocabulary.

This is Codex's view of what the thread IS running, which is not the same
thing as what the client asked for: Codex can change model, effort or
tier on its own (reroute, guardian downgrade, config reload, another
client on the same thread). Agent Overflow keeps the two apart.
`thread_settings.go` records the echo for usage attribution, and the
requested turn config stays owned by `ApplyLiveUpdate` so a stale echo
cannot undo a pending user selection.

### `developerInstructions`, and the collaboration-mode field of the same name

`developerInstructions` (camelCase) is a thread-level parameter of
`thread/start` (`v2/thread.rs` `ThreadStartParams`), `thread/resume`
(`ThreadResumeParams`) and `thread/fork` (`ThreadForkParams`). There is no
such parameter on `turn/start`.

`collaborationMode.settings.developer_instructions` is a different field.
It is snake_case, it is part of the collaboration mode's own settings, and
it feeds a separate world-state section
(`core/src/context/world_state/collaboration_mode.rs`). The per-turn
`ThreadSettingsOverrides` struct carries no developer-instructions field at
all, so sending `developer_instructions: null` in a turn's collaboration
mode cannot clobber the thread-level value; null there means "use the
built-in instructions for the selected mode"
(`app-server/src/request_processors/turn_processor.rs`
`normalize_collaboration_mode`). The turn's own instructions come from
`TurnContext.developer_instructions`, cloned from the thread's session
configuration (`core/src/session/turn_context.rs`).

Unlike base instructions, developer instructions have no history fallback:
a cold start resolves them from config, so an override that names only the
client's own text silently replaces whatever the user configured. Read the
cwd's value first with `config/read {cwd, includeLayers:false}` (the
response's `config` object is `#[serde(rename_all = "snake_case")]`, so the
key is `developer_instructions`) and append to it. Agent Overflow does this
in `internal/provider/codex/developer_instructions.go` to deliver its app
guide and the guides of the tool servers the session has on, and omits the
parameter entirely when it has nothing to append or when the read failed; a
failed read is reported to the thread as a non-fatal error.

Verified against `rust-v0.153.4`.

### Thread unload and cold resume (verified 0.162.1)

Spike 2026-10-16, codex-cli 0.162.1, `gpt-6-luna`, one connection.
Fixture: `internal/provider/wirecaptures/codex/thread_unload_cold_resume_20261016.ndjson`.

- `thread/unsubscribe {threadId}` answers `{status}`: `unsubscribed`,
  `notSubscribed`, or `notLoaded` once the thread is gone. It removes only
  this connection's subscription; the thread stays in `thread/loaded/list`.
- A loaded thread with no subscriber and not active unloads after
  `thread_unload_delay_secs` (config; measured 60.0 s at the default and
  3.0 s at `3`; with `-c thread_unload_delay_secs=0` on the spawn,
  `thread/closed` followed the unsubscribe response within 15 ms, in
  [the per-thread channels fixture](#developer-instructions-across-a-restart-and-per-thread-channels-verified-01621)).
  The clock starts at the later
  of the last unsubscribe and the last activity. The app-server then writes
  `thread/closed {threadId}`, drops it from `thread/loaded/list` and kills
  its MCP children. The notification reaches the unsubscribed connection.
- `thread/resume` on a loaded, idle, unsubscribed thread with any override
  present (`config`, `developerInstructions`, `baseInstructions`, or a
  changed `model`, `sandbox`, `approvalPolicy`, ...) shuts it down and
  cold-resumes it in the same request, with no wait: two
  `thread/status/changed {notLoaded}`, the new MCP round, then `idle`.
  A subscribed or active thread keeps its live config instead.
- A cold resume applies the `config` bag: the old MCP servers are killed
  and the new ones start, and tool toggles (`features.view_image`) take
  effect in both directions. Axes the request omits fall back to config
  defaults (a resume naming no `sandbox` came back `read-only`), except
  the model, which is restored from the rollout unless the request names
  one. A `config` bag carrying `model_reasoning_effort` counts as naming
  one (`has_model_resume_override`), so such a resume without `model`
  came back on the default model.
- `developerInstructions` on a cold resume does not reach the model until
  a compaction; see
  [Developer instructions on a resumed or forked thread](#developer-instructions-on-a-resumed-or-forked-thread-verified-01621).
- The model's own account of its tools is unreliable after a resume: it
  answered "missing" in the same turn that produced an `imageView` item.
  Read the tool item, not the reply.

### Per-thread shell environment and MCP processes (verified 0.162.1)

Same spike. Several threads on one app-server:

- `config.shell_environment_policy.set` on `thread/start`, as a nested
  table or as the dotted key `shell_environment_policy.set.NAME`, reaches
  the shell commands of that thread only; three concurrent threads each saw
  their own value. The values were not written anywhere under
  `CODEX_HOME` (rollouts and SQLite files grepped).
- A stdio server in a thread's `config.mcp_servers` is one child process
  of the native app-server per loaded thread, spawned at `thread/start`.
  Two threads with an identical name and command run two processes; the
  thread's unload kills its process.
- `mcpServerStatus/list` spawns its own connections
  ([`mcpServerStatus/list`](#mcpserverstatuslist)), so it is not a count of
  running servers.

### Developer instructions across a restart and per-thread channels (verified 0.162.1)

Spike 2026-10-16, codex-cli 0.162.1, `gpt-5.6-luna` (`gpt-6-luna` is
refused for a ChatGPT account: "not supported when using Codex with a
ChatGPT account"). Fixture:
`internal/provider/wirecaptures/codex/developer_instructions_shared_process_20261016.ndjson`.
Each step asked for a reply ending in the token the current instructions
name.

- What a restart, `thread/inject_items`, `turn/start` `additionalContext`
  and a compaction do to a thread's developer instructions is in
  [Developer instructions on a resumed or forked thread](#developer-instructions-on-a-resumed-or-forked-thread-verified-01621).
- A second thread started on the same process with its own token D replied
  with D; the first thread kept its own token on its next turn.
- Keeping client developer messages across compaction is the
  `retain_client_developer_messages` feature, under development and off by
  default (`features/src/lib.rs`).

### Developer instructions on a resumed or forked thread (verified 0.162.1)

A `developerInstructions` value sent on `thread/resume` or `thread/fork`
is accepted into the thread's configuration but does not reach the model.
Both loads restore the model's context from the rollout
(`record_initial_history`: `InitialHistory::Resumed` and
`InitialHistory::Forked` both run `apply_rollout_reconstruction`,
`core/src/session/mod.rs`). The full developer context is injected only
while the session has no reference context; the restored
`TurnContextItem` carries no developer-instructions field, and developer
instructions are not a world-state section, so no diff is emitted. The
model keeps the text the thread was started with, in the same process or
a new one, until a compaction rebuilds the context from the thread's
configuration. `baseInstructions` is not affected
([codex-instructions-tools.md](codex-instructions-tools.md#base-instructions)).
A spike on codex-cli 0.162.1 (2026-10-16) confirmed it: a thread started
with instructions naming one end token and resumed in a second process
with another kept the first; after `thread/compact/start` it used the one
the resume sent. Unverified: that a compaction installs the thread-level
value when the resume left `developerInstructions` out; no capture shows
that case.

`thread/inject_items` delivers new text to one thread without a restart:

```json
{"method": "thread/inject_items",
 "params": {"threadId": "...",
            "items": [{"type": "message", "role": "developer",
                       "content": [{"type": "input_text", "text": "..."}]}]}}
```

It answers `{}`. In the spike, notifications the resume set off
(`thread/tokenUsage/updated`, `thread/goal/cleared`) arrived between the
request and its answer; the injection itself wrote none that was seen. On
an idle thread the item is appended to the model-visible history and the
rollout as a `developer` message (`core/src/session/inject.rs`), so later
resumes keep it, and the next turn follows it: in the spike, a thread
resumed in a second process and given the injection before any turn
answered with the injected token. With a turn active, the item instead
becomes that turn's pending input (`inject_client_response_items`). A
compaction drops it. An unknown thread is refused with
`-32600` `thread not found: <id>`, and an item that is not a Responses API
item with `-32600` `items[<n>] is not a valid response item: ...`
(`app-server/src/request_processors/turn_processor.rs`
`thread_inject_items_response_inner`). The method exists at 0.143 and
later, which covers every Codex AO supports, and is not experimental. The experimental
`turn/start` `additionalContext` also reaches the model, but each value is
middle-truncated to 1,000 tokens and is not re-emitted after a compaction
while unchanged, so it cannot carry AO's guide.

Agent Overflow records, per thread, the SHA-256 digest of the composed
developer instructions (the cwd's configured value, then its guide) the
thread's Codex thread last received (`codex_developer_instructions`, which
names the Codex thread it describes). A fresh `thread/start` records the
digest without injecting. A resume whose composed text has a different
digest, or no record (a thread that predates the record, a fork child, a
thread a rollback repointed at a forked Codex thread), injects one
developer message before the session is handed to a caller, then records
the new digest. The message states that it replaces the developer
instructions given at the start of the conversation and any earlier
update, and that permissions and environment context are unchanged; with
nothing composed it states that the earlier instructions no longer apply.
An in-place `thread/revert` forgets the record, because the cut can drop
an injected message. A live session whose thread was cut in place gives
the thread back the text it started with (`RestoreDeveloperInstructions`),
since upstream reloads a reverted thread from its rollout. A failed read
of the configured value skips the check; a failed injection or record is
a non-fatal error on the thread, and the next session start sends the
text again. A session that only forks or reverts runs no check. See
`internal/provider/codex/developer_instructions.go`.

A message queued in the provider by `codex queue --thread` is dispatched by
the thread's idle hook (`on_thread_idle`) as soon as `thread/resume` loads
the thread, so that turn can start before the injection; the injection then
joins it as pending input rather than preceding it. Agent Overflow writes
no such rows and retires only its own legacy ones before the resume
(`BeforeResume`), so a row another client queued keeps this order.

### `model/safetyBuffering/updated`

```json
{"method": "model/safetyBuffering/updated",
 "params": {"threadId": "...", "turnId": "...", "model": "gpt-5.6-sol",
            "useCases": ["..."], "reasons": ["..."],
            "showBufferingUi": true, "fasterModel": "gpt-5.6-luna"}}
```

OpenAI held the model's response for review. `reasons` and `useCases`
are server-authored free-form strings, not a closed enum
(`codex-rs/core/src/session/turn.rs` passes the response's lists
straight through), so render them verbatim rather than mapping them.

The signal is a level, not an edge. Codex derives it from every stream
frame that carries `safety_buffering` and forwards each one
(`codex-rs/codex-api/src/sse/responses.rs`), so a held answer repeats it
once per delta, and it arrives with the response rather than ahead of
it. `showBufferingUi` is always `true` on the wire; nothing announces
the hold ending. The session emits the first notice of each turn and
drops the rest (`claimSafetyBufferingNotice`). The Codex TUI collapses
the repeats the same way and stops reacting once the agent message
starts (`codex-rs/tui/src/chatwidget/safety_buffering.rs`).

### `mcpServer/startupStatus/updated`

```json
{"method": "mcpServer/startupStatus/updated",
 "params": {"threadId": "...", "name": "codex_apps", "status": "starting",
            "error": null, "failureReason": null}}
```

`status` ∈ `starting | ready | failed | cancelled`. `failureReason` is
the machine-readable half of a failure; upstream's
`McpStartupFailureReason` enum has exactly one variant today,
`"reauthenticationRequired"` (spelled `reauthentication_required` in the
internal protocol). It means the stored OAuth grant is no longer usable.
The remedy is a sign-in, not a retry, so it must not be flattened into a
generic failure.

**`failureReason` is deterministically `null` for a revoked refresh
token.** `mcp_startup_failure_reason`
([`codex-rs/codex-mcp/src/connection_manager/startup.rs`](https://github.com/openai/codex/blob/main/codex-rs/codex-mcp/src/connection_manager/startup.rs),
read at `rust-v0.147.0`) returns the variant only when the stored token
already reads `AuthorizationRequired`, which is structurally unusable. A refresh
token that is intact on disk but revoked server-side reads `Usable`, so
the attempt fails with `invalid_grant`, `authStatus: "oAuth"` and
`failureReason: null`. Absence of the reason is therefore not drift and
not evidence that a sign-in would not help: a plain `failed` has to be
actionable on its own.

Upstream's own TUI treats these notifications as lossy (a stale update
from a finished round can arrive late and a terminal one can be missed),
so retained state must be last-write-wins and self-correcting, with
`mcpServerStatus/list` as the reconciler.

---

## `mcpServerStatus/list`

```json
{"method": "mcpServerStatus/list",
 "params": {"threadId": "...", "detail": "toolsAndAuthOnly"}}
→ {"data": [{"name": "atlassian", "authStatus": "oAuth",
             "serverInfo": {"name": "atlassian", "version": "1.4.0"},
             "tools": {"fetchTicket": {...}}}],
   "nextCursor": null}
```

`authStatus` ∈ `unsupported | notLoggedIn | bearerToken | oAuth`.

**This is a fresh, settled connection probe, not a read of a loaded
thread's MCP manager.** `list_mcp_server_status`
([`codex-rs/app-server/src/request_processors/mcp_processor.rs`](https://github.com/openai/codex/blob/main/codex-rs/app-server/src/request_processors/mcp_processor.rs))
builds a new `McpConnectionSet` on every call, `threadId` only selecting
which config applies; `collect_mcp_server_status_snapshot_with_detail`
([`codex-rs/codex-mcp/src/mcp/mod.rs`](https://github.com/openai/codex/blob/main/codex-rs/codex-mcp/src/mcp/mod.rs))
answers through `list_available_server_infos`
([`connection_manager.rs`](https://github.com/openai/codex/blob/main/codex-rs/codex-mcp/src/connection_manager.rs)),
which **awaits** every pending client's startup first. By response time
each server's attempt has settled, so "no evidence" means failed, never
"still starting".

- `serverInfo` (`Option<McpServerInfo>`: name / title / version, no
  secrets) is populated whenever `initialize` succeeded, at ALL detail
  levels including `toolsAndAuthOnly`, on every version from
  `rust-v0.143.0`, below AO's minimum. MCP makes `serverInfo` mandatory in a
  successful `initialize` response, so its presence proves
  initialization and its absence on a settled attempt proves failure.
- **Tool count proves nothing on its own.** Zero tools is a legitimate
  answer for a resources-only server; a non-zero count is only a
  secondary confirmation that initialize completed.
- Two consequences for a client: a live thread's own `startupStatus`
  history is the better answer for *that thread's* runtime, and the list
  is the better answer for membership and for a re-checked attempt.

## `config/mcpServer/reload`

```json
{"method": "config/mcpServer/reload", "params": null} → {}
```

Re-reads the on-disk config and marks loaded threads' MCP runtime dirty;
the reload is applied at the next turn boundary and emits a fresh
`mcpServer/startupStatus/updated` round. Spawns no new app-server: it is
one RPC on the connection already running. It re-reads the WHOLE config,
so unrelated hand-edits to `config.toml` land with it.

Observed on 0.174.0 (2026-12-08 spike, offline, isolated `CODEX_HOME`):
a server written to `$CODEX_HOME/config.toml` after `thread/start` was
started in the loaded thread by a reload, while the thread's inline
`config.mcp_servers` entry from `thread/start` stayed connected with no
new `initialize` or `tools/list`. The reload source is the account's
config file plus the thread's frozen inline override, so a reload cannot
add a server to one thread, and writing one into `config.toml` would give
it to every thread of that account. AO adds `ao-remote-tools` to a Codex
thread by restarting it once it is quiet (`remoteToolsMatchSession`).

Without it, a thread that loaded with a failed MCP server (expired OAuth
grant, say) keeps that failed manager for the rest of its life. A
successful `mcpServer/oauth/login` round-trip alone changes nothing for
the running thread.

---

## Background terminals

`#[experimental]`: all three require `capabilities.experimentalApi`.
Available since codex 0.140.0; verified on 0.146.0 and 0.159.1.

```json
{"method": "thread/backgroundTerminals/list",
 "params": {"threadId": "...", "cursor": null, "limit": null}}
→ {"data": [{"itemId": "...", "processId": "42", "command": "pnpm dev",
             "cwd": "/repo", "osPid": 98765, "cpuPercent": 12.5,
             "rssKb": 204800}],
   "nextCursor": null}

{"method": "thread/backgroundTerminals/terminate",
 "params": {"threadId": "...", "processId": "42"}}
→ {"terminated": true}

{"method": "thread/backgroundTerminals/clean", "params": {"threadId": "..."}}
→ {}
```

- `processId` is the app-server handle, not the OS pid; it is the same
  value the `commandExecution` item carries and AO stores as
  `meta.process_id`. Omitting it from `terminate` returns
  `-32600 "Invalid request: missing field processId"`.
- `osPid`, `cpuPercent`, `rssKb` are nullable, and absent is not zero.
- `terminated: false` means no process matched (already exited, or held
  by another thread) or the kill could not be confirmed
  ([one process table per thread](#one-process-table-per-thread)). It is
  not an error, and it does not say the command ended.
- `list` paginates: pass a non-null `nextCursor` back as `cursor`.

### What a kill writes (verified 0.159.1)

Spike 2026-10-15, codex-cli 0.159.1, `gpt-6-luna`. Fixtures under
`internal/provider/wirecaptures/codex/`, one run each:

| Fixture | Case |
|---|---|
| `background_terminal_terminate_after_turn_20261015.ndjson` | terminate after the PTY's turn completed; a repeat and an unknown id |
| `background_terminal_terminate_mid_turn_20261015.ndjson` | terminate while the PTY's turn runs a foreground command |
| `background_terminals_clean_20261015.ndjson` | `clean` with two PTYs running, then again with none |
| `background_terminals_survive_interrupt_20261015.ndjson` | `turn/interrupt` with two PTYs running, then `clean` |
| `background_terminal_terminate_refused_20261015.ndjson` | `terminate` with no `processId`, then with a non-numeric one |

- `terminate` answers `{"terminated":true}`, then the exit watcher writes
  one `item/completed` for the killed command, about 10 ms later: the
  `commandExecution` item as `item/started` carried it, with
  `status:"failed"`, `exitCode:-1` and `durationMs` from its start, under
  the `turnId` it started in, plus `completedAtMs`. Nothing else follows:
  no `thread/status/changed`, no turn frame.
- After the PTY's turn completed, that `item/completed` names the ended
  turn and arrives with no turn open. During the turn it lands
  mid-turn and the turn goes on: the model is not told, and the turn ends
  normally.
- A process id that matches no running terminal answers
  `{"terminated":false}` and writes nothing, including a repeat terminate
  of a killed one. A missing `processId` is `-32600 "Invalid request:
  missing field `processId`"`; a non-numeric one is `-32600 "invalid
  background terminal process id: invalid digit found in string"`
  (`background_terminal_terminate_refused_20261015.ndjson`).
- `clean` answers `{}`, then writes that `item/completed` for every
  running PTY. Upstream drains a hash map (`terminate_all_processes`), so
  their order is unspecified. With nothing running it answers `{}` and
  writes nothing.
- `turn/interrupt` kills no PTY: the turn completes `interrupted` and both
  PTYs keep running, the foreground command still running at the
  interrupt included; `list` shows it and a later `clean` kills it under
  the interrupted turn's id.
- `list` rows carry the command as the model wrote it; the item's
  `command` is the shell-wrapped form (`/usr/bin/zsh -lc "..."`).

AO reads the `item/completed` as the PTY's completion, which removes its
live tray row (`observeCodexUnifiedExecComplete`). The mock writes the same
frames from the terminals it announced (`cmd/ao-mockprovider/codex_terminals.go`).

### One process table per thread

Source-read at 0.154.0, 0.169.0 and 0.173.0, in
`codex-rs/core/src/unified_exec/process_manager.rs`,
`core/src/session/handlers.rs`, `core/src/agent/control/` and
`app-server/src/request_processors/thread_processor.rs`. Not run against a
live Codex.

- Each session, an agent's thread included, has its own
  `UnifiedExecProcessManager`. `allocate_process_id` draws from
  `1_000..100_000` and checks only that manager's ids, so two threads of one
  root can hold different processes under one `processId`. A command has its
  id from its start, before any poll.
- The three requests act on the table of the `threadId` they name. An
  agent's command is reached only through the agent's thread id. The root's
  `clean` leaves it running, and the root's `terminate` with its id answers
  `false`, or stops a root process that drew the same id.
- `terminate` answers `false` when the thread holds no such process and
  also when the kill could not be confirmed (`terminate_process`). `false`
  does not say the command ended.
- A poll's `itemId` on `item/commandExecution/terminalInteraction` is the
  polled command's own item id (the process entry's call id).
- A thread's shutdown (`shutdown_session_runtime`) calls
  `terminate_all_processes` and promises no `item/completed` for those
  commands. Its `ShutdownComplete` reports the thread `notLoaded` to a client
  subscribed to it. A thread shuts down on an unload, on a V1 `close_agent`,
  on the app-server's exit, and when Codex evicts an idle V2 agent to make
  room (`agent/control/residency.rs`), which does not check for a running
  command first.
- A V1 `close_agent` also shuts down the receiver's live descendants
  (`shutdown_agent_tree`); the item names only the receiver. The item
  completes with the receiver's previous status whether the close happened,
  failed, or shut down only part of the tree.
- A request that names a thread the app-server no longer holds is refused
  with `-32600` `thread not found: <id>` (`load_thread`).

AO records the agent thread on the command's tracker from the frame that
started it (`ProviderEvent.ScopeThreadID`). A Stop and a clean of an agent's
command name that thread (`Session.TerminateBackgroundTerminal`,
`Session.CleanBackgroundTerminals`), and the session refuses a thread it did
not spawn. An agent's tray row carries no `process_id`, so a client cannot
send it to the root's terminate; its Stop names the launch. A poll yields
the command its `itemId` names.

An agent's command stops being live work when its thread is reported
`notLoaded`, when a `close_agent` item names its thread
(`endCodexAgentCommands`), or when Codex refuses a Stop of it with
`thread not found` (`EndCodexCommands`). A completion Codex still writes
for it saves its row, and so does the completion of a command a revert's
clean killed. `false` from a terminate ends nothing: the Stop fails and the
row stays. A clean of a thread Codex refuses as not found has nothing left
to clean. The live-work rule is `codexCommandLiveLocked` in
`internal/triage/codex_background_live.go`.

Two cases the wire does not settle:

- A `close_agent` item reads the same when Codex failed the close. AO
  takes the item as the close, as it does when it stops routing the child
  on it, so after a failed close the agent's commands leave the tray and
  the count while they run, until the session ends.
- A descendant shut down by its ancestor's close is known only by its own
  `notLoaded`. If that frame does not arrive, its command stays counted
  until a Stop learns the thread is gone.

---

## Skills

Skills are Codex's user-invokable prompt units: a directory holding a
`SKILL.md` (plus an optional `SKILL.json` interface block). **They are the
replacement for custom prompts, which upstream removed in 0.118**; there is
no `customPrompts/list` to fall back to.

Types: [`codex-rs/app-server-protocol/src/protocol/v2/plugin.rs`](https://github.com/openai/codex/blob/main/codex-rs/app-server-protocol/src/protocol/v2/plugin.rs)
(`SkillsListParams`, `SkillsListResponse`, `SkillsListEntry`,
`SkillMetadata`, `SkillInterface`, `SkillErrorInfo`,
`SkillsChangedNotification`). Method registration:
`codex-rs/app-server-protocol/src/protocol/common.rs`. Shapes below verified
against `rust-v0.146.0-alpha.4`.

### `skills/list`

`SkillsList => "skills/list"` with `serialization:
global_shared_read("config")`. It is **global**, no thread, no turn, no
`#[experimental]` gate. Since codex 0.73.0, far below AO's minimum Codex, so
no capability probe is needed.

```json
{"method": "skills/list",
 "params": {"cwds": ["/repo"], "forceReload": false}}
→ {"data": [{
     "cwd": "/repo",
     "skills": [{
       "name": "code-review",
       "description": "Reviews a diff",
       "shortDescription": "legacy short",
       "interface": {"displayName": "Code Review",
                     "shortDescription": "Review a diff",
                     "iconSmall": "/repo/.codex/skills/code-review/small.png",
                     "iconLarge": null, "brandColor": "#ff0000",
                     "defaultPrompt": "Review my working tree"},
       "dependencies": {"tools": [{"type": "mcp", "value": "github"}]},
       "path": "/repo/.codex/skills/code-review/SKILL.md",
       "scope": "repo",
       "enabled": true}],
     "errors": [{"path": "/repo/.codex/skills/broken",
                 "message": "missing SKILL.md"}]}]}
```

- **`cwds` is per-directory and the answer is per-directory.** Skills are
  directory-scoped: the `repo` tier comes from the workspace itself, so two
  workspaces genuinely have different answers. The response `cwd` echoes the
  REQUESTED path, not the resolved absolute form, so it joins back to the
  request.
- **Always send absolute paths.** The handler resolves each entry with
  `AbsolutePathBuf::relative_to_current_dir`
  (`app-server/src/request_processors/catalog_processor.rs`), so a relative
  cwd means a different directory depending on which process answered, a
  live session's workspace versus an ephemeral fetcher's WorkDir.
- **An empty `cwds` defaults to the answering process's own cwd.** That
  default is a property of the process, not of the request, so AO never
  relies on it (`buildSkillsListParams` rejects an empty list).
- `scope` is snake_case (`user | repo | system | admin`) while everything
  else on this wire is camelCase, because `SkillScope` carries
  `#[serde(rename_all = "snake_case")]`.
- `interface.shortDescription` wins over the top-level `shortDescription`;
  upstream's own comment marks the latter legacy.
- `enabled: false` is a skill the user turned off in Codex's config. It is
  still returned, so a UI shows it as off rather than omitting it.
- `errors[]` is per-cwd load failure, not per-skill. A directory that could
  not be read reports here instead of shortening the list silently.
- `forceReload: true` bypasses the app-server's own on-disk skill cache.
  Reserve it for a user-initiated refresh.

### `skills/changed`

```json
{"method": "skills/changed", "params": {}}
```

`SkillsChangedNotification` is an **empty struct**. Upstream documents it
as "treat this as an invalidation signal and re-run `skills/list` with the
client's current parameters". It carries no cwd, no scope and no skill
name, so a consumer cannot narrow the drop. The only correct response is
to invalidate everything it has cached.

### Invoking a skill

Two forms, both server-side; neither takes arguments (there is no
`arguments` field anywhere in the skill surface).

1. **Text token.** A `$skill-name` token inside ordinary turn text is
   scanned server-side and expanded.
2. **Structured input.** `turn/start`'s `input` array accepts a
   `UserInput::Skill` variant
   (`codex-rs/app-server-protocol/src/protocol/v2/turn.rs`):

```json
{"type": "skill", "name": "code-review",
 "path": "/repo/.codex/skills/code-review/SKILL.md"}
```

Both `name` and `path` are required, which is why AO drops a listed skill
missing either, since it could be shown but not invoked.

---

## Code review: `review/start`

Types: [`codex-rs/app-server-protocol/src/protocol/v2/review.rs`](https://github.com/openai/codex/blob/main/codex-rs/app-server-protocol/src/protocol/v2/review.rs).
`ReviewStart => "review/start"` with `serialization:
thread_id(params.thread_id)`; **not** `#[experimental]`. Since codex
0.59.0.

```json
{"method": "review/start",
 "params": {"threadId": "thread-1",
            "target": {"type": "baseBranch", "branch": "main"}}}
→ {"turn": {"id": "turn-1", "items": [], "status": "inProgress"},
   "reviewThreadId": "thread-1"}
```

`ReviewTarget` is an internally-tagged union: `#[serde(tag = "type",
rename_all = "camelCase")]` on the enum (so the tag is the camelCased
variant name) plus `#[serde(rename_all = "camelCase")]` on each struct
variant:

```json
{"type": "uncommittedChanges"}
{"type": "baseBranch",  "branch": "main"}
{"type": "commit",      "sha": "abc123", "title": "fix: thing"}
{"type": "commit",      "sha": "abc123", "title": null}
{"type": "custom",      "instructions": "look for races"}
```

`commit.title` is `Option<String>` with **no** `skip_serializing_if`, so
the key is always present and `null` when there is no label.

AO omits `delivery`. Omitted means inline on every supported version, and
since 0.166.0 `"inline"` is the only value (`ReviewDelivery`).

`reviewThreadId` names the thread the review runs on; upstream's TUI
routes on it (`codex-rs/tui/src/app/thread_routing.rs`). AO verifies it
equals the requesting thread and treats any other id, or a missing one, as
a protocol fault.

The transcript is bracketed by two thread items
(`codex-rs/app-server-protocol/src/protocol/v2/item.rs`):

```json
{"type": "enteredReviewMode", "id": "...", "review": "..."}
{"type": "exitedReviewMode",  "id": "...", "review": "..."}
```

A current inline review exposes two distinct turn ids. The id returned by
`review/start` also appears on `enteredReviewMode`, review item activity,
`exitedReviewMode`, and the outer `turn/completed`. A separate private
`turn/started` id identifies the reviewer execution. `turn/interrupt` accepts
only that private id. Showing both would create a false second user turn, but
discarding the private id makes Stop ineffective.

The review's final answer also has two forms. The reviewer first emits raw
structured JSON. After `exitedReviewMode`, Codex emits the formatted Markdown
answer that it injects into the parent context. The formatted answer is the
user-visible result.

A review runs as a **non-steerable turn**: `turn/start` or `turn/steer`
against it fails with `codexErrorInfo:
{"type":"activeTurnNotSteerable","turnKind":"review"}`
(`v2/shared.rs`).

### Current state in agent-overflow

`/review` follows the normal composer send transaction and calls
`Session.StartReviewForTurn`. The outer id owns one visible turn and one
`codex_review` agent launch. Review tools, thinking, and intermediate prose
are parented under that launch. The private id stays in `activeTurnID` for
Stop. The raw final JSON is discarded. The formatted answer becomes a
top-level sourced `command_result`, so it reads as "Code review result"
without claiming the parent agent authored it.

`config/read` resolves `review_model`; the parent model is the fallback. A
response naming another thread, or none, fails the send and closes the
session, because a review elsewhere cannot be scoped or interrupted through
it.

On disk, the root rollout contains the review boundary and formatted result,
while a separate `source:{"subagent":"review"}` rollout contains the reviewer
tools and reasoning. Session import joins that child by parent thread id and
private control turn id. An incomplete root review is held behind the import
cursor until its terminal boundary arrives, so refresh never persists a launch
that a later independent batch cannot settle.

---

## SessionStart hooks (verified 0.169.0)

Spikes 2026-10-18, codex-cli 0.157.1 against a mock Responses server, and
2026-11-18, codex-cli 0.169.0 against the model (the context limit
below); source read at `rust-v0.143.0`, `rust-v0.153.4` and
`rust-v0.162.1`, which agree on everything below unless a bullet names a
tag. Agent Overflow
uses a SessionStart and a UserPromptSubmit hook to deliver a session's
memory ([memory](../specs/memory.md#delivery)); the mechanism is
`internal/provider/codex/session_start_hooks.go`.

### Registration in the thread config

`thread/start` and `thread/resume` take hooks in their `config` map,
which Codex reads as the thread's session-flags config layer:

```json
{"config": {"hooks": {
  "SessionStart": [{"matcher": "startup|compact|clear",
                    "hooks": [{"type": "command", "command": "...", "timeout": 60}]}],
  "state": {"/<session-flags>/config.toml:session_start:0:0":
              {"trusted_hash": "sha256:..."}}}}}
```

- Sources: `startup`, `resume`, `clear`, `compact`. A matcher that is
  empty or `*` takes every source; one of only letters, digits, `_` and
  `|` is a list of exact names; anything else is a regular expression
  found anywhere in the source (`hooks/src/engine/matcher.rs`).
- `timeout` is in seconds: 600 when absent, at least 1.
- The command runs in the thread's cwd, with the hook input JSON on
  stdin (`session_id`, `cwd`, `hook_event_name`, `source`, ...),
  through the thread's local shell (`build_hooks_config`,
  `core/src/session/mod.rs`): the user's shell when it is zsh, bash or
  sh, otherwise zsh then bash on macOS and bash then zsh on Linux, then
  `/bin/sh` (`default_user_shell`, `shell-command/src/shell_detect.rs`).
  It runs as `<shell> -c <command>`, not as a login shell; PowerShell
  takes `-NoProfile -Command` and cmd `/c` (`Shell::derive_exec_args`,
  `core/src/shell.rs`). A thread without exactly one local environment
  runs `$SHELL -lc <command>` instead (`/bin/sh` when `SHELL` is unset,
  `%COMSPEC% /C` on Windows; `hooks/src/engine/command_runner.rs`). Exit 0 delivers stdout as context:
  `hookSpecificOutput.additionalContext` of a JSON object, or the
  trimmed text when stdout is not JSON. A non-zero exit fails the run
  ("hook exited with code N"), and so does a JSON object that is not
  SessionStart output ("hook returned invalid session start JSON
  output").
- A context over 2,500 tokens, counted at 4 bytes a token so over
  10,000 bytes, is written to `hook_outputs/` and replaced by its head
  and tail with `Full hook output saved to: <path>`
  (`hooks/src/output_spill.rs`). When the file cannot be written, the
  context is cut to the same head and tail with no path. From
  `rust-v0.145.0` a SessionStart or UserPromptSubmit command handler's
  `additionalContextLimit` (tokens) sets the threshold, `0` turning the
  spill off, and is part of the handler's trust identity
  (`hooks/src/engine/discovery.rs`, `hooks/src/output_spill.rs` at that
  tag); `rust-v0.144.0` and `rust-v0.143.0` have the fixed limit and no
  key. The limit applies to each handler's output on
  its own. On 0.169.0, two handlers in one group, one printing 39,087
  bytes with a marker in its middle and one at its end: with
  `additionalContextLimit` 0 on each, the model quoted both markers and
  the end of the other output; with the default it quoted the end
  markers and not the middle one. `hook/completed` carried the whole text
  in its `context` entry either way.
- A group's handlers run at once, and their contexts reach the model in
  configured order, whatever order they finish in
  (`hooks/src/engine/dispatcher.rs`).
- The `hooks` feature (stable, on by default) turns all hooks off when a
  user sets `features.hooks = false`.

### Trust

Codex runs a hook from a non-managed layer only when
`hooks.state[<key>].trusted_hash` equals the hook's current hash. An
untrusted hook does not run: no `hook/started`, and nothing reaches the
model. `hooks/list` reports each hook's `key`, `trustStatus` and
`currentHash`.

- Key: `<key source>:<event>:<group index>:<handler index>`. The
  session-flags layer's key source is `/<session-flags>/config.toml`, so
  the first handler of the first SessionStart group is
  `/<session-flags>/config.toml:session_start:0:0`.
- Hash: `sha256:` and the lowercase hex SHA-256 of the canonical JSON of
  the handler's normalized identity, object keys sorted, no white space,
  strings escaped as serde_json escapes them (`"`, `\` and the control
  characters below U+0020 only; `<`, `>`, `&`, U+2028, U+2029 and
  non-ASCII as they are):

  ```json
  {"event_name":"session_start","hooks":[{"async":false,"command":"<command>","timeout":60,"type":"command"}],"matcher":"startup|compact|clear"}
  ```

  (`hook_hash` in `hooks/src/engine/discovery.rs`, `version_for_toml` in
  `config/src/fingerprint.rs`). The spike matched `hooks/list`
  `currentHash` to this computation for a command holding quotes, a
  backslash, `<>&`, non-ASCII, U+2028, an emoji, a tab and control
  characters.

  An `additionalContextLimit` other than the default 2,500 is part of the
  identity, its key sorted first:

  ```json
  {"event_name":"session_start","hooks":[{"additionalContextLimit":0,"async":false,"command":"<command>","timeout":60,"type":"command"}],"matcher":"startup|compact|clear"}
  ```

  On 0.169.0 handlers under the hash of this identity ran, as handlers
  without the key ran under the hash of the identity above.

A hash in the thread's own config trusts exactly that command, matcher
and timeout in that layer. Hooks of the user's or a project's config
keep their own trust state.

A UserPromptSubmit group takes no matcher: Codex ignores one
(`matcher_pattern_for_event`), and the identity leaves the key out, as
TOML has no null (`/<session-flags>/config.toml:user_prompt_submit:0:0`):

```json
{"event_name":"user_prompt_submit","hooks":[{"async":false,"command":"<command>","timeout":60,"type":"command"}]}
```

On codex-cli 0.157.1 a thread config holding such a group and the
hash of this identity ran the hook on `turn/start`: `hook/started` and
`hook/completed` with `eventName` `userPromptSubmit`, `source`
`sessionFlags` and run id
`user-prompt-submit:0:/<session-flags>/config.toml`, the input naming the
thread as `session_id` and the turn as `turn_id`, and the output's
`additionalContext` reported as a `context` entry. The same group under
another hash did not run: no `hook/started`. `hooks/list` for the
thread's cwd lists none of the thread config's hooks.

### When the hooks run

- A start, a cold resume, a compaction or a clear queues the hooks
  whose matcher takes its source. Codex runs queued hooks before the
  first model request of the next regular turn, and right after a
  compaction inside a turn (`run_pending_session_start_hooks`,
  `core/src/session/turn.rs`).
- The queue lives only in the loaded thread's memory
  (`pending_session_start_sources`, `core/src/state/session.rs`). A cold
  load queues its own source alone (`resume` for a resumed history), so
  a start or a compaction whose hooks had not run when the thread was
  unloaded never runs them.
- `thread/compact/start` is a turn of its own that runs no hooks; the
  next turn runs the `compact` ones. A review (`review/start`) runs as a
  sub-conversation and runs none either.
- A warm `thread/resume`, of a thread still loaded in the process, runs
  none. A resume that carries `config` reloads a loaded thread cold when
  it is idle and no other connection subscribes to it
  (`resume_running_thread`,
  `app-server/src/request_processors/thread_processor.rs`). A spawned
  subagent's thread runs no SessionStart hooks.
- Each run reports `hook/started` and then `hook/completed`, each with
  a `run` (`HookRunSummary`): `id` (`session-start:<order>:<key source>`),
  `eventName` `sessionStart`, `handlerType` `command`, `executionMode`
  `sync`, `scope` `thread`, `sourcePath`, `source` (`sessionFlags` for
  the thread config, `user` for the user's `config.toml`, ...),
  `displayOrder`, `status` (`running`, then `completed` or `failed`),
  `statusMessage`, `startedAt`, `completedAt`, `durationMs` and
  `entries` (`{kind, text}`; `context` carries the delivered text,
  `error` a failure).
- The context reaches the model as a `developer` message after the
  thread's other initial context, and is written to the rollout as a
  `response_item`.

### UserPromptSubmit

Source read at `rust-v0.143.0` and `rust-v0.162.1`; every Codex AO
supports has it.

- Each user input a turn takes runs the hooks before it is recorded: the
  turn's own prompt, after the SessionStart hooks the turn runs, and each
  input steered into a running turn (`inspect_pending_input`,
  `core/src/hook_runtime.rs`). Another agent's message and a tool result
  run none.
- The input is `session_id` (the thread id), `turn_id`, `transcript_path`,
  `cwd`, `hook_event_name` `UserPromptSubmit`, `model`, `permission_mode`
  and `prompt`; a thread a turn spawned adds `agent_id` and `agent_type`.
- The output is read as SessionStart's: exit 0 with
  `hookSpecificOutput.additionalContext` (or plain text) is context for
  the model beside the prompt; exit 2, or `decision` `block`, stops the
  prompt. Each run reports `hook/started` and `hook/completed` with
  `eventName` `userPromptSubmit` and `scope` `turn`.

### Copies across resumes and compactions

Spike, one thread, a matcher that takes every source:

- Each cold resume added another developer message with that run's
  output after the previous turn. After three cold resumes the request
  carried four copies (startup and three resumes). They persist in the
  rollout, so every later resume keeps them.
- A warm resume added none.
- A compaction dropped every earlier copy: the next request carried
  exactly one, the `compact` run's, after the summary and the rebuilt
  initial context.
- With `startup|compact` a cold resume ran nothing, and the request
  carried the startup copy alone.

A matcher without `resume` keeps one copy per compaction window, holding
the text as it was at the last start or compaction.

### What Agent Overflow does

- Registers its memory hook, timeout 60, on `thread/start` and
  `thread/resume`, so a resumed thread that compacts runs it too: a
  SessionStart group of its own with the matcher `startup|compact|clear`,
  or `startup|compact|clear|resume|fork` for a rehydrate below, holding
  one handler per part of the delivery, and a UserPromptSubmit group with
  each part's prompt command, each handler under its trust hash
  (`sessionStartHookConfig`). On a Codex whose app-server reports 0.145.0
  or later each handler carries `additionalContextLimit` 0, and its hash
  covers it; an older or unknown version gets handlers without the key. The
  command quotes its words in POSIX single quotes, which sh, bash and zsh
  read verbatim. A fish user's hooks run under zsh or bash; only the
  `$SHELL -lc` fallback can reach fish, which reads the quotes the same
  unless a path holds a backslash. Agent Overflow runs Codex on Unix
  only, on Windows inside WSL, so the command never reaches PowerShell
  or `cmd.exe`. A shell startup file that prints to stdout for every
  command (zsh's `.zshenv`, or a login profile under the fallback) puts
  its text ahead of the hook's output, which then no longer opens with
  its heading and is reported as not delivered.
- Root `hook/started` and `hook/completed` of either event with `source`
  `sessionFlags` render no row. A `completed` SessionStart run's
  `context` entry counts as the delivery of the part whose heading it
  opens with; a start or compaction is delivered once every part is. A failed UserPromptSubmit run is a non-fatal error row.
- The prompt command exits 0 with no output when nothing changed, and
  never exits 2, so it cannot block a prompt. A subagent's run, whose
  input names `agent_id`, delivers nothing.
- A fresh `thread/start`, a rehydrate that registers the hook for
  `resume`, and a compaction (the `contextCompaction` item, or the
  deprecated `thread/compacted`) expect a delivery. A start arms the
  expectation before it sends the request: the read loop is live, and a
  turn the app-server starts as it answers (a queued message, a running
  turn) can run the hook before the answer is read. The delivery is
  checked when the turn that ran the hook, or else the next regular
  turn, completes with status `completed`; an interrupted or failed turn
  leaves it to the turn after (`observeSessionStartHooks`). A turn that
  ends with the delivery still pending forgets the thread's records of
  what its sessions were shown, since the hook runs only at a later turn
  and a stop before then loses it; a delivery that does not arrive
  forgets them too.
- An in-place `thread/rollback` cuts the turn that ran the hook with
  the rest. The app forgets the records before the cut and again once it
  lands, and the session ends the open expectation without a warning
  (`restoreCodexSessionAfterCut`): the next prompt delivers the whole
  memory.
- A rehydrate registers the hook for `resume` while the open
  expectation still waits for it, since the unload dropped what Codex had
  queued.

## Stop hook (verified 0.177.1)

Captured on Linux, codex-cli 0.177.1, synthetic prompts. Agent Overflow
uses a Stop hook as a posts session's turn-end check
(`internal/postshook`, `internal/provider/codex/turn_end_hook.go`).

A Stop group in the session-flags layer takes no matcher, and its trust
key is `/<session-flags>/config.toml:stop:0:0`. A Stop group with a
matcher, and a run with a wrong or missing trust hash, were not
captured.

```json
{"Stop":[{"hooks":[{"type":"command","command":"<command>","timeout":3}]}],
 "state":{"/<session-flags>/config.toml:stop:0:0":{"trusted_hash":"sha256:<hex>"}}}
```

- The hash is the §Trust computation of
  `{"event_name":"stop","hooks":[{"async":false,"command":"<command>","timeout":3,"type":"command"}]}`.
  With it the hook ran; it is the only form captured.
- Input on stdin: `session_id` (the thread id), `turn_id`,
  `transcript_path`, `cwd`, `hook_event_name` (`Stop`), `model`,
  `permission_mode`, `stop_hook_active` and `last_assistant_message`.
  `stop_hook_active` is true on the run after a block.
- A spawned child's end runs SubagentStop, not Stop: its input names the
  root's `session_id`, the child's own `turn_id`, and the child's thread
  as `agent_id` (`codex-rs/core/src/hook_runtime.rs`,
  `codex-rs/hooks/src/schema.rs` at `rust-v0.178.0`; not captured). The
  check lets an input that is not `Stop` end (`codex.TurnEndCaller`).
- The hook runs after the final `agentMessage` and before
  `turn/completed`. Its run is reported with id
  `stop:0:/<session-flags>/config.toml`, `eventName` `stop`, `scope`
  `turn` and `source` `sessionFlags`.
- Exit 0 with `{"decision":"block","reason":"<text>"}` on stdout
  completes the run `blocked` and continues the same turn; exit 0 with no
  output completes it `completed`. Exit 2 blocks too, with the stderr
  text as a `feedback` entry. Exit 1 completes it `failed`
  (`hook exited with code 1`) and lets the turn end; so does a run past
  its timeout (`hook timed out after 3s`). Exit 0 with invalid JSON was
  not captured.
- A block adds a `hookPrompt` item holding the reason, between the run
  and the continuation, which runs in the same `turnId`; the hook runs
  again at its end with `stop_hook_active` true. The turn ends with one
  `turn/completed`, after the last run.
- Whether an interrupt runs the hook was not captured.

Agent Overflow registers its check beside the SessionStart hook's groups
(`sessionFlagsHookConfig`), timeout 60 (`postshook.TimeoutSeconds`).
The runs of the check render no row (`observeTurnEndHookRun`); a Stop
hook from another layer renders as every hook run does. `hookPrompt`
items are dropped for every hook (`protocol_item.go`).

## Memories and writable roots (verified 0.162.1)

Source read at `rust-v0.162.1`; the feature key, the creation-time
memory mode and the turn sandbox policy are the same at `rust-v0.153.4`
and `rust-v0.157.1`, the installed release. No spike. Agent Overflow
relies on these for its Codex memory setting and its writable memory
folders ([memory](../specs/memory.md#settings)).

### Memories config

The `config` map of `thread/start`, `thread/resume` and `thread/fork`
is applied as `-c` overrides would be, dotted keys included
(`load_with_cli_overrides`, `app-server/src/config_manager.rs`), above
the user's `config.toml`. A feature the map sets is not changed by the
app-server's runtime feature enablement (`protected_feature_keys`).

- `features.memories` (`Feature::MemoryTool`, stable, off by default;
  `features/src/lib.rs`) gates the memory extension's context and tools
  (`ext/memories/src/extension.rs`), the memories folder as a readable
  root (`core/src/config/mod.rs`), and the startup pipeline that writes
  memories from earlier threads for a root session
  (`start_memories_startup_task`, `memories/write/src/start.rs`).
- `memories.generate_memories` (default `true`; `config/src/types.rs`)
  sets the memory mode of a thread Codex creates: a new, cleared or
  forked thread is stored with `memory_mode` `disabled` when it is
  `false` (`core/src/session/session.rs`, `rollout/src/recorder.rs`).
  A resume passes the mode in its parameters, but the local thread store
  keeps the stored mode of the existing thread
  (`thread-store/src/local/live_writer.rs`,
  `thread_metadata_sync.rs`). `thread/memoryMode/set`, experimental and
  present since `rust-v0.143.0`, changes a stored mode:
  `{"threadId": "...", "mode": "disabled"}` answers `{}`
  (`ThreadMemoryModeSetParams`, `v2/thread.rs`). Agent Overflow sends it
  after a resume when its setting turns Codex's own memory off for
  the thread.
- The pipeline reads only other threads whose stored mode is `enabled`
  (`state/src/runtime/memories.rs`), so a `disabled` thread is never
  mined, whichever session runs it.

### Writable roots on `turn/start`

`turn/start` takes `sandboxPolicy`, which overrides the thread's policy
for that turn and the turns after it (`TurnStartParams`,
`app-server-protocol/src/protocol/v2/turn.rs`). Its `workspaceWrite`
form carries `writableRoots`, absolute paths
(`v2/permissions.rs`). Each becomes a write entry beside the workspace
roots and the temporary directories, with an existing `.git`, `.agents`,
`.codex` or `.aws` in it kept read-only
(`FileSystemSandboxPolicy::workspace_write`, `protocol/src/permissions.rs`).
A patch under a writable root is checked as one under the workspace is
(`is_write_patch_constrained_to_writable_paths`, `core/src/safety.rs`).
The `readOnly` and `dangerFullAccess` forms take no roots.

## Manual compaction: `thread/compact/start`

```json
{"method": "thread/compact/start", "params": {"threadId": "..."}}
→ {}
```

`ThreadCompactStart` with `serialization: thread_id(params.thread_id)`;
not `#[experimental]`. Since codex 0.96.0. Params and response are typed at
`codex-rs/app-server-protocol/src/protocol/v2/thread.rs`
(`ThreadCompactStartParams` / `ThreadCompactStartResponse`).

The response body is empty, and **the boundary is not on it**. It surfaces as
the `contextCompaction` thread item:

```json
{"method": "item/started",
 "params": {"threadId": "...", "turnId": "...",
            "item": {"type": "contextCompaction", "id": "..."}}}
{"method": "item/completed",
 "params": {"threadId": "...", "turnId": "...",
            "item": {"type": "contextCompaction", "id": "..."}}}
```

All three compaction paths in codex core (`compact.rs`,
`compact_remote.rs`, `compact_remote_v2.rs`, auto-compact included)
emit both halves. AO consumes `item/started` as `EventCompactionStatus`
Active (the `provider:compacting` window open) and `item/completed` as
the boundary. ⚠ A **failed** compaction sends an error event and never
completes its item, so triage's turn-completion clear is the only close
on that path.

⚠ **`thread/compacted` is deprecated.** It is still in the notification
catalogue and still fires on older builds, so both paths must produce the
same downstream input. Agent Overflow emits `EventCompactBoundary` from
each (`protocol_item.go` for the item, `protocol_thread.go` for the
notification), which triage routes through one compaction-divider case.

Compaction is also a non-steerable turn (`turnKind: "compact"`), so callers
gate it on the thread being idle rather than racing a live turn.

---

## History truncation: `thread/revert` and `historyMode`

Three turn-granular cuts exist upstream; AO uses two, and the choice is
per THREAD, decided at creation.

```json
{"method": "thread/start",
 "params": {"cwd": "...", "historyMode": "paginated", ...}}
{"method": "thread/revert",
 "params": {"threadId": "...", "beforeTurnId": "turn-7"}}
→ {"thread": {"id": "<same id>", "turns": []},
   "turnsBackwardsCursor": null, "itemsBackwardsCursor": null}
{"method": "thread/reverted", "params": {"threadId": "..."}}
```

`ThreadRevertParams` / `ThreadRevertResponse` at
`codex-rs/app-server-protocol/src/protocol/v2/thread.rs` @ rust-v0.150.1;
handler `thread_revert_response` in
`codex-rs/app-server/src/request_processors/thread_processor.rs`.
`#[experimental("thread/revert")]`, so it rides the
`capabilities.experimentalApi` every AO handshake already sets. Since
0.148.

Five facts that decide how a client must call it:

- **`beforeTurnId` is EXCLUSIVE**: the first turn DROPPED. `thread/fork`'s
  `lastTurnId` is the last turn KEPT. Same boundary, opposite sides, so
  the two anchors must be resolved separately and never interchanged.
- **Paginated threads only.** Upstream refuses a legacy-history thread
  before shutdown or history mutation, and a thread's history contract
  is fixed at creation (`ThreadResumeParams` has no history-mode field).
  Upstream's default is legacy, so a client that never sends
  `historyMode` gets threads that can never be reverted, which is why
  AO asks for `"paginated"` on `thread/start` from 0.148 up. The floor is
  the REVERT floor, not the field's own (paginated shipped in 0.147): a
  paginated thread on a server with no `thread/revert` carries the
  differences with none of the benefit. An app-server whose thread store
  has no SQLite state database refuses the field itself ("paginated
  threads require thread/turns/list and thread/items/list support"),
  raised while destructuring the params, so the client retries once
  without it.
- **`thread.turns` on the response is ALWAYS empty.** Upstream points
  clients at `thread/turns/list` to re-hydrate. The thread-identity echo
  is therefore the only validation available, and the load-bearing one,
  since a caller keeps its session pointed at that thread.
- **It is NOT refused mid-turn.** The handler subscribes to shutdown events,
  submits a shutdown, waits for both the runtime and listener to drain, reverts,
  then reloads the runtime with
  `has_live_in_progress_turn = false`. AO's in-place cut keeps the live
  app-server connection around it (`rollbackCodexThreadToMessage`).
- **Nothing is destroyed on disk.** `revert_thread` writes a NEW immutable
  rollout referencing the retained prefix and moves only the SQLite
  rollout pointer (`codex-rs/thread-store/src/local/revert_thread.rs`),
  so the pre-revert rollout survives exactly like a fork's source does.

Failure taxonomy matters here, because a client that falls back to
`thread/fork` must know whether durable history changed. Every refusal AO
maps to a fallback is raised before the replacement rollout is written
and long before the pointer CAS: the paginated gate, and the anchor
resolution in `history_base_at_boundary` ("turn not found: …", "does not
have persisted rollout positions", "does not have a persisted start
boundary", "fork boundary exceeds inherited source history"). All arrive
as invalid_request (-32600), because upstream folds them onto one code in
`thread_store_mutation_error`, and they are told apart by message. Errors
from a later stage (the shutdown timeouts, the CAS conflict) leave a
thread no fork should be built on.

`thread/reverted` carries `{threadId}` only: it is an echo for the client
that asked, not a description of what was cut.

### What `historyMode: paginated` changes

Checked against rust-v0.150.1 for every consumer of thread shape:

- `thread/fork` still works on a paginated source (`prepare_fork` with
  `ForkBoundary::ThroughTurn`), so the fork cut stays valid as a fallback. AO
  sends `excludeTurns: true` on every fork because hydrating a long transcript
  into that single response can exceed the process line cap. Anchored forks
  validate the resulting tail with one descending
  `thread/turns/list {itemsView:"notLoaded", limit:1}` page. The one
  paginated-specific fork refusal needs `ephemeral: true`.
- `thread/rollback` is refused outright on a paginated thread
  ("paginated threads do not support thread/rollback"). Review is
  unaffected.
- Rollout persistence: `RolloutItem::ResponseItem` and
  `RolloutItem::InterAgentCommunication` are written in BOTH modes
  (`codex-rs/rollout/src/policy.rs`). What paginated drops is the legacy
  `EventMsg` mirror (`user_message`, `agent_message`, `sub_agent_activity`,
  and the rest), replaced by `item_completed`. A reader that only knows the
  legacy set imports a paginated thread with no tool detail at all.
- Resume feeds the model `load_latest_model_context` rather than the full
  stored history. For a thread that never compacted those are the same items;
  after a compaction it is the compacted window, which is what the model had.
- Live turn and item notifications do not depend on the mode.
- Downgrade hazard: a paginated rollout is unreadable by a codex older than
  0.143 (`reject_unknown_thread_history_mode`), which is below AO's provider
  floor, so every supported app-server understands the mode.

---

## The provider-owned queue: `thread/queue/*`

Since 0.148, all `#[experimental]`.

```json
{"method": "thread/queue/add",
 "params": {"threadId": "...", "input": [{"type": "text", "text": "..."}],
            "clientUserMessageId": "user:3:flush:1"}}
→ {"queuedSubmission": {"id": "...", "input": [...],
                        "clientUserMessageId": "user:3:flush:1"}}
{"method": "thread/queue/list",
 "params": {"threadId": "...", "cursor": null, "limit": null}}
→ {"data": [QueuedSubmission], "nextCursor": null}
{"method": "thread/queue/delete",
 "params": {"threadId": "...", "queuedSubmissionId": "..."}}
→ {"deleted": true}
```

`update` (`{threadId, queuedSubmissionId, input}`) and `reorder`
(`{threadId, queuedSubmissionIds}`) exist on the same file. `start`
(`{threadId, queuedSubmissionId?}` → `{turn}`) exists too and **must not
be called**: `QueuedItemService` is a `ThreadLifecycleContributor` whose
`on_thread_idle` → `dispatch_if_idle` → `start_turn_if_idle` path already
drains the queue, and `enqueue` itself calls `wake_if_loaded`, so an
idle thread dispatches INSIDE the `add` request and a client `start` on
top of that races the drain.

`list` returns ONE PAGE. Upstream's own README states the contract:
"pass optional `cursor` and `limit` values to request a page, and continue
with the returned `nextCursor` until it is `null`"
(`codex-rs/app-server/README.md:808`, rust-v0.149.0), so `nextCursor` is
the only thing that says the walk finished. A client that stops early for
any other reason (its own page cap, a server repeating a cursor) is
holding a PREFIX, and a prefix presented as the whole queue is
indistinguishable from a short queue: it reads as "nothing else is
queued". AO returns `ErrThreadQueueListIncomplete` with the rows it did
read rather than let a purge or an ownership walk conclude anything from
a truncated answer.

**Every field on these three shapes is required.** `QueuedSubmission` is
`{id: String, input: Vec<UserInput>, client_user_message_id: String}` and
`ThreadQueueDeleteResponse` is `{deleted: bool}`, all non-`Option`, none
with a serde default (`codex-rs/app-server-protocol/src/protocol/v2/thread.rs`
lines 869 and 940, rust-v0.149.0), so upstream's own deserializer refuses a
body missing any of them. A client that decodes them leniently converts wire
drift into a plausible-looking answer: an unreadable `QueuedSubmission`
becomes an empty one, which is indistinguishable from an ABSENT row, and a
missing `deleted` becomes `false`, which reads as "already dispatched". Both
are the direction that loses a message rather than reporting a fault, so AO
decodes `deleted` as a pointer and returns
`ErrThreadQueueListMalformed` for an element it cannot read (including a
server-assigned `id` that came back empty).

`clientUserMessageId` is required and upstream mints a uuid when a
producer omits it, so an empty value gives up correlation silently rather
than failing. It comes back on the echoed `userMessage` as `clientId`,
which is what lets a `thread/queue/list` say which entries belong to this
client.

### Externally queued turns

The queue is also how a turn can start on a thread a client owns without that
client ever sending `turn/start`. It is a normal condition, not a protocol
violation, and there is no way to opt out of it.

- Every app-server backed by a LOCAL thread store installs the queued-item
  extension unconditionally (`codex-rs/app-server/src/extensions.rs`). No
  initialize capability disables it.
- `QueuedItemService::watch_external_messages`
  (`codex-rs/ext/queue/src/service.rs`) polls SQLite's cheap `data_version` on
  `state_5.sqlite` every 10 seconds, asks the durable revision index which
  LOADED threads changed, emits `thread/queue/changed` for each, and spawns a
  dispatch task calling `start_turn_if_idle`, retrying every 10s while the
  thread stays busy.
- The producer is `codex queue --thread <uuid> --message <text>`
  (`codex-rs/cli/src/queue_cmd.rs`). It writes one SQLite row and exits: no
  running app-server needed, and it never takes the thread writer lock, so it
  works while another client holds the thread.

What a client sees, in order: `thread/queue/changed`, then up to ~10s later a
`turn/started` it did not ask for, followed by a full `item/*` stream
including an `item/completed` `userMessage` it never sent.
`thread/queue/changed` carries `{threadId}` and nothing else, so depth and
authorship can only come from a `thread/queue/list`. AO's adoption and
attribution rules are described below in §Externally queued turns.

---

## Thread-scoped `account/usage/read`

Since 0.148 the params carry an optional `threadId`
(`GetAccountTokenUsageParams`, `codex-rs/app-server-protocol/src/protocol/v2/account.rs`):

```json
{"method": "account/usage/read", "params": {"threadId": "..."}}
→ {"summary": {…all null…}, "dailyUsageBuckets": null,
   "threadUsage": {"threadId": "...", "estimatedUsageCreditsMicros": 4200000,
                   "estimatedUsageUsdMicros": 137500, "groups": [...]}}
```

Four things a caller has to know:

- **The params were `Option<()>` through 0.147.** A `{threadId}` request
  to an older app-server is a hard `invalid_params`, not a graceful
  degradation, so the call has to be version-gated off the handshake.
- **The response is thread-scoped or account-scoped, never both.** A
  thread-scoped answer's `summary` is all-`None` and its
  `dailyUsageBuckets` is `null`, so it must never feed an account-usage
  cache.
- **The estimate is CUMULATIVE for the thread**, not a per-turn delta,
  and it is the ChatGPT backend's own billing estimate rather than a
  settled invoice.
- **Absence is a state.** `threadUsage: null` is what upstream returns
  when the billing route is unavailable for the thread (403/404 mapped to
  null in `account_processor.rs`), and a present object with no
  `estimatedUsageUsdMicros` means the thread was priced in credits only.
  Both mean "keep your own price", not "the call failed".

---

## `<subagent_notification>` parent-mailbox carrier

When Codex core detects a detached child thread that finished without
a matching `wait` outstanding on the parent, it enqueues an
`InterAgentCommunication` / contextual-user notification for the parent.
On mailbox delivery, raw events can expose a `rawResponseItem/completed`
message item. Current Codex app-server builds that context as `role:
"user"` with a direct `<subagent_notification>` fragment in the single
`input_text` block. Some traces and rollout tooling expose a serialized
`InterAgentCommunication` wrapper in an assistant/commentary raw message;
that wrapper's `content` field carries the same notification fragment.
On resumed threads, app-server has no raw-event opt-in; Agent Overflow
tails the active rollout file from EOF and parses appended
`response_item` records with the same `role:"user"` / `input_text`
payload as the parent-sees-context signal.

Compatibility path: older/replay builds can still surface the same
fragment inside an `item/completed` (`type: userMessage`) text content
carrier. That path is parsed only when the carrier is standalone and
resolves to a known spawned child, so user prose cannot forge a
completion row.

### Authoritative wire shape

Produced by `format_subagent_notification_message` at
[`codex-rs/core/src/session_prefix.rs:8-18`](https://github.com/openai/codex/blob/main/codex-rs/core/src/session_prefix.rs):

```
<subagent_notification>
{"agent_path":"<child_agent_reference>","status":"<AgentStatus>"}
</subagent_notification>
```

⚠ **The wire field is `agent_path`, NOT `agent_id`.** Named Codex agents
report a path such as `/root/researcher`; unnamed or older flows may use
the child thread id as the reference. The `status` value is serialized
from Codex core's `AgentStatus`, so terminal variants may be objects such
as `{"completed":"final message"}` or `{"errored":"boom"}`, not just
plain strings.

### Current state in agent-overflow

Extraction is wired at the Codex session parser: it pulls
`<subagent_notification>` fragments out of raw mailbox message carriers
(direct raw user context or serialized raw inter-agent wrapper), appended
rollout `response_item` records on resumed sessions, and the legacy
standalone user-message carrier, then emits
`EventSubagentNotification`. The provider also maps child
`turn/completed` lifecycle notifications to `EventSubagentStatus`, which
updates a separate live projection. Native child turn completion writes a
new completion item for that execution; it never updates the spawn event. The provider maps named `agent_path` values back to the
parent `spawn_agent` item when it has seen the child `thread/started`;
triage falls back to receiver-thread matching for legacy unnamed flows.
Legacy transcript completions also use explicit `wait_agent` completion or
terminal `EventSubagentNotification`. Modern mailbox receipts remain distinct
from execution completion.

---

## Account sign-in

`account/login/start` in two variants of one RPC, on an app-server spawned for
nothing else. Both complete on the same notification. Client:
`internal/provider/codex/login.go`.

The connection is an ordinary `app-server` — same argv as a session — with
`CODEX_HOME` pointed at an isolated login home and
`cli_auth_credentials_store="file"` pinned, so the credential lands as a file
the account layer can move rather than in a keyring AO cannot. `initialize`
opts out of every notification except `account/login/completed`;
`account/updated` (which follows a success with `{authMode, planType}`) is
deliberately among the opt-outs, because the adoption epilogue probes the login
home for identity and that answer is authoritative.

**Only one login runs per process.** Starting a second supersedes the first,
which is why a client that offers both variants cancels before switching.

### `account/login/start {type:"chatgpt"}`

```json
{"jsonrpc":"2.0","id":2,"method":"account/login/start",
 "params":{"type":"chatgpt","codexStreamlinedLogin":false}}
```

```json
{"id":2,"result":{"type":"chatgpt","loginId":"…","authUrl":"https://auth.openai.com/…"}}
```

`authUrl` completes on a loopback listener THIS app-server bound, so it is
finishable only by a browser on this machine. Showing it to another device
produces a page that can never come back.

### `account/login/start {type:"chatgptDeviceCode"}`

```json
{"jsonrpc":"2.0","id":2,"method":"account/login/start",
 "params":{"type":"chatgptDeviceCode"}}
```

```json
{"id":2,"result":{"type":"chatgptDeviceCode","loginId":"…",
                  "verificationUrl":"https://…","userCode":"XXXX-XXXX"}}
```

`verificationUrl` is CONSTANT and carries no code, so it is only useful shown
beside `userCode`. This is the variant for a person who is not at the machine.

**The discriminant's casing is exact.** Upstream matches the string literally
and answers a wrong spelling by listing every variant it knows, which reads as
a protocol failure rather than as the typo it is.

**There is no expiry field on the wire.** A countdown has to come from the
client, and the value used is upstream's own device-code `max_wait`
(15 minutes) — a user watching a timer that outlives the code is worse than no
timer.

### `account/login/completed`

```json
{"method":"account/login/completed",
 "params":{"loginId":"…","success":true}}
```

Failure carries `success:false` and an `error` string.

**`loginId` is not bookkeeping.** A superseded or cancelled login emits a
FAILED completion for its OWN id, so a client that ignored the correlation
would report the previous login's failure as the current one's.

### `account/login/cancel`

```json
{"jsonrpc":"2.0","id":3,"method":"account/login/cancel","params":{"loginId":"…"}}
```

Answers `{"status":"canceled"}` or `{"status":"notFound"}`. `notFound` is a
real outcome, not an error: after our own cancel, or after the login already
settled, there is nothing left to cancel and that is what was wanted.
Cancelling makes upstream emit the FAILED completion described above — the
frame is real, it is just not news.

Closing the process is what actually guarantees a cancelled sign-in stops: the
device-code poll and the browser flow's listener both live in that child, and
the login home goes with it.

### Responses omit `jsonrpc`

Same as everywhere else on this app-server (§The two critical differences from
Claude), and it bites harder here because a login client is a small decoder
written on its own: nothing on this path may REQUIRE the field. Decoding
leniently is the contract, not a tolerance.

Error responses carry provider-controlled text on a path holding OAuth state,
so the numeric code is what the client surfaces. It is enough to tell a
wrong-shape request from a refused one.

---

## Wire surface Agent Overflow declines

Everything below exists at rust-v0.150.1, or at the later version its entry
names, and is deliberately not consumed.
Listed so a future sync can tell "we have not looked at this" from "we looked
and declined". None of these methods is in `codexNotificationCatalog`'s
consumed set, and the notification methods here are opted out at initialize.

- `thread/queue/add` / `start` / `update` / `reorder` (0.148). AO does not
  write to the provider's queue; a mid-turn message goes to `turn/steer`. Only
  `list` / `delete` are adopted, and only to clear a foreign producer's rows.
  `start` is the one that would be actively dangerous, since dispatch is
  already automatic (`QueuedItemService::on_thread_idle`) and a client `start`
  races that drain.
- `project/create` / `delete` / `import` / `list` / `move` / `read` / `update`
  plus `project/changed` and `thread/project/updated` (0.149). AO owns its own
  project rows keyed on the git root (core principle 7), and adopting
  upstream's project identity would mean two authorities for one concept.
- `Thread.projectId` (0.149). It rides on every `thread/start`,
  `thread/resume`, `thread/fork` and `thread/read` response AO decodes. AO's
  structs are narrow and none uses `deny_unknown_fields`, so it is dropped
  silently (`TestThreadProjectIDIsIgnoredWithoutError`).
- `server/diagnostics` (0.149): a health surface with no consumer.
- `account/bedrock/discover` / `setup` (0.149): AO offers no Bedrock login.
- `McpServerStatus.pluginId` (0.149): plugin provenance has no UI.
- `mcpServer/event/stream/notification` (0.150): AO does not start the
  event-stream surface.
- `thread/realtime/item/started`, `thread/realtime/item/transcript/delta`,
  `thread/realtime/item/completed` (0.150): AO starts no realtime session.
  Historical `realtime_item` transcript segments are still imported.
- `thread/attachment/updated` (0.155), `account/gatewayOAuth/changed`
  (0.157), `thread/prediction/updated` (0.161), `thread/readState/changed`
  (0.163), `thread/section/changed` (0.167): thread and account surfaces AO
  has no UI for.
- `modelProvider/authRecoveryStarted` / `authRecoveryCompleted` (0.152):
  progress text for a credential refresh inside one request.
- `thread/rollback`: deprecated upstream, mutates in place, and its `num_turns`
  counts user-MESSAGE boundaries rather than wire turns.
- `close_agent` / `write_stdin`: model tools, not client-callable.

---

## Captured samples

2026-05-03 spike against `codex-cli 0.128.0` confirmed
`experimentalRawEvents` behavior for terminal waits and collab agents.
Important ordering observed:

- Empty-stdin terminal wait start arrives as raw
  `function_call name=write_stdin` before the typed
  `item/commandExecution/terminalInteraction`. Agent Overflow treats this
  raw item as event-log detail only; the typed terminal-interaction
  notification updates process tracking without creating a poll history row.
- The `write_stdin` raw `function_call_output` distinguishes timeout
  from completion via the tool-output text:
  `Process running with session ID ...` vs
  `Process exited with code ...`.
- `wait_agent` typed `item/completed` reports a completed tool call for
  both timeout and completion. The raw output's `timed_out` boolean is
  the timeout/completion discriminator; `agentsStates` is the completed
  child-status carrier when a child actually completed.
- A long foreground `exec_command` is not a terminal wait. It emits
  `rawResponseItem/completed` for the function call, then typed
  `item/started` / `item/completed` commandExecution events. Do not
  render that path as a wait carrier.
- For explicit `wait_agent`, the typed `wait_agent` `item/completed`
  already carries the terminal child state needed to attach the
  subagent completion under the wait row. The later
  `subagent_notification` is a secondary notification path, not the
  source of truth for the wait-attached completion.
- For detached `spawn_agent` completions with no explicit wait, the
  parent-observation signal is currently the raw `message` item with
  `role:"user"` and a direct `input_text` notification fragment. Some
  traces can expose the same delivery as a serialized
  `InterAgentCommunication` assistant message; in both cases the
  notification is parsed only after that mailbox context is accepted
  into parent input.
- 2026-05-04 spike against `codex-cli 0.128.0` confirmed
  `turn/completed` shape as `{threadId, turn}` with no
  `lastAssistantMessageId`, and confirmed parent `turn/completed`
  fires before spawned child-thread completion. In the captured
  spawn-agent run, the parent completed about 8.9s before the child.

Raw `experimentalRawEvents` can echo developer/user prompt material.
Do not check in raw Codex spike captures unredacted; summarize the
ordering and field shapes instead.

To capture fresh samples, run a session in agent-overflow with
`AGENT_OVERFLOW_DEBUG=provider`. Raw JSON-RPC frames land in
`<dbDir>/logs/provider-events-YYYY-MM-DD.ndjson`.

---

## Contradictions and ambiguities

1. `"wait"` vs `"waitAgent"`: wire value is `"wait"`; some old
   docs and tests say `"waitAgent"`. Canonical: the Rust
   `CollabAgentTool::Wait` variant serialises to `"wait"` (camelCase
   but single word).
2. `activeFlags` enum: observed `runningBackground` and
   `waitingForUser` in test fixtures; full set not documented in
   codex-source's TypeScript schema. Treat as open.
3. `CollabAgentStatus` values: v2 schema lists seven; v1 wait tool
   reports them on `agentsStates`, v2 wait does not. Be defensive.

---

## When this doc is wrong

Capture fresh JSON-RPC (`AGENT_OVERFLOW_DEBUG=provider`), compare,
update before coding. For upstream ambiguities, check codex-source
at the pinned rev; if still unclear, CodexMonitor's handling is the
next-best authority.
