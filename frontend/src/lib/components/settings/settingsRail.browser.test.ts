// Real-Chromium suite for the Settings list of pages: the active page's
// entry is in view when Settings opens on a page far down the list, and
// when the active page changes to one out of view.

import { afterEach, describe, expect, it } from 'vitest';
import { mount, unmount } from 'svelte';
import { SvelteMap } from 'svelte/reactivity';
import '../../../app.css';
import SettingsRail from './SettingsRail.svelte';
import type { SettingsSection } from '../../stores/settingsSections';
import { HOME_BACKEND } from '../../transport/backendKey';
import { raf, waitFor } from '../../../test/helpers/browserFrames';

const mounted: { app: object; host: HTMLElement }[] = [];

afterEach(() => {
  for (const { app, host } of mounted.splice(0)) {
    unmount(app);
    host.remove();
  }
});

function mountRail(section: SettingsSection) {
  const host = document.createElement('div');
  host.style.cssText = 'position: fixed; top: 0; left: 0; width: 260px; height: 320px; display: flex;';
  document.body.appendChild(host);
  const state = new SvelteMap<string, SettingsSection>([['section', section]]);
  const app = mount(SettingsRail, {
    target: host,
    props: { get activeSection() { return state.get('section')!; }, computer: HOME_BACKEND, onSelectSection() {}, onSelectHit() {} },
  });
  mounted.push({ app, host });
  const list = host.querySelector<HTMLElement>('[role="tablist"]')!;
  const inView = (id: SettingsSection) => {
    const tab = host.querySelector<HTMLElement>(`#settings-tab-${id}`)!.getBoundingClientRect();
    const box = list.getBoundingClientRect();
    return tab.top >= box.top && tab.bottom <= box.bottom;
  };
  return { list, inView, show: (id: SettingsSection) => state.set('section', id) };
}

describe('the Settings list of pages', () => {
  it('opens with the active page in view, and follows it to a page out of view', async () => {
    const rail = mountRail('experimental');
    await raf();
    expect(rail.list.scrollHeight, 'the list is taller than its box').toBeGreaterThan(rail.list.clientHeight);
    expect(rail.inView('experimental')).toBe(true);
    expect(rail.list.scrollTop).toBeGreaterThan(0);

    rail.show('theme');
    await waitFor(() => rail.inView('theme'), 'the first page back in view');
    rail.show('experimental');
    await waitFor(() => rail.inView('experimental'), 'the Experimental page in view again');
  });

  it('leaves the list where it is while the active page is in view', async () => {
    const rail = mountRail('theme');
    await raf();
    expect(rail.inView('theme')).toBe(true);
    expect(rail.list.scrollTop).toBe(0);
  });
});
