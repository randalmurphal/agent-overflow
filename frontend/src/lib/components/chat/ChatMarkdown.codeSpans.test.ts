import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import ChatMarkdown from './ChatMarkdown.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { CHAT_MARKDOWN_SETTLED_CONTEXT } from './markdownSettledContext';
import {
  getCachedBlockSpans,
  requestBlockSpans,
  trimCodeSpanCache,
} from '../../stores/codeSpanCache';
import { resetRegistry } from '../../../test/resetRegistry';
import { isCodeBlockUnwrapped } from './markdown/codeWrapState';
import { installDiagnosticsCapture } from '../../../test/helpers/diagnostics';
import {
  MIN_FIRE_INTERVAL_MS,
  __streamdownCodeHostStatsForTest,
} from './markdown/StreamdownCodeHost.svelte';
import { createProvenAppend } from '../../markdown';
import {
  TextLineChain,
  applyLiveCode,
  type HighlightLiveCodeEvent,
} from '../../stores/liveCodeSpans.svelte';
import { contentKey } from '../../utils/fnv1a';
import { __resetAnimationFrameCoordinatorForTest } from '../../utils/animationFrameBatcher';
import { ensureSyntaxClassNames } from '../../stores/syntaxSpans';

// Integration coverage for the backend-span code-block host
// (StreamdownCodeHost + codeSpanCache) mounted through a real
// Streamdown instance. Proves the wire round trip: fenced block →
// HighlightCode request → `syntax-<name>` class spans in the DOM,
// plus the copy contract (code textContent === fence source) and the
// plain-render degrade paths.

const SOURCE = 'def route():\n    pass';

function keywordSpans() {
  // Line 1: "def" (3 bytes) as class 1, rest plain. Line 2: plain.
  return {
    lang: 'python',
    lines: [{ r: [3, 1] }, {}],
    truncated: false,
  };
}

function mockHighlightMetadata(): void {
  setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
  setBindingMock('HighlightClassNames', async () => ['none', 'keyword', 'string']);
}

beforeEach(mockHighlightMetadata);

const LIVE_ROW = { threadId: 't1', itemId: 'i1' };

function chainOf(text: string): number[] {
  const chain = new TextLineChain(text);
  return Array.from({ length: chain.lineCount }, (_, i) => chain.at(i));
}

// A backend `highlight:live` push with spans for fence 0 of LIVE_ROW (seq 1
// is the fence's first push, which has none), applied to the store as the
// ingest does once the schema check passes: a push naming span classes
// lands only after the class table has loaded.
async function pushLive(text: string, lines: object[], overrides: Partial<HighlightLiveCodeEvent> = {}) {
  const event: HighlightLiveCodeEvent = {
    threadId: 't1',
    itemId: 'i1',
    fence: 0,
    lang: 'python',
    seq: 2,
    from: 0,
    lineHashes: chainOf(text),
    lines: lines as HighlightLiveCodeEvent['lines'],
    final: false,
    ...overrides,
  };
  const firstPush = event.seq === 1 && (event.lines ?? []).every((line) => !line.r?.length);
  if (!firstPush) await ensureSyntaxClassNames();
  applyLiveCode(event, '');
  await tick();
}

// The host fires a span request at once or on its throttle timer, at most
// MIN_FIRE_INTERVAL_MS later. A test proving that no request is made fakes
// that timer and the clock it reads (`nowMs`), and keeps the clock fake while
// it waits: `vi.waitFor` advances it.
function fakeFireThrottle(): void {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] });
  onTestFinished(() => {
    vi.useRealTimers();
  });
}

// Runs every fire the host has queued and settles the request each starts.
async function runQueuedFires(): Promise<void> {
  await vi.advanceTimersByTimeAsync(MIN_FIRE_INTERVAL_MS);
}

function keywordText(container: HTMLElement): string[] {
  return Array.from(container.querySelectorAll('.syntax-keyword'), (el) => el.textContent ?? '');
}

import { OBSERVE_SCOPES, pairWithScopes, resetToLocalPage } from '../../../test/helpers/scopes';
import { getToasts } from '../../stores/toast.svelte';

