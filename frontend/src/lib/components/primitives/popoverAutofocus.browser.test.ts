// Real-Chromium suite for the field a popover's content starts the
// keyboard in (`data-autofocus`): a hidden element takes no focus, so the
// field is focused once the popover is positioned, also when the content
// arrives later, and focus already inside is left alone.

import { afterEach, describe, expect, it } from 'vitest';
import { createRawSnippet, flushSync, mount, unmount } from 'svelte';
import '../../../app.css';
import Popover from './Popover.svelte';
import { waitFor } from '../../../test/helpers/browserFrames';

const mounted: object[] = [];
const made: HTMLElement[] = [];
afterEach(() => {
  for (const app of mounted.splice(0)) unmount(app);
  for (const el of made.splice(0)) el.remove();
});

function open(html: string, props: Record<string, unknown> = {}): HTMLButtonElement {
  const anchor = document.createElement('button');
  anchor.style.cssText = 'position: fixed; top: 100px; left: 100px; width: 80px; height: 24px;';
  document.body.appendChild(anchor);
  made.push(anchor);
  anchor.focus();
  mounted.push(mount(Popover, {
    target: document.body,
    props: { anchor, open: true, onClose: () => {}, panel: true, children: createRawSnippet(() => ({ render: () => html })), ...props },
  }));
  flushSync();
  return anchor;
}

const floating = () => document.querySelector<HTMLElement>('[data-popover]');

describe('a popover whose content names its first field', () => {
  it('gives that field the keyboard once it shows', async () => {
    open('<form><input id="first" /><input id="named" data-autofocus /></form>');
    await waitFor(() => document.activeElement?.id === 'named', 'the named field focused');
    expect(floating()!.style.visibility).toBe('');
  });

  it('focuses a field that arrives after the popover opened', async () => {
    const anchor = open('<div id="host"><p>Opening…</p></div>');
    await waitFor(() => floating()?.style.visibility === '', 'the popover placed');
    expect(document.activeElement).toBe(anchor);
    const field = document.createElement('input');
    field.id = 'late';
    field.setAttribute('data-autofocus', '');
    document.getElementById('host')!.appendChild(field);
    await waitFor(() => document.activeElement === field, 'the late field focused');
  });

  it('leaves focus that is already inside where it is', async () => {
    open('<div id="host"><button id="row">Row</button></div>');
    await waitFor(() => floating()?.style.visibility === '', 'the popover placed');
    const row = document.getElementById('row')!;
    row.focus();
    const field = document.createElement('input');
    field.setAttribute('data-autofocus', '');
    document.getElementById('host')!.appendChild(field);
    await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    expect(document.activeElement).toBe(row);
  });

  it('takes no focus when it leaves the keyboard with its anchor', async () => {
    const anchor = open('<input id="named" data-autofocus />', { takesKeyboard: false });
    await waitFor(() => floating()?.style.visibility === '', 'the popover placed');
    await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    expect(document.activeElement).toBe(anchor);
  });
});
