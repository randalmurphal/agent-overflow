// PaneTitleHandle's rename / drag behavior is exercised end-to-end by
// ChatHeader.test (chat header) and TerminalView.test (terminal header), both
// of which render the real component. This file locks the parts those don't
// touch: the parameterized testids that let each pane surface keep its own
// identity, and the no-thread gate.

import { describe, expect, it, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import PaneTitleHandle from './PaneTitleHandle.svelte';
import { registerPaneForTest } from '../../stores/panes.svelte';
import { createThreadPane } from '../../stores/thread.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import type { Thread } from '../../types/models';
import { TransportError } from '../../transport/wsClient';
import { buildPane as buildRegisteredPane, makeThread as makeBaseThread } from '../../../test/helpers/chat';
import { replaceAllThreads } from '../../stores/threads.svelte';
import { __resetEntityIndexForTest, noteThread } from '../../transport/entityIndex';
import { HOME_BACKEND } from '../../transport/backendKey';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    title: 'Title',
    workspacePath: '/tmp/ws',
    projectPath: '/tmp/proj',
    projectId: 'project-1',
    ...overrides,
  });
}

async function buildPane(thread: Thread = makeFixtureThread(), paneId = 'main') {
  return buildRegisteredPane(thread, [], paneId);
}

describe('<PaneTitleHandle>', () => {

  it('defaults to the pane-title testid and renders the thread title as a button', async () => {
    const pane = await buildPane(makeFixtureThread({ title: 'Defaulted' }));
    const { getByTestId } = render(PaneTitleHandle, { props: { pane } });
    await tick();
    const title = getByTestId('pane-title');
    expect(title.tagName.toLowerCase()).toBe('button');
    expect(title).toHaveTextContent('Defaulted');
  });

  it('names an assistant with its computer while another computer holds the same name', async () => {
    __resetEntityIndexForTest();
    stageBackend({ id: 'laptop', name: 'Laptop' });
    try {
      const here = makeFixtureThread({ id: 'here', title: 'Ops', agentId: 'a1' });
      noteThread('here', HOME_BACKEND);
      noteThread('there', 'laptop');
      replaceAllThreads([here, makeFixtureThread({ id: 'there', title: 'Ops', agentId: 'a2' })]);
      const pane = await buildPane(here);
      const { getByTestId } = render(PaneTitleHandle, { props: { pane } });
      await tick();
      expect(getByTestId('pane-title').textContent?.trim()).toMatch(/^Ops-\S/);
    } finally {
      replaceAllThreads([]);
      resetStagedBackends();
    }
  });

  it('lets a consumer override the title/input testids', async () => {
    const pane = await buildPane();
    const { getByTestId, queryByTestId } = render(PaneTitleHandle, {
      props: { pane, titleTestId: 'custom-title', inputTestId: 'custom-input' },
    });
    await tick();
    expect(getByTestId('custom-title')).toBeInTheDocument();
    // The default id must not leak when overridden.
    expect(queryByTestId('pane-title')).toBeNull();
  });

  it('fade mode keeps the title on one line in a swipeable scroller instead of truncating', async () => {
    // The compact chat header: the whole title stays in the DOM on one
    // line; the scroller fades the edge with more text behind it and
    // swipes sideways. jsdom does no layout, so the contract is the
    // structure and the fade custom properties a scroll drives.
    const pane = await buildPane(makeFixtureThread({ title: 'A title long enough to run past a phone header' }));
    const { getByTestId } = render(PaneTitleHandle, { props: { pane, fade: true } });
    await tick();
    const title = getByTestId('pane-title');
    expect(title.classList.contains('truncate')).toBe(false);
    expect(title.classList.contains('flex-1')).toBe(true);
    const scroller = getByTestId('pane-title-scroller');
    expect(scroller.textContent).toBe('A title long enough to run past a phone header');
    expect(scroller.classList.contains('whitespace-nowrap')).toBe(true);
    expect(scroller.classList.contains('overflow-clip')).toBe(true);
    // No text beyond either edge in jsdom: no fade on either side and no scroller/mask gate.
    expect(scroller.hasAttribute('data-title-fade')).toBe(false);
    expect(scroller.style.getPropertyValue('--fade-left')).toBe('0px');
    expect(scroller.style.getPropertyValue('--fade-right')).toBe('0px');

    // Text beyond the right edge, none scrolled past the left: fade right only.
    Object.defineProperty(scroller, 'scrollWidth', { configurable: true, get: () => 400 });
    Object.defineProperty(scroller, 'clientWidth', { configurable: true, get: () => 200 });
    await fireEvent.scroll(scroller);
    expect(scroller.hasAttribute('data-title-fade')).toBe(true);
    expect(scroller.style.getPropertyValue('--fade-left')).toBe('0px');
    expect(scroller.style.getPropertyValue('--fade-right')).toBe('2em');

    // Swiped to the end: fade left only.
    scroller.scrollLeft = 200;
    await fireEvent.scroll(scroller);
    expect(scroller.style.getPropertyValue('--fade-left')).toBe('2em');
    expect(scroller.style.getPropertyValue('--fade-right')).toBe('0px');
  });

  it('renders nothing when the pane has no thread', async () => {
    const pane = createThreadPane({ paneId: 'empty' });
    registerPaneForTest('empty', pane);
    const { queryByTestId } = render(PaneTitleHandle, { props: { pane } });
    await tick();
    expect(queryByTestId('pane-title')).toBeNull();
  });

  it('keeps an open rename alive across a same-id thread reassignment, cancels on a real swap', async () => {
    // events.ts bumps pane.thread on activity/token-usage/status via
    // replaceThread({ ...thread, … }) — same id, new object. Reading
    // pane.thread.id subscribes the reset effect to that field, so without the
    // id-change guard those same-id reassignments would re-run it and drop the
    // user's in-flight draft. The reset must fire ONLY on a real id change.
    const pane = await buildPane(makeFixtureThread({ id: 'thread-1', title: 'Original' }));
    const { getByTestId, queryByTestId } = render(PaneTitleHandle, { props: { pane } });
    await tick();

    // Open the inline rename (right-click) and type a draft.
    await fireEvent.contextMenu(getByTestId('pane-title'));
    await tick();
    await fireEvent.input(getByTestId('pane-title-input'), { target: { value: 'My Draft' } });

    // A same-id activity bump must leave the edit (and the draft) intact.
    pane.replaceThread({ ...pane.thread!, updatedAt: 999 });
    await tick();
    const stillEditing = getByTestId('pane-title-input') as HTMLInputElement;
    expect(stillEditing).toBeInTheDocument();
    expect(stillEditing.value).toBe('My Draft');

    // An actual thread swap (different id) cancels the rename.
    pane.replaceThread(makeFixtureThread({ id: 'thread-2', title: 'Other' }));
    await tick();
    expect(queryByTestId('pane-title-input')).toBeNull();
    expect(getByTestId('pane-title')).toHaveTextContent('Other');
  });

  it("keeps the editor open with the refusal beside it when another assistant has the name", async () => {
    setBindingMock('RenameThread', async () => {
      throw new TransportError('assistant_name_taken', 'The assistant "Ops" already has that name; names are unique on this computer.');
    });
    const pane = await buildPane(makeFixtureThread({ id: 'thread-1', title: 'Original' }));
    const { getByTestId } = render(PaneTitleHandle, { props: { pane } });
    await tick();

    await fireEvent.contextMenu(getByTestId('pane-title'));
    await tick();
    await fireEvent.input(getByTestId('pane-title-input'), { target: { value: 'ops' } });
    await fireEvent.keyDown(getByTestId('pane-title-input'), { key: 'Enter' });

    await waitFor(() => expect(getByTestId('pane-title-rename-error')).toHaveTextContent('The assistant "Ops" already has that name'));
    expect(getByTestId('pane-title-input')).toBeInTheDocument();
    expect(pane.generalError).toBeNull();
  });

  it('drops a refusal when the pane switches threads', async () => {
    setBindingMock('RenameThread', async () => {
      throw new TransportError('assistant_name_taken', 'The assistant "Ops" already has that name; names are unique on this computer.');
    });
    const pane = await buildPane(makeFixtureThread({ id: 'thread-1', title: 'Original' }));
    const { getByTestId, queryByTestId } = render(PaneTitleHandle, { props: { pane } });
    await tick();

    await fireEvent.contextMenu(getByTestId('pane-title'));
    await tick();
    await fireEvent.input(getByTestId('pane-title-input'), { target: { value: 'ops' } });
    await fireEvent.keyDown(getByTestId('pane-title-input'), { key: 'Enter' });
    await waitFor(() => expect(getByTestId('pane-title-rename-error')).toBeInTheDocument());

    pane.replaceThread(makeFixtureThread({ id: 'thread-2', title: 'Other' }));
    await tick();
    expect(queryByTestId('pane-title-input')).toBeNull();

    await fireEvent.contextMenu(getByTestId('pane-title'));
    await tick();
    expect((getByTestId('pane-title-input') as HTMLInputElement).value).toBe('Other');
    expect(queryByTestId('pane-title-rename-error')).toBeNull();
  });

  it('keeps a failed rename behind the pane banner', async () => {
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {});
    setBindingMock('RenameThread', async () => {
      throw new Error('database is locked');
    });
    const pane = await buildPane(makeFixtureThread({ id: 'thread-1', title: 'Original' }));
    const { getByTestId } = render(PaneTitleHandle, { props: { pane } });
    await tick();

    await fireEvent.contextMenu(getByTestId('pane-title'));
    await tick();
    await fireEvent.input(getByTestId('pane-title-input'), { target: { value: 'Renamed' } });
    await fireEvent.keyDown(getByTestId('pane-title-input'), { key: 'Enter' });

    await waitFor(() => expect(pane.generalError).toBe('Failed to rename thread: database is locked'));
    expect(pane.paneErrorList.find((e) => e.kind === 'general')?.captured?.report.chain)
      .toEqual(['database is locked']);
    consoleError.mockRestore();
  });

  it('gates data-title-fade behind horizontal title overflow in fade mode', async () => {
    const pane = await buildPane(makeFixtureThread({ id: 'thread-1', title: 'Short title' }));
    const { getByTestId } = render(PaneTitleHandle, { props: { pane, fade: true } });
    await tick();

    const scroller = getByTestId('pane-title-scroller');
    let scrollW = 100;
    const clientW = 100;
    Object.defineProperty(scroller, 'scrollWidth', { get: () => scrollW, configurable: true });
    Object.defineProperty(scroller, 'clientWidth', { get: () => clientW, configurable: true });

    await fireEvent.scroll(scroller);
    await tick();
    expect(scroller.hasAttribute('data-title-fade')).toBe(false);

    scrollW = 240;
    await fireEvent.scroll(scroller);
    await tick();
    expect(scroller.hasAttribute('data-title-fade')).toBe(true);

    scrollW = 100;
    await fireEvent.scroll(scroller);
    await tick();
    expect(scroller.hasAttribute('data-title-fade')).toBe(false);
  });
});
