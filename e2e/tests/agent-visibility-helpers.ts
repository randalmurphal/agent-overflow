// Shared fixtures for the agent-visibility specs
// (docs/specs/agent-visibility.md § "Success criteria").
//
// Every Claude wire shape below is modelled on a checked-in 2026-08-22
// capture — `internal/provider/wirecaptures/claude/{task_progress,
// can_use_tool_agent_id,forked_skill,background_tasks_control}_20260822
// .ndjson` — and the same shapes the parser's replay tests pin
// (`internal/provider/claude/subagent_visibility_replay_test.go`). The
// scenarios are written inline rather than added to the embedded library
// because they exist to drive ONE spec each; the library is for shapes
// more than one consumer replays.
//
// One deliberate deviation from the captures:
//
//   - `session_id` is omitted, except on `compactBoundaryLine`, which
//     carries the mock's own `${SESSION_ID}` because the app keeps a
//     compaction's SessionStart receipts under it. The mock owns the
//     session id, and a hard-coded one from a capture would make the app's
//     own session bookkeeping disagree with the process it is talking to.

import { expect, type Locator } from '@playwright/test';
import type { HarnessApp } from '../src/harness.js';
import type { SeedResult } from './fixtures.js';

// Following can move the timeline between two boundingBox calls.
export function completionGap(launch: Locator, card: Locator): Promise<number> {
  return launch.or(card).evaluateAll(nodes => {
    const result = nodes.find(node => node.getAttribute('data-testid') === 'subagent-group');
    const row = nodes.find(node => node !== result);
    if (nodes.length !== 2 || !row || !result) throw new Error('Expected one launch and its completion card');
    return result.getBoundingClientRect().top - row.getBoundingClientRect().bottom;
  });
}

// ---------------------------------------------------------------------
// Wire-line builders
// ---------------------------------------------------------------------

type Json = Record<string, unknown>;

function withParent(envelope: Json, parentToolUseId?: string): Json {
  return parentToolUseId ? { ...envelope, parent_tool_use_id: parentToolUseId } : envelope;
}

function j(envelope: Json): string {
  return JSON.stringify(envelope);
}

/** An assistant message whose single content block is a tool_use. */
export function toolUseLine(
  messageId: string,
  toolUseId: string,
  name: string,
  input: Json,
  parentToolUseId?: string,
): string {
  return j(
    withParent(
      {
        type: 'assistant',
        message: {
          id: messageId,
          role: 'assistant',
          model: 'claude-mock-1',
          content: [{ type: 'tool_use', id: toolUseId, name, input }],
        },
      },
      parentToolUseId,
    ),
  );
}

/** A `user` envelope carrying one tool_result block. */
export function toolResultLine(
  toolUseId: string,
  content: unknown,
  opts: {
    parentToolUseId?: string;
    isError?: boolean;
    toolUseResult?: unknown;
  } = {},
): string {
  const block: Json = { type: 'tool_result', tool_use_id: toolUseId, content };
  if (opts.isError) block.is_error = true;
  const envelope: Json = {
    type: 'user',
    message: { role: 'user', content: [block] },
  };
  if (opts.toolUseResult !== undefined) envelope.tool_use_result = opts.toolUseResult;
  return j(withParent(envelope, opts.parentToolUseId));
}

/**
 * The §E5 async-agent launch ack. The literal opening sentence and the
 * `agentId:` line are the parser's text fallback; the structured
 * `tool_use_result` is the primary signal, and `isAsync` is what marks
 * the launch row background.
 */
export function asyncAgentAckLine(
  toolUseId: string,
  agentId: string,
  description: string,
  parentToolUseId?: string,
): string {
  return toolResultLine(
    toolUseId,
    [
      {
        type: 'text',
        text:
          `Async agent launched successfully.\nagentId: ${agentId} (internal ID - do not mention to user.` +
          ` Use SendMessage with to: '${agentId}', summary: '<5-10 word recap>' to continue this agent.)`,
      },
    ],
    {
      parentToolUseId,
      toolUseResult: {
        isAsync: true,
        status: 'async_launched',
        agentId,
        description,
      },
    },
  );
}

/** Streamed assistant text: message_start … message_stop plus the
 * coalesced envelope the app dedupes against the registered message id. */
