import { flushSync, mount, unmount } from 'svelte';
import { expect, it } from 'vitest';
import Clicker from './Clicker.svelte';

it("hears a delegated click outside its root through Svelte's document listener, which Svelte counted as added", () => {
  let clicks = 0;
  const target = document.body.appendChild(document.createElement('div'));
  const root = mount(Clicker, { target, props: { onclick: () => { clicks += 1; } } });
  flushSync();
  // Moved out of its container, as a portal moves it: only the document's
  // listener sees the click.
  const button = target.querySelector('button')!;
  document.body.append(button);
  button.click();
  expect(clicks).toBe(1);
  unmount(root);
});
