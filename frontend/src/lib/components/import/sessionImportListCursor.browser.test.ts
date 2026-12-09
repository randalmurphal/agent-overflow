import { mount, unmount } from 'svelte';
import { afterEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import SessionImportList from './SessionImportList.svelte';
import type { ImportableSession } from '../../types/sessionImport';
import { waitFor } from '../../../test/helpers/browserFrames';

// The list scrolls its roving cursor into view through VirtualList's bound
// `viewportRef`, including for the cursor it mounts with.

const ROW_COUNT = 500;
const ACTIVE = 300;
const ID_PREFIX = 'import-row';

const ROWS: ImportableSession[] = Array.from({ length: ROW_COUNT }, (_, index) => ({
  id: `claude:${index}`,
  provider: 'claude',
  sessionId: `s${index}`,
  title: `Session ${index}`,
  projectPath: '/repos/alpha',
  projectId: 'p-alpha',
  projectLabel: 'alpha',
  createdAt: 1,
  lastActivityAt: 1,
  sizeBytes: 2048,
  subagentCount: 0,
  sourcePath: `/home/u/.claude/s${index}.jsonl`,
  knownProject: true,
  origin: '',
  ranInAgentOverflow: false,
}));

let host: HTMLDivElement | undefined;
let app: Record<string, unknown> | undefined;

afterEach(() => {
  if (app) void unmount(app);
  host?.remove();
  app = undefined;
  host = undefined;
});

describe('<SessionImportList> cursor in a real browser', () => {
  it('scrolls the cursor it mounts with into view', async () => {
    host = document.createElement('div');
    host.style.cssText = 'width: 900px;';
    document.body.appendChild(host);
    const activeDescendant = `${ID_PREFIX}-${ROWS[ACTIVE].id}`;
    app = mount(SessionImportList, {
      target: host,
      props: {
        id: 'import-list',
        rows: ROWS,
        selection: new Set<string>(),
        activeIndex: ACTIVE,
        activeDescendant,
        resultFor: () => undefined,
        disabled: false,
        idPrefix: ID_PREFIX,
        onToggle: () => {},
      },
    });
    const list = host.querySelector<HTMLElement>('[data-testid="virtual-list-viewport"]')!;
    await waitFor(() => list.scrollTop > 0, 'the list to scroll to the cursor');
    const row = document.getElementById(activeDescendant)!;
    const rowRect = row.getBoundingClientRect();
    const listRect = list.getBoundingClientRect();
    expect(rowRect.top).toBeGreaterThanOrEqual(listRect.top - 0.5);
    expect(rowRect.bottom).toBeLessThanOrEqual(listRect.bottom + 0.5);
  });
});
