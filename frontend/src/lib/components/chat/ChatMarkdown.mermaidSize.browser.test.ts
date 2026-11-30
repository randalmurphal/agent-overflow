import { render, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import ChatMarkdown from './ChatMarkdown.svelte';
import { EMPTY_PATH_REFS } from '../../utils/pathLinkify';

// A drawn diagram takes the size Mermaid gave it: the column's width, up
// to the diagram's own width, at the diagram's aspect ratio. Labels with
// `<br/>` make Mermaid's markup HTML rather than XML; the size must
// survive that, on a first render and on a remount served from the SVG
// cache.

const HOST_WIDTH = 600;

// Wide: its natural width is well over the column, so it scales down.
const WIDE = `flowchart LR
  a["<b>First step</b><br/>kept when open<br/>or closed this year"] --> b["<b>Second step</b><br/>kept when linked<br/>to a kept record"]
  b --> c["<b>Third step</b><br/>kept when created<br/>in the past 60 days"]
  c --> d["<b>Fourth step</b><br/>otherwise purged"]
  d --> e["<b>Fifth step</b><br/>reviewed before delete"]`;

// Tall: narrower than the column, so it draws at its natural size.
const TALL = `flowchart TD
  a["<b>First</b><br/>line two"] --> b["<b>Second</b><br/>line two"] --> c["<b>Third</b><br/>line two"]
  c --> d["<b>Fourth</b><br/>line two"] --> e["<b>Fifth</b><br/>line two"]`;

beforeEach(() => {
  setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
  setBindingMock('HighlightClassNames', async () => ['none']);
  setBindingMock('HighlightPatch', async () => ({ lines: [] }));
  document.body.innerHTML = '';
});

async function drawn(code: string): Promise<SVGSVGElement> {
  const host = document.createElement('div');
  host.style.width = `${HOST_WIDTH}px`;
  document.body.appendChild(host);
  const { container } = render(ChatMarkdown, {
    target: host,
    props: { source: `\`\`\`mermaid\n${code}\n\`\`\`\n\nlast line`, pathRefs: EMPTY_PATH_REFS },
  });
  await waitFor(
    () => expect(container.querySelector('[data-mermaid-svg] *')).not.toBeNull(),
    { timeout: 10_000 },
  );
  return container.querySelector<SVGSVGElement>('svg[data-mermaid-svg]')!;
}

describe('a drawn Mermaid diagram with HTML labels', () => {
  it.each([
    ['wide', WIDE, true],
    ['tall', TALL, false],
  ])('takes the column width at most, at its own aspect ratio (%s), also from cache', async (_name, code, widerThanColumn) => {
    for (let mount = 0; mount < 2; mount++) {
      document.body.innerHTML = '';
      const svg = await drawn(code);
      const viewBox = svg.viewBox.baseVal;
      expect(viewBox.width, svg.outerHTML.slice(0, 300)).toBeGreaterThan(0);
      const available = svg.parentElement!.getBoundingClientRect().width;
      // The fixture exercises the branch it names.
      expect(viewBox.width > available).toBe(widerThanColumn);
      const width = Math.min(available, viewBox.width);
      const box = svg.getBoundingClientRect();
      expect(box.width).toBeCloseTo(width, 0);
      expect(box.height).toBeCloseTo((width * viewBox.height) / viewBox.width, 0);
    }
  });
});