export function textLines(
  messageId: string,
  text: string,
  parentToolUseId?: string,
): string[] {
  const p = parentToolUseId ? { parent_tool_use_id: parentToolUseId } : {};
  return [
    j({ type: 'stream_event', event: 'message_start', ...p, data: { type: 'message_start', message: { id: messageId, role: 'assistant' } } }),
    j({ type: 'stream_event', event: 'content_block_start', ...p, data: { type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } } }),
    j({ type: 'stream_event', event: 'content_block_delta', ...p, data: { type: 'content_block_delta', delta: { type: 'text_delta', text } } }),
    j({ type: 'stream_event', event: 'content_block_stop', ...p, data: { type: 'content_block_stop', index: 0 } }),
    j({ type: 'stream_event', event: 'message_stop', ...p, data: { type: 'message_stop' } }),
    j(withParent({ type: 'assistant', message: { id: messageId, role: 'assistant', model: 'claude-mock-1', content: [{ type: 'text', text }] } }, parentToolUseId)),
  ];
}

/** The opening of a streamed text block that is still streaming: the
 * message and block starts and a first delta, with no stop. */
export function openTextLines(messageId: string, text: string, parentToolUseId?: string): string[] {
  return textLines(messageId, text, parentToolUseId).slice(0, 3);
}

/** The rest of a block openTextLines began: one more delta and the
 * stops. A top-level block also gets the coalesced envelope carrying the
 * whole text. A scoped block does not: the CLI delivers a subagent's text
 * whole, never streamed, so its stream events carry no item id to match
 * an envelope against, and a scoped stream here stands for any row an
 * agent holds open. */
export function finishTextLines(
  messageId: string,
  delta: string,
  fullText: string,
  parentToolUseId?: string,
): string[] {
  const p = parentToolUseId ? { parent_tool_use_id: parentToolUseId } : {};
  const rest = textLines(messageId, fullText, parentToolUseId).slice(3);
  return [
    j({ type: 'stream_event', event: 'content_block_delta', ...p, data: { type: 'content_block_delta', delta: { type: 'text_delta', text: delta } } }),
    ...(parentToolUseId ? rest.slice(0, 2) : rest),
  ];
}

/** Claude's `system/compact_boundary` for an automatic compaction. A
 * scenario's uuid may hold ${TURN}, so each turn's boundary is its own
 * row. */
export function compactBoundaryLine(uuid: string): string {
  return j({
    type: 'system',
    subtype: 'compact_boundary',
    session_id: '${SESSION_ID}',
    uuid,
    content: 'Context compacted',
    compact_metadata: { trigger: 'auto', pre_tokens: 312377, post_tokens: 22074 },
  });
}

/** Streamed thinking block, same framing contract as textLines. */
export function thinkingLines(
  messageId: string,
  thinking: string,
  parentToolUseId?: string,
): string[] {
  const p = parentToolUseId ? { parent_tool_use_id: parentToolUseId } : {};
  return [
    j({ type: 'stream_event', event: 'message_start', ...p, data: { type: 'message_start', message: { id: messageId, role: 'assistant' } } }),
    j({ type: 'stream_event', event: 'content_block_start', ...p, data: { type: 'content_block_start', index: 0, content_block: { type: 'thinking', thinking: '' } } }),
    j({ type: 'stream_event', event: 'content_block_delta', ...p, data: { type: 'content_block_delta', delta: { type: 'thinking_delta', thinking } } }),
    j({ type: 'stream_event', event: 'content_block_stop', ...p, data: { type: 'content_block_stop', index: 0 } }),
    j({ type: 'stream_event', event: 'message_stop', ...p, data: { type: 'message_stop' } }),
    j(withParent({ type: 'assistant', message: { id: messageId, role: 'assistant', model: 'claude-mock-1', content: [{ type: 'thinking', thinking }] } }, parentToolUseId)),
  ];
}

export function taskStartedLine(
  taskId: string,
  toolUseId: string,
  description: string,
  opts: { taskType?: string; ownedBySubagent?: boolean; prompt?: string; subagentType?: string } = {},
): string {
  // The CLI names the agent's own type on every task_started of it, the
  // launch's and each resume's.
  const envelope: Json = {
    type: 'system',
    subtype: 'task_started',
    task_id: taskId,
    description,
    subagent_type: opts.subagentType ?? 'general-purpose',
    task_type: opts.taskType ?? 'local_agent',
  };
  // A typed forked command's task names no tool_use (claude-wire.md §E9).
  if (toolUseId) envelope.tool_use_id = toolUseId;
  if (opts.ownedBySubagent) envelope.owned_by_subagent = true;
  if (opts.prompt) envelope.prompt = opts.prompt;
  return j(envelope);
}

