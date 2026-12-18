import { render } from '@testing-library/svelte';
import { beforeEach, describe, expect, it } from 'vitest';
import DirectMarkdownDifferentialHarness from './DirectMarkdownDifferentialHarness.svelte';
import { recordVisibleText } from '../../../test/helpers/visibleTextMonotonicity';
import { mockPlainCodeHighlighting } from '../../../test/helpers/highlighting';

type Harness = {
  append(delta: string): Promise<boolean>;
  complete(finalSource: string): Promise<void>;
};

// The reveal crosses several text nodes before completion.
const FIRST_PARAGRAPH =
  'The hour-long monitor rules out a process crash and a multi-minute ' +
  'main-thread lock. Backend items kept persisting. Renderer animation ' +
  'callbacks continued near 165 Hz. The page remained partly interactive. ' +
  'Frontend exceptions explain the pane-local failure.';

// Shorter, with a different ending. The reveal must be replaced atomically.
const COMPLETION =
  'The hour-long monitor rules out a process crash and a multi-minute ' +
  'main-thread lock. Backend items kept persisting. The page remained ' +
  'partly interactive.';

const SECOND_PARAGRAPH =
  'Frontend exceptions explain the pane-local failure without a renderer ' +
  'stall, so the recovery spring is a consequence rather than a physics bug.';

const MULTI_PARAGRAPH_COMPLETION =
  `${FIRST_PARAGRAPH}\n\n` +
  'Frontend exceptions explain the pane-local failure without a renderer ' +
  'stall.';

/** Word-sized reveal units, the shape the smoother emits. */
function revealUnits(source: string): string[] {
  const units: string[] = [];
  let index = 0;
  while (index < source.length) {
    let end = source.indexOf(' ', index);
    end = end < 0 ? source.length : end + 1;
    units.push(source.slice(index, end));
    index = end;
  }
  return units;
}

beforeEach(mockPlainCodeHighlighting);

describe('direct markdown reveal visible-text monotonicity', () => {
  it('extends the visible string at every mutation record of a paragraph reveal', async () => {
    const view = render(DirectMarkdownDifferentialHarness);
    const harness = view.component as unknown as Harness;
    const root = view.container.querySelector<HTMLElement>('[data-differential-direct]');
    if (!root) throw new Error('direct markdown root did not mount');

    const recorder = recordVisibleText(root);
    try {
      for (const unit of revealUnits(FIRST_PARAGRAPH)) await harness.append(unit);
      expect(recorder.check().trim()).toBe(FIRST_PARAGRAPH);

      await harness.complete(COMPLETION);
      expect(recorder.check().trim()).toBe(COMPLETION);
      const baseline = view.container.querySelector('[data-differential-baseline] .markdown-body');
      const direct = view.container.querySelector('[data-differential-direct] .markdown-body');
      expect(direct?.textContent).toBe(baseline?.textContent);
    } finally {
      recorder.stop();
    }
  });

  it('extends the visible string at every mutation record of a tail reveal below a committed paragraph', async () => {
    const view = render(DirectMarkdownDifferentialHarness);
    const harness = view.component as unknown as Harness;
    const root = view.container.querySelector<HTMLElement>('[data-differential-direct]');
    if (!root) throw new Error('direct markdown root did not mount');

    // Start recording after Streamdown has promoted the first paragraph.
    for (const unit of revealUnits(FIRST_PARAGRAPH)) await harness.append(unit);
    await harness.append('\n\n');
    await harness.append('Frontend ');

    const recorder = recordVisibleText(root);
    try {
      for (const unit of revealUnits(SECOND_PARAGRAPH.slice('Frontend '.length))) {
        await harness.append(unit);
      }
      await harness.complete(MULTI_PARAGRAPH_COMPLETION);
      recorder.check();

      const baseline = view.container.querySelector('[data-differential-baseline] .markdown-body');
      const direct = view.container.querySelector('[data-differential-direct] .markdown-body');
      expect(direct?.textContent).toBe(baseline?.textContent);
    } finally {
      recorder.stop();
    }
  });
});
