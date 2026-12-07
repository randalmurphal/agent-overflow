// Sidebar thread filter + multi-select state. Lives outside the sidebar
// component so the command palette can imperatively focus the search box or
// jump to a thread by index even when the sidebar isn't mounted.
import { createStore } from '../utils/store.svelte';

const store = createStore();
const query = store.state(() => '');
const selected = store.raw<ReadonlySet<string>>(() => new Set());

export function getThreadFilterQuery(): string {
  return query.current;
}

export function setThreadFilterQuery(next: string): void {
  query.current = next;
}

export function getSelectedThreadIds(): ReadonlySet<string> {
  return selected.current;
}

export function isThreadSelected(id: string): boolean {
  return selected.current.has(id);
}

export function toggleThreadSelection(id: string): void {
  const next = new Set(selected.current);
  if (next.has(id)) next.delete(id);
  else next.add(id);
  selected.current = next;
}

export function setThreadSelection(ids: Iterable<string>): void {
  selected.current = new Set(ids);
}

export function clearThreadSelection(): void {
  if (selected.current.size === 0) return;
  selected.current = new Set();
}
