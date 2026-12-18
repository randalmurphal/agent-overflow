import { render, waitFor } from '@testing-library/svelte';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { tick } from 'svelte';
import { applySettingsSnapshot, getSettings } from '../../stores/settings.svelte';
import '../../../app.css';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import ChatMarkdown from './ChatMarkdown.svelte';
import { CHAT_MARKDOWN_SETTLED_CONTEXT } from './markdownSettledContext';
import { EMPTY_PATH_REFS } from '../../utils/pathLinkify';
import { FORGE_ATTACHMENT_SOURCE_CONTEXT } from './markdown/forgeAttachmentContext';
import { markdownFindText } from './markdown/markdownFindText';
import { findTextSegments } from '../../utils/findHighlights';
import { foldFindText } from '../../utils/findMatch';
import type { ForgeAttachmentSource } from '../../utils/forgeAttachments';

// An island drawn after the render (math, a Mermaid diagram) whose
// renderer rejects its source shows that source, at the size of the text,
// on every surface; find skips it as it skips a drawn island.

const GITHUB: ForgeAttachmentSource = {
  pr: { forge: 'github', host: 'github.com', namespace: 'acme', repo: 'widget', number: 4 },
  backend: 'home',
  webBase: 'https://github.com/acme/widget/pull/4',
};
const GITLAB: ForgeAttachmentSource = {
  pr: { forge: 'gitlab', host: 'gitlab.com', namespace: 'group', repo: 'widget', number: 3 },
  backend: 'home',
  webBase: 'https://gitlab.com/group/widget/-/merge_requests/3',
};

beforeEach(() => {
  setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
  setBindingMock('HighlightClassNames', async () => ['none']);
  setBindingMock('HighlightPatch', async () => ({ lines: [] }));
  document.body.innerHTML = '';
});

async function mounted(source: string, forge: ForgeAttachmentSource | null): Promise<HTMLElement> {
  const host = document.createElement('div');
  host.style.width = '600px';
  document.body.appendChild(host);
  let drawnAtSettlement: boolean | undefined;
  function settled() {
    drawnAtSettlement ??= Boolean(
      host.querySelector('.mermaid-rendered') &&
      !host.querySelector('.math-source-fallback, .mermaid-source-fallback'),
    );
  }
  const { container } = render(ChatMarkdown, {
    target: host,
    props: forge
      ? { source, pathRefs: EMPTY_PATH_REFS, embeddedHtml: true, class: 'review-prose' }
      : { source, pathRefs: EMPTY_PATH_REFS },
    context: new Map<string, unknown>([
      [FORGE_ATTACHMENT_SOURCE_CONTEXT, () => forge],
      [CHAT_MARKDOWN_SETTLED_CONTEXT, settled],
    ]),
  });
  await waitFor(() => expect(drawnAtSettlement).toBeDefined(), { timeout: 10_000 });
  expect(drawnAtSettlement).toBe(true);
  expect(container.querySelector('.markdown-body')?.textContent).toContain('last line');
  return container.querySelector<HTMLElement>('.markdown-body')!;
}

const BAD_DIAGRAM = 'graph TD\n  A--> this is not valid ((';

const SURFACES = [
  // Each surface's inline and display math forms.
  ['GitHub', GITHUB, 'Invalid: $\\frac{1}{$ and $`\\undefinedmacro`$', '```math\n\\frac{1}{\n```'],
  ['GitLab', GITLAB, 'Invalid: $\\frac{1}{$ and $`\\undefinedmacro`$', '```math\n\\frac{1}{\n```'],
  ['agent chat', null, 'Invalid: $$\\frac{1}{$$ and $$\\undefinedmacro$$', '$$\n\\frac{1}{\n$$'],
] as const;

it('withdraws a queued settlement when its row leaves before the flush ends', async () => {
  const settled = vi.fn();
  const view = render(ChatMarkdown, {
    props: { source: 'plain', pathRefs: EMPTY_PATH_REFS },
    context: new Map([[CHAT_MARKDOWN_SETTLED_CONTEXT, settled]]),
  });
  view.unmount();
  await Promise.resolve();
  expect(settled).not.toHaveBeenCalled();
});

describe('an island its renderer rejects', () => {
  it.each(SURFACES)('shows its source on %s', async (_name, forge, inline, display) => {
    const source = `${inline}\n\n${display}\n\n\`\`\`mermaid\n${BAD_DIAGRAM}\n\`\`\`\n\nlast line`;
    const root = await mounted(source, forge);

    expect(root.querySelectorAll('.math-inline [data-render-failed]')).toHaveLength(2);
    expect(root.querySelector('p')!.innerText).toBe('Invalid: \\frac{1}{ and \\undefinedmacro');

    // Display math: the source once, the host settled on it.
    const display_ = root.querySelector<HTMLElement>('.math-display')!;
    expect(display_.querySelector('[data-render-failed]')).not.toBeNull();
    expect(display_.classList.contains('math-rendered')).toBe(true);
    expect(display_.innerText.trim()).toBe('\\frac{1}{');
    expect(display_.querySelectorAll('pre')).toHaveLength(1);

    // The diagram: its source once, in a box the size of that text.
    const diagram = root.querySelector<HTMLElement>('.streamdown-mermaid-host')!;
    expect(diagram.querySelector('[data-render-failed]')).not.toBeNull();
    expect(diagram.classList.contains('mermaid-rendered')).toBe(true);
    expect(diagram.innerText.trim()).toBe(BAD_DIAGRAM);
    expect(diagram.querySelectorAll('pre')).toHaveLength(1);
    const pre = diagram.querySelector('pre')!;
    const margins = parseFloat(getComputedStyle(pre).marginTop) + parseFloat(getComputedStyle(pre).marginBottom);
    expect(Math.abs(diagram.getBoundingClientRect().height - pre.getBoundingClientRect().height - margins)).toBeLessThan(1);
    expect(pre.getBoundingClientRect().height).toBeLessThan(120);

    // Find skips every island, drawn or not, as its projection does.
    const text = (run: string) => foldFindText(run).replace(/\s+/g, ' ').trim();
    const dom = findTextSegments(root).map(text).filter(Boolean);
    const projected = markdownFindText(source, { embeddedHtml: forge !== null, forgeSource: forge }).runs.map(text).filter(Boolean);
    expect(projected).toEqual(dom);
  });

  it('settles on the source when Mermaid cannot identify the diagram type', async () => {
    const source = 'unknownDiagram\n  first --> second';
    const root = await mounted('```mermaid\n' + source + '\n```\n\nlast line', null);
    const pre = root.querySelector('[data-streamdown-mermaid][data-render-failed] pre');
    expect(pre?.textContent?.trim()).toBe(source);
    const settings = getSettings();
    try {
      const sansFont = settings.sansFont === 'system' ? 'geist' : 'system';
      applySettingsSnapshot({ ...settings, sansFont });
      await tick();
      expect(pre!.isConnected).toBe(true);
    } finally {
      applySettingsSnapshot(settings);
    }
  });

  it('still typesets a valid formula and draws a valid diagram', async () => {
    const root = await mounted('Valid $x^2$ here.\n\n```mermaid\ngraph TD\n  A --> B\n```\n\nlast line', GITHUB);
    expect(root.querySelector('.math-inline .katex')).not.toBeNull();
    expect(root.querySelector('[data-mermaid-svg] svg')).not.toBeNull();
    expect(root.querySelector('[data-render-failed]')).toBeNull();
  });
});
