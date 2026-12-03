// Sidebar thread filter + multi-select state. Lives outside the sidebar
// component so the command palette can imperatively focus the search box or
// jump to a thread by index even when the sidebar isn't mounted.

let query = $state('');
let selected = $state.raw<ReadonlySet<string>>(new Set());

export function getThreadFilterQuery(): string {
  return query;
}

export function setThreadFilterQuery(next: string): void {
  query = next;
}

export function getSelectedThreadIds(): ReadonlySet<string> {
  return selected;
}

export function isThreadSelected(id: string): boolean {
  return selected.has(id);
}

export function toggleThreadSelection(id: string): void {
  const next = new Set(selected);
  if (next.has(id)) next.delete(id);
  else next.add(id);
  selected = next;
}

export function setThreadSelection(ids: Iterable<string>): void {
  selected = new Set(ids);
}

export function clearThreadSelection(): void {
  if (selected.size === 0) return;
  selected = new Set();
}

