// The layout and the hidden companion stash read the same saved agent scope.
import type { AgentPaneBreadcrumbEntry, AgentPaneScopeSnapshot, PaneLayoutPersistedTicket } from '../types/settings';

const MAX_ITEM_ID_LENGTH = 256;
const MAX_BREADCRUMB_ENTRIES = 32;
const MAX_BREADCRUMB_LABEL_LENGTH = 200;

/**
 * Validate an agent companion's persisted scope. Anything short of a
 * well-formed trail ending at a non-empty scope id answers null, and the
 * caller drops the pane. An agent pane with no scope has nothing to render,
 * and guessing a scope would open a reader onto the wrong node's transcript.
 *
 * The scoped ROW is deliberately not required here: items load after the
 * layout does, so restore cannot know yet whether the row survives. The pane
 * body self-closes when it resolves the scope to nothing (spec Q5).
 */
export function parsePersistedAgentScope(value: unknown): AgentPaneScopeSnapshot | null {
  if (!value || typeof value !== 'object') return null;
  const record = value as Record<string, unknown>;
  const scopeItemId = record.scopeItemId;
  if (typeof scopeItemId !== 'string') return null;
  if (scopeItemId.length === 0 || scopeItemId.length > MAX_ITEM_ID_LENGTH) return null;
  if (!Array.isArray(record.breadcrumb)) return null;
  if (record.breadcrumb.length === 0 || record.breadcrumb.length > MAX_BREADCRUMB_ENTRIES) return null;
  const breadcrumb: AgentPaneBreadcrumbEntry[] = [];
  for (const entry of record.breadcrumb) {
    if (!entry || typeof entry !== 'object') return null;
    const hop = entry as Record<string, unknown>;
    // The root hop is the thread itself and carries an empty itemId; every
    // other hop names a launch row.
    if (typeof hop.itemId !== 'string' || hop.itemId.length > MAX_ITEM_ID_LENGTH) return null;
    if (typeof hop.label !== 'string') return null;
    breadcrumb.push({ itemId: hop.itemId, label: hop.label.slice(0, MAX_BREADCRUMB_LABEL_LENGTH) });
  }
  // The trail must END at the scope, or the breadcrumb would describe an
  // ancestry the pane is not actually showing.
  if (breadcrumb[breadcrumb.length - 1].itemId !== scopeItemId) return null;
  return { scopeItemId, breadcrumb };
}

function boundedString(value: unknown, max: number): value is string {
  return typeof value === 'string' && value.length <= max;
}

/**
 * Validate a ticket pane's saved ticket: its computer, connection and
 * issue. Anything else answers null: the pane comes back with no ticket
 * and says so (components/panes/TicketPane.svelte). A layout saved with
 * the ticket's key, title, board and tracker (before they stopped being
 * saved) reads the same; those are not kept.
 */
export function parsePersistedTicket(value: unknown): PaneLayoutPersistedTicket | null {
  if (!value || typeof value !== 'object') return null;
  const { backend, connection, issue } = value as Record<string, unknown>;
  // The home computer's key is the empty string.
  if (!boundedString(backend, MAX_ITEM_ID_LENGTH)) return null;
  if (!boundedString(connection, MAX_ITEM_ID_LENGTH) || connection.length === 0) return null;
  if (!boundedString(issue, MAX_ITEM_ID_LENGTH) || issue.length === 0) return null;
  return { backend, connection, issue };
}
