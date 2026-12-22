// Hides a plain background COMMAND's bell once its completion renders, and
// never touches an agent's rows.
//
// A command's `task_notification` bell ("Background command … completed
// (exit code 0)") is the CLI's formulaic restatement of facts the
// completion card already shows, so rendering both prints one completion
// twice. The common agentic wait pattern (bg Bash + a blocking TaskOutput)
// writes the sibling before the bell arrives, so existence of a rendered
// lifecycle row with the bell's task_id that says the command ended is the
// whole hide predicate (user ruling 2026-08-22): a completion sibling
// whatever its status, or a tool call once completed. A running, errored
// or killed tool call keeps its bell as the explicit failure ping. Nothing
// is lost durably: the row stays in SQLite, and this filter only
// suppresses rendering.
//
// An agent's rows (the Agent and Task tools and a §E6 resume carrier's
// SendMessage) are never hidden and never hide anything: every stop of an
// agent is its own completion sibling and card (docs/specs/
// agent-visibility.md, §Agent runs and stops), triage writes an agent no
// bell, and an agent bell older builds left with no sibling to cover it is
// the only record of that report.
//
// LOAD-BEARING ASSUMPTION: the completion sibling RENDERS, in place, at
// the completion point. This filter deletes the only other row that says
// "the task finished". `backgroundCompletionVisibility.test.ts` runs this
// filter and the grouping in production order and counts rows; keep it
// green.
//
// A WATCH task's notifications (Claude's Monitor, claude-wire.md §E7) are
// exempt: a Monitor fires one per output event of the stream it watches,
// so those rows are its history, and its terminal lifecycle row means only
// "the stream ended". Triage stamps `meta.watch_task` onto each at write
// time so the decision does not depend on the launch row being in the
// rendered window.
//
// Filter before grouping so a hidden bell never enters a run.

import type { Item } from '../types/models';
import { extractClaudeTaskID, isClaudeWatchTaskNotification } from './claudeTaskMeta';

/** An agent's row, by the tool the row records. */
function isAgentRow(item: Item): boolean {
  const tool = (item.toolName ?? '').trim();
  return tool === 'Agent' || tool === 'Task' || tool === 'SendMessage';
}

function isCommandBell(item: Item): boolean {
  return item.kind === 'notification' && !isAgentRow(item);
}

/** A bell the filter may hide: a command's, outside a watch task. */
function isHideableBell(item: Item): boolean {
  return isCommandBell(item) && !isClaudeWatchTaskNotification(item);
}

/** A row that says a plain command ended, and so hides its bell. */
export function isCompletedCommandLifecycle(item: Item): boolean {
  return (item.kind === 'tool_completion' || (item.kind === 'tool_call' && item.status === 'completed'))
    && !isAgentRow(item);
}

/** A bell the filter may hide: a command's, outside a watch task. */
export function isHideableCommandBell(item: Item): boolean {
  return isHideableBell(item);
}

/** Collect every completed non-agent command task_id present in `items`. */
export function completedCommandTaskIds(items: readonly Item[]): Set<string> {
  const ids = new Set<string>();
  for (const it of items) {
    if (!isCompletedCommandLifecycle(it)) continue;
    const id = extractClaudeTaskID(it);
    if (id) ids.add(id);
  }
  return ids;
}

export function filterRedundantNotifications(
  items: readonly Item[],
  rendersLifecycle: (item: Item) => boolean = () => true,
  onHidden?: (bell: Item) => void,
  extraCoveredTaskIds?: ReadonlySet<string>,
): readonly Item[] {
  // Hot path: no command bells → nothing to filter, return the original
  // array reference so downstream `$derived` chains see no change.
  if (!items.some(isCommandBell)) return items;

  const completedTaskIDs = new Set<string>(extraCoveredTaskIds);
  for (const it of items) {
    if (!isCompletedCommandLifecycle(it) || !rendersLifecycle(it)) continue;
    const id = extractClaudeTaskID(it);
    if (id) completedTaskIDs.add(id);
  }
  if (completedTaskIDs.size === 0) return items;

  const out: Item[] = [];
  for (const it of items) {
    if (isHideableBell(it)) {
      const id = extractClaudeTaskID(it);
      if (id && completedTaskIDs.has(id)) {
        onHidden?.(it);
        continue;
      }
    }
    out.push(it);
  }
  return out;
}

/**
 * The rows that can hide `itemId`'s bell: the completed lifecycle rows
 * sharing its task id, completion siblings first, in item order. Empty for
 * a row the filter never hides. Navigation to a hidden bell lands on the
 * first of these that renders; which ones render is the projection's
 * answer, so this applies no render predicate of its own.
 */
export function notificationCoverIds(items: readonly Item[], itemId: string): string[] {
  const bell = items.find((it) => it.id === itemId);
  if (!bell || !isHideableBell(bell)) return [];
  const taskID = extractClaudeTaskID(bell);
  if (!taskID) return [];
  const completions: string[] = [];
  const calls: string[] = [];
  for (const it of items) {
    if (!isCompletedCommandLifecycle(it) || extractClaudeTaskID(it) !== taskID) continue;
    (it.kind === 'tool_completion' ? completions : calls).push(it.id);
  }
  return [...completions, ...calls];
}
