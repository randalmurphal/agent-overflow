import { expect, it, vi } from 'vitest';
import { mount, unmount } from 'svelte';
import '../../../app.css';
import WorkspaceFile from './WorkspaceFile.svelte';
import { makeStubPanelContext } from '../../../test/helpers/panelContext';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { HOME_BACKEND } from '../../transport/backendKey';

it.each(['short', 'wide'])('centers a %s line inside the file without moving the pane strip', async (width) => {
  const strip = document.createElement('div');
  strip.style.cssText = 'width:650px;overflow:auto';
  const target = document.createElement('div');
  target.style.cssText = 'display:flex;flex-direction:column;width:500px;height:400px;margin-left:450px';
  strip.append(target);
  document.body.append(strip);
  const ctx = makeStubPanelContext();
  const file = { backend: HOME_BACKEND, path: 'example.ts', workspacePath: '/repo', line: 70, col: 1 };
  setBindingMock('ReadWorkspaceText', async () => Array.from({ length: 140 }, (_, i) =>
    i === 69 && width === 'wide' ? 'a long source line '.repeat(20) : 'line ' + i).join('\n'));
  const app = mount(WorkspaceFile, { target, props: {
    ctx, file, workspace: ctx.workspace!, onClose() {}, onReview() {},
  } });
  try {
    const scroller = target.querySelector<HTMLElement>('[data-testid="workspace-file"]')!;
    scroller.style.scrollBehavior = 'smooth';
    await vi.waitFor(() => expect(target.querySelector('mark[data-line="70"]')).not.toBeNull());
    const view = scroller.getBoundingClientRect();
    const line = target.querySelector('mark')!.getBoundingClientRect();
    expect(Math.abs(line.top + line.height / 2 - view.top - scroller.clientHeight / 2)).toBeLessThan(1);
    expect(strip.scrollLeft).toBe(0);
    if (width === 'wide') expect(Math.abs(line.left - view.left)).toBeLessThan(1);
    else expect(scroller.scrollLeft).toBe(0);
  } finally {
    await unmount(app);
    strip.remove();
  }
});
