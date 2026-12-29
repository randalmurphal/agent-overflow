// Only uiwindow advertises this capability, once per document and on
// fullscreen changes. The platform serving the SPA can be a different host.
import { createLifetime } from '../utils/lifetime';
import { createStore } from '../utils/store.svelte';

const store = createStore();
const fullscreen = store.state<boolean | null>(() => null);

export function hasMacIntegratedChrome(): boolean {
  return fullscreen.current !== null;
}

export function isMacFullscreen(): boolean {
  return fullscreen.current === true;
}

function apply(value: unknown): void {
  fullscreen.current = typeof value === 'boolean' ? value : null;
  const root = document.documentElement;
  root.classList.toggle('mac-window', hasMacIntegratedChrome());
  root.classList.toggle('mac-fullscreen', isMacFullscreen());
}

export function installMacWindowChrome(): () => void {
  const host = window as Window & { __aoMacWindowChrome?: { fullscreen: boolean } };
  const sync = () => apply(host.__aoMacWindowChrome?.fullscreen);
  const life = createLifetime();
  life.listen(window, 'ao-mac-window-chrome', sync);
  life.add(() => apply(null));
  sync();
  return life.dispose;
}