/**
 * A SendMessage resume of an idle async agent (claude-wire.md §E6): the
 * resuming tool_use, the rebind `task_started` that binds the agent's task
 * to it with the message as its prompt, and the ack, which carries no
 * async marker. The resuming tool_use becomes the round's carrier.
 */
export function agentResumeLines(
  messageId: string,
  carrierToolUseId: string,
  taskId: string,
  description: string,
  message: string,
  subagentType?: string,
): string[] {
  const ack = `Agent "${taskId}" had no active task; resumed from transcript in the background with your message. You'll be notified when it finishes.`;
  return [
    toolUseLine(messageId, carrierToolUseId, 'SendMessage', { to: taskId, summary: 'follow up', message }),
    taskStartedLine(taskId, carrierToolUseId, description, { prompt: message, subagentType }),
    toolResultLine(carrierToolUseId, [{ type: 'text', text: JSON.stringify({ success: true, message: ack, resumedAgentId: taskId }) }], {
      toolUseResult: { success: true, message: ack, resumedAgentId: taskId },
    }),
  ];
}

/**
 * The wake of a parked async agent (claude-wire.md §E6b): a `local_agent`
 * `task_started` that names NO tool_use, carrying the owned shell's
 * notification as the prompt. The parser writes it as the wake row under
 * the agent's bound tool_use.
 */
export function agentWakeLine(
  taskId: string,
  description: string,
  shell: { taskId: string; toolUseId: string; status: string; summary: string },
): string {
  const prompt =
    `<task-notification>\n<task-id>${shell.taskId}</task-id>\n<tool-use-id>${shell.toolUseId}</tool-use-id>\n` +
    `<status>${shell.status}</status>\n<summary>${shell.summary}</summary>\n</task-notification>`;
  return j({
    type: 'system',
    subtype: 'task_started',
    task_id: taskId,
    description,
    subagent_type: 'general-purpose',
    is_backgrounded: true,
    spawn_depth: 1,
    task_type: 'local_agent',
    prompt,
  });
}

/** The Bash backgrounding ack a subagent's shell gets on the sidechain:
 * text only (Claude omits `tool_use_result` there), naming the task id
 * the later terminal carries. */
export function shellBackgroundAckLine(toolUseId: string, taskId: string, parentToolUseId: string): string {
  return toolResultLine(
    toolUseId,
    `Command running in background with ID: ${taskId}. Output is being written to: /tmp/tasks/${taskId}.output. You will be notified when it completes.`,
    { parentToolUseId },
  );
}

export function taskProgressLine(
  taskId: string,
  toolUseId: string,
  activity: string,
  usage: { total_tokens?: number; tool_uses?: number; duration_ms?: number },
  lastToolName: string,
): string {
  return j({
    type: 'system',
    subtype: 'task_progress',
    task_id: taskId,
    tool_use_id: toolUseId,
    description: activity,
    subagent_type: 'general-purpose',
    usage,
    last_tool_name: lastToolName,
  });
}

export function taskUpdatedLine(taskId: string, patch: Json): string {
  return j({ type: 'system', subtype: 'task_updated', task_id: taskId, patch });
}

export function backgroundTasksChangedLine(
  tasks: Array<{ task_id: string; task_type: string; description: string }>,
): string {
  return j({ type: 'system', subtype: 'background_tasks_changed', tasks });
}

export function taskNotificationLine(
  taskId: string,
  toolUseId: string,
  summary: string,
  opts: {
    outputFile?: string;
    usage?: { total_tokens?: number; tool_uses?: number; duration_ms?: number };
    uuid?: string;
  } = {},
): string {
  const envelope: Json = {
    type: 'system',
    subtype: 'task_notification',
    task_id: taskId,
    status: 'completed',
    summary,
    uuid: opts.uuid ?? `notify-${taskId}`,
  };
  // A woken agent's later stops name no tool_use (claude-wire.md §E6b).
  if (toolUseId) envelope.tool_use_id = toolUseId;
  if (opts.outputFile) envelope.output_file = opts.outputFile;
  if (opts.usage) envelope.usage = opts.usage;
  return j(envelope);
}

