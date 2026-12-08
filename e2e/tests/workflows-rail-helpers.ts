// A workflow run bound to a thread, as the composer's Background tray shows
// it (workflows-rail.spec.ts on desktop, compact-workflows-rail.spec.ts on a
// phone): the run is a tray row while it runs, tints the toggle amber once
// it parks on a human gate, and its row opens it in the Workflows pane
// beside the thread.

import type { Page } from '@playwright/test';

import { expect, type SeedResult } from './fixtures.js';
import type { HarnessApp } from '../src/harness.js';
import {
  doneResult,
  humanGateWorkflow,
  setClaudeScenario,
  setGlobalPause,
  startWorkflow,
  waitForWorkflowState,
} from './workflows-helpers.js';

export const RAIL_THREAD_TITLE = 'Rail origin';
const GOAL = 'Rename the billing tables';

/**
 * Starts a gate workflow held by the global pause, binds it to a new thread
 * and opens that thread. Returns the run id; the run is `running`.
 */
export async function openThreadWithBoundRun(harness: HarnessApp, page: Page): Promise<string> {
  await setClaudeScenario(harness, 'rail-gate', [{ steps: [{ emit: { lines: [doneResult({ complete: true })] } }] }]);
  // The sidebar lists a thread once it has a turn.
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'workflow-rail-project',
      repo: {},
      threads: [{
        title: RAIL_THREAD_TITLE,
        provider: 'claude',
        turns: [{ userText: 'Migrate the billing schema', items: [{ kind: 'assistant_text', summary: 'Started the migration run.' }] }],
      }],
      workflows: {
        definitions: [{ name: 'gate-flow', yaml: humanGateWorkflow('gate-flow'), prompts: { 'gate-flow.md': 'Do the work.' } }],
      },
    }],
  });
  const project = seed.projects[0]!;
  const threadId = project.threadIds![0]!;
  await setGlobalPause(harness, true);
  const item = await startWorkflow(harness, project.projectId, 'gate-flow', GOAL);
  const bound = await harness.rpc<{ originThreadId: string }>('WorkflowBindThread', item.id, threadId);
  expect(bound.originThreadId).toBe(threadId);

  await harness.open(page);
  await page.getByTestId('thread-row').filter({ hasText: RAIL_THREAD_TITLE }).click();
  return item.id;
}

/**
 * The running row, then the park: the toggle turns amber, the row names the
 * gate. Leaves the tray open.
 */
export async function expectRunningThenParked(harness: HarnessApp, page: Page, runId: string): Promise<void> {
  const thread = page.locator('section[data-pane-kind="thread"]');
  const toggle = thread.getByTestId('activity-rail-background-toggle');
  await expect(thread.getByTestId('activity-rail-background-count')).toHaveText('1');
  await expect(toggle).not.toHaveAttribute('data-attention');
  await toggle.click();
  const row = thread.getByTestId('workflow-run-tray-row');
  await expect(row).toHaveAttribute('data-item-id', runId);
  await expect(row).toHaveAttribute('data-run-state', 'running');
  await expect(row).toHaveAccessibleName(`Running: Open ${GOAL} in workflows`);

  const parked = waitForWorkflowState(harness, runId, 'needs-human', 'gate');
  await setGlobalPause(harness, false);
  await parked;
  await expect(toggle).toHaveAttribute('data-attention', 'true');
  await expect(toggle).toHaveAccessibleName('Background 1, needs attention');
  await expect(row).toHaveAttribute('data-run-state', 'needs-human');
  await expect(row.getByTestId('workflow-run-tray-row-state')).toHaveText('Review gate');
  await expect(row).toHaveAccessibleName(`Review gate: Open ${GOAL} in workflows`);
  await expect(thread.getByTestId('activity-rail-background-running-label')).toHaveText('1 needs attention');
}

/** Clicks the row; the Workflows pane shows that run and the thread pane stays. */
export async function openRowInWorkflows(page: Page, runId: string): Promise<void> {
  const thread = page.locator('section[data-pane-kind="thread"]');
  await thread.getByTestId('workflow-run-tray-row').click();
  const workflows = page.locator('section[data-pane-kind="workflows"]');
  await expect(workflows.getByTestId('workflow-run-detail')).toHaveAttribute('data-item-id', runId);
  await expect(workflows.getByTestId('workflow-run-detail')).toBeVisible();
  await expect(thread).toHaveCount(1);
  await expect(thread.getByTestId('composer-root')).toBeAttached();
}
