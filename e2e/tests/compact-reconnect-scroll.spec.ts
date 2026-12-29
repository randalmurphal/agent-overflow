import type { Page, WebSocketRoute } from '@playwright/test';
import { waitForScrollSettle } from '../src/scroll.js';
import { test, expect, type SeedResult } from './fixtures.js';
import { RESULT_LINE, advance, claudeScenario, emit, startMock, textLines, waitForGate } from './agent-visibility-helpers.js';

interface ScrollSample {
  top: number;
  distance: number;
  masked: boolean;
}

/** Observe whether the transport status banner ever enters the DOM during a window. */
async function startBannerObserver(page: Page): Promise<void> {
  await page.evaluate(() => {
    const found = () => document.querySelector('[data-testid="transport-status-banner"]') !== null;
    const state = { sawBanner: found(), stop: () => {} };
    const observer = new MutationObserver(() => {
      if (found()) state.sawBanner = true;
    });
    observer.observe(document.body, { childList: true, subtree: true });
    state.stop = () => observer.disconnect();
    (window as any).__bannerObserver = state;
  });
}

async function stopBannerObserver(page: Page): Promise<boolean> {
  return page.evaluate(() => {
    const state = (window as any).__bannerObserver as { sawBanner: boolean; stop: () => void } | undefined;
    state?.stop();
    return state?.sawBanner ?? false;
  });
}

/**
 * Count visible jumps (steps between unmasked frames) and verify that once a
 * snap lands and unmasks, there is no secondary visible chase or jump.
 */
function assertSingleAtomicSnap(samples: ScrollSample[], cutoff: number): void {
  const unmasked = samples.filter((s) => !s.masked);
  const visibleSteps = unmasked.slice(1).map((s, i) => s.top - unmasked[i].top);
  const visibleLargeSteps = visibleSteps.filter((d) => d > cutoff);
  expect(visibleLargeSteps).toHaveLength(1);
  // On the first visible frame after the snap jump, the timeline is already
  // at the measured bottom (no secondary visible jump after unmasking).
  const jumpIdx = visibleSteps.findIndex((d) => d > cutoff);
  const afterJump = unmasked.slice(jumpIdx + 1);
  expect(afterJump[0]!.distance).toBeLessThanOrEqual(2);
  const postJumpSteps = afterJump.slice(1).map((s, i) => Math.abs(s.top - afterJump[i].top));
  expect(Math.max(0, ...postJumpSteps)).toBeLessThanOrEqual(2);
}