/**
 * The CLI's record that it dropped a parked agent's wake: the session
 * file's `queue-operation` removal of the command's notification, as
 * `--session-mirror` streams it (claude-wire.md §E6b, dropped wake;
 * `local_agent_dropped_wake_20261014.ndjson`).
 */
export function wakeDroppedMirrorLine(taskId: string, toolUseId: string, summary: string): string {
  const notification = [
    '<task-notification>',
    `<task-id>${taskId}</task-id>`,
    `<tool-use-id>${toolUseId}</tool-use-id>`,
    '<status>completed</status>',
    `<summary>${summary}</summary>`,
    '</task-notification>',
  ].join('\n');
  return j({
    type: 'transcript_mirror',
    filePath: '/home/user/.claude/projects/-work-repo/session.jsonl',
    entries: [
      { type: 'queue-operation', operation: 'enqueue', content: notification },
      { type: 'queue-operation', operation: 'remove', reason: 'agent_stopped', content: notification },
    ],
  });
}

/** `system/permission_denied` — a pre-ask refusal, scoped by agent_id. */
export function permissionDeniedLine(
  toolName: string,
  toolUseId: string,
  agentId: string,
  reason: string,
): string {
  return j({
    type: 'system',
    subtype: 'permission_denied',
    tool_name: toolName,
    tool_use_id: toolUseId,
    agent_id: agentId,
    decision_reason_type: 'rule',
    decision_reason: reason,
    message: `Permission to use ${toolName} has been denied.`,
    uuid: `pd-${toolUseId}`,
  });
}

export const RESULT_LINE = j({ type: 'result', subtype: 'success', is_error: false });

export function claudeUsageResult(inputTokens: number, outputTokens: number): string {
  return j({ type: 'result', subtype: 'success', is_error: false,
    usage: { input_tokens: inputTokens, output_tokens: outputTokens },
  });
}

// ---------------------------------------------------------------------
// Scenario / thread setup
// ---------------------------------------------------------------------

export interface ScenarioStep {
  emit?: { lines: string[]; delayBetweenMs?: number };
  waitSignal?: { name: string };
  writeFile?: { path: string; content: string; append?: boolean };
  /**
   * `control_request/can_use_tool`, answered by the app. `toolUseId` and
   * `agentId` are the correlation fields the real CLI carries; `agentId`
   * (the subagent's task id) is what scopes the prompt to a card.
   */
  approval?: {
    toolName: string;
    input?: Json;
    toolUseId?: string;
    agentId?: string;
    onAllow?: ScenarioStep[];
    onDeny?: ScenarioStep[];
    timeoutMs?: number;
  };
  delayMs?: number;
  /** A real MCP call against one of the app's MCP servers. */
  mcpCall?: { server: string; tool: string; args?: Json; toolUseId?: string; timeoutMs?: number };
  /** Consumes the input held under `holdQueuedInput` into the running turn. */
  drainQueuedInput?: true;
  /** Retires the input held under `holdQueuedInput` unrun (`cancelled`, no `started`). */
  cancelQueuedInput?: true;
  /** Ends the mock process: non-zero models a crash. */
  exit?: { code: number; flushDelayMs?: number };
}

export function claudeScenario(name: string, steps: ScenarioStep[]): unknown {
  return {
    version: 1,
    name,
    provider: 'claude',
    turns: [{ label: name, steps }],
    // These scenarios script exactly one turn; a stray second send must
    // not replay the whole agent fan-out on top of the first.
    afterTurns: 'silent',
  };
}

/** The mock's Claude-specific knobs (`scenario.ClaudeOptions`). */
export interface ClaudeScenarioOptions {
  /**
   * Hold a user envelope that arrives mid-turn. The turn's next
   * `drainQueuedInput` step consumes it into the running turn (the CLI's
   * mid-loop consumption); undrained, it is picked up as a turn of its own
   * when the running turn ends, after every row that turn still wrote (the
   * CLI's turn-pickup consumption). Off, the mock picks a mid-turn envelope
   * up at once.
   */
  holdQueuedInput?: boolean;
}

/** A Claude scenario of several turns, each consumed by one user message. */
export function claudeTurnsScenario(
  name: string,
  turns: ScenarioStep[][],
  claude?: ClaudeScenarioOptions,
): unknown {
  return {
    version: 1,
    name,
    provider: 'claude',
    turns: turns.map((steps, i) => ({ label: `${name}-${i + 1}`, steps })),
    afterTurns: 'silent',
    ...(claude ? { claude } : {}),
  };
}

