// Scenario framing and wire narrowing shared by the thread-tools specs.
//
// A thread-tools spec drives the app through a mock provider that makes
// REAL MCP calls against `ao-thread-tools` (the scenario `mcpCall` /
// `mcpList` steps, docs/architecture/agent-harness.md). Everything here
// exists so a spec states which tools a turn calls and what the thread
// then says, instead of hand-writing provider frames per case.
//
// Scenario rules are scoped by the mock's cwd, which is the thread's
// workspace: two threads that must run different scripts have to live in
// different projects. Every helper takes that cwd explicitly.

import { expect } from '@playwright/test';

import type { HarnessApp, HarnessMockEventData } from '../src/harness.js';

export const THREAD_TOOLS_SERVER = 'ao-thread-tools';

export type ProviderName = 'claude' | 'codex';

/** One tool call a turn makes. */
export interface ToolCall {
  tool: string;
  /** The built-in MCP server to call; ao-thread-tools when omitted. */
  server?: string;
  args?: Record<string, unknown>;
  toolUseId?: string;
  /** Bounds the HTTP call. A parked wait needs its own value. */
  timeoutMs?: number;
}

/** A step inside one scripted turn. */
export type TurnStep =
  | { call: ToolCall }
  | { list: { server?: string; timeoutMs?: number } }
  | { capture: { var: string; from: string; pattern: string } }
  | { emitLines: string[] }
  /** A message of the turn that is not its last: its text, or its deltas in order. */
  | { say: string | MessagePart[] }
  /** Park the turn until the test advances the named gate. */
  | { gate: string }
  /** Claude under holdQueuedInput: consume every held message into this turn. */
  | { drainQueued: true }
  /** Ask the app for a decision and branch on it. */
  | { approval: ApprovalRequest }
  /** Claude: take input held under `holdQueuedInput` into the running turn. */
  | { drainQueuedInput: true }
  | { delayMs: number };

/** One provider approval a turn raises, with the branches it takes. */
export interface ApprovalRequest {
  toolName: string;
  input?: Record<string, unknown>;
  toolUseId?: string;
  onAllow?: TurnStep[];
  onDeny?: TurnStep[];
  timeoutMs?: number;
}

/** One delta of a streamed message, or a gate that holds the message open between two. */
export type MessagePart = string | { gate: string };

/** One scripted turn: its steps, then the assistant text it ends with. */
export interface ScriptedTurn {
  steps?: TurnStep[];
  /**
   * Final assistant text, as one delta or as its deltas in order. Empty
   * keeps the turn silent but complete.
   */
  text?: string | MessagePart[];
  /** Overrides the scenario's echoUserMessage for this turn. */
  echo?: boolean;
  /** Ends the turn failed with this provider error instead of with `text`. */
  fail?: string;
  /**
   * What the model does after a Stop hook blocks the turn's end (the
   * scenario turn's `continuation`): these steps, then a message with
   * `text`, in the same turn. Without it the model answers a block with
   * nothing.
   */
  continuation?: Pick<ScriptedTurn, 'steps' | 'text'>;
}

/**
 * The token line every agent-written message carries
 * (internal/threadtools/footer.go). A responder scenario captures the
 * token out of it the way a model reads it off the footer.
 */
export const FOOTER_TOKEN_PATTERN = 'thread_reply with token (\\S+),';

/** `thread_spawn` / `thread_send` / `thread_ask` answer JSON. */
export const RESULT_TOKEN_PATTERN = '"token":"([^"]+)"';
/** The thread id in a spawn answer. */
export const RESULT_THREAD_PATTERN = '"thread_id":"([^"]+)"';

function jsonString(value: string): string {
  return JSON.stringify(value);
}

/** A message's deltas in order, with its gates between them; an empty text has none. */
function messageParts(text: string | MessagePart[]): MessagePart[] {
  if (typeof text !== 'string') return text;
  return text === '' ? [] : [text];
}

function messageText(parts: MessagePart[]): string {
  return parts.map((part) => (typeof part === 'string' ? part : '')).join('');
}

/**
 * A Claude main-agent message in the CLI's order: the block's snapshot
 * comes before its stop. A message the model ended names `stop_reason`
 * `end_turn`, after which the CLI runs its Stop hooks; one the turn goes on
 * from names `tool_use`. No parts is a message with no content.
 */