for (const mode of ['large', 'small', 'reading', 'gesture', 'gap'] as const) {
  test(`reconnect scrolling: ${mode}`, async ({ harness, page }) => {
    let online = true;
    let recovering = false;
    let releaseReplay: (() => void) | undefined;
    let connection: { page: WebSocketRoute; server: WebSocketRoute } | undefined;
    await page.routeWebSocket(/\/ws(?:\?|$)/, (socket) => {
      if (!online) { void socket.close({ code: 1012 }); return; }
      const server = socket.connectToServer();
      connection = { page: socket, server };
      socket.onMessage((message) => server.send(message));
      server.onMessage((message) => {
        if (recovering && JSON.parse(String(message)).type === 'replay') {
          releaseReplay = () => socket.send(message);
        } else socket.send(message);
      });
    });
    const seed = await harness.rpc<SeedResult>('HarnessSeed', { projects: [{
      name: 'reconnect-scroll', repo: {}, threads: [{ title: 'Catch up', provider: 'claude',
        turns: Array.from({ length: 20 }, (_, i) => ({ userText: `Earlier question ${i}`,
          items: [{ kind: 'assistant_text', summary: `Earlier answer ${i}.\n\nMore history to read.` }],
        })),
      }],
    }] });
    const thread = seed.projects[0].threadIds[0];
    const lines = mode === 'small' ? textLines('end', 'Done.') : Array.from(
      { length: mode === 'gap' ? 180 : 30 }, (_, i) => textLines(`missed-${i}`,
        `Recovered paragraph ${i}.\n\nThis arrived while the phone was disconnected.\n\nEnd of recovered paragraph ${i}.`),
    ).flat();
    await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('scroll-reconnect', [
      emit(textLines('start', 'Working before the disconnect.')),
      { waitSignal: { name: 'finish' } }, emit([...lines, RESULT_LINE]),
    ]) });
    await harness.open(page);
    await page.getByTestId('thread-row').click();
    const mock = await startMock(harness, thread);
    await harness.send(thread, 'Continue');
    await waitForGate(harness, 'finish');
    const scroll = page.getByTestId('message-timeline-scroll');
    await expect(page.getByText('Working before the disconnect.', { exact: true })).toBeVisible();
    const distance = () => scroll.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop);
    await expect.poll(distance).toBeLessThanOrEqual(2);
    if (mode === 'reading') {
      await scroll.hover();
      await page.mouse.wheel(0, -400);
      await expect.poll(distance).toBeGreaterThan(200);
      await waitForScrollSettle(scroll);
    }
    const before = await scroll.evaluate((el) => el.scrollTop);
    // For multi-page offline modes (`large`, `gap`), simulate the phone being
    // backgrounded while disconnected so returning triggers immediate wake and
    // a fresh foreground banner grace. Keep `small` in foreground to also cover
    // a quick foreground reconnect.
    const backgroundWhileOffline = mode === 'large' || mode === 'gap';
    if (backgroundWhileOffline) {
      await page.evaluate(() => {
        let state: DocumentVisibilityState = 'hidden';
        (window as any).__setVis = (next: DocumentVisibilityState) => {
          state = next;
          document.dispatchEvent(new Event('visibilitychange'));
        };
        Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
        document.dispatchEvent(new Event('visibilitychange'));
      });
    } else {
      await startBannerObserver(page);
    }
    online = false;
    await connection!.page.close({ code: 1012 });
    await connection!.server.close();
    await advance(harness, mock, 'finish');
    await harness.waitForEvent('provider:turn_completed');

    if (backgroundWhileOffline) {
      await startBannerObserver(page);
    }
    // Frame samples distinguish one atomic placement from multiple visible
    // jumps or a long scroll through recovered history.
    await scroll.evaluate((el) => {
      const readSample = (): ScrollSample => {
        const mask = el.querySelector('[data-testid="message-timeline-content-mask"]') as HTMLElement | null;
        return {
          top: el.scrollTop,
          distance: el.scrollHeight - el.clientHeight - el.scrollTop,
          masked: mask !== null && getComputedStyle(mask).visibility === 'hidden',
        };
      };
      const state = { samples: [readSample()], done: false };
      (window as any).__reconnectScroll = state;
      const sample = () => {
        state.samples.push(readSample());
        if (!state.done) requestAnimationFrame(sample);
      };
      requestAnimationFrame(sample);
    });
    recovering = true;
    online = true;
    if (backgroundWhileOffline) {
      await page.evaluate(() => { (window as any).__setVis('visible'); });
    }
    await expect.poll(() => !!releaseReplay).toBe(true);
    let readingTop = before;
    if (mode === 'gesture') {
      await scroll.hover();
      await page.mouse.wheel(0, -200);
      await expect.poll(() => scroll.evaluate((el) => el.scrollTop)).toBeLessThan(before - 50);
      await waitForScrollSettle(scroll);
      readingTop = await scroll.evaluate((el) => el.scrollTop);
    }
    releaseReplay!();
    await expect(page.getByRole('button', { name: 'Interrupt current turn', exact: true })).toHaveCount(0);
    if (mode === 'reading' || mode === 'gesture') {
      await waitForScrollSettle(scroll);
      expect(await scroll.evaluate((el) => el.scrollTop)).toBeCloseTo(readingTop, 0);
      expect(await distance()).toBeGreaterThan(200);
    } else {
      await expect(page.getByText(mode === 'small' ? 'Done.' :
        `End of recovered paragraph ${mode === 'gap' ? 179 : 29}.`, { exact: mode === 'small' })).toBeVisible();
      await expect.poll(distance).toBeLessThanOrEqual(2);
      // Wait a few frames after settle so any post-reveal jump would be caught.
      await waitForScrollSettle(scroll);
      // Bottom followers must never be stranded in a detached window with
      // "Load newer messages" / "Jump to latest" after reconnect or gap recovery.
      await expect(page.getByTestId('load-newer-messages')).toHaveCount(0);
      await expect(page.getByTestId('jump-to-latest-messages')).toHaveCount(0);
      // A fast return/reconnect must never flash the banner at any point.
      expect(await stopBannerObserver(page)).toBe(false);
      const samples = await page.evaluate(() => {
        const state = (window as any).__reconnectScroll;
        state.done = true;
        return state.samples as ScrollSample[];
      });
      const viewport = await scroll.evaluate((el) => el.clientHeight);
      const cutoff = Math.min(160, viewport * 0.25);
      if (mode === 'small') {
        expect(samples.some((s) => s.masked)).toBe(false);
        const steps = samples.slice(1).map((s, i) => s.top - samples[i].top);
        const positiveSteps = steps.filter((d) => d > 0.5);
        expect(Math.max(0, ...steps)).toBeLessThan(cutoff);
        expect(positiveSteps.length).toBeGreaterThanOrEqual(2);
        expect(Math.min(0, ...steps)).toBeGreaterThanOrEqual(-1);
      } else {
        assertSingleAtomicSnap(samples, cutoff);
      }
    }
    await stopBannerObserver(page);
    await page.evaluate(() => { (window as any).__reconnectScroll.done = true; });
  });
}

