// This client's icon library stays out of settings snapshots and remote
// preferences. The same verified repository has one entry on this screen.
import { createStore } from '../utils/store.svelte';
import { onFrontendValueChanged, readFrontendValue, writeFrontendValue } from './frontendStorage';
import { projectEntryKey } from './projects.svelte';
import type { RecordKeyChanges } from './sidebar.svelte';

export const symbols = ['Folder', 'Code', 'Terminal', 'Globe', 'Box', 'Layers', 'Database', 'Server', 'Bot', 'Rocket', 'Gamepad', 'Book', 'Music', 'Flask', 'Heart', 'Star'] as const;
export const colors = ['Accent', 'Red', 'Yellow', 'Green', 'Cyan', 'Blue', 'Purple', 'Pink'] as const;
export type ProjectIcon =
  | { kind: 'symbol'; symbol: typeof symbols[number]; color: typeof colors[number] }
  | { kind: 'ao' }
  | { kind: 'image'; png: string };

const KEY = 'projectIcons';
// Holds any 64px thumbnail (ProjectIconDialog): uncompressed RGBA is 16 KiB,
// 22 KiB in base64.
const MAX_PNG_LENGTH = 28 * 1024;

function valid(value: unknown): value is ProjectIcon {
  if (!value || typeof value !== 'object' || !('kind' in value)) return false;
  switch (value.kind) {
    case 'ao': return true;
    case 'symbol':
      return 'symbol' in value && symbols.some(s => s === value.symbol)
        && 'color' in value && colors.some(c => c === value.color);
    case 'image':
      return 'png' in value && typeof value.png === 'string' && value.png.length < MAX_PNG_LENGTH
        && /^data:image\/png;base64,iVBORw0KGgo[A-Za-z0-9+/]+=*$/.test(value.png);
    default: return false;
  }
}

function read(): ReadonlyMap<string, ProjectIcon> {
  const raw = readFrontendValue(KEY);
  const icons = new Map<string, ProjectIcon>();
  if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
    for (const [key, icon] of Object.entries(raw)) if (valid(icon)) icons.set(key, icon);
  }
  return icons;
}

const store = createStore();
const icons = store.raw(read);
onFrontendValueChanged(KEY, () => { icons.current = read(); });

export function projectIcon(projectId: string): ProjectIcon | null {
  return icons.current.get(projectEntryKey(projectId)) ?? null;
}

function persist(next: Map<string, ProjectIcon>): boolean {
  if (!writeFrontendValue(KEY, Object.fromEntries(next))) return false;
  icons.current = next;
  return true;
}

export function setProjectIcon(projectId: string, icon: ProjectIcon | null): boolean {
  const key = projectEntryKey(projectId);
  const next = new Map(icons.current);
  if (icon === null) next.delete(key);
  else if (valid(icon)) next.set(key, icon);
  else return false;
  return persist(next);
}

// Follow the same identity transitions as the project row, including a
// repository that is verified after the user has picked its icon.
export function moveProjectIcons({ copies, clears }: RecordKeyChanges): void {
  const current = icons.current;
  if (!current.size) return;
  const next = new Map(current);
  for (const key of clears) next.delete(key);
  for (const [to, from] of copies) {
    const icon = current.get(from);
    if (icon) next.set(to, icon);
  }
  if (next.size !== current.size || [...next].some(([key, icon]) => current.get(key) !== icon)) {
    // writeFrontendValue reports a storage failure and the old record stays intact.
    persist(next);
  }
}