describe('<ChatMarkdown> code-block spans', () => {
  afterEach(() => {
    delete (navigator as { clipboard?: unknown }).clipboard;
  });

  it('renders backend spans as syntax classes and keeps textContent equal to the source', async () => {
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });

    await waitFor(() => {
      expect(container.querySelector('.syntax-keyword')).not.toBeNull();
    });

    expect(rpc).toHaveBeenCalledWith({ lang: 'python', source: SOURCE });
    const keyword = container.querySelector('.syntax-keyword');
    expect(keyword?.textContent).toBe('def');

    // Copy contract: exact partition + real newline text nodes.
    const code = container.querySelector('[data-code-source] code');
    expect(code?.textContent).toBe(SOURCE);
    expect(container.querySelector('[data-code-source]')?.getAttribute('data-code-source')).toBe('');
  });

  it('unmounts the completed code component after its exact spans become cacheable', async () => {
    let resolveHighlight!: (value: ReturnType<typeof keywordSpans>) => void;
    setBindingMock(
      'HighlightCode',
      () => new Promise((resolve) => {
        resolveHighlight = resolve;
      }),
    );
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    const { markdown, liveRoot } = await waitFor(() => {
      const found = container.querySelector('.md-committed');
      const host = container.querySelector<HTMLElement>('.streamdown-code-host');
      expect(found).not.toBeNull();
      expect(host).not.toBeNull();
      expect(host?.querySelector('.syntax-keyword')).toBeNull();
      return { markdown: found!, liveRoot: host! };
    });
    const commentCount = (): number => {
      const walker = document.createTreeWalker(markdown, NodeFilter.SHOW_COMMENT);
      let count = 0;
      while (walker.nextNode()) count++;
      return count;
    };
    const mountedComments = commentCount();
    expect(mountedComments).toBeGreaterThan(2);

    // Retiring a cacheable island must neither force a live Selection read
    // nor build the syntax-span DOM reactively before the static copy does.
    let reactiveSyntaxInsertion = false;
    const inspect = (records: MutationRecord[]): void => {
      for (const record of records) {
        if (!liveRoot.contains(record.target)) continue;
        for (const node of record.addedNodes) {
          if (
            node instanceof Element &&
            (node.matches('.syntax-keyword') || node.querySelector('.syntax-keyword'))
          ) reactiveSyntaxInsertion = true;
        }
      }
    };
    const observer = new MutationObserver(inspect);
    observer.observe(liveRoot, { subtree: true, childList: true });
    const getSelection = vi.spyOn(document, 'getSelection');
    try {
      await waitFor(() => expect(resolveHighlight).toBeTypeOf('function'));
      resolveHighlight(keywordSpans());
      await waitFor(() => {
        expect(liveRoot.isConnected).toBe(false);
        expect(container.querySelector('.syntax-keyword')).not.toBeNull();
      });
      inspect(observer.takeRecords());
      expect(reactiveSyntaxInsertion).toBe(false);
      expect(getSelection).not.toHaveBeenCalled();
      await waitFor(() => expect(commentCount()).toBeLessThan(mountedComments / 2));
    } finally {
      observer.disconnect();
      getSelection.mockRestore();
    }

    expect(container.querySelector('[data-code-source] code')?.textContent).toBe(SOURCE);
  });

  it('retires at most one completed code island per coordinated frame', async () => {
    __resetAnimationFrameCoordinatorForTest();
    let nextFrame = 0;
    const frames = new Map<number, FrameRequestCallback>();
    const requestFrame = vi.spyOn(globalThis, 'requestAnimationFrame').mockImplementation(
      (callback) => {
        const handle = ++nextFrame;
        frames.set(handle, callback);
        return handle;
      },
    );
    const cancelFrame = vi.spyOn(globalThis, 'cancelAnimationFrame').mockImplementation(
      (handle) => {
        frames.delete(handle);
      },
    );
    const highlightResolvers: Array<(value: ReturnType<typeof keywordSpans>) => void> = [];
    setBindingMock(
      'HighlightCode',
      () => new Promise((resolve) => highlightResolvers.push(resolve)),
    );
    const fence = '```python\n' + SOURCE + '\n```\n\n';
    const view = render(ChatMarkdown, {
      props: { source: fence.repeat(3), pathRefs: [] },
    });

    const runFrame = async (): Promise<void> => {
      const next = frames.entries().next().value as
        | [number, FrameRequestCallback]
        | undefined;
      if (!next) throw new Error('expected a coordinated animation frame');
      const [handle, callback] = next;
      frames.delete(handle);
      callback(performance.now());
      await tick();
      await Promise.resolve();
    };

    try {
      await waitFor(() => {
        expect(view.container.querySelectorAll('.streamdown-code-host')).toHaveLength(3);
        expect(highlightResolvers.length).toBeGreaterThan(0);
      });
      // Drain the initial cache-miss retry while highlighting remains pending.
      while (frames.size > 0) await runFrame();
      expect(view.container.querySelectorAll('[data-static-code-copy]')).toHaveLength(0);

      for (const resolve of highlightResolvers) resolve(keywordSpans());
      await waitFor(() => expect(frames.size).toBe(1));

      for (let retired = 1; retired <= 3; retired++) {
        await runFrame();
        expect(view.container.querySelectorAll('[data-static-code-copy]')).toHaveLength(retired);
        if (retired < 3) expect(frames.size).toBe(1);
      }
      expect(frames.size).toBe(0);
    } finally {
      view.unmount();
      __resetAnimationFrameCoordinatorForTest();
      requestFrame.mockRestore();
      cancelFrame.mockRestore();
    }
  });

  it('retires a ready code island while a sibling highlight remains pending', async () => {
    __resetAnimationFrameCoordinatorForTest();
    let nextFrame = 0;
    const frames = new Map<number, FrameRequestCallback>();
    const requestFrame = vi.spyOn(globalThis, 'requestAnimationFrame').mockImplementation(
      (callback) => {
        const handle = ++nextFrame;
        frames.set(handle, callback);
        return handle;
      },
    );
    const cancelFrame = vi.spyOn(globalThis, 'cancelAnimationFrame').mockImplementation(
      (handle) => {
        frames.delete(handle);
      },
    );
    const resolvers = new Map<string, (value: ReturnType<typeof keywordSpans>) => void>();
    setBindingMock(
      'HighlightCode',
      ({ source }: { source: string }) => new Promise((resolve) => {
        resolvers.set(source, resolve);
      }),
    );
    const ready = 'const ready = true;';
    const blocked = 'const blocked = true;';
    const view = render(ChatMarkdown, {
      props: {
        source:
          `\`\`\`python\n${ready}\n\`\`\`\n\n` +
          `\`\`\`python\n${blocked}\n\`\`\``,
        pathRefs: [],
      },
    });

    const runFrame = async (): Promise<void> => {
      const next = frames.entries().next().value as
        | [number, FrameRequestCallback]
        | undefined;
      if (!next) throw new Error('expected a coordinated animation frame');
      const [handle, callback] = next;
      frames.delete(handle);
      callback(performance.now());
      await tick();
      await Promise.resolve();
    };

    try {
      await waitFor(() => {
        expect(resolvers.has(ready)).toBe(true);
        expect(resolvers.has(blocked)).toBe(true);
      });
      while (frames.size > 0) await runFrame();

      resolvers.get(ready)!(keywordSpans());
      await waitFor(() => expect(frames.size).toBe(1));
      await runFrame();
      expect(view.container.querySelectorAll('[data-static-code-copy]')).toHaveLength(1);
      expect(view.container.querySelectorAll('[data-code-source] code')).toHaveLength(2);
      while (frames.size > 0) await runFrame();

      resolvers.get(blocked)!(keywordSpans());
      await waitFor(() => expect(frames.size).toBe(1));
      await runFrame();
      expect(view.container.querySelectorAll('[data-static-code-copy]')).toHaveLength(2);
    } finally {
      view.unmount();
      __resetAnimationFrameCoordinatorForTest();
      requestFrame.mockRestore();
      cancelFrame.mockRestore();
    }
  });

  it('postpones code-island retirement until focus leaves it', async () => {
    let resolveHighlight!: (value: ReturnType<typeof keywordSpans>) => void;
    setBindingMock(
      'HighlightCode',
      () => new Promise((resolve) => {
        resolveHighlight = resolve;
      }),
    );
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    const markdown = await waitFor(() => {
      const found = container.querySelector('.md-committed');
      expect(found).not.toBeNull();
      return found!;
    });
    const commentCount = (): number => {
      const walker = document.createTreeWalker(markdown, NodeFilter.SHOW_COMMENT);
      let count = 0;
      while (walker.nextNode()) count++;
      return count;
    };
    const mountedComments = commentCount();
    const button = await waitFor(() => {
      const found = container.querySelector<HTMLButtonElement>('button[aria-label="Copy code"]');
      expect(found).not.toBeNull();
      return found!;
    });
    button.focus();
    expect(document.activeElement).toBe(button);

    await waitFor(() => expect(resolveHighlight).toBeTypeOf('function'));
    resolveHighlight(keywordSpans());
    await waitFor(() => expect(container.querySelector('.syntax-keyword')).not.toBeNull());
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(commentCount()).toBeGreaterThan(mountedComments / 2);
    expect(button.isConnected).toBe(true);

    const outside = document.createElement('button');
    document.body.append(outside);
    try {
      outside.focus();
      await waitFor(() => expect(commentCount()).toBeLessThan(mountedComments / 2));
      expect(button.isConnected).toBe(false);
    } finally {
      outside.remove();
    }
  });

  it('postpones code-island retirement until a text selection clears', async () => {
    let resolveHighlight!: (value: ReturnType<typeof keywordSpans>) => void;
    setBindingMock(
      'HighlightCode',
      () => new Promise((resolve) => {
        resolveHighlight = resolve;
      }),
    );
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    const markdown = await waitFor(() => {
      const found = container.querySelector('.md-committed');
      expect(found).not.toBeNull();
      return found!;
    });
    const commentCount = (): number => {
      const walker = document.createTreeWalker(markdown, NodeFilter.SHOW_COMMENT);
      let count = 0;
      while (walker.nextNode()) count++;
      return count;
    };
    const mountedComments = commentCount();
    const codeText = await waitFor(() => {
      const code = container.querySelector('code');
      if (!code) throw new Error('code element was not mounted');
      const walker = document.createTreeWalker(code, NodeFilter.SHOW_TEXT);
      for (let node = walker.nextNode(); node; node = walker.nextNode()) {
        if (node.textContent?.includes('route')) return node as Text;
      }
      throw new Error('code source text was not mounted');
    });
    const selection = document.getSelection();
    if (!selection) throw new Error('test document has no Selection');
    selection.removeAllRanges();
    const range = document.createRange();
    range.setStart(codeText, 4);
    range.setEnd(codeText, 9);
    selection.addRange(range);
    document.dispatchEvent(new Event('selectionchange'));
    expect(selection.toString()).toBe('route');

    try {
      await waitFor(() => expect(resolveHighlight).toBeTypeOf('function'));
      resolveHighlight(keywordSpans());
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(commentCount()).toBeGreaterThan(mountedComments / 2);
      expect(selection.toString()).toBe('route');
      expect(container.querySelector('.syntax-keyword')).toBeNull();

      selection.removeAllRanges();
      document.dispatchEvent(new Event('selectionchange'));
      await waitFor(() => {
        expect(commentCount()).toBeLessThan(mountedComments / 2);
        expect(container.querySelector('.syntax-keyword')).not.toBeNull();
      });
    } finally {
      selection.removeAllRanges();
      document.dispatchEvent(new Event('selectionchange'));
    }
  });

  it('renders plain text immediately and skips the RPC for language-less fences', async () => {
    fakeFireThrottle();
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    const { container } = render(ChatMarkdown, {
      props: { source: '```\nplain text block\n```', pathRefs: [] },
    });

    await vi.waitFor(() => {
      expect(container.querySelector('[data-code-source] code')?.textContent).toBe(
        'plain text block',
      );
    });
    await runQueuedFires();
    expect(rpc).not.toHaveBeenCalled();
  });

  it('copies settled code through one delegated button without retaining the source in an attribute', async () => {
    setBindingMock('HighlightCode', async () => keywordSpans());
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    });
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });

    const button = await waitFor(() => {
      const found = container.querySelector<HTMLButtonElement>(
        'button[data-static-code-copy]',
      );
      expect(found).not.toBeNull();
      return found!;
    });
    const icon = button.querySelector<HTMLElement>('[data-static-code-copy-icon]')!;
    const beforeMaskClass = Array.from(icon.classList).find((cls) => /^ao-mi-\d+$/.test(cls));
    expect(beforeMaskClass).toBeDefined();
    expect(icon.getAttribute('style') ?? '').not.toMatch(/mask-image/i);

    await fireEvent.click(button);

    await waitFor(() => expect(writeText).toHaveBeenCalledWith(SOURCE));
    expect(button.getAttribute('aria-label')).toBe('Copied');
    const afterMaskClass = Array.from(icon.classList).find((cls) => /^ao-mi-\d+$/.test(cls));
    expect(afterMaskClass).toBeDefined();
    expect(afterMaskClass).not.toBe(beforeMaskClass);
    expect(icon.classList.contains(beforeMaskClass!)).toBe(false);
    expect(icon.getAttribute('style') ?? '').not.toMatch(/mask-image/i);
    expect(
      container.querySelector('[data-code-source]')?.getAttribute('data-code-source'),
    ).toBe('');
  });

  describe('Run on a shell block', () => {
    const FENCES = '```bash\necho hi\nls\n```\n\n```python\nprint(1)\n```';

    function chatSurface(threadId: string): HTMLElement {
      const host = document.createElement('div');
      host.setAttribute('data-ui-surface', 'chat');
      host.setAttribute('data-thread-id', threadId);
      document.body.appendChild(host);
      return host;
    }

    async function settledRunButton(container: HTMLElement): Promise<HTMLButtonElement> {
      return await waitFor(() => {
        const found = container.querySelector<HTMLButtonElement>('button[data-static-code-run]');
        expect(found).not.toBeNull();
        return found!;
      });
    }

    afterEach(() => {
      document.querySelectorAll('[data-ui-surface="chat"]').forEach((node) => node.remove());
    });

    it('offers Run on shell fences only and runs the whole block for the thread that shows it', async () => {
      setBindingMock('HighlightCode', async () => keywordSpans());
      const run = setBindingMock('RunThreadShellCommand', async () => ({ state: 'running' }));
      const target = chatSurface('thread-7');
      const { container } = render(ChatMarkdown, { target, props: { source: FENCES, pathRefs: [] } });

      const button = await settledRunButton(container);
      await waitFor(() => expect(container.querySelectorAll('button[data-static-code-copy]')).toHaveLength(2));
      expect(container.querySelectorAll('button[data-static-code-run]')).toHaveLength(1);
      expect(button.closest('.streamdown-code-host')?.getAttribute('data-code-lang')).toBe('bash');
      expect(button.getAttribute('aria-label')).toBe('Run and send the output to the agent');

      await fireEvent.click(button);
      await waitFor(() => expect(run).toHaveBeenCalledWith('thread-7', {
        runId: expect.any(String), command: 'echo hi\nls',
      }));

      // One command per thread: a second click while it runs is refused here.
      await fireEvent.click(button);
      expect(run).toHaveBeenCalledTimes(1);
    });

    // A block still streaming holds the start of a command: running it would
    // run something the model has not finished writing.
    it('withholds Run from a block still streaming and offers it once the block completes', async () => {
      setBindingMock('HighlightCode', async () => keywordSpans());
      const run = setBindingMock('RunThreadShellCommand', async () => ({ state: 'running' }));
      const target = chatSurface('thread-streaming');
      const runControls = () =>
        view.container.querySelectorAll('[aria-label="Run and send the output to the agent"]');
      const view = render(ChatMarkdown, {
        target,
        props: { source: 'Run this:\n\n```bash\necho hi\nrm -rf bu', streaming: true, pathRefs: [] },
      });
      await waitFor(() => {
        expect(view.container.querySelector('.streamdown-code-host[data-code-lang="bash"] code')?.textContent)
          .toBe('echo hi\nrm -rf bu');
      });
      expect(runControls()).toHaveLength(0);

      // The fence is still open as more of the command arrives.
      await view.rerender({ source: 'Run this:\n\n```bash\necho hi\nrm -rf build\n', streaming: true, pathRefs: [] });
      await waitFor(() => {
        expect(view.container.querySelector('.streamdown-code-host[data-code-lang="bash"] code')?.textContent)
          .toBe('echo hi\nrm -rf build');
      });
      expect(runControls()).toHaveLength(0);

      // The closing fence and the next block arrive while the reply streams on.
      await view.rerender({
        source: 'Run this:\n\n```bash\necho hi\nrm -rf build\n```\n\nThen look at the',
        streaming: true,
        pathRefs: [],
      });
      await waitFor(() => expect(runControls()).toHaveLength(1));
      await fireEvent.click(runControls()[0]);
      await waitFor(() => expect(run).toHaveBeenCalledWith('thread-streaming', {
        runId: expect.any(String), command: 'echo hi\nrm -rf build',
      }));
    });

    it('does nothing outside a chat surface, where no thread would receive the output', async () => {
      setBindingMock('HighlightCode', async () => keywordSpans());
      const run = setBindingMock('RunThreadShellCommand', async () => ({ state: 'running' }));
      const { container } = render(ChatMarkdown, { props: { source: FENCES, pathRefs: [] } });
      await fireEvent.click(await settledRunButton(container));
      // The click decides before its first await; a macrotask settles any
      // call it started.
      await new Promise((resolve) => setTimeout(resolve));
      expect(run).not.toHaveBeenCalled();
    });

    it.each([
      ['terminal:operate'],
      ['threads:operate'],
    ])('refuses a session granted only %s', async (scope) => {
      setBindingMock('HighlightCode', async () => keywordSpans());
      const run = setBindingMock('RunThreadShellCommand', async () => ({ state: 'running' }));
      await pairWithScopes([...OBSERVE_SCOPES, scope]);
      try {
        const target = chatSurface('thread-9');
        const { container } = render(ChatMarkdown, { target, props: { source: FENCES, pathRefs: [] } });
        await fireEvent.click(await settledRunButton(container));
        await waitFor(() => {
          expect(getToasts().map((toast) => toast.message)).toContain('This session cannot run commands');
        });
        expect(run).not.toHaveBeenCalled();
      } finally {
        resetToLocalPage();
      }
    });

    it('reports a refused run', async () => {
      setBindingMock('HighlightCode', async () => keywordSpans());
      setBindingMock('RunThreadShellCommand', async () => {
        throw new Error('the workspace is not a directory');
      });
      const target = chatSurface('thread-8');
      const { container } = render(ChatMarkdown, { target, props: { source: FENCES, pathRefs: [] } });
      await fireEvent.click(await settledRunButton(container));
      await waitFor(() => {
        expect(getToasts().map((toast) => toast.message)).toContain('Failed to run the command');
      });
    });
  });

  it('keeps an empty settled fence idle when its copy button is clicked', async () => {
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    });
    const { container } = render(ChatMarkdown, {
      props: { source: '```\n```', pathRefs: [] },
    });

    const button = await waitFor(() => {
      const found = container.querySelector<HTMLButtonElement>(
        'button[data-static-code-copy]',
      );
      expect(found).not.toBeNull();
      return found!;
    });
    await fireEvent.click(button);

    expect(writeText).not.toHaveBeenCalled();
    expect(button.getAttribute('aria-label')).toBe('Copy code');
  });

  it('reports a malformed delegated copy button instead of rejecting silently', async () => {
    const writeText = vi.fn(async () => undefined);
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    });
    const error = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    try {
      const { container } = render(ChatMarkdown, {
        props: { source: '```\nsource\n```', pathRefs: [] },
      });
      const button = await waitFor(() => {
        const found = container.querySelector<HTMLButtonElement>(
          'button[data-static-code-copy]',
        );
        expect(found).not.toBeNull();
        return found!;
      });
      button.querySelector('[data-static-code-copy-icon]')?.remove();
      await fireEvent.click(button);

      await waitFor(() => {
        expect(error).toHaveBeenCalledWith(
          '[static-code-copy] handler failed',
          expect.any(Error),
        );
      });
      expect(writeText).toHaveBeenCalledWith('source');
    } finally {
      error.mockRestore();
    }
  });

  it('unwraps a settled block through the delegated toggle and remembers the choice by content', async () => {
    setBindingMock('HighlightCode', async () => keywordSpans());
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    const button = await waitFor(() => {
      const found = container.querySelector<HTMLButtonElement>('button[data-static-code-wrap]');
      expect(found).not.toBeNull();
      return found!;
    });
    const host = container.querySelector('.streamdown-code-host')!;
    expect(host.hasAttribute('data-code-unwrapped')).toBe(false);
    expect(button.getAttribute('aria-label')).toBe('Unwrap lines');

    await fireEvent.click(button);
    expect(host.hasAttribute('data-code-unwrapped')).toBe(true);
    expect(button.getAttribute('aria-label')).toBe('Wrap lines');
    expect(button.title).toBe('Wrap lines');
    expect(isCodeBlockUnwrapped('python', SOURCE)).toBe(true);

    // A remount of the same block (virtualizer, settle rerender) renders
    // from the span cache without a host and keeps the choice.
    const again = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    const remounted = await waitFor(() => {
      const found = again.container.querySelector('.streamdown-code-host');
      expect(found?.querySelector('button[data-static-code-wrap]')).not.toBeNull();
      return found!;
    });
    expect(remounted.hasAttribute('data-code-unwrapped')).toBe(true);
    expect(
      remounted.querySelector('button[data-static-code-wrap]')?.getAttribute('aria-label'),
    ).toBe('Wrap lines');

    await fireEvent.click(button);
    expect(host.hasAttribute('data-code-unwrapped')).toBe(false);
    expect(isCodeBlockUnwrapped('python', SOURCE)).toBe(false);
  });

  it('carries a live host unwrap into the static block it retires to', async () => {
    let resolveHighlight!: (value: ReturnType<typeof keywordSpans>) => void;
    setBindingMock(
      'HighlightCode',
      () => new Promise((resolve) => {
        resolveHighlight = resolve;
      }),
    );
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    const liveButton = await waitFor(() => {
      const found = container.querySelector<HTMLButtonElement>(
        'button[aria-label="Unwrap lines"]:not([data-static-code-wrap])',
      );
      expect(found).not.toBeNull();
      return found!;
    });
    await fireEvent.click(liveButton);
    await waitFor(() => {
      expect(container.querySelector('.streamdown-code-host')?.hasAttribute('data-code-unwrapped')).toBe(true);
    });
    expect(liveButton.getAttribute('aria-label')).toBe('Wrap lines');

    await waitFor(() => expect(resolveHighlight).toBeTypeOf('function'));
    resolveHighlight(keywordSpans());
    const staticButton = await waitFor(() => {
      const found = container.querySelector<HTMLButtonElement>('button[data-static-code-wrap]');
      expect(found).not.toBeNull();
      return found!;
    });
    const host = container.querySelector('.streamdown-code-host')!;
    expect(host.hasAttribute('data-code-unwrapped')).toBe(true);
    expect(staticButton.getAttribute('aria-label')).toBe('Wrap lines');
    expect(isCodeBlockUnwrapped('python', SOURCE)).toBe(true);
  });

  describe('delegated wrap toggle diagnostics', () => {
    const diagnostics = installDiagnosticsCapture();

    it('reports an incomplete host instead of flipping it silently', async () => {
      const { container } = render(ChatMarkdown, {
        props: { source: '```\nsource\n```', pathRefs: [] },
      });
      const button = await waitFor(() => {
        const found = container.querySelector<HTMLButtonElement>('button[data-static-code-wrap]');
        expect(found).not.toBeNull();
        return found!;
      });
      container.querySelector('.streamdown-code-host pre')?.remove();
      await fireEvent.click(button);

      expect(await diagnostics.messages()).toContain('[static-code-wrap] handler failed');
      expect(diagnostics.warnings().some((w) => w.includes('[static-code-wrap]'))).toBe(true);
      expect(container.querySelector('.streamdown-code-host')?.hasAttribute('data-code-unwrapped')).toBe(false);
      expect(button.getAttribute('aria-label')).toBe('Unwrap lines');
    });
  });

  it('settled code keeps no per-line Svelte control nodes', async () => {
    setBindingMock('HighlightCode', async () => keywordSpans());
    const fences = Array.from(
      { length: 8 },
      (_, index) => `\`\`\`python\ndef block_${index}():\n    pass\n\`\`\``,
    ).join('\n\n');
    const { container } = render(ChatMarkdown, {
      props: { source: fences, pathRefs: [] },
    });

    const controlNodeCount = (host: Element): { comments: number; emptyText: number } => {
      const walker = document.createTreeWalker(
        host,
        NodeFilter.SHOW_COMMENT | NodeFilter.SHOW_TEXT,
      );
      let comments = 0;
      let emptyText = 0;
      for (let node = walker.nextNode(); node; node = walker.nextNode()) {
        if (node.nodeType === Node.COMMENT_NODE) comments++;
        if (node.nodeType === Node.TEXT_NODE && node.textContent === '') emptyText++;
      }
      return { comments, emptyText };
    };
    await waitFor(() => {
      const hosts = container.querySelectorAll('.streamdown-code-host');
      expect(hosts).toHaveLength(8);
      for (const host of hosts) {
        expect(controlNodeCount(host)).toEqual({ comments: 0, emptyText: 0 });
      }
    });
  });

  it('does not split the full open-code source again for a proven append', async () => {
    const body = Array.from(
      { length: 300 },
      (_, index) => `const value_${index} = ${index};`,
    ).join('\n');
    const initial = `\`\`\`\n${body}`;
    const view = render(ChatMarkdown, {
      props: { source: initial, streaming: true, pathRefs: [] },
    });
    await waitFor(() => {
      expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe(body);
    });

    const delta = '\nconst appended = true;';
    const append = createProvenAppend(initial, delta);
    const nextCodeText = body + delta;
    const originalSplit = String.prototype.split;
    const splitImplementation = function (
      this: string,
      separator?: string | RegExp,
      limit?: number,
    ): string[] {
      if (separator === '\n' && String(this) === nextCodeText) {
        throw new Error('open code source was split from the beginning');
      }
      return Reflect.apply(originalSplit, this, [separator, limit]) as string[];
    };
    const split = vi
      .spyOn(String.prototype, 'split')
      .mockImplementation(splitImplementation as never);
    try {
      await view.rerender({
        source: append.next,
        sourceAppend: append,
        streaming: true,
        pathRefs: [],
      });
      await waitFor(() => {
        expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe(
          nextCodeText,
        );
      });
    } finally {
      split.mockRestore();
    }
  });

  it('does not hash the full open-code source again for a proven append', async () => {
    const body = Array.from(
      { length: 300 },
      (_, index) => `const value_${index} = ${index};`,
    ).join('\n');
    const initial = `\`\`\`typescript\n${body}`;
    const view = render(ChatMarkdown, {
      props: { source: initial, streaming: true, pathRefs: [] },
    });
    await waitFor(() => {
      expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe(body);
    });

    const delta = '\nconst appended = true;';
    const append = createProvenAppend(initial, delta);
    const nextCodeText = body + delta;
    const originalCharCodeAt = String.prototype.charCodeAt;
    const charCodeAt = vi.spyOn(String.prototype, 'charCodeAt').mockImplementation(function (
      this: string,
      index: number,
    ): number {
      if (String(this) === nextCodeText) {
        throw new Error('open code source was hashed from the beginning');
      }
      return Reflect.apply(originalCharCodeAt, this, [index]) as number;
    });
    try {
      await view.rerender({
        source: append.next,
        sourceAppend: append,
        streaming: true,
        pathRefs: [],
      });
      await waitFor(() => {
        expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe(
          nextCodeText,
        );
      });
    } finally {
      charCodeAt.mockRestore();
    }
  });

  it('degrades to plain text when the highlight RPC rejects', async () => {
    setBindingMock('HighlightCode', async () => {
      throw new Error('backend down');
    });
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });

    await waitFor(() => {
      expect(container.querySelector('[data-code-source] code')?.textContent).toBe(SOURCE);
    });
    // The failed request settles and the block retires to static HTML.
    await waitFor(() => {
      expect(getToasts().map((toast) => toast.message)).toContain('Syntax highlighting unavailable for python');
      expect(container.querySelector('[data-static-code-copy]')).not.toBeNull();
    });
    expect(container.querySelector('.syntax-keyword')).toBeNull();
    expect(container.querySelector('[data-code-source] code')?.textContent).toBe(SOURCE);
  });

  it('reuses the cache for a remounted identical block (no second RPC)', async () => {
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    const first = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    await waitFor(() => {
      expect(first.container.querySelector('.syntax-keyword')).not.toBeNull();
    });
    first.unmount();

    // The settle-remount path: an identical block mounts fresh and
    // must paint highlighted from the synchronous cache hit.
    const second = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    await waitFor(() => {
      expect(second.container.querySelector('.syntax-keyword')).not.toBeNull();
    });
    expect(rpc).toHaveBeenCalledTimes(1);
  });

  it('seeds a fresh mount from the previous instance while the exact result is pending', async () => {
    // The committed-prefix migration remounts a block without waiting
    // on span requests; the fresh instance must keep the previous
    // instance's stale-prefix colors instead of flashing plain.
    setBindingMock('HighlightCode', async () => keywordSpans());
    const first = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    await waitFor(() => {
      expect(first.container.querySelector('.syntax-keyword')).not.toBeNull();
    });
    first.unmount();

    // Cold span cache (evicted), extended source, and a gated RPC: the
    // only color source is the previous instance's adoption.
    trimCodeSpanCache(0, 0);
    let release: ((value: ReturnType<typeof keywordSpans>) => void) | undefined;
    setBindingMock(
      'HighlightCode',
      () => new Promise<ReturnType<typeof keywordSpans>>((resolve) => { release = resolve; }),
    );
    const second = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\nx = 1\n```', pathRefs: [] },
    });
    // Synchronously seeded: the prefix line paints on first render,
    // before the (gated) exact request has resolved.
    expect(second.container.querySelector('.syntax-keyword')).not.toBeNull();

    await waitFor(() => expect(release).toBeDefined());
    release!({ lang: 'python', lines: [{ r: [3, 1] }, {}, {}], truncated: false });
    await waitFor(() => {
      expect(second.container.querySelector('[data-code-source] code')?.textContent).toBe(
        SOURCE + '\nx = 1',
      );
    });
  });

  it('adopts the result when a block is replaced with SHORTER source', async () => {
    // Non-append rerenders (for example, edited messages) can
    // shrink a block; supersession is by request sequence, not source
    // length, so the shorter source's spans must land.
    const longSource = 'def much_longer_name():\n    pass';
    const shortSource = '"abc"';
    setBindingMock('HighlightCode', async (req: { source: string }) =>
      req.source === longSource
        ? keywordSpans()
        : { lang: 'python', lines: [{ r: [5, 2] }], truncated: false },
    );
    const view = render(ChatMarkdown, {
      props: { source: '```python\n' + longSource + '\n```', pathRefs: [] },
    });
    await waitFor(() => {
      expect(view.container.querySelector('.syntax-keyword')).not.toBeNull();
    });

    await view.rerender({ source: '```python\n' + shortSource + '\n```', pathRefs: [] });
    await waitFor(() => {
      expect(view.container.querySelector('.syntax-string')?.textContent).toBe(shortSource);
    });
    expect(view.container.querySelector('.syntax-keyword')).toBeNull();
  });

  it('re-requests when the fence language changes for identical text', async () => {
    const rpc = setBindingMock('HighlightCode', async (req: { lang: string }) =>
      req.lang === 'python' ? keywordSpans() : { lang: 'go', lines: [{ r: [3, 2] }, {}], truncated: false },
    );
    const view = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    await waitFor(() => {
      expect(view.container.querySelector('.syntax-keyword')).not.toBeNull();
    });

    // Same text, new language: the old classes must not survive the
    // language change.
    await view.rerender({ source: '```go\n' + SOURCE + '\n```', pathRefs: [] });
    await waitFor(() => {
      expect(view.container.querySelector('.syntax-string')).not.toBeNull();
    });
    expect(rpc).toHaveBeenCalledWith({ lang: 'go', source: SOURCE });
    expect(view.container.querySelector('.syntax-keyword')).toBeNull();
  });

  it('never adopts superseded content over a newer synchronous adoption', async () => {
    // Sequence: cached content A → uncached content B (fired, in
    // flight) → back to A (sync cache hit). B's result must never
    // adopt afterwards — an undemoted in-flight fire would paint B's
    // spans against A's text.
    const staleContent = 'stale_content';
    let releaseStale: ((v: ReturnType<typeof keywordSpans>) => void) | undefined;
    const rpc = setBindingMock('HighlightCode', async (req: { source: string }) => {
      if (req.source === staleContent) {
        return new Promise<ReturnType<typeof keywordSpans>>((resolve) => {
          releaseStale = resolve;
        });
      }
      return keywordSpans();
    });
    const view = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    await waitFor(() => {
      expect(view.container.querySelector('.syntax-keyword')).not.toBeNull();
    });

    await view.rerender({ source: '```python\n' + staleContent + '\n```', pathRefs: [] });
    // B's request goes out, now or on the throttle timer, and stays in flight.
    await waitFor(() => expect(releaseStale).toBeDefined());
    const staleReply = rpc.mock.results[
      rpc.mock.calls.findIndex(([req]) => (req as { source: string }).source === staleContent)
    ].value as Promise<unknown>;
    await view.rerender({ source: '```python\n' + SOURCE + '\n```', pathRefs: [] });

    // Resolve B with distinct classes. A macrotask settles what its reply
    // starts, and a frame runs any static retry it requests.
    releaseStale!({ lang: 'python', lines: [{ r: [staleContent.length, 2] }], truncated: false });
    await staleReply;
    await new Promise((resolve) => setTimeout(resolve));
    await new Promise((resolve) => requestAnimationFrame(resolve));

    expect(view.container.querySelector('.syntax-string')).toBeNull();
    expect(view.container.querySelector('.syntax-keyword')?.textContent).toBe('def');
    expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe(SOURCE);
  });

  it('renders a replacement block plain instead of applying stale spans when its request rejects', async () => {
    setBindingMock('HighlightCode', async () => keywordSpans());
    const view = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    await waitFor(() => {
      expect(view.container.querySelector('.syntax-keyword')).not.toBeNull();
    });

    // Unrelated replacement text (not an extension of the old source)
    // whose request fails: old spans must not be applied by index.
    setBindingMock('HighlightCode', async () => { throw new Error('down'); });
    const replacement = 'totally different\ncontent here';
    await view.rerender({ source: '```python\n' + replacement + '\n```', pathRefs: [] });
    await waitFor(() => {
      expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe(
        replacement,
      );
    });
    // The failed request settles and the replacement retires to static HTML.
    await waitFor(() => {
      expect(getToasts().map((toast) => toast.message)).toContain('Syntax highlighting unavailable for python');
      expect(view.container.querySelector('[data-static-code-copy]')).not.toBeNull();
    });
    expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe(replacement);
    expect(view.container.querySelector('.syntax-keyword')).toBeNull();
  });

  it('drains content that arrives while a demoted request is in flight', async () => {
    // Sequence: cached A → uncached B (fired, stalls in flight) →
    // back to A (sync adoption demotes B and clears the pending
    // debt) → uncached C while B is STILL in flight (schedule defers
    // to the in-flight request). When B finally settles, its drain
    // must fire C's request even though B's seq is stale — otherwise
    // C (and the held settle gate) strands until the next token
    // change, which never comes for final content.
    const settled = vi.fn();
    const bContent = 'stalled_b';
    const cContent = 'final_c';
    let releaseB: ((v: ReturnType<typeof keywordSpans>) => void) | undefined;
    setBindingMock('HighlightCode', async (req: { source: string }) => {
      if (req.source === bContent) {
        return new Promise<ReturnType<typeof keywordSpans>>((resolve) => {
          releaseB = resolve;
        });
      }
      if (req.source === cContent) {
        return { lang: 'python', lines: [{ r: [cContent.length, 2] }], truncated: false };
      }
      return keywordSpans();
    });
    const view = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
      context: new Map([[CHAT_MARKDOWN_SETTLED_CONTEXT, settled]]),
    });
    await waitFor(() => {
      expect(view.container.querySelector('.syntax-keyword')).not.toBeNull();
    });

    await view.rerender({ source: '```python\n' + bContent + '\n```', pathRefs: [] });
    await waitFor(() => expect(releaseB).toBeDefined());
    await view.rerender({ source: '```python\n' + SOURCE + '\n```', pathRefs: [] });
    settled.mockClear();
    await view.rerender({ source: '```python\n' + cContent + '\n```', pathRefs: [] });

    releaseB!({ lang: 'python', lines: [{ r: [bContent.length, 1] }], truncated: false });
    await waitFor(() => {
      expect(view.container.querySelector('.syntax-string')?.textContent).toBe(cContent);
    });
    await waitFor(() => expect(settled).toHaveBeenCalled());
  });

  it('releases the settle gate when current content needs no async work, despite a stalled stale request', async () => {
    // The registerAsyncResource gate must track the CURRENT content
    // only. Sequence: content A settles → content B's request stalls
    // forever → back to A (already exact, no async work). The gate
    // must release — Streamdown's onsettled drives the chat warm gate,
    // and a superseded request that never resolves must not block it.
    const settled = vi.fn();
    const staleContent = 'stale_content';
    const rpc = setBindingMock('HighlightCode', async (req: { source: string }) =>
      req.source === staleContent ? new Promise<never>(() => {}) : keywordSpans(),
    );
    const view = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
      context: new Map([[CHAT_MARKDOWN_SETTLED_CONTEXT, settled]]),
    });
    await waitFor(() => {
      expect(view.container.querySelector('.syntax-keyword')).not.toBeNull();
    });
    await waitFor(() => expect(settled).toHaveBeenCalled());

    await view.rerender({ source: '```python\n' + staleContent + '\n```', pathRefs: [] });
    // The throttled fire dispatches the stale request, which stays in flight.
    await waitFor(() => expect(rpc).toHaveBeenCalledWith({ lang: 'python', source: staleContent }));
    settled.mockClear();

    await view.rerender({ source: '```python\n' + SOURCE + '\n```', pathRefs: [] });
    await waitFor(() => expect(settled).toHaveBeenCalled());
  });

  it.each([
    { name: 'paints a streaming block from pushed spans without any RPC', info: 'python' },
    // The backend follows fences under the first info-string word; the host
    // looks them up under the same identity.
    { name: 'matches pushed spans against an attributed fence', info: 'python title=demo' },
  ])('$name', async ({ info }) => {
    fakeFireThrottle();
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    await pushLive(SOURCE, [{ r: [3, 1] }, {}]);
    const { container } = render(ChatMarkdown, {
      props: { source: '```' + info + '\n' + SOURCE, streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await vi.waitFor(() => expect(keywordText(container)).toEqual(['def']));
    await runQueuedFires();
    expect(rpc).not.toHaveBeenCalled();
  });

  it('paints the partial last line from its pushed line and keeps colors as the text grows', async () => {
    // The backend is ahead of the reveal: its line 2 is whole while the
    // block shows part of it. The part takes the line's spans, clipped, so
    // colors appear as characters do and never leave them.
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    const full = 'def route():\n    return 1\n';
    await pushLive(full, [{ r: [3, 1] }, { r: [4, 0, 6, 1, 2, 0] }, {}]);
    const view = render(ChatMarkdown, {
      props: { source: '```python\ndef route():\n    re', streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await waitFor(() => expect(keywordText(view.container)).toEqual(['def', 're']));
    for (const shown of ['def route():\n    retu', 'def route():\n    return 1']) {
      const previous = '```python\n' + view.container.querySelector('[data-code-source] code')!.textContent;
      const append = createProvenAppend(previous, shown.slice(previous.length - '```python\n'.length));
      await view.rerender({ source: append.next, sourceAppend: append, streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW });
      expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe(shown);
      expect(keywordText(view.container)).toEqual(['def', shown.endsWith('1') ? 'return' : 'retu']);
    }
    expect(rpc).not.toHaveBeenCalled();
  });

  it('keeps earlier colors while the text runs ahead of the pushes, then paints the next push', async () => {
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    await pushLive('def route():\n', [{ r: [3, 1] }, {}]);
    const view = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE, streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await waitFor(() => expect(keywordText(view.container)).toEqual(['def']));
    await pushLive(SOURCE, [{ r: [3, 1] }, { r: [4, 0, 4, 1] }], { seq: 3 });
    await waitFor(() => expect(keywordText(view.container)).toEqual(['def', 'pass']));
    expect(rpc).not.toHaveBeenCalled();
  });

  it('requests spans for a settled block whose last line a final fence continues', async () => {
    // A settled block's last line is complete, so a longer fence line does
    // not color it.
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    await pushLive('def route():\n    return 1', [{ r: [3, 1] }, { r: [4, 0, 6, 1, 2, 0] }], { final: true });
    render(ChatMarkdown, {
      props: { source: '```python\ndef route():\n    return\n```', pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await waitFor(() => expect(rpc).toHaveBeenCalledWith({ lang: 'python', source: 'def route():\n    return' }));
  });

  it('requests nothing for a streaming block with no text yet', async () => {
    fakeFireThrottle();
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    const { container } = render(ChatMarkdown, {
      props: { source: 'Intro\n\n```python\n', streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await vi.waitFor(() => expect(container.querySelector('[data-code-source] code')).not.toBeNull());
    await runQueuedFires();
    expect(rpc).not.toHaveBeenCalled();
  });

  it('waits on a fence whose first push has no spans, then paints its first line by the head', async () => {
    fakeFireThrottle();
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    // The fence's first push: hashes and head of what the backend has, no
    // spans. The block shows more of the first line than the fence has.
    await pushLive('def ro', [{}], { seq: 1, head: 'def ro' });
    const view = render(ChatMarkdown, {
      props: { source: '```python\ndef route', streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await vi.waitFor(() => expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe('def route'));
    await runQueuedFires();
    expect(rpc).not.toHaveBeenCalled();
    expect(keywordText(view.container)).toEqual([]);
    // The backend is now ahead: its first line is whole; the block's
    // partial first line is a prefix of it and takes its spans, clipped.
    await pushLive(SOURCE, [{ r: [3, 1] }, {}], { head: 'def route():' });
    await vi.waitFor(() => expect(keywordText(view.container)).toEqual(['def']));
    await runQueuedFires();
    expect(rpc).not.toHaveBeenCalled();
  });

  it('keeps requested colors until a push colors as many lines', async () => {
    fakeFireThrottle();
    const rpc = setBindingMock('HighlightCode', async () => ({ lang: 'python', lines: [{ r: [3, 1] }, { r: [4, 0, 4, 1] }], truncated: false }));
    const view = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE, streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await vi.waitFor(() => expect(keywordText(view.container)).toEqual(['def', 'pass']));
    // A fence that colors only the first line does not take over.
    await pushLive('def route():\n', [{ r: [3, 1] }, {}], { seq: 1, lines: [{}, {}], head: 'def route():' });
    await pushLive('def route():\n', [{ r: [3, 1] }, {}]);
    await runQueuedFires();
    expect(keywordText(view.container)).toEqual(['def', 'pass']);
    const previous = '```python\n' + SOURCE;
    const append = createProvenAppend(previous, '\n    return');
    await view.rerender({ source: append.next, sourceAppend: append, streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW });
    await vi.waitFor(() => expect(rpc).toHaveBeenCalledTimes(2));
    // One that colors every line takes over once the block grows past its
    // requested spans.
    await vi.waitFor(() => expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe(append.next.slice('```python\n'.length)));
    rpc.mockClear();
    const grown = createProvenAppend(append.next, '\n    x');
    await pushLive(grown.next.slice('```python\n'.length), [{ r: [3, 1] }, { r: [4, 0, 4, 1] }, { r: [4, 0, 6, 1] }, {}], { seq: 3 });
    await view.rerender({ source: grown.next, sourceAppend: grown, streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW });
    await vi.waitFor(() => expect(keywordText(view.container)).toEqual(['def', 'pass', 'return']));
    await runQueuedFires();
    expect(rpc).not.toHaveBeenCalled();
  });

  it('requests spans when the pushed fence stops, keeping its colors meanwhile', async () => {
    let release: ((v: ReturnType<typeof keywordSpans>) => void) | undefined;
    const rpc = setBindingMock(
      'HighlightCode',
      () => new Promise<ReturnType<typeof keywordSpans>>((resolve) => { release = resolve; }),
    );
    await pushLive(SOURCE, [{ r: [3, 1] }, { r: [4, 0, 2, 1] }]);
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE, streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await waitFor(() => expect(keywordText(container)).toEqual(['def', 'pa']));
    await pushLive('', [], { seq: 3, from: 2, lineHashes: null, lines: null, final: true });
    await waitFor(() => expect(rpc).toHaveBeenCalledWith({ lang: 'python', source: SOURCE }));
    expect(keywordText(container)).toEqual(['def', 'pa']);
    release!(keywordSpans());
    await waitFor(() => expect(keywordText(container)).toEqual(['def']));
  });

  it('requests spans when the pushed fence is not this text', async () => {
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    // Line 1 verifies; line 2 is whole on both sides and differs.
    const text = SOURCE + '\n    return';
    await pushLive('def route():\n    x = 1\n', [{ r: [3, 1] }, {}, {}]);
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + text, streaming: true, pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await waitFor(() => expect(rpc).toHaveBeenCalledWith({ lang: 'python', source: text }));
    await waitFor(() => expect(keywordText(container)).toEqual(['def']));
  });

  it('adopts an exact final push without any RPC, arriving after mount', async () => {
    // The final push can land AFTER the last token change: the row's
    // version signal re-runs the cover.
    const rpc = setBindingMock('HighlightCode', () => new Promise<never>(() => {}));
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [], liveCodeRow: LIVE_ROW },
    });
    await waitFor(() => {
      expect(container.querySelector('[data-code-source] code')?.textContent).toBe(SOURCE);
    });
    expect(container.querySelector('.syntax-keyword')).toBeNull();
    rpc.mockClear();

    await pushLive(SOURCE, [{ r: [3, 1] }, {}], { final: true, contentKey: contentKey(SOURCE) });
    await waitFor(() => expect(keywordText(container)).toEqual(['def']));
  });

  it('ignores pushed spans on a surface that names no row', async () => {
    const rpc = setBindingMock('HighlightCode', () => new Promise<never>(() => {}));
    await pushLive(SOURCE, [{ r: [3, 1] }, {}]);
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE, streaming: true, pathRefs: [] },
    });
    await waitFor(() => {
      expect(container.querySelector('[data-code-source] code')?.textContent).toBe(SOURCE);
    });
    // The host requests its own spans, which never arrive: it took no pushed fence.
    await waitFor(() => expect(rpc).toHaveBeenCalledWith({ lang: 'python', source: SOURCE }));
    expect(container.querySelector('.syntax-keyword')).toBeNull();
  });

  it('keeps a stale last line colored while the next request runs', async () => {
    // Own request results describe a prefix of the growing text; the last
    // line keeps its runs over the part they were computed for instead of
    // going plain until the next response.
    let calls = 0;
    let releaseSecond: ((v: object) => void) | undefined;
    setBindingMock('HighlightCode', (req: { source: string }) => {
      calls += 1;
      if (calls === 1) return Promise.resolve({ lang: 'python', lines: [{ r: [3, 1] }, { r: [4, 0, 2, 1] }], truncated: false });
      return new Promise((resolve) => { releaseSecond = resolve; void req; });
    });
    const initial = '```python\ndef route():\n    pa';
    const view = render(ChatMarkdown, {
      props: { source: initial, streaming: true, pathRefs: [] },
    });
    await waitFor(() => expect(keywordText(view.container)).toEqual(['def', 'pa']));
    const append = createProvenAppend(initial, 'ss');
    await view.rerender({ source: append.next, sourceAppend: append, streaming: true, pathRefs: [] });
    await waitFor(() => expect(releaseSecond).toBeTypeOf('function'));
    expect(view.container.querySelector('[data-code-source] code')?.textContent).toBe('def route():\n    pass');
    expect(keywordText(view.container)).toEqual(['def', 'pa']);
  });

  it('uses the first info-string word as highlight identity for attributed fences', async () => {
    // marked's token.lang is the FULL info string ("python title=x");
    // spans and seeds key by its first word so the backend recognizes
    // the language and pushed seeds match. The stamp keeps the full
    // string for fence-faithful copy serialization.
    const rpc = setBindingMock('HighlightCode', async () => keywordSpans());
    const { container } = render(ChatMarkdown, {
      props: { source: '```python title=demo\n' + SOURCE + '\n```', pathRefs: [] },
    });
    await waitFor(() => {
      expect(container.querySelector('.syntax-keyword')).not.toBeNull();
    });
    expect(rpc).toHaveBeenCalledWith({ lang: 'python', source: SOURCE });
    expect(container.querySelector('[data-code-lang]')?.getAttribute('data-code-lang')).toBe(
      'python title=demo',
    );
  });

  it('does not memoize empty span sets for remount seeding', async () => {
    // Truncated over-cap results come back with no lines; remembering
    // them would retain the full dead source for nothing.
    setBindingMock('HighlightCode', async () => ({ lang: 'python', lines: [], truncated: true }));
    const { container } = render(ChatMarkdown, {
      props: { source: '```python\n' + SOURCE + '\n```', pathRefs: [] },
    });
    // The block adopts the empty result, then retires to static HTML.
    await waitFor(() => expect(container.querySelector('[data-static-code-copy]')).not.toBeNull());
    expect(__streamdownCodeHostStatsForTest().lastAdopted).toBe(0);
    expect(__streamdownCodeHostStatsForTest().chars).toBe(0);
  });

  it('bounds the remount-adoption memo', async () => {
    // Fence "languages" are arbitrary info-string text; the memo is an
    // 8-entry LRU so unique labels cannot retain sources forever.
    setBindingMock('HighlightCode', async () => ({ lang: 'x', lines: [{}], truncated: false }));
    const fences = Array.from(
      { length: 10 },
      (_, i) => '```lang' + i + '\nblock ' + i + '\n```',
    ).join('\n\n');
    const { container } = render(ChatMarkdown, { props: { source: fences, pathRefs: [] } });
    await waitFor(() => {
      expect(__streamdownCodeHostStatsForTest().lastAdopted).toBeGreaterThan(0);
    });
    // Every block adopts its result before it retires to static HTML.
    await waitFor(() => expect(container.querySelectorAll('[data-static-code-copy]')).toHaveLength(10));
    expect(__streamdownCodeHostStatsForTest().lastAdopted).toBeLessThanOrEqual(8);
  });

  // A reset between tests clears the cache and its in-flight requests; a
  // request it overtook must not leak its answer into the next test.
  it('ignores in-flight HighlightCode settlements after a reset', async () => {
    let resolveFirst: ((value: ReturnType<typeof keywordSpans>) => void) | undefined;
    let resolveSecond: ((value: ReturnType<typeof keywordSpans>) => void) | undefined;
    let callCount = 0;
    const highlight = () => {
      callCount += 1;
      return new Promise<ReturnType<typeof keywordSpans>>((resolve) => {
        if (callCount === 1) resolveFirst = resolve;
        else resolveSecond = resolve;
      });
    };
    setBindingMock('HighlightCode', highlight);

    const first = requestBlockSpans('python', SOURCE);
    await waitFor(() => expect(resolveFirst).toBeDefined());
    expect(await resetRegistry.reset()).toEqual([]); // as between two tests
    mockHighlightMetadata();
    setBindingMock('HighlightCode', highlight);

    // A second request for the same key starts after the reset.
    const second = requestBlockSpans('python', SOURCE);
    await waitFor(() => expect(resolveSecond).toBeDefined());

    // Settling the pre-reset request must not populate the cache or evict the
    // post-reset inFlight entry (a third request must coalesce onto `second`).
    resolveFirst!(keywordSpans());
    expect(await first).toBeNull();
    expect(getCachedBlockSpans('python', SOURCE)).toBeNull();

    const coalesced = requestBlockSpans('python', SOURCE);
    expect(coalesced).toBe(second);
    expect(callCount).toBe(2);

    resolveSecond!(keywordSpans());
    await second;
    expect(getCachedBlockSpans('python', SOURCE)).not.toBeNull();

    // A pre-reset rejection must not mutate warnedLanguages or emit a toast.
    let rejectStale: ((err: Error) => void) | undefined;
    setBindingMock('HighlightCode', () => new Promise<ReturnType<typeof keywordSpans>>((_, reject) => {
      rejectStale = reject;
    }));
    const staleReject = requestBlockSpans('rust', 'fn main() {}');
    await waitFor(() => expect(rejectStale).toBeDefined());
    expect(await resetRegistry.reset()).toEqual([]);
    rejectStale!(new Error('boom'));
    expect(await staleReject).toBeNull();
    expect(getToasts()).toEqual([]);
  });
});