/** Writes lines 5 ms apart, the rate the CLI writes a streaming turn. */
export function emit(lines: string[]): ScenarioStep {
  return { emit: { lines, delayBetweenMs: 5 } };
}

/**
 * Writes lines back to back. For fixtures of hundreds or thousands of lines
 * whose arrival rate is not under test, where `emit`'s 5 ms cadence would
 * cost seconds per thousand lines.
 */
export function emitBurst(lines: string[]): ScenarioStep {
  return { emit: { lines } };
}

/**
 * A project + a thread with one turn of seeded history, so the thread is
 * sidebar-visible (drafts are hidden) before any live turn runs. Live
 * progress ticks are in-memory frontend state, so these specs open the UI
 * FIRST and only then start the session — a tick emitted before the page
 * subscribed is simply gone.
 */
export async function seedAgentThread(
  harness: HarnessApp,
  projectName: string,
  title: string,
  provider: 'claude' | 'codex' = 'claude',
): Promise<string> {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: projectName,
        repo: { commits: [{ message: 'init', files: { 'README.md': '# fixture\n' } }] },
        threads: [
          {
            title,
            provider,
            turns: [{ userText: 'set the stage', items: [{ kind: 'assistant_text', summary: 'Ready.' }] }],
          },
        ],
      },
    ],
  });
  return seed.projects[0].threadIds[0];
}

/** Start the provider session and wait for the mock to register. */
export async function startMock(harness: HarnessApp, threadId: string): Promise<string> {
  await harness.startSession(threadId);
  const registered = await harness.waitForEvent<{ mockId: string }>(
    'harness:mock',
    (ev: any) => ev.report.kind === 'registered',
  );
  return registered.mockId;
}

export function advance(harness: HarnessApp, mockId: string, name: string): Promise<unknown> {
  return harness.rpc('HarnessMockCommand', mockId, { type: 'advance', name });
}

// The opening prompt can flush on this thread before the queued follow-up.
export async function waitForMessageFlush(harness: HarnessApp, threadId: string, message: string, timeout?: number) {
  type FlushedItem = { message: string; userItemId: string };
  const matches = (item: FlushedItem) => item.message === message;
  const { items } = await harness.waitForEvent<{ threadId: string; items: FlushedItem[] }>(
    'provider:queue_flushed',
    (ev) => ev.threadId === threadId && ev.items.some(matches),
    timeout,
  );
  return items.find(matches)!;
}

/**
 * Waits until the backend has flushed `message` AND the mock provider has
 * acknowledged holding it (`command_lifecycle: queued` for that exact row).
 * Releasing a gate into `drainQueuedInput` earlier can race the mock's stdin
 * reader and miss the message.
 */
export async function waitForMessageHeld(harness: HarnessApp, threadId: string, message: string, timeout = 30_000) {
  const flushed = await waitForMessageFlush(harness, threadId, message, timeout);
  await harness.waitForEvent<{ threadId?: string; state?: string; userItemId?: string }>(
    'provider:command_lifecycle',
    (ev) => ev.threadId === threadId && ev.state === 'queued' && ev.userItemId === flushed.userItemId,
    timeout,
  );
  return flushed;
}

/**
 * Waits until `count` messages are flushed on `threadId` (with none still
 * queued locally) AND every flushed row has the mock provider's `queued` ack.
 */
export async function waitForFlushedHeld(
  harness: HarnessApp,
  threadId: string,
  count: number,
  opts: { message?: string; timeout?: number } = {},
): Promise<void> {
  await expect
    .poll(async () => {
      const live = await harness.rpc<{ queueItems?: unknown[]; flushedItems?: Array<{ userItemId: string }> }>(
        'GetThreadLiveState',
        threadId,
      );
      if ((live.queueItems?.length ?? 0) > 0 || (live.flushedItems?.length ?? 0) !== count) return false;
      return (live.flushedItems ?? []).every(
        (item) =>
          harness.countEvents<{ threadId?: string; state?: string; userItemId?: string }>(
            'provider:command_lifecycle',
            (ev) => ev.threadId === threadId && ev.state === 'queued' && ev.userItemId === item.userItemId,
          ) > 0,
      );
    }, { message: opts.message ?? 'the mock never held every flushed message', timeout: opts.timeout ?? 30_000 })
    .toBe(true);
}

