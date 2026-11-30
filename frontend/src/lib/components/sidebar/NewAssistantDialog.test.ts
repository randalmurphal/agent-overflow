import { readSidebarCatalogs } from '../../../test/helpers/sidebarCatalogs';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import NewAssistantDialog from './NewAssistantDialog.svelte';
import { closeNewAssistantDialog, getNewAssistantRequest, openNewAssistantDialog } from '../../stores/newAssistant.svelte';
import { setSelectedBackend } from '../../stores/selectedBackend.svelte';
import { HOME_BACKEND } from '../../transport/backendKey';
import { getThreads } from '../../stores/threads.svelte';
import { applyThreadUpdated } from '../../stores/eventsThreadRows';
import { createPane, destroyPane, ensureMainPane, findPaneShowingThread, getPane } from '../../stores/panes.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { makeThread } from '../../../test/helpers/chat';
import { modelCatalog } from '../../../test/helpers/modelCatalog';
import { TransportError } from '../../transport/wsClient';
import type { Project } from '../../types/models';
import { applySettingsSnapshot, resetSettingsForTest } from '../../stores/settings.svelte';
import { makeSettings } from '../../../test/helpers/settings';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';

/** A new thread's defaults as the backend answers them, per provider. */
function threadDefaults(provider = 'claude') {
  const model = provider === 'codex' ? 'gpt-5.5' : 'claude-opus-4-7';
  return { provider, model, reasoningEffort: provider === 'codex' ? 'medium' : 'xhigh', fastMode: false, contextWindow: 0, runtimeMode: 'full-access', branch: '', workspacePath: '' };
}

/** The model fields the dialog sends with a new thread's defaults unchanged:
 * the effort only once the person picks one, the backend applying the default. */
const DEFAULT_MODEL = { provider: 'claude', model: 'claude-opus-4-7', reasoningEffort: '' };

