// Real-Chromium layout of a run placed on another computer at the compact
// width: the computer's name wraps inside the node, unit chip, open lane and
// folded lane instead of widening the map, and the parked run's resume stays
// on screen.

import { afterEach, expect, it, vi } from 'vitest';
import { page } from 'vitest/browser';
import { render } from '@testing-library/svelte';
import '../../../app.css';
import type { WorkItem, WorkflowItemDetail } from '../../types/workflow';
import WorkflowRunMapWave from './WorkflowRunMapWave.svelte';
import WorkflowActionRow from './WorkflowActionRow.svelte';
import { createRunMapFollow } from './runMapFollow.svelte';
import { WORKFLOWS_SCROLLER_KEY } from './workflowsScroller';
import { buildRunMap } from '../../utils/workflowRunMap';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import { pushWorkflowRunDetail } from '../../stores/workflowsOverlay.svelte';
import { setPageGrantsFromBootstrap } from '../../transport/scopes';
import { mapRun, mapUnit, mapView, phaseAttempt, skeletonPhase } from '../../../test/fixtures/runMap';

const GPU = '6f1c2a1e-8d4b-4c7a-9e2f-1a2b3c4d5e6f';
const LONG_NAME = 'Workstation-in-the-basement-with-the-big-graphics-card-and-the-very-long-hostname-it-was-given';
// One token with no break opportunity at all.
const TOKEN_NAME = 'W'.repeat(120);
const WIDTH = 360;

let host: HTMLDivElement | null = null;

afterEach(() => {
  host?.remove();
  host = null;
  setCompactLayoutForTest(false);
});

function placedView(name: string) {
  const at = { computer: GPU, computerName: name, retainedChanges: 2, retainedBranch: 'ao/remote-12345678' };
  return mapView([
    mapRun('root', {
      state: 'needs-human', reason: 'computer-unavailable',
      skeleton: [skeletonPhase('build', at), skeletonPhase('port', { shape: 'fan-out', ...at })],
      phases: [
        phaseAttempt('build', at),
        phaseAttempt('port', { status: 'parked', endedAt: 0, startedAt: 9_880_000 }),
      ],
      units: [
        // An open lane (failed), a chip in the done group, and a folded lane
        // (settled, with a child run behind it).
        mapUnit('port-a', { unitIndex: 0, status: 'failed', ...at }),
        mapUnit('port-b', { unitIndex: 1, status: 'done', ...at }),
        mapUnit('port-c', { unitIndex: 2, status: 'done', ...at }),
      ],
    }),
    mapRun('port-c-child', {
      workflowId: 'porter', state: 'done',
      parentItemId: 'root', parentPhaseId: 'port', parentAttempt: 1, parentUnitId: 'port-c',
      skeleton: [skeletonPhase('land')],
      phases: [phaseAttempt('land')],
    }),
  ], 'root');
}

function mountPlaced(name: string) {
  const model = buildRunMap(placedView(name), 10_000_000, {
    expandedWaveIds: ['root'], expandedCompositionIds: [], expandedLaneIds: [],
  });
  host = document.createElement('div');
  host.style.width = `${WIDTH}px`;
  host.style.overflow = 'auto';
  document.body.appendChild(host);
  const scroller = host;
  return render(WorkflowRunMapWave, {
    target: host,
    props: {
      wave: model.waves[0], nowKey: model.followTarget?.key ?? '',
      onOpenThread: () => {}, onToggleWave: () => {}, onToggleComposition: () => {}, onToggleLane: () => {},
    },
    context: new Map<symbol, () => HTMLElement | null>([[WORKFLOWS_SCROLLER_KEY, () => scroller]]),
  });
}

it('places a new run before paint even if the scroller uses smooth scrolling', () => {
  const map = mountPlaced(LONG_NAME);
  const scroller = host!;
  scroller.style.height = '100px';
  scroller.style.scrollBehavior = 'smooth';
  const target = map.getAllByTestId('workflow-map-node-computer').at(-1)!;
  const follow = createRunMapFollow({ followDefault: () => true, followTargetEl: () => target });
  const detach = follow.attach(scroller);
  try {
    const bottom = scroller.getBoundingClientRect().bottom;
    expect(target.getBoundingClientRect().top).toBeGreaterThan(bottom);
    follow.placeOnOpen();
    expect(target.getBoundingClientRect().top).toBeLessThan(bottom);
  } finally {
    detach();
    map.unmount();
  }
});

