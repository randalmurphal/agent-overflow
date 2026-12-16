import { describe, expect, it, beforeEach, afterEach, vi } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import EditorHostDialog from './EditorHostDialog.svelte';
import { openWorkspaceInEditor } from '../../stores/openInEditor';
import { saveComputerSSH } from '../../stores/computerSSH.svelte';
import EditorLink from './EditorLink.svelte';
import { setBindingMock, getBindingMock } from '../../../test/mocks/bindings-app';
import { getToasts, removeToast } from '../../stores/toast.svelte';
import { setPageGrantsFromBootstrap } from '../../transport/scopes';

describe('<EditorLink>', () => {
  beforeEach(() => {
    setPageGrantsFromBootstrap(false);
    // The toast registry is a module-level singleton; drain it so a
    // toast left by a sibling describe block can't satisfy a "find
    // this error" assertion below.
    for (const toast of getToasts()) {
      removeToast(toast.id);
    }
  });

  afterEach(() => {
    setPageGrantsFromBootstrap(false);
  });

  it('asks once for a local SSH alias and opens the selected file only on confirmation', async () => {
    const launch = setBindingMock('OpenSSHWorkspace', vi.fn(async () => undefined));
    saveComputerSSH('other', { target: 'user@server', binary: 'agent-overflow' });
    setBindingMock('ListSSHConfigHosts', async () => ['server-alias']);
    const dialog = render(EditorHostDialog);
    const view = render(EditorLink, { props: {
      asIcon: true, backend: 'other', path: 'src/a.ts', workspacePath: '/two', line: 42, col: 7,
    } });
    const link = view.getByTestId('editor-link-icon');
    await fireEvent.click(link);
    await fireEvent.click(await dialog.findByText('Cancel'));
    expect(launch).not.toHaveBeenCalled();
    await fireEvent.click(link);
    const alias = await dialog.findByLabelText('SSH host for other');
    await fireEvent.input(alias, { target: { value: 'server-alias' } });
    await fireEvent.click(dialog.getByText('Save and open'));
    await waitFor(() => expect(launch).toHaveBeenCalledWith('server-alias', '/two', 'src/a.ts', 42, 7, ''));
    await openWorkspaceInEditor('other', '/three', 'zed');
    expect(launch).toHaveBeenLastCalledWith('server-alias', '/three', '', 0, 0, 'zed');
    expect(launch).toHaveBeenCalledTimes(2);
  });

  it('renders inline with the path as text by default', () => {
    setBindingMock('OpenInEditor', vi.fn(async () => undefined));
    const { getByTestId } = render(EditorLink, { props: { backend: '', path: 'src/lib/foo.ts' } });
    const link = getByTestId('editor-link');
    // Inline mode uses a <button> rather than <a href="#"> — Svelte's
    // a11y rule rejects "#"; the visual treatment + accessibility live
    // in the class + aria-label.
    expect(link.tagName).toBe('BUTTON');
    expect(link.textContent).toBe('src/lib/foo.ts');
    expect(link.getAttribute('data-path')).toBe('src/lib/foo.ts');
  });

  it('renders as an icon button when asIcon=true', () => {
    setBindingMock('OpenInEditor', vi.fn(async () => undefined));
    const { getByTestId, queryByTestId } = render(EditorLink, {
      props: { backend: '', path: 'a/b.ts', asIcon: true },
    });
    expect(queryByTestId('editor-link')).toBeNull();
    const btn = getByTestId('editor-link-icon');
    expect(btn.tagName).toBe('BUTTON');
  });

  it.each([
    ['invokes OpenInEditor with path/line/col/workspacePath on click', { path: 'src/foo.ts', line: 12, col: 4, workspacePath: '/work' }, ['src/foo.ts', 12, 4, '/work', '']],
    ['defaults line/col/workspacePath when not supplied', { path: 'README.md' }, ['README.md', 0, 0, '', '']],
  ])('%s', async (_case, props, args) => {
    const mock = setBindingMock('OpenInEditor', vi.fn(async () => undefined));
    const { getByTestId } = render(EditorLink, { props: { backend: '', ...props } });
    await fireEvent.click(getByTestId('editor-link'), { ctrlKey: true });
    await waitFor(() => {
      expect(mock).toHaveBeenCalledTimes(1);
    });
    expect(mock.mock.calls[0]).toEqual(args);
  });

  it('toasts the binding error message verbatim', async () => {
    setBindingMock('OpenInEditor', vi.fn(async () => {
      throw new Error('no editor available — set $EDITOR');
    }));
    const { getByTestId } = render(EditorLink, { props: { backend: '', path: 'a.ts' } });
    await fireEvent.click(getByTestId('editor-link'), { ctrlKey: true });
    await waitFor(() => {
      const toasts = getToasts();
      const match = toasts.find((t) => t.message === 'no editor available — set $EDITOR');
      expect(match?.type).toBe('error');
    });
  });

  it.each([
    ['stops propagation when stopPropagation=true so a wrapping click does not fire', { stopPropagation: true }, 0],
    ['lets the click bubble when stopPropagation=false (default)', {}, 1],
  ])('%s', async (_case, props, parentClicks) => {
    setBindingMock('OpenInEditor', vi.fn(async () => undefined));
    const parentClick = vi.fn();
    const { getByTestId } = render(EditorLink, {
      props: { backend: '', path: 'a.ts', asIcon: true, ...props },
    });
    // Listen on document.body so the event has to bubble through the
    // testing-library container to reach us.
    document.body.addEventListener('click', parentClick);
    try {
      await fireEvent.click(getByTestId('editor-link-icon'));
      expect(parentClick).toHaveBeenCalledTimes(parentClicks);
    } finally {
      document.body.removeEventListener('click', parentClick);
    }
  });

  it('prevents default click behavior so a parent form submit does not fire', async () => {
    setBindingMock('OpenInEditor', vi.fn(async () => undefined));
    const { getByTestId } = render(EditorLink, { props: { backend: '', path: 'a.ts' } });
    const link = getByTestId('editor-link');
    const event = new MouseEvent('click', { bubbles: true, cancelable: true, ctrlKey: true });
    link.dispatchEvent(event);
    expect(event.defaultPrevented).toBe(true);
    // Ensure the binding was still invoked despite preventDefault.
    await waitFor(() => {
      const mock = getBindingMock('OpenInEditor');
      expect(mock?.mock.calls.length).toBe(1);
    });
  });

  it('overrides label when provided', () => {
    setBindingMock('OpenInEditor', vi.fn(async () => undefined));
    const { getByTestId } = render(EditorLink, {
      props: { backend: '', path: 'a/b/c.ts', label: 'c.ts' },
    });
    const link = getByTestId('editor-link');
    expect(link.textContent).toBe('c.ts');
    expect(link.getAttribute('title')).toBe('View c.ts');
    expect(link.getAttribute('aria-label')).toBe('View c.ts');
  });

  it('does not duplicate line and column suffixes in labelled editor tooltips', () => {
    setBindingMock('OpenInEditor', vi.fn(async () => undefined));
    const { getByTestId } = render(EditorLink, {
      props: { backend: '', path: 'src/lib/foo.ts', line: 12, col: 4, label: 'foo.ts:12:4' },
    });
    expect(getByTestId('editor-link').getAttribute('title')).toBe(
      'View foo.ts:12:4',
    );
  });

  it('supports explicit action text for icon-only callers', () => {
    setBindingMock('OpenInEditor', vi.fn(async () => undefined));
    const { getByTestId } = render(EditorLink, {
      props: { backend: '',
        path: '/work/project',
        asIcon: true,
        ariaLabel: 'Open Workspace in Editor',
        title: 'Open Workspace in Editor',
      },
    });
    const button = getByTestId('editor-link-icon');
    expect(button.getAttribute('title')).toBe('Open Workspace in Editor');
    expect(button.getAttribute('aria-label')).toBe('Open Workspace in Editor');
  });

  it('renders inert text and omits icon actions in a view-only session', () => {
    setPageGrantsFromBootstrap(true);
    const open = setBindingMock('OpenInEditor', vi.fn(async () => undefined));
    const inline = render(EditorLink, { props: { backend: '', path: 'src/foo.ts' } });
    const icon = render(EditorLink, { props: { backend: '', path: 'src/foo.ts', asIcon: true } });

    expect(inline.queryByTestId('editor-link')).toBeNull();
    expect(inline.getByTestId('editor-link-disabled').textContent).toBe('src/foo.ts');
    expect(icon.queryByTestId('editor-link-icon')).toBeNull();
    expect(open).not.toHaveBeenCalled();
  });
});
