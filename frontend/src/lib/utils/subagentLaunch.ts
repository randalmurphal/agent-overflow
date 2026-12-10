// Provider-neutral subagent-launch predicate plus the Codex spawn-row
// label helpers it shares with `CollabToolRow`.
//
// `subagentLaunchInfo` is THE launch predicate: one function that answers
// "does this row anchor a subagent?" for every shape AO renders as an
// agent card (docs/specs/agent-visibility.md § "Anchor set"). Everything
// above it (the timeline tree in `utils/subagentGrouping.ts` and the
// agent pane) is provider-neutral and must key on this and nothing else,
// so a new launch shape lands in one place.
//
// The four shapes, and the wire fact each is read from:
//
//   - Claude `Agent` / `Task` tool_call: the ordinary subagent launch.
//     `isBackground` distinguishes awaited from async (claude-wire.md
//     §E5: the CLI stamps it from the `isAsync` / `async_launched` ack,
//     so a foreground launch is the ABSENCE of the flag, never `false`).
//   - Claude forked `Skill` tool_call: structural detection only, never
//     a skill-name list (claude-wire.md §E9). A fork is proven by any of
//     four signals, in cost order: a loaded child row attributed to the
//     Skill tool_use, the local_agent `task_type` the fork's own
//     `system/task_started` stamps (Claude 2.1.284+), the `skillFork`
//     stamp the parser writes from the completion's `tool_use_result
//     {status:"forked", agentId, commandName}`, or the backend's
//     `subagentDescendantCount` decoration (the main timeline loads no
//     children at all, so a live fork shows through the meta signals; a
//     history window has only the decoration). An INLINE skill has none
//     of them and is not a launch; it stays a plain tool row.
//   - Claude `SendMessage` background carrier: the §E6 resume rebind.
//     The parser marks the resuming tool_use backgrounded and triage
//     stamps the rebound `task_id` on it, so "backgrounded SendMessage
//     carrying a task id" is the carrier and nothing else is. A carrier
//     is the round's LIFECYCLE row only: the round's rows stay parented
//     to the original launch, which `agentScopeRootId` resolves from
//     `meta.transcript_root_id`.
//   - Codex `spawn_agent` (normalized to `toolName=collab_agent`): child
//     threads, always asynchronous.
//
// `ctx.hasChildren` is supplied by the caller because only the caller
// knows which rows are loaded; it is consulted ONLY for `Skill` rows, so
// a context that builds an index lazily pays nothing on a thread with no
// skills in the window.

import type { Item } from '../types/models';
import { parseJsonObject } from './parseJsonObject';
import { displayModelLabel } from './modelLabels';
import { effortLabel, joinLabelParts } from './effortLabels';
import { extractClaudeTaskID } from './claudeTaskMeta';
import { truncateEnd } from './truncate';
import {
  deriveClaudeSubagentLabel,
  knownEffort,
  readEffortAlternatives,
  readClaudeSubagentInputFromStrings,
  titleCaseClaudeSubagentToken,
} from './claudeSubagentLabel';

interface ParsedCodexSubagentInput {
  tool: string;
  activityKind: string;
  prompt: string;
  model: string;
  reasoningEffort: string;
  receiverThreadIds: string[];
  agentNickname: string;
  agentRole: string;
  agentPath: string;
}

export interface CodexSubagentLaunchInfo extends ParsedCodexSubagentInput {
  /**
   * `Heisenberg [migration_bridge]`: the Codex-generated nickname, then
   * the parent-chosen task name (the agent path's tail) in brackets.
   * Either half alone when the other is missing. A V1 spawn has no task
   * name and brackets its role instead.
   */
  agentLabel: string;
  /** The task name alone (`migration_bridge`); empty when Codex sent none. */
  taskLabel: string;
  modelAffix: string;
  title: string;
}

function parsedInput(item: Item): Record<string, unknown> {
  const payloadInput = parseJsonObject(item.payloadMeta)?.input;
  if (isObjectInput(payloadInput)) return payloadInput;
  const metaInput = parseJsonObject(item.meta)?.input;
  return isObjectInput(metaInput) ? metaInput : {};
}