function project(id: string, name: string): Project {
  return { id, path: `/repo/${id}`, name, sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
}

describe('<NewAssistantDialog>', () => {
  beforeEach(async () => {
    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
    setBindingMock('ListProjects', async () => [
      { project: project('p1', 'Alpha'), threadCount: 0 },
      { project: project('p2', 'Beta'), threadCount: 0 },
    ]);
    await readSidebarCatalogs();
    setBindingMock('SwitchThread', async () => {});
    setBindingMock('GetThreadDefaults', async (opts: { provider?: string }) => threadDefaults(opts.provider));
    setBindingMock('GetModelsForProvider', async (provider: string) => modelCatalog([{
      slug: threadDefaults(provider).model, name: threadDefaults(provider).model, provider,
      reasoningEfforts: [{ slug: 'medium', label: 'Medium' }, { slug: 'high', label: 'High' }, { slug: 'xhigh', label: 'Extra high', default: true }],
    }]));
  });
  afterEach(() => closeNewAssistantDialog());

  const item = (view: { getAllByTestId: (id: string) => HTMLElement[] }, id: string) =>
    view.getAllByTestId('assistant-projects-item').find((el) => el.getAttribute('data-project-id') === id) as HTMLInputElement;

  it('opens with the project it came from checked and creates the assistant serving the chosen projects', async () => {
    const created = makeThread({ id: 'assistant-thread', title: 'Ops', projectId: '', agentId: 'agent-1' });
    const create = setBindingMock('CreateAssistant', vi.fn(async () => created));
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p2' });
    await tick();

    expect(view.getAllByTestId('assistant-projects-item').map((el) => el.getAttribute('data-project-id'))).toEqual(['p1', 'p2']);
    expect(item(view, 'p2').checked).toBe(true);
    expect(item(view, 'p1').checked).toBe(false);
    await fireEvent.click(item(view, 'p1'));
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: '  Ops  ' } });
    await fireEvent.click(view.getByTestId('new-assistant-create'));

    await waitFor(() => expect(create).toHaveBeenCalledWith({ name: 'Ops', projectIds: ['p2', 'p1'], allProjects: false, ...DEFAULT_MODEL }));
    await waitFor(() => expect(view.queryByTestId('new-assistant-dialog')).toBeNull());
    expect(getThreads().some((thread) => thread.id === 'assistant-thread')).toBe(true);
  });

  it('omits Antigravity from the provider picker by default and falls back when defaults return agy', async () => {
    setBindingMock('GetThreadDefaults', async (opts: { provider?: string }) =>
      opts.provider ? threadDefaults(opts.provider) : { ...threadDefaults('claude'), provider: 'agy', model: 'gemini-3-pro-high' },
    );
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await waitFor(() => expect((view.getByTestId('new-assistant-provider') as HTMLSelectElement).value).toBe('codex'));
    const options = [...(view.getByTestId('new-assistant-provider') as HTMLSelectElement).options].map((o) => o.value);
    expect(options).not.toContain('agy');
    closeNewAssistantDialog();

    applySettingsSnapshot(makeSettings({ assistantsEnabled: true, agyAllowAgentDelegation: true }));
    openNewAssistantDialog({ projectId: 'p1' });
    await waitFor(() => {
      const enabledOptions = [...(view.getByTestId('new-assistant-provider') as HTMLSelectElement).options].map((o) => o.value);
      expect(enabledOptions).toContain('agy');
    });
  });

  it('serves every project with All projects, and returns to the checked ones without it', async () => {
    const create = setBindingMock('CreateAssistant', vi.fn(async () => makeThread({ id: 't', projectId: '', agentId: 'a' })));
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await tick();
    const all = view.getByTestId('assistant-projects-all') as HTMLInputElement;
    await fireEvent.click(all);
    expect(item(view, 'p1').disabled && item(view, 'p2').disabled && item(view, 'p2').checked).toBe(true);
    await fireEvent.click(all);
    expect([item(view, 'p1').checked, item(view, 'p2').checked]).toEqual([true, false]);
    await fireEvent.click(all);
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Scout' } });
    await fireEvent.click(view.getByTestId('new-assistant-create'));
    await waitFor(() => expect(create).toHaveBeenCalledWith({ name: 'Scout', projectIds: [], allProjects: true, ...DEFAULT_MODEL }));
  });

  it('keeps the row a frame brought during the creation over the older reply', async () => {
    const created = makeThread({ id: 'assistant-raced', title: 'Ops', projectId: 'p1', agentId: 'agent-1' });
    setBindingMock('CreateAssistant', async () => {
      applyThreadUpdated({ action: 'listed', thread: { ...created, title: 'Ops renamed meanwhile' } });
      return created;
    });
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await tick();
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Ops' } });
    await fireEvent.click(view.getByTestId('new-assistant-create'));
    await waitFor(() => expect(view.queryByTestId('new-assistant-dialog')).toBeNull());
    expect(getThreads().find((thread) => thread.id === 'assistant-raced')?.title).toBe('Ops renamed meanwhile');
  });

  it("starts on a new thread's defaults, and takes the chosen provider's defaults and the chosen effort", async () => {
    const create = setBindingMock('CreateAssistant', vi.fn(async () => makeThread({ id: 't', projectId: '', agentId: 'a' })));
    const defaults = setBindingMock('GetThreadDefaults', async (opts: { provider?: string }) => threadDefaults(opts.provider));
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await waitFor(() => expect((view.getByTestId('new-assistant-model') as HTMLSelectElement).value).toBe('claude-opus-4-7'));
    expect(defaults).toHaveBeenCalledWith({ projectId: '', provider: undefined, mode: 'chat' });

    await fireEvent.change(view.getByTestId('new-assistant-provider'), { target: { value: 'codex' } });
    await waitFor(() => expect((view.getByTestId('new-assistant-model') as HTMLSelectElement).value).toBe('gpt-5.5'));
    expect(defaults).toHaveBeenLastCalledWith({ projectId: '', provider: 'codex', mode: 'chat' });
    await fireEvent.change(view.getByTestId('new-assistant-effort'), { target: { value: 'high' } });

    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Ops' } });
    await fireEvent.click(view.getByTestId('new-assistant-create'));
    await waitFor(() => expect(create).toHaveBeenCalledWith({
      name: 'Ops', projectIds: ['p1'], allProjects: false, provider: 'codex', model: 'gpt-5.5', reasoningEffort: 'high',
    }));
  });

  it('takes the defaults of a chosen model, and a reply asked before a later choice does not land', async () => {
    const create = setBindingMock('CreateAssistant', vi.fn(async () => makeThread({ id: 't', projectId: '', agentId: 'a' })));
    setBindingMock('GetModelsForProvider', async (provider: string) => modelCatalog([
      { slug: threadDefaults(provider).model, name: threadDefaults(provider).model, provider, reasoningEfforts: [{ slug: 'medium', label: 'Medium', default: true }, { slug: 'high', label: 'High' }] },
      { slug: `${provider}-mini`, name: `${provider}-mini`, provider, reasoningEfforts: [{ slug: 'low', label: 'Low', default: true }] },
    ]));
    const replies: Array<{ opts: { provider?: string; model?: string }; resolve: (value: unknown) => void }> = [];
    const defaults = setBindingMock('GetThreadDefaults', vi.fn((opts: { provider?: string; model?: string }) => new Promise((resolve) => { replies.push({ opts, resolve }); })));
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await waitFor(() => expect(replies).toHaveLength(1));
    replies[0].resolve(threadDefaults());
    await waitFor(() => expect((view.getByTestId('new-assistant-model') as HTMLSelectElement).value).toBe('claude-opus-4-7'));

    await fireEvent.change(view.getByTestId('new-assistant-provider'), { target: { value: 'codex' } });
    await waitFor(() => expect(replies).toHaveLength(2));
    await waitFor(() => expect(view.getAllByRole('option').some((el) => (el as HTMLOptionElement).value === 'codex-mini')).toBe(true));
    await fireEvent.change(view.getByTestId('new-assistant-model'), { target: { value: 'codex-mini' } });
    await waitFor(() => expect(replies).toHaveLength(3));
    expect(defaults).toHaveBeenLastCalledWith({ projectId: '', provider: 'codex', model: 'codex-mini', mode: 'chat' });
    replies[2].resolve({ ...threadDefaults('codex'), model: 'codex-mini', reasoningEffort: 'low' });
    await waitFor(() => expect((view.getByTestId('new-assistant-effort') as HTMLSelectElement).value).toBe('low'));
    // The provider's reply, asked before the model was chosen, arrives last.
    replies[1].resolve(threadDefaults('codex'));
    await tick();
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect((view.getByTestId('new-assistant-model') as HTMLSelectElement).value).toBe('codex-mini');

    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Ops' } });
    await fireEvent.click(view.getByTestId('new-assistant-create'));
    await waitFor(() => expect(create).toHaveBeenCalledWith({
      name: 'Ops', projectIds: ['p1'], allProjects: false, provider: 'codex', model: 'codex-mini', reasoningEffort: '',
    }));
  });

  it('keeps an effort chosen before the defaults arrived', async () => {
    let resolve!: (value: unknown) => void;
    setBindingMock('GetThreadDefaults', () => new Promise((settle) => { resolve = settle; }));
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await tick();
    await fireEvent.change(view.getByTestId('new-assistant-effort'), { target: { value: 'high' } });
    resolve(threadDefaults());
    await tick();
    await new Promise((settle) => setTimeout(settle, 0));
    expect((view.getByTestId('new-assistant-effort') as HTMLSelectElement).value).toBe('high');
  });

  it('creates on the backend\'s defaults when the computer cannot read them for the dialog', async () => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
    const create = setBindingMock('CreateAssistant', vi.fn(async () => makeThread({ id: 't', projectId: '', agentId: 'a' })));
    setBindingMock('GetThreadDefaults', async () => { throw new TransportError('internal', 'catalog unavailable'); });
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await tick();
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Ops' } });
    await waitFor(() => expect((view.getByTestId('new-assistant-create') as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(view.getByTestId('new-assistant-create'));
    await waitFor(() => expect(create).toHaveBeenCalledWith({
      name: 'Ops', projectIds: ['p1'], allProjects: false, provider: '', model: '', reasoningEffort: '',
    }));
  });

  it('refuses a name in use inline, naming the assistant that holds it, and stays open', async () => {
    setBindingMock('CreateAssistant', async () => {
      throw new TransportError('assistant_name_taken', 'The assistant "Ops" already has that name; names are unique on this computer.');
    });
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await tick();
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'ops' } });
    await fireEvent.click(view.getByTestId('new-assistant-create'));
    await waitFor(() => expect(view.getByTestId('new-assistant-error')).toHaveTextContent('The assistant "Ops" already has that name'));
    expect(view.getByTestId('new-assistant-dialog')).toBeInTheDocument();
  });

  it('keeps Create inert until a name is typed and a project is chosen', async () => {
    const view = render(NewAssistantDialog);
    // From the Assistants header: no project comes preselected.
    openNewAssistantDialog({});
    await tick();
    const create = view.getByTestId('new-assistant-create') as HTMLButtonElement;
    expect(create.disabled).toBe(true);
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: '   ' } });
    expect(create.disabled).toBe(true);
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Ops' } });
    expect(create.disabled).toBe(true);
    await fireEvent.click(item(view, 'p1'));
    expect(create.disabled).toBe(false);
    await fireEvent.click(item(view, 'p1'));
    expect(create.disabled).toBe(true);
  });

  /** Starts a creation whose answer the test settles, then cancels and reopens the dialog on p2. */
  async function cancelAndReopenDuringCreate() {
    let settle!: { resolve: (thread: unknown) => void; reject: (err: unknown) => void };
    const create = setBindingMock('CreateAssistant', vi.fn(() => new Promise((resolve, reject) => { settle = { resolve, reject }; })));
    const open = setBindingMock('SwitchThread', vi.fn(async () => {}));
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await tick();
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Ops' } });
    await fireEvent.click(view.getByTestId('new-assistant-create'));
    await waitFor(() => expect(create).toHaveBeenCalled());
    await fireEvent.click(view.getByTestId('new-assistant-cancel'));
    openNewAssistantDialog({ projectId: 'p2' });
    await tick();
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Second' } });
    return { view, settle, open };
  }

  it('lists an assistant created after Cancel, and leaves the newer opening and the panes alone', async () => {
    const { view, settle, open } = await cancelAndReopenDuringCreate();
    settle.resolve(makeThread({ id: 'late-assistant', title: 'Ops', projectId: '', agentId: 'agent-late' }));
    await waitFor(() => expect(getThreads().some((thread) => thread.id === 'late-assistant')).toBe(true));
    await tick();
    expect(view.getByTestId('new-assistant-dialog')).toBeInTheDocument();
    expect((view.getByTestId('new-assistant-name') as HTMLInputElement).value).toBe('Second');
    expect((view.getByTestId('new-assistant-create') as HTMLButtonElement).disabled).toBe(false);
    expect(open).not.toHaveBeenCalled();
  });

  it('keeps a creation that failed after Cancel off the newer opening', async () => {
    const { view, settle } = await cancelAndReopenDuringCreate();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    settle.reject(new TransportError('assistant_name_taken', 'Taken.'));
    await new Promise((resolve) => setTimeout(resolve, 0));
    await tick();
    expect(view.queryByTestId('new-assistant-error')).toBeNull();
    expect((view.getByTestId('new-assistant-create') as HTMLButtonElement).disabled).toBe(false);
  });

  it('opens the created thread in the focused pane when the pane it came from closed meanwhile', async () => {
    const main = ensureMainPane();
    const side = createPane('side');
    let resolve!: (thread: unknown) => void;
    setBindingMock('CreateAssistant', () => new Promise((settle) => { resolve = settle; }));
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1', targetPane: side });
    await tick();
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Ops' } });
    await fireEvent.click(view.getByTestId('new-assistant-create'));
    destroyPane('side');
    resolve(makeThread({ id: 'made', title: 'Ops', projectId: '', agentId: 'a' }));
    await waitFor(() => expect(findPaneShowingThread('made')).toBe(main));
    expect(getPane('side')).toBeUndefined();
  });

  it('keeps the computer selected when it opened from the Assistants header', () => {
    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }), 'gpu');
    setSelectedBackend('gpu');
    try {
      openNewAssistantDialog({});
      setSelectedBackend(HOME_BACKEND);
      expect(getNewAssistantRequest()?.selectedBackend).toBe('gpu');
      // An opening from a project creates on the project's computer.
      openNewAssistantDialog({ projectId: 'p1' });
      expect(getNewAssistantRequest()?.selectedBackend).toBeUndefined();
    } finally {
      setSelectedBackend(HOME_BACKEND);
    }
  });

  it('starts each opening clean', async () => {
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await tick();
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Ops' } });
    await fireEvent.click(view.getByTestId('assistant-projects-all'));
    closeNewAssistantDialog();
    await tick();
    openNewAssistantDialog({ projectId: 'p2' });
    await tick();
    expect((view.getByTestId('new-assistant-name') as HTMLInputElement).value).toBe('');
    expect((view.getByTestId('assistant-projects-all') as HTMLInputElement).checked).toBe(false);
    expect([item(view, 'p1').checked, item(view, 'p2').checked]).toEqual([false, true]);
  });

  // Turning assistants off while the dialog is open closes it, and turning
  // them on again does not bring it back; while they are off nothing opens it.
  it('closes when assistants are turned off and opens for nothing while they are', async () => {
    const view = render(NewAssistantDialog);
    openNewAssistantDialog({ projectId: 'p1' });
    await tick();
    await fireEvent.input(view.getByTestId('new-assistant-name'), { target: { value: 'Ops' } });
    applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
    await tick();
    expect(getNewAssistantRequest()).toBeNull();
    await waitFor(() => expect(view.queryByTestId('new-assistant-dialog')).toBeNull());
    openNewAssistantDialog({ projectId: 'p2' });
    await tick();
    expect(getNewAssistantRequest()).toBeNull();
    expect(view.queryByTestId('new-assistant-dialog')).toBeNull();

    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }));
    await tick();
    expect(view.queryByTestId('new-assistant-dialog')).toBeNull();
  });

  // It follows the computer it creates on, not this one.
  it('closes when the computer it creates on turns them off', async () => {
    stageBackend();
    applySettingsSnapshot(makeSettings({ assistantsEnabled: true }), 'laptop');
    setSelectedBackend('laptop');
    try {
      const view = render(NewAssistantDialog);
      openNewAssistantDialog({});
      await tick();
      applySettingsSnapshot(makeSettings({ assistantsEnabled: false }));
      await tick();
      expect(getNewAssistantRequest()?.selectedBackend).toBe('laptop');
      expect(view.queryByTestId('new-assistant-dialog')).not.toBeNull();
      applySettingsSnapshot(makeSettings({ assistantsEnabled: false }), 'laptop');
      await tick();
      expect(getNewAssistantRequest()).toBeNull();
    } finally {
      setSelectedBackend(HOME_BACKEND);
      resetStagedBackends();
      resetSettingsForTest();
    }
  });
});