export function waitForGate(harness: HarnessApp, name: string): Promise<unknown> {
  return harness.waitForEvent(
    'harness:mock',
    (ev: any) => ev.report.kind === 'waiting_signal' && ev.report.detail === name,
  );
}

// ---------------------------------------------------------------------
// Item reads
// ---------------------------------------------------------------------

export interface Item {
  id: string;
  threadId: string;
  kind: string;
  status: string;
  summary: string;
  toolName?: string;
  parentId?: string;
  isBackground?: boolean;
  completionOf?: string;
  meta?: string;
  payloadKind?: string;
  payloadMeta?: string;
}

export function listItems(harness: HarnessApp, threadId: string): Promise<Item[]> {
  return harness.items<Item>(threadId, true);
}

export function itemMeta(item: Item | undefined): Record<string, unknown> {
  if (!item?.meta) return {};
  try {
    return JSON.parse(item.meta) as Record<string, unknown>;
  } catch {
    return {};
  }
}

/**
 * One `--session-mirror` frame carrying an agent's sidechain rows, as the
 * CLI writes them to `subagents/agent-<agentId>.jsonl`. Rows are
 * `isSidechain`, carry `agentId`, and chain by `parentUuid`. They carry no
 * timestamp, so the parser stamps each with its arrival time. The mirror
 * binds them to the launch the parser armed for `agentId` (the task id)
 * on `task_updated{is_backgrounded:true}`.
 *
 * A typed forked command's agent (claude-wire.md §E9) is proven by an
 * `agent_metadata` row with no `toolUseId` (`metadata`) and rows that name
 * the skill (`attributionSkill`). An agent launched inside it names its
 * launch on its metadata row (`metadataToolUseId`). Row uuids carry
 * `uuidPrefix`, so several frames of one agent stay distinct rows.
 */
export function transcriptMirrorLine(
  agentId: string,
  rows: Array<{
    text?: string;
    user?: string;
    tool?: { id: string; name: string; result: string };
    toolUse?: { id: string; name: string; input: Json };
    toolResult?: { id: string; result: string };
  }>,
  opts: { metadata?: boolean; metadataToolUseId?: string; attributionSkill?: string; uuidPrefix?: string } = {},
): string {
  const entries: Json[] = [];
  if (opts.metadata || opts.metadataToolUseId) {
    entries.push({
      type: 'agent_metadata',
      agentType: 'general-purpose',
      ...(opts.metadataToolUseId ? { toolUseId: opts.metadataToolUseId } : {}),
    });
  }
  const at = opts.uuidPrefix ?? 'm';
  let prev: string | null = null;
  const sidechain = {
    isSidechain: true,
    agentId,
    ...(opts.attributionSkill ? { attributionSkill: opts.attributionSkill } : {}),
  };
  const push = (uuid: string, role: 'assistant' | 'user', message: Json) => {
    entries.push({ type: role, uuid, parentUuid: prev, ...sidechain, message: { role, ...message } });
    prev = uuid;
  };
  let n = 0;
  for (const row of rows) {
    n += 1;
    if (row.user !== undefined) {
      push(`${at}-user-${n}`, 'user', { content: row.user });
    }
    if (row.text !== undefined) {
      push(`${at}-text-${n}`, 'assistant', {
        id: `msg-${at}-${n}`,
        model: 'claude-mock-1',
        content: [{ type: 'text', text: row.text }],
      });
    }
    const use =
      row.toolUse ?? (row.tool ? { id: row.tool.id, name: row.tool.name, input: { file_path: 'README.md' } } : undefined);
    if (use) {
      push(`${at}-tool-${n}`, 'assistant', {
        id: `msg-${at}-tool-${n}`,
        model: 'claude-mock-1',
        content: [{ type: 'tool_use', id: use.id, name: use.name, input: use.input }],
      });
    }
    const result = row.toolResult ?? (row.tool ? { id: row.tool.id, result: row.tool.result } : undefined);
    if (result) {
      push(`${at}-tool-res-${n}`, 'user', {
        content: [{ type: 'tool_result', tool_use_id: result.id, content: result.result }],
      });
    }
  }
  return j({
    type: 'transcript_mirror',
    filePath: `/mock/.claude/projects/mock/session/subagents/agent-${agentId}.jsonl`,
    entries,
  });
}