function isObjectInput(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function isSpawnAgentTool(raw: string): boolean {
  return raw === '' || raw === 'spawn_agent' || raw === 'spawnAgent';
}

function stringValue(input: Record<string, unknown>, ...keys: string[]): string {
  for (const key of keys) {
    const value = input[key];
    if (typeof value === 'string' && value.trim()) return value.trim();
  }
  return '';
}

function stringArray(input: Record<string, unknown>, key: string): string[] {
  const value = input[key];
  return Array.isArray(value)
    ? value.filter((entry): entry is string => typeof entry === 'string' && entry.trim().length > 0)
    : [];
}

function parseCodexSubagentInput(item: Item): ParsedCodexSubagentInput {
  const input = parsedInput(item);
  return {
    tool: stringValue(input, 'tool'),
    activityKind: stringValue(input, 'activityKind'),
    prompt: stringValue(input, 'prompt'),
    model: stringValue(input, 'model'),
    reasoningEffort: stringValue(input, 'reasoningEffort', 'reasoning_effort'),
    receiverThreadIds: stringArray(input, 'receiverThreadIds'),
    agentNickname: stringValue(input, 'newAgentNickname', 'agentNickname', 'nickname'),
    agentRole: stringValue(input, 'newAgentRole', 'agentRole', 'agent_type', 'agentType'),
    agentPath: stringValue(input, 'taskName', 'agentPath', 'task_name', 'agent_path'),
  };
}

export function agentPathLabel(agentPath: string): string {
  const segments = agentPath.split('/').map((segment) => segment.trim()).filter(Boolean);
  return segments.at(-1) ?? '';
}

/**
 * `name [qualifier]`, but only when the two actually differ. The
 * qualifier is the V2 task name or the V1 role; "reviewer [reviewer]" is
 * noise that also costs the row its truncation budget. Matched
 * case-insensitively: the nickname is free-form text, the qualifier a slug.
 */
export function codexSubagentDisplayLabel(label: string, role: string, fallback: string): string {
  const base = label.trim() || fallback.trim() || 'agent';
  const roleLabel = role.trim();
  if (!roleLabel || roleLabel.toLowerCase() === base.toLowerCase()) return base;
  return `${base} [${roleLabel}]`;
}

export function codexModelEffortAffix(model: string, reasoningEffort: string): string {
  const modelLabel = model ? displayModelLabel('codex', model) : '';
  return joinLabelParts(modelLabel, effortLabel(reasoningEffort.trim()));
}

export function codexAgentMetadataAffix(role: string, model: string, reasoningEffort: string): string {
  const modelLabel = model ? displayModelLabel('codex', model) : '';
  return joinLabelParts(role.trim() || 'default', modelLabel, effortLabel(reasoningEffort.trim()));
}

/**
 * Codex's spawned-child launch is normalized as `toolName=collab_agent`.
 * Other collab controls use dedicated tool names (`send_input`, `wait_agent`,
 * etc.), so a collab_agent row is the stable frontend signal for the spawn
 * card. If metadata carries the raw collab tool, require it to be spawn_agent.
 */
export function isCodexSubagentLaunchItem(item: Item): boolean {
  if (item.kind !== 'tool_call') return false;
  if ((item.toolName ?? '').trim() !== 'collab_agent') return false;
  return isSpawnAgentTool(parseCodexSubagentInput(item).tool);
}

export function codexSubagentLaunchInfo(item: Item): CodexSubagentLaunchInfo {
  const parsed = parseCodexSubagentInput(item);
  const isV2Activity = parsed.activityKind !== '';
  const failedWithoutReceiver =
    parsed.receiverThreadIds.length === 0 &&
    (item.status === 'errored' || item.status === 'killed' || item.status === 'declined');
  const fallbackLabel = agentPathLabel(parsed.agentPath) || (
    parsed.receiverThreadIds.length === 1
      ? 'Agent'
      : parsed.receiverThreadIds.length > 1
        ? `${parsed.receiverThreadIds.length} agents`
        : 'agent'
  );
  const taskLabel = agentPathLabel(parsed.agentPath);
  // V2 brackets the task name; its role rides in the affix. V1 has no
  // task name and brackets the role.
  const agentLabel = isV2Activity
    ? codexSubagentDisplayLabel(parsed.agentNickname, taskLabel, fallbackLabel)
    : codexSubagentDisplayLabel(parsed.agentNickname, parsed.agentRole, fallbackLabel);
  const modelAffix = isV2Activity
    ? codexAgentMetadataAffix(parsed.agentRole, parsed.model, parsed.reasoningEffort)
    : codexModelEffortAffix(parsed.model, parsed.reasoningEffort);
  return {
    ...parsed,
    prompt: isV2Activity ? '' : parsed.prompt,
    agentRole: isV2Activity ? parsed.agentRole || 'default' : parsed.agentRole,
    agentLabel,
    taskLabel,
    modelAffix,
    title: failedWithoutReceiver ? 'Agent spawn failed' : `Spawned ${agentLabel}`,
  };
}

export function codexSubagentReceiverLabels(items: readonly Item[]): Map<string, string> {
  const labels = new Map<string, string>();
  for (const item of items) {
    if (!isCodexSubagentLaunchItem(item)) continue;
    const launchInfo = codexSubagentLaunchInfo(item);
    for (const receiverThreadId of launchInfo.receiverThreadIds) {
      labels.set(receiverThreadId, launchInfo.agentLabel);
    }
  }
  return labels;
}

export const EMPTY_SUBAGENT_LABELS: ReadonlyMap<string, string> = new Map();

export function sameStringMap(
  a: ReadonlyMap<string, string>,
  b: ReadonlyMap<string, string>,
): boolean {
  if (a === b) return true;
  if (a.size !== b.size) return false;
  for (const [key, value] of a) {
    if (!b.has(key) || b.get(key) !== value) return false;
  }
  return true;
}

/**
 * Builds a single-pass map from subagent conversation/task id to display label
 * across loaded launch rows. Preserves Codex's exact nickname/path rules while
 * adding Claude and Antigravity launch/carrier labels (`Agent`, `Task`, and
 * background `SendMessage` resume carriers). Non-launch tool calls that merely
 * reference a task id are excluded so labels only come from actual launches.
 * Returns the shared EMPTY_SUBAGENT_LABELS instance when no labels are present
 * so callers avoid per-revision allocations and Svelte prop churn.
 */
export function subagentDisplayLabels(
  items: readonly Item[],
  threadProvider?: string,
): ReadonlyMap<string, string> {
  if (items.length === 0) return EMPTY_SUBAGENT_LABELS;
  let labels: Map<string, string> | null = null;
  const isCodex = threadProvider === 'codex';
  for (const item of items) {
    if (item.kind !== 'tool_call') continue;
    if (isCodexSubagentLaunchItem(item)) {
      const launchInfo = codexSubagentLaunchInfo(item);
      for (const receiverThreadId of launchInfo.receiverThreadIds) {
        if (!labels) labels = new Map<string, string>();
        labels.set(receiverThreadId, launchInfo.agentLabel);
      }
      continue;
    }
    if (isCodex) continue;
    const toolName = (item.toolName ?? '').trim();
    const isAgentLaunch = toolName === 'Agent' || toolName === 'Task';
    const isResumeCarrier = !isAgentLaunch && isClaudeResumeCarrierItem(item);
    if (!isAgentLaunch && !isResumeCarrier) continue;
    const meta = parseJsonObject(item.meta);
    const taskId = extractClaudeTaskID(item)
      ?? (typeof meta?.agent_id === 'string' && meta.agent_id.trim() ? meta.agent_id.trim() : null);
    if (!taskId || labels?.has(taskId)) continue;
    let label = '';
    if (isResumeCarrier) {
      const identity = claudeResumeCarrierIdentity(item);
      label = identity.description || (identity.name !== 'Agent' ? identity.name : '');
    } else {
      const input = readClaudeSubagentInputFromStrings(item.payloadMeta, item.meta);
      label = trimmedInputString(input, 'description')
        || (typeof meta?.description === 'string' ? meta.description.trim() : '')
        || trimmedInputString(input, 'subagent_type')
        || (typeof meta?.subagent_type === 'string' ? meta.subagent_type.trim() : '');
    }
    if (label) {
      if (!labels) labels = new Map<string, string>();
      labels.set(taskId, label);
    }
  }
  return labels ?? EMPTY_SUBAGENT_LABELS;
}

// ---------------------------------------------------------------------
// Provider-neutral launch predicate
// ---------------------------------------------------------------------

/**
 * What kind of node a launch anchors. `agent` is a conversational
 * subagent (Claude `Agent`/`Task`, a resumed async agent, a Codex
 * spawned child); `skill` is a forked Skill, which runs as a subagent
 * whose context is a copy of the parent's (claude-wire.md §E9) and has
 * no task id, so it can never be killed or backgrounded by id.
 */
export type SubagentLaunchKind = 'agent' | 'skill';

export interface SubagentLaunchInfo {
  kind: SubagentLaunchKind;
  provider: 'claude' | 'codex' | 'agy';
  /**
   * The launch runs asynchronously: the main turn is not blocked on it.
   * Codex children are always async; a Claude agent is async when the CLI
   * stamped `is_background` (an explicit `run_in_background`, the §E5
   * async ack, or a mid-flight `background_tasks` control_request).
   */
  background: boolean;
  /** Display name for the card header (`Explore`, `code-review`, …). */
  name: string;
  /** Effective model when the provider reports the child-specific choice. */
  model?: string;
  /** Codex's effective reasoning effort, read with the model. */
  reasoningEffort?: string;
  /** Claude's `subagent_type` when the launch input carried one. */
  agentType?: string;
}

/**
 * What the predicate needs from the caller: whether any LOADED row is
 * attributed to `itemId`. Only forked-Skill detection consults it.
 * `threadProvider` disambiguates shared normalized tool names (e.g. `Agent`
 * from both Claude and Antigravity) when older persisted rows lack
 * `meta.provider`.
 */
export interface SubagentLaunchContext {
  hasChildren(itemId: string): boolean;
  threadProvider?: string;
}

/**
 * The provider whose `Agent`/`Task` wire a Claude-shaped launch speaks.
 * Antigravity normalizes its subagents onto the same tool names: its rows
 * carry `meta.provider`, and older ones only the thread's provider.
 */
export function agentToolProvider(
  threadProvider: string | undefined,
  meta: Record<string, unknown> | null,
): 'claude' | 'agy' {
  return threadProvider === 'agy' || meta?.provider === 'agy' ? 'agy' : 'claude';
}

/**
 * The provider a subagent card reads its launch as: Antigravity's on an
 * Antigravity thread, else the launch's own, else Claude's.
 */
export function subagentProvider(
  threadProvider: string | undefined,
  launch: SubagentLaunchInfo | null,
): SubagentLaunchInfo['provider'] {
  return threadProvider === 'agy' ? 'agy' : (launch?.provider ?? 'claude');
}

/**
 * Context for callers with no loaded rows to offer (a single row read in
 * isolation: a tray entry, a background-section entry). Forked skills
 * then rest on their two meta signals, which is exactly the cold-thread
 * case those surfaces are in anyway.
 */
export const NO_LOADED_SUBAGENT_CHILDREN: SubagentLaunchContext = {
  hasChildren: () => false,
};

/**
 * Build a context over a list of loaded items. The parent-id index is
 * built on FIRST USE, not eagerly: `subagentLaunchInfo` reaches
 * `hasChildren` only for `Skill` rows, so a window with none never pays
 * for the pass.
 */
export function subagentLaunchContextFrom(
  items: readonly Item[],
): SubagentLaunchContext {
  let parentIds: Set<string> | null = null;
  return {
    hasChildren(itemId: string): boolean {
      if (parentIds === null) {
        parentIds = new Set<string>();
        for (const item of items) {
          const parentId = item.parentId ?? '';
          if (parentId) parentIds.add(parentId);
        }
      }
      return parentIds.has(itemId);
    },
  };
}

/**
 * Meta key the store stamps on every anchor it finds children for
 * (internal/store/subagent_items.go `decorateSubagentAnchors`). Read here
 * rather than in `subagentGrouping.ts` because forked-Skill detection is
 * one of its two consumers and this module must not import upward into
 * the grouping pass.
 */
export function subagentDescendantCountFromMeta(
  meta: Record<string, unknown> | null,
): number {
  const raw = meta?.subagentDescendantCount;
  return typeof raw === 'number' && Number.isFinite(raw) && raw > 0
    ? Math.floor(raw)
    : 0;
}

/**
 * Cheap tool-name prefilter: a strict SUPERSET of `subagentLaunchInfo`,
 * parsing no meta. Used by the grouping pass's no-signal fast path, which
 * only has to be conservative: a false positive costs one grouping walk,
 * a false negative would render a launch as a leaf.
 */
export function isPotentialSubagentLaunch(item: Item): boolean {
  if (item.kind !== 'tool_call') return false;
  const toolName = (item.toolName ?? '').trim();
  return (
    toolName === 'Agent'
    || toolName === 'Task'
    || toolName === 'Skill'
    || toolName === 'SendMessage'
    || toolName === 'collab_agent'
    || toolName === 'codex_review'
  );
}

function trimmedInputString(
  input: Record<string, unknown> | null,
  key: string,
): string {
  const value = input?.[key];
  return typeof value === 'string' ? value.trim() : '';
}

/**
 * Structural fork detection (claude-wire.md §E9): "did this Skill fork"
 * is answered by attribution and by the completion's `status:"forked"`,
 * never by a skill-name list. Four signals, checked cheapest first:
 *
 *  1. a loaded row is attributed to the Skill tool_use;
 *  2. `meta.task_type: "local_agent"`, the fork's own task, which its
 *     `system/task_started` stamps before any child row exists;
 *  3. `meta.skillFork`, what the parser stamps from the fork's
 *     completion (`{agentId, commandName}`), which survives on the launch
 *     row because triage merges completion meta into it;
 *  4. the backend's descendant-count decoration, stamped on history loads
 *     and on the row triage re-pushes once children are written; the main
 *     timeline loads no child rows at all.
 */
function isForkedSkillLaunch(item: Item, ctx: SubagentLaunchContext): boolean {
  return ctx.hasChildren(item.id) || hasForkedSkillMeta(item);
}

/**
 * Signals 2 to 4 of `isForkedSkillLaunch`: the ones a `Skill` row carries
 * on itself. Shared with `itemTimelineStructureChanged`, because a Skill
 * row that gains one becomes a card with no child row loading.
 */
export function hasForkedSkillMeta(item: Item): boolean {
  const meta = parseJsonObject(item.meta);
  // A fork's own `system/task_started` (Claude 2.1.284+) stamps its
  // local_agent task before any child row exists.
  if (meta?.task_type === 'local_agent') return true;
  const fork = meta?.skillFork;
  if (fork !== null && typeof fork === 'object' && !Array.isArray(fork)) return true;
  return subagentDescendantCountFromMeta(meta) > 0;
}

function forkedSkillName(item: Item): string {
  const input = readClaudeSubagentInputFromStrings(item.payloadMeta, item.meta);
  const fromInput = trimmedInputString(input, 'skill') || trimmedInputString(input, 'command');
  if (fromInput) return fromInput;
  const fork = parseJsonObject(item.meta)?.skillFork;
  if (fork !== null && typeof fork === 'object' && !Array.isArray(fork)) {
    const commandName = (fork as Record<string, unknown>).commandName;
    if (typeof commandName === 'string' && commandName.trim()) return commandName.trim();
  }
  return 'Skill';
}

/**
 * A §E6 resume carrier: the `SendMessage` tool_use Claude rebound an idle
 * async agent's task onto. The parser marks it backgrounded and triage
 * stamps the rebound `task_id`, so "backgrounded SendMessage carrying a
 * task id" is the carrier and nothing else is; an ordinary SendMessage
 * (a cross-session peer message) is neither and stays a plain tool row.
 */
export function isClaudeResumeCarrierItem(item: Item): boolean {
  if (item.kind !== 'tool_call') return false;
  if ((item.toolName ?? '').trim() !== 'SendMessage') return false;
  if (item.isBackground !== true) return false;
  return extractClaudeTaskID(item) !== null;
}

/**
 * The ORIGINAL launch a resume carrier's round belongs to, or '' for
 * every other row (claude-wire.md §E6). Claude parents a resumed round's
 * rows (tool calls, prose, nested launches, background Bash) to the
 * launch that STARTED the agent, in every round; only the task
 * LIFECYCLE (progress ticks, the terminal, Stop) rebinds onto the
 * carrier. Triage stamps the original's id as `meta.transcript_root_id`,
 * and for round 3+ it still names the ORIGINAL, never the previous
 * carrier, so the chain is one hop deep by construction.
 */
export function claudeResumeTranscriptRootId(item: Item): string {
  if (!isClaudeResumeCarrierItem(item)) return '';
  const root = parseJsonObject(item.meta)?.transcript_root_id;
  if (typeof root !== 'string') return '';
  const trimmed = root.trim();
  return trimmed && trimmed !== item.id ? trimmed : '';
}

/**
 * THE agent-scope resolver: the id whose SUBTREE is this launch's
 * transcript. Every surface that opens or hydrates an agent scope goes
 * through it (the row door, the card, the tray, the pane), so a resumed
 * agent's pane, hydration and breadcrumb all land on the one row the
 * rounds are parented to. Identity (name, description, model) stays with
 * whatever row the caller was looking at; only the SCOPE moves.
 */
export function agentScopeRootId(item: Item): string {
  return claudeResumeTranscriptRootId(item) || item.id;
}

export interface ClaudeResumeCarrierIdentity {
  /** Display name: title-cased `subagent_type`, else the description. */
  name: string;
  /** The ORIGINAL agent's `subagent_type` slug ('' when unstamped). */
  agentType: string;
  /** The ORIGINAL agent's model ('' when unstamped). */
  model: string;
  /**
   * The effort slug this resumed round runs at: the carrier's `run_effort`,
   * which the round's request reported, else the effort the original
   * launch named, else the carrier's own `inherited_effort` ('' when
   * unknown).
   */
  effort: string;
  /** Higher tiers the sender may have been at instead of `effort`. */
  effortAlternatives: string[];
  /**
   * The one-line task beside the name: the original launch description.
   * Empty when the description already IS the name (no `subagent_type`
   * stamp), so a card never renders the same line twice.
   */
  description: string;
}

/**
 * Identity for a §E6 resume carrier. The resuming tool is a
 * `SendMessage`, so its own input says nothing about the agent; the
 * parser stamps the ORIGINAL agent's `subagent_type` + `description` off
 * the rebind `task_started` with its own `inherited_effort`, triage copies
 * `subagent_model` and the launch's named `subagent_effort` from the
 * original launch row in the keep-running flip,
 * and the row Summary is
 * rewritten to `Agent: <description>`. Read the stamps first, fall back
 * to un-prefixing the summary, and never render the bare tool name.
 */
const RESUME_SUMMARY_PREFIX = 'Agent: ';

export function claudeResumeCarrierIdentity(item: Item): ClaudeResumeCarrierIdentity {
  const meta = parseJsonObject(item.meta);
  const agentType =
    typeof meta?.subagent_type === 'string' ? meta.subagent_type.trim() : '';
  const model =
    typeof meta?.subagent_model === 'string' ? meta.subagent_model.trim() : '';
  const namedEffort =
    typeof meta?.subagent_effort === 'string' ? meta.subagent_effort.trim() : '';
  const inheritedEffort =
    typeof meta?.inherited_effort === 'string' ? meta.inherited_effort.trim() : '';
  const ran = typeof meta?.run_effort === 'string' ? meta.run_effort.trim() : undefined;
  const effort = ran ?? knownEffort(namedEffort) ?? inheritedEffort;
  const effortAlternatives = ran !== undefined || namedEffort ? [] : readEffortAlternatives(meta);
  let description =
    typeof meta?.description === 'string' ? meta.description.trim() : '';
  if (!description) {
    const summary = (item.summary ?? '').trim();
    if (summary.startsWith(RESUME_SUMMARY_PREFIX)) {
      description = summary.slice(RESUME_SUMMARY_PREFIX.length).trim();
    }
  }
  const name = agentType
    ? titleCaseClaudeSubagentToken(agentType)
    : description || 'Agent';
  return { name, agentType, model, effort, effortAlternatives, description: agentType ? description : '' };
}

/**
 * Whether a launch runs DETACHED from the main turn, stamped at launch
 * (the §E5 async ack, an explicit `run_in_background`, a Codex spawn, a
 * SendMessage resume carrier) or mid-flight (the background button /
 * Ctrl+B, which triage stamps on the launch row as
 * `meta.subagentBackgroundedAt`).
 *
 * The one rule the card and the grouping share for "does this launch keep
 * its pre-card launch row?": a detached launch's row never changes after
 * the spawn (the tray invariant: it stays `running` forever and its
 * outcome lands on a separate `complete:<id>` sibling), so it is never a
 * group. A Claude detached launch's card sits at its completion point
 * (`SubagentGroupNode.anchor`); a Codex spawn has no card.
 */
export function launchRunsDetached(
  info: SubagentLaunchInfo | null,
  meta: Record<string, unknown> | null,
): boolean {
  return info?.background === true || meta?.subagentBackgroundedAt !== undefined;
}

/**
 * THE launch predicate. Returns null for every row that does not anchor a
 * subagent, including an inline (non-forking) `Skill` and a
 * `SendMessage` that is just a message.
 */
export function subagentLaunchInfo(
  item: Item,
  ctx: SubagentLaunchContext,
): SubagentLaunchInfo | null {
  if (item.kind !== 'tool_call') return null;
  const toolName = (item.toolName ?? '').trim();

  if (toolName === 'Agent' || toolName === 'Task') {
    const input = readClaudeSubagentInputFromStrings(item.payloadMeta, item.meta);
    const agentType = trimmedInputString(input, 'subagent_type');
    const provider = agentToolProvider(ctx.threadProvider, parseJsonObject(item.meta));
    return {
      kind: 'agent',
      provider,
      // Optional on the wire: undefined and false both mean awaited, so
      // this is deliberately not a strict `=== false` negation.
      background: item.isBackground === true,
      // `Task` is the older name for the same tool; both resolve through
      // the `Agent` label rules so one launch never renders two ways.
      name: deriveClaudeSubagentLabel(input, 'Agent'),
      ...(agentType ? { agentType } : {}),
    };
  }

  if (toolName === 'Skill') {
    if (!isForkedSkillLaunch(item, ctx)) return null;
    return {
      kind: 'skill',
      provider: 'claude',
      background: item.isBackground === true,
      name: forkedSkillName(item),
    };
  }

  if (toolName === 'SendMessage') {
    // A resume carrier is backgrounded AND bound to the resumed agent's
    // task id; an ordinary SendMessage is neither.
    if (!isClaudeResumeCarrierItem(item)) return null;
    const identity = claudeResumeCarrierIdentity(item);
    const provider = agentToolProvider(ctx.threadProvider, parseJsonObject(item.meta));
    return {
      kind: 'agent',
      provider,
      background: true,
      name: identity.name,
      ...(identity.model ? { model: identity.model } : {}),
      ...(identity.agentType ? { agentType: identity.agentType } : {}),
    };
  }

  if (isCodexSubagentLaunchItem(item)) {
    const codex = codexSubagentLaunchInfo(item);
    const agentType = codex.agentRole.trim();
    return {
      kind: 'agent',
      provider: 'codex',
      // Codex children are their own threads; the parent never awaits one
      // inline, it waits on them explicitly through `wait_agent`.
      background: true,
      name: codex.agentLabel,
      ...(codex.model ? { model: codex.model } : {}),
      ...(codex.reasoningEffort ? { reasoningEffort: codex.reasoningEffort } : {}),
      ...(agentType ? { agentType } : {}),
    };
  }

  if (isCodexReviewLaunchItem(item)) {
    const codex = codexSubagentLaunchInfo(item);
    return {
      kind: 'agent',
      provider: 'codex',
      background: false,
      name: 'Code review',
      ...(codex.model ? { model: codex.model } : {}),
      agentType: 'review',
    };
  }

  return null;
}

export function isCodexReviewLaunchItem(item: Item): boolean {
  if (item.kind !== 'tool_call') return false;
  if ((item.toolName ?? '').trim() !== 'codex_review') return false;
  const tool = parseCodexSubagentInput(item).tool;
  return tool === '' || tool === 'review';
}

export function isCodexAgentLaunchItem(item: Item): boolean {
  return isCodexSubagentLaunchItem(item) || isCodexReviewLaunchItem(item);
}

/**
 * The COLLAPSED one-line summary of a finished agent's outcome, read off
 * the launch's completion record (`payloadMeta.preview`, the first 240
 * chars of the answer). A settled agent's conclusion is what a reader
 * wants on the collapsed row, not its last progress beat. The rule is the
 * same for both providers: a Codex completion is
 * written when the child's FINAL_ANSWER lands and carries it as payload;
 * a Claude background agent's completion carries the `output_file`
 * report (`notification_output_loaded`), and only then, so the ack a
 * sibling holds before the report is read never becomes the line.
 *
 * Preview ONLY. The answer itself is not rendered from here: a Codex
 * child streams its whole transcript to the parent thread as rows
 * parented to the launch (`isUnsafeChildProjectionEvent` lets assistant
 * text through), so the final answer already IS a normal message in the
 * card body and the pane. Rendering the preview as a second body block
 * showed the same text twice, unformatted and cut mid-word.
 */
export function completionAnswerPreview(
  launch: Item | null | undefined,
  completion: Item | null | undefined,
  threadProvider?: string,
): string {
  if (!launch || !completion) return '';
  const ctx: SubagentLaunchContext = threadProvider
    ? { hasChildren: NO_LOADED_SUBAGENT_CHILDREN.hasChildren, threadProvider }
    : NO_LOADED_SUBAGENT_CHILDREN;
  const info = subagentLaunchInfo(launch, ctx);
  if (!info) return '';
  if (info.provider === 'claude' && parseJsonObject(completion.meta)?.notification_output_loaded !== true) {
    return '';
  }
  const preview = parseJsonObject(completion.payloadMeta)?.preview;
  return typeof preview === 'string' ? preview.trim() : '';
}

/**
 * The one-line task description a Codex spawn shows beside its label.
 *
 * Codex-shaped on purpose, so a spawn never reads the CLAUDE input keys
 * by coincidence: `description` there is returned untruncated, and
 * Codex growing a key by that name would put an unclamped string on the
 * row.
 *
 * MultiAgentV1 carries the real prompt in plaintext, so that wins.
 *
 * MultiAgentV2 has nothing to add and returns '': the model service
 * encrypts `spawn_agent.message` and the child's NEW_TASK payload alike
 * (docs/references/codex-wire.md), so the model-chosen task name is the
 * only plaintext statement of what the agent was asked to do, and
 * `agentLabel` already carries it in brackets. Repeating it would spend
 * the row's truncation budget on nothing.
 */
export function codexSubagentTaskDescription(info: CodexSubagentLaunchInfo): string {
  const text = info.prompt || info.taskLabel;
  const shown = text.toLowerCase();
  if (!text || shown === info.agentLabel.trim().toLowerCase() || shown === info.taskLabel.toLowerCase()) return '';
  return truncateEnd(text, 80);
}
