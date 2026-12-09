// The intake form's reset contract in real Chromium, where the modal's exit
// transition runs: each opening starts the form over, a close leaves it as it
// was while the dialog leaves, and picking a workflow adopts its defaults
// without undoing what the human typed.

import { beforeEach, describe, expect, it } from 'vitest';
import { render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import '../../../app.css';
import type { Project } from '../../types/models';
import WorkflowIntakeDialog from './WorkflowIntakeDialog.svelte';
import { addProjectLocal } from '../../stores/projects.svelte';
import { loadWorkflowsOverlayData } from '../../stores/workflowRuns.svelte';
import { setWorkflowProjectFilter } from '../../stores/workflowsOverlay.svelte';
import { noteProject } from '../../transport/entityIndex';
import { HOME_BACKEND } from '../../transport/backendKey';
import { setBindingMock } from '../../../test/mocks/bindings-app';

function project(id: string): Project {
  return { id, name: id, path: `/${id}`, sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
}

function definition(id: string, defaultStepMode: boolean) {
  return {
    id,
    name: id,
    scope: 'project',
    phaseCount: 1,
    humanGateCount: 0,
    phases: [],
    inputs: [{ name: 'target', type: 'string', required: false, default: '"src"' }],
    defaultStepMode,
    valid: true,
    allBindingsAvailable: true,
  };
}

beforeEach(async () => {
  for (const id of ['p1', 'p2']) {
    noteProject(id, HOME_BACKEND);
    addProjectLocal(project(id));
  }
  setBindingMock('WorkflowListItems', async () => []);
  setBindingMock('WorkflowGetEngineState', async () => ({ paused: false }));
  setBindingMock('WorkflowListItemCosts', async () => ({}));
  setBindingMock('WorkflowListDefinitions', async (projectId: string) => ({
    baseBranch: projectId === 'p1' ? 'main' : 'trunk',
    workflows: [definition(`${projectId}-flow`, projectId === 'p1')],
  }));
  await loadWorkflowsOverlayData(['p1', 'p2']);
  setWorkflowProjectFilter('p1');
});

const goal = () => document.querySelector<HTMLTextAreaElement>('[data-testid="workflow-intake-goal"]');
const baseBranch = () => document.querySelector<HTMLInputElement>('[data-testid="workflow-intake-base-branch"]')!;
const stepMode = () => document.querySelector<HTMLInputElement>('[data-testid="workflow-intake-step-mode"]')!;
const seed = () => document.querySelector<HTMLInputElement>('[data-testid="workflow-seed-target"]');

function click(selector: string): void {
  document.querySelector<HTMLElement>(selector)!.click();
}

async function type(el: HTMLInputElement | HTMLTextAreaElement, value: string): Promise<void> {
  el.value = value;
  el.dispatchEvent(new Event('input', { bubbles: true }));
  await tick();
}

describe('<WorkflowIntakeDialog>', () => {
  it('starts each opening over and leaves the form as it was while the dialog closes', async () => {
    const onClose = () => {};
    const view = render(WorkflowIntakeDialog, { props: { open: true, onClose } });
    await waitFor(() => expect(goal()).not.toBeNull());
    await type(goal()!, 'Port the parser');
    click('[data-workflow-id="p1-flow"]');
    await tick();
    expect(stepMode().checked).toBe(true);

    await view.rerender({ open: false, onClose });
    await tick();
    // The exit transition still shows what the form had.
    expect(goal()?.value).toBe('Port the parser');
    expect(stepMode().checked).toBe(true);
    await waitFor(() => expect(goal()).toBeNull());

    await view.rerender({ open: true, onClose });
    await waitFor(() => expect(goal()).not.toBeNull());
    expect(goal()!.value).toBe('');
    expect(stepMode().checked).toBe(false);
    expect(baseBranch().value).toBe('');
    expect(seed()).toBeNull();
  });

  it('adopts a picked workflow\'s defaults without undoing the human\'s edits', async () => {
    render(WorkflowIntakeDialog, { props: { open: true, onClose: () => {} } });
    await waitFor(() => expect(goal()).not.toBeNull());

    click('[data-workflow-id="p1-flow"]');
    await tick();
    expect(baseBranch().value).toBe('main');
    expect(stepMode().checked).toBe(true);
    expect(seed()!.value).toBe('src');

    // Clicking the picked workflow again keeps an edited seed.
    await type(seed()!, 'lib');
    click('[data-workflow-id="p1-flow"]');
    await tick();
    expect(seed()!.value).toBe('lib');

    // Switching project clears the pick and its seeds but keeps an edited
    // branch and the step mode.
    await type(baseBranch(), 'feature');
    click('[data-testid="workflow-intake-project"][data-project-id="p2"]');
    await tick();
    expect(seed()).toBeNull();
    expect(baseBranch().value).toBe('feature');
    expect(stepMode().checked).toBe(true);

    click('[data-workflow-id="p2-flow"]');
    await tick();
    expect(baseBranch().value).toBe('feature');
    expect(stepMode().checked).toBe(false);
    expect(seed()!.value).toBe('src');
  });
});