it.each([
  ['a hyphenated name', LONG_NAME],
  ['one unbreakable token', TOKEN_NAME],
])('wraps %s inside every placed node, chip and lane at 360px', async (_case, name) => {
  await page.viewport(WIDTH, 720);
  setCompactLayoutForTest(true);
  const map = mountPlaced(name);
  const scroller = host!;
  const right = scroller.getBoundingClientRect().right;

  const nodes = map.getAllByTestId('workflow-map-node-computer');
  const chips = map.getAllByTestId('workflow-map-unit-computer');
  const lanes = map.getAllByTestId('workflow-map-lane-computer');
  expect(nodes).toHaveLength(2);
  expect(chips).toHaveLength(1);
  for (const element of [nodes[0], ...chips, ...lanes]) {
    expect(element.textContent).toContain('Kept 2 uncommitted changes in the worktree on branch ao/remote-12345678');
  }
  expect(lanes).toHaveLength(2);
  const folded = map.getAllByTestId('workflow-map-branch').find((lane) => lane.dataset.collapsed === 'true');
  if (!folded) throw new Error('the settled lane did not fold');
  const foldedComputer = folded.querySelector('[data-testid="workflow-map-lane-computer"]');
  if (!foldedComputer) throw new Error('the folded lane does not show its computer');

  for (const element of [...nodes, ...chips, ...lanes]) {
    expect(element.textContent).toContain(name);
    const box = element.getBoundingClientRect();
    // Visible, and inside the map's width.
    expect(box.width).toBeGreaterThan(0);
    expect(box.height).toBeGreaterThan(0);
    expect(box.right).toBeLessThanOrEqual(right + 0.5);
  }
  // The folded lane stays a summary: its computer line takes no part in its
  // width, so the lane is as wide as its header line.
  const header = folded.querySelector('[data-testid="workflow-map-lane-name"]')!.parentElement!;
  expect(folded.getBoundingClientRect().width).toBeLessThanOrEqual(header.getBoundingClientRect().width + 1);
  expect(folded.getBoundingClientRect().right).toBeLessThanOrEqual(right + 0.5);
  expect(scroller.scrollWidth).toBeLessThanOrEqual(scroller.clientWidth + 1);
  map.unmount();
});

it('keeps the resume of a computer-unavailable park on screen at 360px', async () => {
  await page.viewport(WIDTH, 720);
  setCompactLayoutForTest(true);
  setPageGrantsFromBootstrap(false);
  pushWorkflowRunDetail('run-1');
  const actions = render(WorkflowActionRow, {
    item: { id: 'run-1', projectId: 'p', goal: 'ship', workflowId: 'port', state: 'needs-human',
      reason: 'computer-unavailable', createdAt: 1 } as WorkItem,
    detail: { item: { id: 'run-1' }, checkPhaseIds: [], units: [], outputs: {}, artifacts: [], usage: { costUsd: 0 },
      phases: [{ itemId: 'run-1', phaseId: 'build', attempt: 1, status: 'parked', startedAt: 1,
        cause: `${LONG_NAME} is not reachable, so phase "build" was not sent` }],
    } as unknown as WorkflowItemDetail,
    costUsd: 0, nextPhaseId: '', failedUnitId: '', failedUnitThreadId: '', onToggleFirstDiff: vi.fn(),
  });
  const resume = actions.container.querySelector('[data-action-id="resume"]');
  if (!resume) throw new Error('a computer-unavailable park offers no resume');
  const box = resume.getBoundingClientRect();
  expect(box.left).toBeGreaterThanOrEqual(0);
  expect(box.right).toBeLessThanOrEqual(WIDTH);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(WIDTH);
  actions.unmount();
});
