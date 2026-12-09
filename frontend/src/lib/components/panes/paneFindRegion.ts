// The attachments that make an element a target of its pane's find
// commands (stores/paneFind.svelte.ts).
//
// `paneFindRegion` marks a declared region (`declarePaneFindRegions`):
// focus moving into it, or a press inside it, makes it the region find acts
// on, and it is the root a find seed is read from.
//
// `paneFindSurface` marks a nested surface with keys of its own
// (`declarePaneFindSurface`): focus or a press anywhere in the pane moves
// the commands into the surface or back out of it. Outside a pane element
// only the surface's own events count.

import type { Attachment } from 'svelte/attachments';
import { createLifetime } from '../../utils/lifetime';
import {
  activatePaneFindRegion,
  declarePaneFindSurface,
  setPaneFindRegionElement,
} from '../../stores/paneFind.svelte';

export function paneFindRegion(key: string): Attachment<HTMLElement> {
  return (node) => {
    const life = createLifetime();
    const activate = (): void => activatePaneFindRegion(key);
    life.add(setPaneFindRegionElement(key, node));
    life.listen(node, 'focusin', activate);
    life.listen(node, 'pointerdown', activate, true);
    return life.dispose;
  };
}

export function paneFindSurface(paneId: string, key: () => string | null): Attachment<HTMLElement> {
  return (node) => {
    const root = node.closest<HTMLElement>('[data-pane-id]') ?? node;
    const active = node.ownerDocument.activeElement;
    const surface = declarePaneFindSurface(paneId, key, active !== null && node.contains(active));
    const life = createLifetime();
    life.add(surface.release);
    const track = (event: Event): void => {
      surface.setActive(event.target instanceof Node && node.contains(event.target));
    };
    life.listen(root, 'focusin', track);
    life.listen(root, 'pointerdown', track, true);
    return life.dispose;
  };
}
