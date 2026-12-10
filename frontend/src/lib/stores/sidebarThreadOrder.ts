/**
 * Sidebar navigation order is owned by the rendered sidebar tree: it already
 * accounts for project grouping, collapsed active-thread pins, filters, and
 * truncation. Keep the DOM query isolated here so pane-focused navigation code
 * does not duplicate the sidebar's sorting rules.
 */
export function getVisibleSidebarThreadIds(
  root: ParentNode | null = typeof document === 'undefined' ? null : document,
): string[] {
  if (!root) return [];
  return Array.from(root.querySelectorAll<HTMLElement>('[data-sidebar-thread-id]'))
    .map((el) => el.dataset.sidebarThreadId)
    .filter((id): id is string => !!id);
}

export const SIDEBAR_JUMP_LIMIT = 9;

/**
 * Numbered jumps count only front-burner pin targets, across projects.
 * `groupAware`: while the active thread sits in a group, they count that
 * group's rendered rows instead.
 */
export function getSidebarJumpThreadIds(
  root: ParentNode | null = typeof document === 'undefined' ? null : document,
  groupAware = false,
): string[] {
  if (!root) return [];
  const groupId = groupAware ? activeGroupId(root) : null;
  const rows = groupId === null
    ? root.querySelectorAll<HTMLElement>('[data-sidebar-thread-id][data-sidebar-jump-target]')
    : groupRows(root, groupId);
  const ids = new Set<string>();
  for (const row of rows) {
    const id = row.dataset.sidebarThreadId;
    if (!id) continue;
    ids.add(id);
    if (ids.size === SIDEBAR_JUMP_LIMIT) break;
  }
  return [...ids];
}

/** The group of the focused pane's thread row, or null when it is not in one. */
function activeGroupId(root: ParentNode): string | null {
  const active = root.querySelector('[data-group-member] [data-focused] [data-sidebar-thread-id]');
  return active?.closest<HTMLElement>('[data-group-member]')?.dataset.groupMember || null;
}

function groupRows(root: ParentNode, groupId: string): HTMLElement[] {
  return Array.from(root.querySelectorAll<HTMLElement>('[data-group-member]'))
    .filter((member) => member.dataset.groupMember === groupId)
    .flatMap((member) => Array.from(member.querySelectorAll<HTMLElement>('[data-sidebar-thread-id]')));
}
