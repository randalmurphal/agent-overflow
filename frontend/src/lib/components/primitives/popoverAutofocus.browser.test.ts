// Real-Chromium suite for the field a popover's content starts the
// keyboard in (`data-autofocus`): a hidden element takes no focus, so the
// field is focused once the popover is positioned, also when the content
// arrives later, and focus already inside is left alone.

import { afterEach, describe, expect, it } from 'vitest';
import { createRawSnippet, flushSync, mount, unmount } from 'svelte';
import '../../../app.css';
import Popover from './Popover.svelte';
import { waitFor } from '../../../test/helpers/browserFrames';
import { rawProps } from '../../../test/helpers/rawProps.svelte';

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
const frames = () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));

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

  it('stops watching once a field took the keyboard', async () => {
    // Fields that do not resize the popover, so no refit re-runs the effect
    // and only the watch's own disconnect can stop it.
    const anchor = open('<div id="host" style="position: relative; width: 120px; height: 40px;"></div>');
    await waitFor(() => floating()?.style.visibility === '', 'the popover placed');
    // The watch starts a tick after placement; a field added sooner is taken there.
    await frames();
    const field = (): HTMLInputElement => {
      const input = document.createElement('input');
      input.setAttribute('data-autofocus', '');
      input.style.cssText = 'position: absolute; inset: 0; width: 10px; height: 10px;';
      return input;
    };
    const first = field();
    document.getElementById('host')!.appendChild(first);
    await waitFor(() => document.activeElement === first, 'the late field focused');
    anchor.focus();
    document.getElementById('host')!.appendChild(field());
    await frames();
    expect(document.activeElement).toBe(anchor);
  });

  it('takes no focus when it stops taking the keyboard before the field could', async () => {
    const anchor = document.createElement('button');
    anchor.style.cssText = 'position: fixed; top: 100px; left: 100px; width: 80px; height: 24px;';
    document.body.appendChild(anchor);
    made.push(anchor);
    anchor.focus();
    const props = rawProps({
      anchor,
      open: true,
      onClose: () => {},
      panel: true,
      takesKeyboard: true,
      children: createRawSnippet(() => ({ render: () => '<input id="named" data-autofocus />' })),
    });
    mounted.push(mount(Popover, { target: document.body, props }));
    flushSync();
    // Before the tick the autofocus effect waits on.
    props.takesKeyboard = false;
    flushSync();
    await frames();
    expect(floating()?.style.visibility).toBe('');
    expect(document.activeElement).toBe(anchor);
  });
});