function claudeMessage(parts: MessagePart[], id: string, stopReason: 'end_turn' | 'tool_use'): MessagePart[] {
  const stream = (event: string) => `{"type":"stream_event","event":${event},"parent_tool_use_id":null}`;
  const delta = (text: string) =>
    stream(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":${jsonString(text)}}}`);
  const content: MessagePart[] =
    parts.length === 0
      ? []
      : [
          stream('{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}'),
          ...parts.map((part) => (typeof part === 'string' ? delta(part) : part)),
          `{"type":"assistant","message":{"id":"${id}","role":"assistant","content":[{"type":"text","text":${jsonString(messageText(parts))}}]},"parent_tool_use_id":null}`,
          stream('{"type":"content_block_stop","index":0}'),
        ];
  return [
    stream(`{"type":"message_start","message":{"id":"${id}","role":"assistant"}}`),
    ...content,
    stream(`{"type":"message_delta","delta":{"stop_reason":"${stopReason}","stop_sequence":null}}`),
    stream('{"type":"message_stop"}'),
  ];
}

/** A Codex agent message item; none for no parts. */
function codexMessage(parts: MessagePart[], id: string): MessagePart[] {
  if (parts.length === 0) return [];
  const notify = (method: string, fields: string) =>
    `{"jsonrpc":"2.0","method":"${method}","params":{"threadId":"\${THREAD_ID}","turnId":"\${TURN_ID}",${fields}}}`;
  return [
    notify('item/started', `"item":{"type":"agentMessage","id":"${id}","status":"inProgress","text":""}`),
    ...parts.map((part) =>
      typeof part === 'string' ? notify('item/agentMessage/delta', `"itemId":"${id}","delta":${jsonString(part)}`) : part),
    notify('item/completed', `"item":{"type":"agentMessage","id":"${id}","status":"completed","text":${jsonString(messageText(parts))}}`),
  ];
}

/** The steps that write one message; the model ends the turn with it unless it goes on. */
function messageSteps(
  provider: ProviderName,
  text: string | MessagePart[],
  id: string,
  stopReason: 'end_turn' | 'tool_use' = 'end_turn',
): Array<Record<string, unknown>> {
  const parts = messageParts(text);
  const lines = provider === 'claude' ? claudeMessage(parts, id, stopReason) : codexMessage(parts, id);
  const steps: Array<Record<string, unknown>> = [];
  let run: string[] = [];
  const flush = () => {
    if (run.length > 0) steps.push({ emit: { lines: run } });
    run = [];
  };
  for (const line of lines) {
    if (typeof line === 'string') {
      run.push(line);
      continue;
    }
    flush();
    steps.push({ waitSignal: { name: line.gate } });
  }
  flush();
  return steps;
}

/**
 * The frame that closes a turn the model ended, which both providers' Stop
 * hooks run before.
 */
const TURN_END_LINE: Record<ProviderName, string> = {
  claude: '{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn"}',
  codex:
    '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"${THREAD_ID}","turn":{"id":"${TURN_ID}","status":"completed"}}}',
};

/** The provider's frames for a turn that ends failed. */
function failedTurnLines(provider: ProviderName, message: string): string[] {
  if (provider === 'claude') {
    return [`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":[${jsonString(message)}]}`];
  }
  return [
    `{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"\${THREAD_ID}","turn":{"id":"\${TURN_ID}","status":"failed","error":{"message":${jsonString(message)}}}}}`,
  ];
}

/** The steps of one turn or continuation; `id` prefixes the ids of the messages they write. */
function stepsJSON(provider: ProviderName, id: string, steps: TurnStep[]): Array<Record<string, unknown>> {
  return steps.flatMap((step, index) =>
    'say' in step
      ? messageSteps(provider, step.say, `${id}-${index + 1}`, 'tool_use')
      : [stepJSON(provider, `${id}-${index + 1}`, step)]);
}

function stepJSON(provider: ProviderName, id: string, step: Exclude<TurnStep, { say: unknown }>): Record<string, unknown> {
  if ('call' in step) {
    const { tool, server, args, toolUseId, timeoutMs } = step.call;
    return {
      mcpCall: {
        server: server ?? THREAD_TOOLS_SERVER,
        tool,
        args: args ?? {},
        ...(toolUseId ? { toolUseId } : {}),
        // A tool that parks needs a bound above its own wait; the
        // default is a minute (scenario.DefaultMcpCallTimeoutMs).
        ...(timeoutMs ? { timeoutMs } : {}),
      },
    };
  }
  if ('list' in step) {
    return {
      mcpList: {
        server: step.list.server ?? THREAD_TOOLS_SERVER,
        ...(step.list.timeoutMs ? { timeoutMs: step.list.timeoutMs } : {}),
      },
    };
  }
  if ('capture' in step) return { capture: step.capture };
  if ('gate' in step) return { waitSignal: { name: step.gate } };
  if ('drainQueued' in step) return { drainQueuedInput: true };
  if ('approval' in step) {
    const { toolName, input, toolUseId, onAllow, onDeny, timeoutMs } = step.approval;
    return {
      approval: {
        toolName,
        ...(input ? { input } : {}),
        ...(toolUseId ? { toolUseId } : {}),
        ...(onAllow ? { onAllow: stepsJSON(provider, `${id}-allow`, onAllow) } : {}),
        ...(onDeny ? { onDeny: stepsJSON(provider, `${id}-deny`, onDeny) } : {}),
        ...(timeoutMs ? { timeoutMs } : {}),
      },
    };
  }
  if ('emitLines' in step) return { emit: { lines: step.emitLines } };
  if ('drainQueuedInput' in step) return { drainQueuedInput: true };
  return { delayMs: step.delayMs };
}

/**
 * A scenario whose turns run thread tools and then answer.
 *
 * Claude frames its own assistant message; Codex opens the turn with
 * `turn/started` before any item, so the tool rows land inside a turn the
 * app has opened.
 */
export function threadToolsScenario(opts: {
  name: string;
  provider: ProviderName;
  turns: ScriptedTurn[];
  afterTurns?: 'repeatLast' | 'silent' | 'exit';
  /**
   * Codex: echo the turn's `userMessage` item with the caller's client id,
   * as a real app-server does for every turn. A queued message (a wake, a
   * reply) persists its row only on that echo. Claude's mock echoes on its
   * own.
   */
  echoUserMessage?: boolean;
  /**
   * Claude only: a message that arrives while a turn runs is held until that
   * turn ends and then opens a turn of its own, as the CLI picks a queued
   * message up. Off, the mock opens its turn at once, over the running one.
   */
  holdQueuedInput?: boolean;
  /** Codex only: JSON-RPC response templates by method. */
  codexResponses?: Record<string, string>;
}): Record<string, unknown> {
  const turns = opts.turns.map((turn, index) => {
    const steps: Array<Record<string, unknown>> = [];
    if (opts.provider === 'codex') {
      const lines = [
        '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"${THREAD_ID}","turn":{"id":"${TURN_ID}"}}}',
      ];
      // The echo's text is a placeholder: the app keys a queued message's
      // row on the client id and keeps its own text.
      if (turn.echo ?? opts.echoUserMessage) {
        lines.push(
          '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"${THREAD_ID}","turnId":"${TURN_ID}","item":{"type":"userMessage","id":"user-${TURN}","clientId":"${CLIENT_ID}","content":[{"type":"text","text":"echo"}]}}}',
        );
      }
      steps.push({ emit: { lines } });
    }
    const id = 'msg-${TURN}';
    steps.push(...stepsJSON(opts.provider, id, turn.steps ?? []));
    if (turn.fail === undefined) {
      const [last, ...before] = messageSteps(opts.provider, turn.text ?? '', id).reverse();
      const lines = (last as { emit?: { lines: string[] } } | undefined)?.emit?.lines ?? [];
      steps.push(...before.reverse(), { emit: { lines: [...lines, TURN_END_LINE[opts.provider]] } });
    } else {
      steps.push({ emit: { lines: failedTurnLines(opts.provider, turn.fail) } });
    }
    if (!turn.continuation) return { label: `${opts.name}-${index + 1}`, steps };
    // The model's next message after a block: its own id, and no terminal
    // frame, which the turn's steps write once the hooks allow.
    const next = turn.continuation;
    const continuedId = `${id}-continued`;
    const continuation = [
      ...stepsJSON(opts.provider, continuedId, next.steps ?? []),
      ...messageSteps(opts.provider, next.text ?? '', continuedId),
    ];
    return { label: `${opts.name}-${index + 1}`, steps, continuation };
  });
  return {
    version: 1,
    name: opts.name,
    description: `thread tools: ${opts.name}`,
    provider: opts.provider,
    turns,
    afterTurns: opts.afterTurns ?? 'repeatLast',
    ...(opts.holdQueuedInput ? { claude: { holdQueuedInput: true } } : {}),
    ...(opts.codexResponses ? { codex: { responses: opts.codexResponses } } : {}),
  };
}

/**
 * The app-server's refusal of a steer into a turn that cannot take input (a
 * review or a compaction). A message sent during such a turn stays on the
 * app's queue until the turn ends, which is the one state in which a queued
 * message can still be taken back.
 */
export const CODEX_STEER_NOT_STEERABLE = {
  'turn/steer':
    '{"jsonrpc":"2.0","id":${REQUEST_ID},"error":{"code":-32600,"message":"the active turn cannot be steered","data":{"codexErrorInfo":{"activeTurnNotSteerable":{"turnKind":"review"}}}}}',
};

/** A scenario that answers with text and calls nothing. */
export function plainScenario(opts: {
  name: string;
  provider: ProviderName;
  texts: string[];
  afterTurns?: 'repeatLast' | 'silent' | 'exit';
  /** Echo each user message, as a real CLI does; Codex needs it for an app-written message to show. */
  echoUserMessage?: boolean;
}): Record<string, unknown> {
  return threadToolsScenario({
    name: opts.name,
    provider: opts.provider,
    echoUserMessage: opts.echoUserMessage,
    turns: opts.texts.map((text) => ({ text })),
    afterTurns: opts.afterTurns,
  });
}

/** What a post asks of the user; `none` clears the thread's flag. */
export type PostNeeds = 'decision' | 'review' | 'problem' | 'none';

/** The text that posts `text` to the user from an assistant's thread. */
export function postText(text: string, needs?: PostNeeds): string {
  return `<ao:post${needs ? ` needs="${needs}"` : ''}>\n${text}\n</ao:post>`;
}

/** The text that ends an assistant's turn with nothing for the user. */
export const QUIET_END = '<ao:quiet/>';

/** A turn of an assistant's thread that answers by posting `text` after `steps`. */
export function postTurn(text: string, steps: TurnStep[] = [], needs?: PostNeeds): ScriptedTurn {
  return { steps, text: postText(text, needs) };
}

/** plainScenario for an assistant's thread: each text is a turn's post. */
export function postsScenario(opts: {
  name: string;
  provider: ProviderName;
  posts: string[];
  afterTurns?: 'repeatLast' | 'silent' | 'exit';
  echoUserMessage?: boolean;
}): Record<string, unknown> {
  return threadToolsScenario({
    name: opts.name,
    provider: opts.provider,
    echoUserMessage: opts.echoUserMessage,
    turns: opts.posts.map((text) => postTurn(text)),
    afterTurns: opts.afterTurns,
  });
}

/** Install a cwd-scoped rule. Every thread-tools spec scopes by workspace. */
export async function setScenario(
  harness: HarnessApp,
  cwd: string,
  scenario: Record<string, unknown>,
): Promise<void> {
  await harness.rpc('HarnessSetScenario', { cwd, scenario });
}

/**
 * The home of the assistant whose current thread is threadId: its
 * sessions run there, outside every project, so a scenario for them is set
 * on it.
 */
export async function assistantHome(harness: HarnessApp, threadId: string): Promise<string> {
  const agent = await harness.rpc<{ home: string } | null>('GetStandingAgent', threadId);
  if (!agent?.home) throw new Error(`thread ${threadId} is no assistant's current thread`);
  return agent.home;
}

/** The tool answer, decoded. A refusal carries `isError` and prose. */
export interface ToolAnswer<T = Record<string, unknown>> {
  isError: boolean;
  /** Raw answer text: a tool's JSON, or a refusal's prose. */
  text: string;
  /** Parsed JSON, or undefined for a refusal (which is prose). */
  value?: T;
}

/**
 * Await one tool's answer on the mock control channel.
 *
 * The answer is the only place a refusal's text exists: the tool result
 * frame carries it to the model, and the timeline shows a failed tool
 * row without the prose.
 */
export async function awaitToolAnswer<T = Record<string, unknown>>(
  harness: HarnessApp,
  filter: { tool: string; cwd?: string; mockId?: string; timeoutMs?: number },
): Promise<ToolAnswer<T>> {
  const event = await harness.awaitMcpResult({
    server: THREAD_TOOLS_SERVER,
    tool: filter.tool,
    cwd: filter.cwd,
    mockId: filter.mockId,
    timeoutMs: filter.timeoutMs,
  });
  const text = event.report.result ?? '';
  const answer: ToolAnswer<T> = { isError: Boolean(event.report.isError), text };
  if (!answer.isError) {
    try {
      answer.value = JSON.parse(text) as T;
    } catch {
      // A successful tool always answers JSON; leaving value unset makes
      // the spec's own assertion the failure rather than a parse throw.
    }
  }
  return answer;
}

/**
 * Await the next turn-end check of an assistant's session in `cwd` (any,
 * when omitted), and fail unless the turn ended with a post or a quiet end.
 * A turn with neither otherwise shows only later, as the "ended without
 * posting" problem flag, so a spec that relies on a post checks it here.
 */
export async function expectTurnAnswered(
  harness: HarnessApp,
  filter: { cwd?: string; timeoutMs?: number } = {},
): Promise<void> {
  const event = await harness.waitForEvent<HarnessMockEventData>(
    'harness:mock',
    (data) => data.report.kind === 'stop_hook' && (filter.cwd === undefined || data.cwd === filter.cwd),
    filter.timeoutMs ?? 60_000,
  );
  if (event.report.detail !== 'allow') {
    throw new Error(`a turn in ${filter.cwd ?? 'an assistant session'} ended with neither a post nor a quiet end: ${event.report.input ?? ''}`);
  }
}

/**
 * What a posts turn that ends with neither a post nor a quiet end is told,
 * once, through its provider's Stop hook (postsReminder in
 * internal/app/app_posts_hooks.go).
 */
export const POSTS_REMINDER =
  '[Agent Overflow] Put your answer between <ao:post> and </ao:post> on separate lines, or end with <ao:quiet/> alone. ' +
  'Ending without either flags this thread.';

/**
 * Whether a `harness:mock` event is a run of a Stop hook of a mock in cwd
 * (`stop_hook`) that ended as decision: `block`, which carries the
 * reason the model reads next as `report.input`, or `allow`.
 */
export function isStopHookRun(cwd: string, decision: 'block' | 'allow'): (event: HarnessMockEventData) => boolean {
  return (event) => event.report.kind === 'stop_hook' && event.cwd === cwd && event.report.detail === decision;
}

/**
 * The line a message Agent Overflow writes into a thread reaches the model
 * under, naming its sender, or the app itself with no sender
 * (agentmeta.WireText).
 */
export function aoMessageOpening(sender?: string): string {
  return sender === undefined
    ? '[Agent Overflow message. The user did not write it.]\n'
    : `[Agent Overflow message from ${sender}. The user did not write it.]\n`;
}

/** The line that closes such a message. */
export const AO_MESSAGE_CLOSING = '\n[End of Agent Overflow message]';

/**
 * Await the next input a mock takes whose text includes every part, from
 * the mock in `cwd` when one is named. `input` on the report is the text
 * the provider received for the turn.
 */
export async function awaitMockInput(
  harness: HarnessApp,
  filter: { includes: string | readonly string[]; cwd?: string; timeoutMs?: number },
): Promise<HarnessMockEventData> {
  const parts = typeof filter.includes === 'string' ? [filter.includes] : filter.includes;
  return await harness.waitForEvent<HarnessMockEventData>(
    'harness:mock',
    (ev) =>
      ev.report.kind === 'user_input' &&
      (filter.cwd === undefined || ev.cwd === filter.cwd) &&
      parts.every((part) => (ev.report.input ?? '').includes(part)),
    filter.timeoutMs ?? 60_000,
  );
}

/**
 * Await inputs the mock in `cwd` takes until every part has reached it, and
 * return, for each part, the input that carried it.
 *
 * Headless Claude takes every message one queue drain hands it as one input
 * (flushDispatchJoinsMessages, internal/app/app_flush_queue.go), so two
 * answers that wait at one turn boundary arrive in one input and two that
 * do not arrive in two. awaitMockInput once per part consumes a joined
 * input on the first part and then waits for one that never comes; this
 * consumes each input once, whatever it carries.
 */
export async function awaitInputsCarrying(
  harness: HarnessApp,
  filter: { cwd: string; parts: readonly string[]; timeoutMs?: number },
): Promise<Map<string, string>> {
  const deadline = Date.now() + (filter.timeoutMs ?? 60_000);
  const carried = new Map<string, string>();
  for (;;) {
    const missing = filter.parts.filter((part) => !carried.has(part));
    if (missing.length === 0) return carried;
    const event = await harness.waitForEvent<HarnessMockEventData>(
      'harness:mock',
      (ev) =>
        ev.report.kind === 'user_input' &&
        ev.cwd === filter.cwd &&
        missing.some((part) => (ev.report.input ?? '').includes(part)),
      Math.max(1, deadline - Date.now()),
    );
    const input = event.report.input ?? '';
    for (const part of missing) if (input.includes(part)) carried.set(part, input);
  }
}

/**
 * How many `queued` acks the Claude provider has written for the thread.
 * Every message gets one when it reaches the mock, the turn's own included,
 * so a send is held once the count passes what it was before the send.
 */
export function queuedAcks(harness: HarnessApp, threadId: string): number {
  return harness.countEvents<{ threadId: string; state: string }>(
    'provider:command_lifecycle',
    (ev) => ev.threadId === threadId && ev.state === 'queued',
  );
}

/** Release one parked `gate` step. */
export async function advanceGate(
  harness: HarnessApp,
  mockId: string,
  name: string,
): Promise<void> {
  await harness.rpc('HarnessMockCommand', mockId, { type: 'advance', name });
}

/** Wait until a mock parks on the named gate. */
export async function awaitGate(
  harness: HarnessApp,
  name: string,
  cwd?: string,
): Promise<{ mockId: string }> {
  return await harness.waitForEvent<{ mockId: string; cwd: string; report: { kind: string; detail?: string } }>(
    'harness:mock',
    (ev) =>
      ev.report.kind === 'waiting_signal' &&
      ev.report.detail === name &&
      (cwd === undefined || ev.cwd === cwd),
  );
}

/**
 * Release a responder parked on `responder.gate` once the call that asked
 * it has answered `backgrounded`.
 *
 * A spawn, send or new assistant without a wait reads its request once, as
 * it returns. A responder that settles before that read is answered in the
 * call's reply, and an answer delivered inline queues no message
 * (docs/specs/agent-thread-tools.md, "notify"). A test that waits for the
 * answer as a message parks its responder on a gate before it replies or
 * ends, and opens the gate here, so the call returns first by order rather
 * than by speed.
 */
export async function releaseAfterBackgrounded(
  answer: ToolAnswer<{ outcome?: string }>,
  responder: { harness: HarnessApp; gate: string; cwd: string },
): Promise<void> {
  expect(answer.isError, answer.text).toBe(false);
  expect(answer.value?.outcome, answer.text).toBe('backgrounded');
  const parked = await awaitGate(responder.harness, responder.gate, responder.cwd);
  await advanceGate(responder.harness, parked.mockId, responder.gate);
}

/** Thread row shape the specs read back through HarnessListThreadRows. */
export interface ThreadRow {
  id: string;
  title: string;
  mode: string;
  archived: boolean;
  projectId: string;
  groupId?: string;
  pinnedAt?: number | null;
  pinGroup?: number | null;
  workspacePath: string;
  worktreePath?: string;
  branch?: string;
  provider: string;
  model: string;
  runtimeMode: string;
  reasoningEffort: string;
  forkedFromThreadId?: string;
  placement: string;
  /** Set on the next thread New Thread, Same Assistant opened, until its first send. */
  nextOfAgentId?: string;
}

/**
 * New Thread, Same Assistant run to its end through the backend: it opens
 * the assistant's next thread and sends `text` there, the person's first
 * send, which moves the assistant to it (docs/specs/standing-agents.md,
 * "Next thread"). Returns the next thread.
 */
export async function handOffAssistant(harness: HarnessApp, threadId: string, text = 'Carry on.'): Promise<{ id: string }> {
  const next = await harness.rpc<{ id: string }>('StartNextAssistantThread', threadId);
  await harness.send(next.id, text);
  return next;
}

/** Every non-archived thread row the backend holds, drafts included. */
export async function threadRows(harness: HarnessApp): Promise<ThreadRow[]> {
  return await harness.rpc<ThreadRow[]>('HarnessListThreadRows');
}

/**
 * One filler line of a seeded payload's padding
 * (internal/harnessrpc.appendSeedPad). Every line is this wide, whichever
 * side it is on, so a fixture's own data sits at an offset a spec can
 * compute instead of searching for.
 */
const PAD_LINE_BYTES = 'pad before 000001: generated filler line\n'.length;

/** Padding of `bytes` rounds up to whole filler lines. */
function paddedBytes(bytes: number): number {
  return Math.ceil(bytes / PAD_LINE_BYTES) * PAD_LINE_BYTES;
}

/** A seeded thread plus what a spec has to know about it. */
export interface SeededThreadFixture {
  /** The `threads` entry of a HarnessSeed spec. */
  thread: Record<string, unknown>;
}

/** A thread near 38k items, with a marker at its head, middle and tail. */
export interface BigThreadFixture extends SeededThreadFixture {
  /** Items the thread holds, all told. */
  items: number;
  /** Turns the thread holds. */
  turns: number;
  /** Phrase in the first turn. */
  head: string;
  /** Phrase in the middle turn, which is what `around` is anchored on. */
  anchor: string;
  /** Phrase in the last turn. */
  tail: string;
  /** Items in the five-turn window `around` the anchor with context 2. */
  aroundItems: number;
}

/**
 * A thread of 38006 items: two blocks of a thousand bulk turns with one
 * distinctive turn at the head, the middle and the tail. `tag` makes every
 * marker unique, so a search that fans out over two computers can name the
 * one thread it means.
 */
export function bigThreadFixture(tag: string, title: string): BigThreadFixture {
  const bulkTurns = 1000;
  const bulkItems = 18;
  const bulk = {
    userText: 'keep sweeping',
    items: Array.from({ length: bulkItems }, (_unused, index) => ({
      kind: 'assistant_text',
      summary: `swept region ${index + 1}`,
    })),
    repeat: bulkTurns,
  };
  const head = `${tag}HEAD`;
  const anchor = `${tag}ANOMALY`;
  const tail = `${tag}TAIL`;
  return {
    thread: {
      title,
      provider: 'claude',
      turns: [
        {
          userText: 'begin the sweep',
          items: [{ kind: 'assistant_text', summary: `${head} sweep started` }],
        },
        bulk,
        {
          userText: 'what went wrong in the middle',
          items: [{ kind: 'assistant_text', summary: `${anchor} the scheduler stalled at tick 41` }],
        },
        bulk,
        {
          userText: 'wrap up',
          items: [{ kind: 'assistant_text', summary: `${tail} sweep complete` }],
        },
      ],
    },
    // Three single turns of two rows each, plus two blocks of a thousand
    // turns carrying a user row and eighteen answers.
    items: 3 * 2 + 2 * bulkTurns * (bulkItems + 1),
    turns: 3 + 2 * bulkTurns,
    head,
    anchor,
    tail,
    // context 2 takes the anchor turn and two bulk turns on each side.
    aroundItems: 2 + 4 * (bulkItems + 1),
  };
}

/** A thread whose one tool call holds a multi-megabyte output. */
export interface BigItemFixture extends SeededThreadFixture {
  /** The whole payload's size in bytes. */
  size: number;
  /** The phrase buried in the middle of it. */
  needle: string;
  /** Byte offset of `needle` inside the payload. */
  needleOffset: number;
}

/**
 * A tool output of about 4MB with one phrase buried halfway through it,
 * which is the only shape `thread_item`'s query and range reads exist for.
 */
export function bigItemFixture(tag: string, title: string): BigItemFixture {
  const needle = `${tag}NEEDLE panic: tokenizer overran the escape\n`;
  const padBefore = 2_000_000;
  const padAfter = 2_000_000;
  return {
    thread: {
      title,
      provider: 'codex',
      turns: [
        {
          userText: 'run the fuzzer and tell me what it found',
          items: [
            { kind: 'assistant_text', summary: 'It crashed; the log is long.' },
            {
              kind: 'tool_call',
              toolName: 'Bash',
              summary: 'go test -run Fuzz ./internal/lex',
              payload: { kind: 'tool_call_result', data: needle, padBefore, padAfter },
            },
          ],
        },
      ],
    },
    size: paddedBytes(padBefore) + needle.length + paddedBytes(padAfter),
    needle,
    needleOffset: paddedBytes(padBefore),
  };
}

/**
 * Wait for one thread's turn to finish.
 *
 * A thread that is still working refuses the next send, so a test that
 * drives several turns waits here between them. The thread id matters:
 * a harness shared by a whole spec file carries the completions of every
 * earlier test, and an unfiltered wait would consume one of those and
 * send into a turn that is still open.
 *
 * A turn a Stop, an archive or a session death cut off reports a completion
 * too, marked aborted. This wait passes it over: a test that ended a held
 * turn would otherwise take that event for the next turn's and go on while
 * the next turn runs. `awaitTurnInterrupted` waits for the cut.
 */
export async function awaitTurnCompleted(
  harness: HarnessApp,
  threadID: string,
  timeoutMs = 120_000,
): Promise<void> {
  await harness.waitForEvent<{ threadId?: string; aborted?: boolean }>(
    'provider:turn_completed',
    (data) => data.threadId === threadID && !data.aborted,
    timeoutMs,
  );
}

/** Wait for a Stop, an archive or a session death to cut one thread's turn off. */
export async function awaitTurnInterrupted(
  harness: HarnessApp,
  threadID: string,
  timeoutMs = 120_000,
): Promise<void> {
  await harness.waitForEvent<{ threadId?: string; aborted?: boolean }>(
    'provider:turn_completed',
    (data) => data.threadId === threadID && data.aborted === true,
    timeoutMs,
  );
}

/**
 * The cursor out of a paged answer.
 *
 * The alternation binds an empty ${CURSOR} on the final page, which
 * carries `done` and no cursor: a capture that matched nothing is a
 * fixture error, and the last call of a paging loop is not one.
 */
export const SHOW_CURSOR_PATTERN = '"cursor":"([^"]+)"|"done":true';

/** The item id of a tool call line a thread_show include tool_calls lists. */
export const TOOL_ROW_ID_PATTERN = '\\[tool ([^\\] ]+)\\]';

/** One provider's row of a thread_options answer, as far as efforts go. */
export interface ProviderOptionRow {
  provider: string;
  models: Array<{ model: string; efforts?: string[]; default_effort?: string }>;
}

/**
 * Per-model efforts, the half of a catalog a spawn's `effort` comes from.
 * Shared by the single-computer and the paired spec: the row a paired
 * computer answers with has the same shape as this computer's own.
 *
 * Efforts are the catalog's, not a list of the tool's own: a model that
 * offers no reasoning tiers (Claude Haiku 4.5) states none and marks no
 * default, and one that offers tiers marks its default among them. Both
 * providers offer tiers on at least one model, so an empty catalog cannot
 * pass this as "no model has efforts".
 */
export function expectEffortsPerModel(providers: ProviderOptionRow[]): void {
  for (const name of ['claude', 'codex']) {
    const entry = providers.find((row) => row.provider === name);
    expect(entry, `provider ${name}`).toBeDefined();
    expect(entry!.models.length).toBeGreaterThan(0);
    for (const model of entry!.models) {
      const efforts = model.efforts ?? [];
      const label = `${name}/${model.model} efforts`;
      if (efforts.length === 0) {
        expect(model.default_effort ?? '', label).toBe('');
        continue;
      }
      expect(efforts, label).toContain(model.default_effort);
    }
    const offered = entry!.models.filter((model) => (model.efforts ?? []).length > 0);
    expect(offered.length, `${name} models offering efforts`).toBeGreaterThan(0);
  }
}
