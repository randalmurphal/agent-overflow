// Leaves a Svelte root mounted, so Svelte's count of the document's
// delegated click listener stays above zero after this file retires.
import { flushSync, mount } from 'svelte';
import { it } from 'vitest';
import Clicker from './Clicker.svelte';

it('mounts a component with a delegated click and leaves it mounted', () => {
  mount(Clicker, { target: document.body.appendChild(document.createElement('div')), props: { onclick: () => {} } });
  flushSync();
});
