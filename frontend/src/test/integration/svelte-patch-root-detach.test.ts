// Regression suite for the "root-detach-unlink" hunk of
// the Svelte pnpm patch (frontend/patches/README.md).
//
// Pristine svelte: `mount()` inside an effect parents the new root
// to that effect. When the effect runs again, `destroy_effect_children`
// detaches each root child (`parent = null`) but leaves its `prev`/`next`
// links. A batch that schedules both detached roots traverses the first,
// climbs through its stale `next` into the second and flips that root's
// CLEAN bit, then flips it again as the second root of the batch. The
// second root stays dirty, so every later update under it bails in
// `Batch#schedule` and its DOM stops changing. CompactBlocks keeps its
// component islands across reconcile runs in exactly this shape: a display
// formula after a paragraph with inline math kept its source fallback once
// KaTeX finished loading after the reconcile effect ran again.
//
// Drop the hunk when this suite passes on an unpatched release.
import { expect, it } from 'vitest';
import { flushSync, mount, unmount } from 'svelte';
import { get, set, state } from 'svelte/internal/client';
import IslandMounter from './svelte-patch-fixtures/IslandMounter.svelte';

it('roots mounted in an effect keep updating after the effect runs again', async () => {
  const revision = state(0);
  const islands: { bump(): void }[] = [];
  const target = document.body.appendChild(document.createElement('div'));
  const app = mount(IslandMounter, { target, props: { revision: () => get(revision), islands } });
  try {
    flushSync();
    expect(islands).toHaveLength(2);
    set(revision, 1);
    flushSync();

    const shown = () => [...target.querySelectorAll('[data-island]')].map((node) => node.textContent).join(',');
    // Both islands in one batch, then the second alone.
    islands[0].bump();
    islands[1].bump();
    flushSync();
    expect(shown()).toBe('1,1');
    islands[1].bump();
    flushSync();
    expect(shown()).toBe('1,2');
  } finally {
    // Detached roots outlive the component that mounted them.
    for (const island of islands) unmount(island);
    unmount(app);
    target.remove();
  }
});
