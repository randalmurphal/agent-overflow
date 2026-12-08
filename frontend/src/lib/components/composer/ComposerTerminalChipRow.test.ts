import { describe, expect, it, vi } from 'vitest';
import { fireEvent, render } from '@testing-library/svelte';
import ComposerTerminalChipRow from './ComposerTerminalChipRow.svelte';
import type { TerminalChip } from '../../types/draft';

function chip(id: string): TerminalChip {
  return { id, label: 'terminal', preview: `$ ${id}`, content: `${id} output`, createdAt: 1 };
}

function previewButton(container: HTMLElement, id: string): HTMLElement {
  return container.querySelector(`[aria-controls="chip-body-${id}"]`) as HTMLElement;
}

describe('<ComposerTerminalChipRow>', () => {
  it('expands only the toggled chip and keeps it expanded across a visible flip', async () => {
    const chips = [chip('a'), chip('b')];
    const { container, rerender } = render(ComposerTerminalChipRow, {
      props: { chips, onRemove: vi.fn() },
    });
    await fireEvent.click(previewButton(container, 'a'));
    expect(previewButton(container, 'a').getAttribute('aria-expanded')).toBe('true');
    expect(previewButton(container, 'b').getAttribute('aria-expanded')).toBe('false');

    await rerender({ chips, onRemove: vi.fn(), visible: false });
    expect(container.querySelector('[data-testid="terminal-chip-row"]')).toBeNull();
    await rerender({ chips, onRemove: vi.fn(), visible: true });
    expect(previewButton(container, 'a').getAttribute('aria-expanded')).toBe('true');

    await fireEvent.click(previewButton(container, 'a'));
    expect(previewButton(container, 'a').getAttribute('aria-expanded')).toBe('false');
  });

  it('forgets a removed chip, so a chip re-staged under the same id starts collapsed', async () => {
    const onRemove = vi.fn();
    const { container, getAllByLabelText, rerender } = render(ComposerTerminalChipRow, {
      props: { chips: [chip('a')], onRemove },
    });
    await fireEvent.click(previewButton(container, 'a'));
    expect(previewButton(container, 'a').getAttribute('aria-expanded')).toBe('true');

    await fireEvent.click(getAllByLabelText('Remove Terminal Context')[0]);
    expect(onRemove).toHaveBeenCalledWith('a');
    await rerender({ chips: [], onRemove });
    await rerender({ chips: [chip('a')], onRemove });
    expect(previewButton(container, 'a').getAttribute('aria-expanded')).toBe('false');
  });
});