test('surviving-socket background return snaps cleanly in one atomic landing without flashing the banner', async ({ harness, page }) => {
  const taggedPings: string[] = [];
  const echoedPings: string[] = [];
  let holdEcho = false;
  let releaseEcho: (() => void) | undefined;
  await page.routeWebSocket(/\/ws(?:\?|$)/, (socket) => {
    const server = socket.connectToServer();
    socket.onMessage((message) => {
      const frame = JSON.parse(String(message)) as { type?: string; id?: string };
      if (frame.type === 'ping' && frame.id) taggedPings.push(frame.id);
      server.send(message);
    });
    server.onMessage((message) => {
      const frame = JSON.parse(String(message)) as { type?: string; id?: string };
      if (frame.type === 'ping' && frame.id) {
        echoedPings.push(frame.id);
        if (holdEcho) {
          releaseEcho = () => socket.send(message);
          return;
        }
      }
      socket.send(message);
    });
  });

  const seed = await harness.rpc<SeedResult>('HarnessSeed', { projects: [{
    name: 'visibility-return', repo: {}, threads: [{ title: 'Space return', provider: 'claude',
      turns: Array.from({ length: 12 }, (_, i) => ({ userText: `Question ${i}`,
        items: [{ kind: 'assistant_text', summary: `Answer ${i}.\n\nMore lines here.` }],
      })),
    }],
  }] });
  const thread = seed.projects[0].threadIds[0];
  const burst = Array.from({ length: 24 }, (_, i) => textLines(
    `bg-${i}`,
    `Background paragraph ${i}.\n\nStreamed while on another Space.\n\nEnd of background paragraph ${i}.`,
  )).flat();
  await harness.rpc('HarnessSetScenario', { scenario: claudeScenario('space-return', [
    emit(textLines('start', 'Before switching Spaces.')),
    { waitSignal: { name: 'finish' } },
    emit([...burst, RESULT_LINE]),
  ]) });

  await harness.open(page);
  await page.getByTestId('thread-row').click();
  const mock = await startMock(harness, thread);
  await harness.send(thread, 'Work while away');
  await waitForGate(harness, 'finish');
  const scroll = page.getByTestId('message-timeline-scroll');
  await expect(page.getByText('Before switching Spaces.', { exact: true })).toBeVisible();
  const distance = () => scroll.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop);
  await expect.poll(distance).toBeLessThanOrEqual(2);
  const beforeTop = await scroll.evaluate((el) => el.scrollTop);

  await startBannerObserver(page);
  // Pause rAF while hidden (as a real backgrounded tab or occluded Space does)
  // so scroll follow cannot keep pinning during the hidden burst.
  await page.evaluate(() => {
    const origRAF = window.requestAnimationFrame.bind(window);
    const origCancel = window.cancelAnimationFrame.bind(window);
    let frozen = true;
    let nextId = 1_000_000;
    const queued = new Map<number, FrameRequestCallback>();
    window.requestAnimationFrame = (cb: FrameRequestCallback) => {
      if (!frozen) return origRAF(cb);
      const id = ++nextId;
      queued.set(id, cb);
      return id;
    };
    window.cancelAnimationFrame = (id: number) => {
      if (queued.delete(id)) return;
      origCancel(id);
    };
    let state: DocumentVisibilityState = 'hidden';
    (window as any).__resumeFromHidden = () => {
      frozen = false;
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      const pending = Array.from(queued.values());
      queued.clear();
      for (const cb of pending) origRAF(cb);
    };
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
    document.dispatchEvent(new Event('visibilitychange'));
  });

  holdEcho = true;
  await advance(harness, mock, 'finish');
  await harness.waitForEvent('provider:turn_completed');

  // Record scroll + mask samples from the exact moment the Space becomes visible.
  await page.evaluate(() => {
    const el = document.querySelector('[data-testid="message-timeline-scroll"]') as HTMLElement;
    const readSample = (): ScrollSample => {
      const mask = el.querySelector('[data-testid="message-timeline-content-mask"]') as HTMLElement | null;
      return {
        top: el.scrollTop,
        distance: el.scrollHeight - el.clientHeight - el.scrollTop,
        masked: mask !== null && getComputedStyle(mask).visibility === 'hidden',
      };
    };
    const state = { samples: [readSample()], done: false };
    (window as any).__wakeScroll = state;
    (window as any).__resumeFromHidden();
    const sample = () => {
      state.samples.push(readSample());
      if (!state.done) requestAnimationFrame(sample);
    };
    requestAnimationFrame(sample);
  });

  // Tagged ping went out and is gated: scroll must stay held before the echo.
  await expect.poll(() => taggedPings.length).toBeGreaterThanOrEqual(1);
  await expect.poll(() => !!releaseEcho).toBe(true);
  expect(await scroll.evaluate((el) => el.scrollTop)).toBeCloseTo(beforeTop, 0);

  // Release the ordered echo and verify one atomic visible snap to the bottom.
  releaseEcho!();
  await expect(page.getByText('End of background paragraph 23.', { exact: false })).toBeVisible();
  await expect.poll(distance).toBeLessThanOrEqual(2);
  await waitForScrollSettle(scroll);
  await expect(page.getByTestId('load-newer-messages')).toHaveCount(0);
  await expect(page.getByTestId('jump-to-latest-messages')).toHaveCount(0);
  expect(await stopBannerObserver(page)).toBe(false);

  const samples = await page.evaluate(() => {
    const state = (window as any).__wakeScroll;
    state.done = true;
    return state.samples as ScrollSample[];
  });
  const viewport = await scroll.evaluate((el) => el.clientHeight);
  const cutoff = Math.min(160, viewport * 0.25);
  assertSingleAtomicSnap(samples, cutoff);
});
