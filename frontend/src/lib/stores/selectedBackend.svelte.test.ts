import { beforeEach, expect, it, vi } from 'vitest';

const launch = vi.hoisted(() => ({ computer: '' }));
vi.mock('../transport/runMode', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../transport/runMode')>()),
  initialComputer: () => launch.computer,
}));

beforeEach(() => {
  vi.resetModules();
  localStorage.clear();
  launch.computer = '';
});

it('remembers this frontend’s explicit computer across launches and catalog ordering', async () => {
  const first = await import('./selectedBackend.svelte');
  first.initializeSelectedBackend([{ id: 'mac' }, { id: 'gpu' }]);
  expect(first.selectedBackend()).toBe('mac');
  first.setSelectedBackend('gpu');
  vi.resetModules();
  const reopened = await import('./selectedBackend.svelte');
  reopened.initializeSelectedBackend([{ id: 'mac' }, { id: 'gpu' }]);
  expect(reopened.selectedBackend()).toBe('gpu');
  // A shell calls this with a list still attaching: a missing computer is not yet a removed one.
  reopened.initializeSelectedBackend([{ id: 'mac' }]);
  expect(reopened.selectedBackend()).toBe('gpu');
});

it('honors a named launch computer over the remembered default even while absent', async () => {
  const first = await import('./selectedBackend.svelte');
  first.setSelectedBackend('mac');
  launch.computer = 'gpu';
  vi.resetModules();
  const reopened = await import('./selectedBackend.svelte');
  reopened.initializeSelectedBackend([{ id: 'mac' }]);
  expect(reopened.selectedBackend()).toBe('gpu');
});

it('keeps a local execution home and can open a frontend with no computers', async () => {
  const selection = await import('./selectedBackend.svelte');
  selection.initializeSelectedBackend([]);
  expect(selection.selectedBackend()).toBe('');
  selection.initializeSelectedBackend([{ id: 'gpu' }, { id: '' }]);
  expect(selection.selectedBackend()).toBe('');
});

it('uses a new draft’s project owner before a stale offline selection or pane override', async () => {
  const selection = await import('./selectedBackend.svelte');
  const index = await import('../transport/entityIndex');
  index.noteProject('mac-project', 'mac');
  selection.setSelectedBackend('offline-gpu');
  selection.setPaneBackend('pane', 'offline-gpu');
  selection.setActiveBackendPaneResolver(() => 'pane');
  selection.setFocusedThreadResolver(() => ({ id: 'draft:mac-project', projectId: 'mac-project' }));
  expect(selection.selectedBackend()).toBe('mac');
  // A moved real conversation’s indexed owner still outranks its project.
  index.noteThread('real-thread', 'gpu');
  selection.setFocusedThreadResolver(() => ({ id: 'real-thread', projectId: 'mac-project' }));
  expect(selection.selectedBackend()).toBe('gpu');
  selection.setFocusedThreadResolver(() => null);
  expect(selection.selectedBackend()).toBe('offline-gpu');
});
