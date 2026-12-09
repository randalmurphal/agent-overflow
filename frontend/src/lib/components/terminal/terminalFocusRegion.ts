import { notifyTerminalFocus } from '../../stores/terminalStore.svelte';
import { createLifetime } from '../../utils/lifetime';

/** Counts focus inside `node` as the pane's terminal focus while it is
 * attached (stores/terminalStore.svelte.ts `getTerminalFocused`). */
export function terminalFocusRegion(paneId: string): (node: HTMLElement) => () => void {
  return (node) => {
    node.dataset.terminalFocusRegion = '';
    let counted = false;
    const set = (focused: boolean) => {
      if (counted === focused) return;
      counted = focused;
      notifyTerminalFocus(paneId, focused);
    };
    const life = createLifetime();
    // Focus moving inside the region leaves and re-enters it in one turn.
    life.listen(node, 'focusin', () => set(true));
    life.listen(node, 'focusout', () => set(false));
    life.add(() => set(false));
    if (node.contains(document.activeElement)) set(true);
    return life.dispose;
  };
}
