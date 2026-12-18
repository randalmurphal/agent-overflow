import { render } from '@testing-library/svelte';
import { afterEach, describe, expect, it } from 'vitest';
import { mockPlainCodeHighlighting } from '../../../test/helpers/highlighting';
import { tick } from 'svelte';
import '../../../app.css';
import { makeItem } from '../../../test/helpers/chat';
import { raf, waitFor } from '../../../test/helpers/browserFrames';
import { captureResizeObserverLoopErrors } from '../../../test/helpers/resizeObserverLoopErrors';
import AssistantMessage from './AssistantMessage.svelte';

async function settleFrames(count = 4): Promise<void> {
  await tick();
  for (let i = 0; i < count; i += 1) {
    await raf();
  }
}

const hosts: HTMLElement[] = [];

function mountHost(widthPx: number, monospace = true): HTMLDivElement {
  const host = document.createElement('div');
  host.style.width = `${widthPx}px`;
  if (monospace) {
    host.style.fontFamily = 'monospace';
    host.style.fontSize = '14px';
    host.style.lineHeight = '20px';
  }
  document.body.appendChild(host);
  hosts.push(host);
  return host;
}

afterEach(() => {
  while (hosts.length > 0) hosts.pop()!.remove();
});

describe('AssistantMessage monotonic streaming height floor', () => {
  it('holds small transient inline-markdown unwraps briefly and clears on settle', async () => {
    const host = mountHost(220);
    const roErrors = captureResizeObserverLoopErrors();
    try {
      // A single-line link reference definition (~20px <= 48px hold cap)
      // models a small 1-line inline unwrap while streaming.
      const unclosed = makeItem({
        id: 'stream-floor-small-item',
        status: 'streaming',
        summary: 'Visible line\n\n[short ref]',
      });
      const view = render(AssistantMessage, {
        target: host,
        props: { item: unclosed },
      });
      await settleFrames(4);

      const body = view.getByTestId('assistant-message-body');
      const wrappedHeight = body.getBoundingClientRect().height;
      expect(wrappedHeight).toBeGreaterThanOrEqual(40);
      expect(body.style.minHeight).not.toBe('');

      // A small width change (+2px) that does not alter line count must
      // re-arm the floor at the reflowed natural height instead of clearing it.
      host.style.width = '222px';
      await settleFrames(4);
      expect(body.style.minHeight).not.toBe('');

      // Closing the short reference contracts by ~1 line + margin (<= 48px),
      // so the floor holds across immediate frames instead of flickering.
      const closed = {
        ...unclosed,
        summary: 'Visible line\n\n[short ref]: https://example.invalid',
      };
      await view.rerender({ item: closed });
      await settleFrames(2);

      const heldHeight = body.getBoundingClientRect().height;
      expect(heldHeight).toBeGreaterThanOrEqual(wrappedHeight - 0.1);

      // Even while still streaming, the bounded hold expires after 350ms so
      // a persistent small contraction does not leave an indefinite gap.
      await waitFor(
        () => body.getBoundingClientRect().height < wrappedHeight - 15,
        'streaming floor hold expiry',
        3_000,
      );

      // Once streaming completes, min-height clears completely.
      await view.rerender({
        item: { ...closed, status: 'completed' },
      });
      await settleFrames(4);

      expect(body.style.minHeight).toBe('');
      expect(body.getBoundingClientRect().height).toBeLessThan(wrappedHeight - 15);
      expect(roErrors.messages).toEqual([]);
    } finally {
      roErrors.stop();
    }
  });

  it('releases large permanent contractions promptly during streaming without leaving a blank gap', async () => {
    const host = mountHost(220);
    const roErrors = captureResizeObserverLoopErrors();
    try {
      // A multi-line link reference definition contracts by > 48px when its
      // destination arrives; keeping that floor would pin a tall blank gap
      // below live streaming text.
      const unclosed = makeItem({
        id: 'stream-floor-large-item',
        status: 'streaming',
        summary:
          'Visible line\n\n[multi word reference label that wraps across several lines before its destination arrives]',
      });
      const view = render(AssistantMessage, {
        target: host,
        props: { item: unclosed },
      });
      await settleFrames(4);

      const body = view.getByTestId('assistant-message-body');
      const wrappedHeight = body.getBoundingClientRect().height;
      expect(wrappedHeight).toBeGreaterThanOrEqual(80);

      await view.rerender({
        item: {
          ...unclosed,
          summary:
            'Visible line\n\n[multi word reference label that wraps across several lines before its destination arrives]: https://example.invalid',
        },
      });
      await waitFor(
        () => body.getBoundingClientRect().height < wrappedHeight - 48,
        'large contraction floor release',
        3_000,
      );
      expect(roErrors.messages).toEqual([]);
    } finally {
      roErrors.stop();
    }
  });

  it('clears the floor on width reflow without triggering a ResizeObserver loop error', async () => {
    const host = mountHost(140);
    const roErrors = captureResizeObserverLoopErrors();
    try {
      const item = makeItem({
        id: 'stream-reflow-item',
        status: 'streaming',
        summary: 'alpha beta gamma delta epsilon zeta eta theta iota kappa lambda',
      });
      const view = render(AssistantMessage, {
        target: host,
        props: { item },
      });
      await settleFrames(4);

      const body = view.getByTestId('assistant-message-body');
      const narrowHeight = body.getBoundingClientRect().height;
      expect(narrowHeight).toBeGreaterThanOrEqual(60);
      expect(body.style.minHeight).not.toBe('');

      host.style.width = '640px';
      await waitFor(
        () => body.getBoundingClientRect().height < narrowHeight - 20,
        'width reflow floor clear',
        3_000,
      );
      expect(roErrors.messages).toEqual([]);
    } finally {
      roErrors.stop();
    }
  });

  it('never installs a min-height floor on settled historical messages', async () => {
    const host = mountHost(240, false);
    const view = render(AssistantMessage, {
      target: host,
      props: {
        item: makeItem({
          id: 'settled-no-floor-item',
          status: 'completed',
          summary: 'Historical settled paragraph text that wraps over a couple lines in the narrow host.',
        }),
      },
    });
    await settleFrames(4);

    const body = view.getByTestId('assistant-message-body');
    expect(body.style.minHeight).toBe('');
  });

  it('releases the floor when unwrapping a long code block while streaming', async () => {
    mockPlainCodeHighlighting();
    const host = mountHost(200);
    const longLine = 'const tokenValue = "abcdefghijklmnopqrstuvwxyz0123456789"; '.repeat(8);
    const item = makeItem({
      id: 'stream-code-unwrap-item',
      status: 'streaming',
      summary: `Intro line\n\n\`\`\`ts\n${longLine}\n\`\`\`\n`,
    });
    const view = render(AssistantMessage, {
      target: host,
      props: { item },
    });
    await settleFrames(5);

    const body = view.getByTestId('assistant-message-body');
    const wrappedHeight = body.getBoundingClientRect().height;
    expect(wrappedHeight).toBeGreaterThan(180);

    const wrapBtn = host.querySelector<HTMLButtonElement>('button[data-code-wrap], button[data-static-code-wrap]');
    expect(wrapBtn).not.toBeNull();
    wrapBtn!.click();

    await waitFor(
      () => body.getBoundingClientRect().height < wrappedHeight - 60,
      'code unwrap floor release',
      3_000,
    );
  });

  it('releases the floor when the pane widens gradually in 1px increments', async () => {
    const host = mountHost(180);
    const item = makeItem({
      id: 'stream-1px-widen-item',
      status: 'streaming',
      summary: 'alpha beta gamma delta epsilon zeta eta theta iota kappa lambda',
    });
    const view = render(AssistantMessage, {
      target: host,
      props: { item },
    });
    await settleFrames(4);

    const body = view.getByTestId('assistant-message-body');
    const narrowHeight = body.getBoundingClientRect().height;
    expect(narrowHeight).toBeGreaterThanOrEqual(60);

    // Step width by 1px per frame across a wrap threshold; a sliding baseline
    // that overwrites on <=1px steps would never clear min-height. Stop once
    // contraction lands so the test finishes as soon as the threshold crosses.
    for (let w = 181; w <= 260; w += 1) {
      host.style.width = `${w}px`;
      await raf();
      if (body.getBoundingClientRect().height < narrowHeight - 15) break;
    }
    await waitFor(
      () => body.getBoundingClientRect().height < narrowHeight - 15,
      '1px incremental widen contraction',
      3_000,
    );
  });
});
