import { afterEach, describe, expect, it, onTestFinished } from 'vitest';
import { captureResizeObserverLoopErrors } from '../../../test/helpers/resizeObserverLoopErrors';
// The REAL production stylesheet: every assertion here is coupled to the
// `.pane-scroll-surface` rules in app.css (zero-width native bar — the clip
// carries that class alongside `.activity-run-clip`) and to the
// centered-column classes the run renders inside. Delete the scrollbar rules
// and the width guard below fails — that is the point of importing it.
import '../../../app.css';
import { chatColumnStyle } from './chatColumn';
import { CHAT_WIDTH_PRESET_PX } from '../../utils/chatWidth';
import {
  ACTIVITY_RUN_CAP_REM_PX,
  activityRunClipLiftPx,
  activityRunClipMaxHeight,
  observeActivityRunExpansion,
} from '../../utils/activityRunClip';

// happy-dom reports zero geometry, so none of this is observable there: a
// scrollbar that consumes width, a `min(50vh, Nrem)` max-height cap, and a
// `calc()` the browser has to resolve all need a real layout engine. This file
// runs in the `browser` vitest project (real Chromium via Playwright); see
// frontend/vitest.config.ts.

const HOST_H_PX = 600;
/**
 * ACTIVITY_RUN_CAP_CSS as this browser resolves it. `50vh` is measured against
 * the real window, not the fixed host below, so which half of the `min()` wins
 * depends on the runner's window — the formula is asserted, the number is not
 * hardcoded.
 */
const CAP_PX = Math.min(window.innerHeight / 2, ACTIVITY_RUN_CAP_REM_PX);
/** clientHeight is integral; a `50vh` of an odd viewport rounds. */
const ROUND_PX = 1;

const mounted: HTMLElement[] = [];

afterEach(() => {
  for (const el of mounted.splice(0)) el.remove();
});

function expectHeightNear(actual: number, expected: number): void {
  expect(Math.abs(actual - expected)).toBeLessThanOrEqual(ROUND_PX);
}

/**
 * Past the resize path: two frames for the ResizeObserver to deliver, one
 * more for the measurement it defers (`observeActivityRunExpansion`). The
 * mount and style-only cases below go this way.
 */
function afterDelivery(): Promise<void> {
  return new Promise((resolve) => {
    requestAnimationFrame(() => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
  });
}

/**
 * Past the mutation path only: the MutationObserver callback queued by a DOM
 * change runs before a microtask queued after it, and no frame has elapsed
 * when this resolves. A cap asserted here landed in the same flush as the
 * change, which is the whole contract (a frame later moves the clicked row).
 */
function afterMutationObservers(): Promise<void> {
  return Promise.resolve();
}

/**
 * A faithful slice of the column a run renders inside: the timeline's
 * row shell (`chatColumnStyle('row', …)`), holding a prose row and a run whose
 * rail indents the clip. The prose row is the reference the run's content must
 * stay aligned with — the whole reason the clip cannot use a scrollbar gutter.
 */
function mountColumn(): { prose: HTMLElement; clip: HTMLElement; content: HTMLElement } {
  const host = document.createElement('div');
  host.style.cssText = `position: fixed; inset: 0; height: ${HOST_H_PX}px; width: 900px;`;
  const column = document.createElement('div');
  column.className = 'mx-auto w-full';
  column.setAttribute('style', chatColumnStyle('row', CHAT_WIDTH_PRESET_PX.standard, false));
  const prose = document.createElement('div');
  const run = document.createElement('div');
  // Matches ActivityRun's rail geometry.
  run.className = 'relative ml-[14px] border-l border-border-subtle pl-[18px]';
  const clip = document.createElement('div');
  clip.className = 'activity-run-clip pane-scroll-surface overflow-y-auto overflow-x-hidden';
  clip.style.maxHeight = activityRunClipMaxHeight(0);
  const content = document.createElement('div');
  content.className = 'flow-root';
  const range = document.createElement('div');
  range.appendChild(content);
  clip.appendChild(range);
  run.appendChild(clip);
  column.append(prose, run);
  host.appendChild(column);
  document.body.appendChild(host);
  mounted.push(host);
  return { prose, clip, content };
}

function rows(content: HTMLElement, count: number, heightPx = 40): void {
  content.replaceChildren();
  for (let i = 0; i < count; i += 1) {
    const row = document.createElement('div');
    row.style.cssText = `height: ${heightPx}px;`;
    row.textContent = `row ${i}`;
    content.appendChild(row);
  }
}

/** Every style rule in the loaded sheets, `@layer` / `@media` blocks included. */
function styleRules(): CSSStyleRule[] {
  const found: CSSStyleRule[] = [];
  const visit = (rules: CSSRuleList): void => {
    for (const rule of rules) {
      if (rule instanceof CSSStyleRule) found.push(rule);
      if (rule instanceof CSSGroupingRule) visit(rule.cssRules);
    }
  };
  for (const sheet of document.styleSheets) visit(sheet.cssRules);
  return found;
}

describe('activity run clip — scrollbar suppression', () => {
  // This is the one invariant in the file that headless Chromium CANNOT see.
  // It reserves no width for a scrollbar at all — not even a custom one under
  // the app's global `::-webkit-scrollbar { width: 10px }` (measured: a 300px
  // box holding 1000px of content reports clientWidth 300, with or without the
  // suppression, with or without --disable-features=OverlayScrollbar). So the
  // geometric form of this guard — "the clip's content width does not change
  // when it starts overflowing" — passes here with the fix DELETED, and
  // asserting it would be false confidence.
  //
  // What is observable is the declaration, and it is coupled to app.css. Both
  // paths have to suppress the bar because the two engines take different
  // ones: WebKitGTK (production) honors `scrollbar-width`, Chromium honors the
  // pseudo-element. The geometric consequence is checked by hand on a real
  // WebKitGTK build; see docs/architecture/activity-runs.md.
  it('declares away both scrollbar paths', () => {
    const { clip } = mountColumn();

    expect(getComputedStyle(clip).scrollbarWidth).toBe('none');
    const bar = styleRules().find(
      (rule) => rule.selectorText.split(/,\s*/).includes('.pane-scroll-surface::-webkit-scrollbar'),
    );
    expect(bar?.style.width).toBe('0px');
    expect(bar?.style.height).toBe('0px');
  });

  it('takes no gutter either, so its rows sit on the rail', () => {
    const { prose, clip, content } = mountColumn();
    rows(content, 40);

    // A gutter — the outer scroller's fix for the same problem — would inset
    // the run's rows relative to the prose above and below, knocking them off
    // the rail the run draws. Unlike the bar itself, `scrollbar-gutter` is
    // observable here as a computed value.
    expect(getComputedStyle(clip).scrollbarGutter).toBe('auto');
    const RAIL_PX = 14 + 18 + 1;
    expect(clip.clientWidth).toBe(prose.clientWidth - RAIL_PX);
    expect(content.clientWidth).toBe(clip.clientWidth);
  });
});

describe('activity run clip — the cap', () => {
  it('bounds a long run and leaves it scrollable in place', () => {
    const { clip, content } = mountColumn();
    rows(content, 40);

    expectHeightNear(clip.clientHeight, CAP_PX);
    expect(clip.scrollHeight).toBe(40 * 40);
  });

  it('does not bound a run that fits', () => {
    const { clip, content } = mountColumn();
    rows(content, 3);

    expect(clip.clientHeight).toBe(3 * 40);
  });

  it('grows by exactly what an expanded body added', async () => {
    const { clip, content } = mountColumn();
    rows(content, 40);

    // The disclosure contract the cap reads: an expanded header pointing at
    // its body (see utils/activityRunClip.ts for why it is not a marker
    // attribute).
    const trigger = document.createElement('button');
    trigger.setAttribute('aria-expanded', 'true');
    trigger.setAttribute('aria-controls', 'body-1');
    const body = document.createElement('div');
    body.id = 'body-1';
    body.style.cssText = 'height: 220px;';
    content.append(trigger, body);

    const stop = observeActivityRunExpansion(clip);
    await afterDelivery();

    // Reading a diff inside a run must not mean scroll-within-scroll: the cap
    // gives back exactly the height the expansion asked for.
    expect(activityRunClipLiftPx(clip)).toBe(220);
    expectHeightNear(clip.clientHeight, CAP_PX + 220);
    stop();
  });

  it('lifts by only the growth of a body that was on screen while collapsed', async () => {
    // The always-mounted kind (a command result's output pane): its collapsed
    // preview was already inside the base cap's budget, so expansion lifts
    // the cap by what it ADDED, not by the body's whole height.
    const { clip, content } = mountColumn();
    rows(content, 40);
    const trigger = document.createElement('button');
    trigger.setAttribute('aria-expanded', 'false');
    trigger.setAttribute('aria-controls', 'body-1');
    const body = document.createElement('div');
    body.id = 'body-1';
    body.style.cssText = 'height: 58px;';
    content.append(trigger, body);

    const stop = observeActivityRunExpansion(clip);
    await afterDelivery();
    // Collapsed contributes nothing — the preview is activity, not expansion.
    expect(activityRunClipLiftPx(clip)).toBe(0);

    trigger.setAttribute('aria-expanded', 'true');
    body.style.height = '220px';
    await afterMutationObservers();

    expect(activityRunClipLiftPx(clip)).toBe(220 - 58);
    stop();
  });

  // A reasoning row remounting already-expanded from its lease never renders
  // its collapsed clamp, so there is nothing to measure: the body's
  // `data-collapsed-lines` declaration carries the baseline. The zero case is
  // the reported defect: expanding a think block whose full text already fit
  // under the 3-line clamp added no height to the row, yet grew the run by
  // three lines of cap.
  it.each([
    ['subtracts a declared line clamp from a body mounted already expanded', { heightPx: 220, lift: 220 - 3 * 20 }],
    ['reports zero for an expanded body no taller than its declared clamp', { heightPx: 40, lift: 0 }],
  ])('%s', async (_, { heightPx, lift }) => {
    const { clip, content } = mountColumn();
    rows(content, 40);
    const trigger = document.createElement('button');
    trigger.setAttribute('aria-expanded', 'true');
    trigger.setAttribute('aria-controls', 'body-1');
    const body = document.createElement('div');
    body.id = 'body-1';
    body.setAttribute('data-collapsed-lines', '3');
    body.style.cssText = `height: ${heightPx}px; line-height: 20px;`;
    content.append(trigger, body);

    const stop = observeActivityRunExpansion(clip);
    await afterDelivery();

    expect(activityRunClipLiftPx(clip)).toBe(lift);
    stop();
  });

  it('prefers the declared clamp over a measurement that went stale', async () => {
    // Expanded mid-clamp-fill: the last collapsed measurement froze at two
    // lines, then the text kept streaming while expanded. Collapsing NOW
    // would show the full clamp, so the declared baseline is the truth and
    // the frozen measurement must not inflate the lift by the difference.
    const { clip, content } = mountColumn();
    rows(content, 40);
    const trigger = document.createElement('button');
    trigger.setAttribute('aria-expanded', 'false');
    trigger.setAttribute('aria-controls', 'body-1');
    const body = document.createElement('div');
    body.id = 'body-1';
    body.setAttribute('data-collapsed-lines', '3');
    body.style.cssText = 'height: 40px; line-height: 20px;';
    content.append(trigger, body);

    const stop = observeActivityRunExpansion(clip);
    await afterDelivery();
    expect(activityRunClipLiftPx(clip)).toBe(0); // measured at 40 while collapsed

    trigger.setAttribute('aria-expanded', 'true');
    body.style.height = '220px';
    await afterMutationObservers();

    expect(activityRunClipLiftPx(clip)).toBe(220 - 3 * 20);
    stop();
  });

  it('gives the height back when the body collapses', async () => {
    const { clip, content } = mountColumn();
    rows(content, 40);
    const trigger = document.createElement('button');
    trigger.setAttribute('aria-expanded', 'true');
    trigger.setAttribute('aria-controls', 'body-1');
    const body = document.createElement('div');
    body.id = 'body-1';
    body.style.cssText = 'height: 220px;';
    content.append(trigger, body);

    const stop = observeActivityRunExpansion(clip);
    await afterDelivery();
    expect(activityRunClipLiftPx(clip)).toBe(220);

    trigger.setAttribute('aria-expanded', 'false');
    body.remove();
    await afterMutationObservers();

    expect(activityRunClipLiftPx(clip)).toBe(0);
    expectHeightNear(clip.clientHeight, CAP_PX);
    stop();
  });

  it.each(['steady', 'just grown'])('keeps the end when one of two open bodies collapses (%s)', async (state) => {
    const errors = captureResizeObserverLoopErrors();
    onTestFinished(errors.stop);
    const { clip, content } = mountColumn();
    rows(content, 40);
    const bodies = [1, 2].map((n) => {
      const trigger = document.createElement('button');
      trigger.setAttribute('aria-expanded', 'true');
      trigger.setAttribute('aria-controls', `body-${n}`);
      const body = document.createElement('div');
      body.id = `body-${n}`;
      body.style.cssText = 'height: 100px;';
      content.append(trigger, body);
      return { trigger, body };
    });
    const stop = observeActivityRunExpansion(clip);
    onTestFinished(stop);
    await afterDelivery();
    expect(activityRunClipLiftPx(clip)).toBe(200);
    if (state === 'just grown') {
      // Enter the next frame after resize delivery and before its
      // deferred measurement.
      (content.firstElementChild as HTMLElement).style.height = '140px';
      await new Promise((resolve) => requestAnimationFrame(resolve));
    }
    clip.scrollTop = clip.scrollHeight;
    const bottomGap = () => clip.scrollHeight - clip.scrollTop - clip.clientHeight;
    expect(bottomGap()).toBeLessThanOrEqual(ROUND_PX);

    // Change text elsewhere in the same flush. WebKit can lay out the
    // removed body against the old cap before applying the new style.
    content.firstElementChild!.firstChild!.nodeValue = 'updated row';
    bodies[0].trigger.setAttribute('aria-expanded', 'false');
    bodies[0].body.remove();
    await afterMutationObservers();
    expect(activityRunClipLiftPx(clip)).toBe(100);
    // The clip lost exactly the collapsed body: still resting on its last row.
    expect(bottomGap()).toBeLessThanOrEqual(ROUND_PX);
    await afterDelivery();
    expect(errors.messages).toEqual([]);
  });

  it('keeps the range current across a window change and a collapse before the next frame', async () => {
    const { clip, content } = mountColumn();
    rows(content, 40);
    const stop = observeActivityRunExpansion(clip);
    const row = document.createElement('div');
    row.innerHTML = '<button aria-expanded="true" aria-controls="body-1"></button><div id="body-1" style="height:220px"></div>';
    content.append(row);
    await afterMutationObservers();
    expect(activityRunClipLiftPx(clip)).toBe(220);
    clip.scrollTop = clip.scrollHeight;
    const top = clip.scrollTop;

    content.firstElementChild!.remove();
    await afterMutationObservers();
    expectHeightNear(clip.scrollHeight, content.offsetHeight);
    expectHeightNear(clip.scrollTop, top - 40);
    content.firstElementChild!.firstChild!.nodeValue = 'updated row';
    row.firstElementChild!.setAttribute('aria-expanded', 'false');
    row.lastElementChild!.remove();
    await afterMutationObservers();
    expect(activityRunClipLiftPx(clip)).toBe(0);
    expectHeightNear(clip.scrollTop, top - 40);
    stop();
  });

  it('follows content landing inside an open body in the same flush', async () => {
    // A payload arriving, or streamed text growing an expanded reasoning
    // row: the body's mutation is the signal, and the cap must not wait for
    // the resize path (a frame later, the clip pins against the old cap and
    // the rows above the body move by the growth and back).
    const { clip, content } = mountColumn();
    rows(content, 40);
    const trigger = document.createElement('button');
    trigger.setAttribute('aria-expanded', 'true');
    trigger.setAttribute('aria-controls', 'body-1');
    const body = document.createElement('div');
    body.id = 'body-1';
    content.append(trigger, body);
    const stop = observeActivityRunExpansion(clip);
    await afterDelivery();
    expect(activityRunClipLiftPx(clip)).toBe(0);

    const loaded = document.createElement('div');
    loaded.style.cssText = 'height: 150px;';
    body.appendChild(loaded);
    await afterMutationObservers();
    expect(activityRunClipLiftPx(clip)).toBe(150);

    loaded.firstChild?.remove();
    loaded.append(document.createTextNode('more'));
    loaded.style.height = '190px';
    await afterMutationObservers();
    expect(activityRunClipLiftPx(clip)).toBe(190);
    stop();
  });

  it('follows a resize with no mutation on the next frame', async () => {
    // Width reflow, a font or an image load: nothing mutates, so only the
    // ResizeObserver sees it, and writing the clip from inside that delivery
    // is the loop Chromium reports. The deferral is confined to this path.
    const { clip, content } = mountColumn();
    rows(content, 40);
    const trigger = document.createElement('button');
    trigger.setAttribute('aria-expanded', 'true');
    trigger.setAttribute('aria-controls', 'body-1');
    const body = document.createElement('div');
    body.id = 'body-1';
    body.style.cssText = 'height: 100px;';
    content.append(trigger, body);
    const stop = observeActivityRunExpansion(clip);
    await afterDelivery();
    expect(activityRunClipLiftPx(clip)).toBe(100);

    body.style.height = '160.5px';
    await afterDelivery();
    expect(activityRunClipLiftPx(clip)).toBe(160.5);

    clip.scrollTop = clip.scrollHeight;
    const top = clip.scrollTop;
    body.style.height = '60.5px';
    await afterDelivery();
    expect(activityRunClipLiftPx(clip)).toBe(60.5);
    expectHeightNear(clip.scrollTop, top);
    expectHeightNear(clip.scrollHeight, content.offsetHeight);
    stop();
  });
});

describe('activity run clip — margins', () => {
  it('keeps a row trailing margin inside the scrolled content', () => {
    const { clip, content } = mountColumn();
    const row = document.createElement('div');
    row.style.cssText = 'height: 100px; margin-bottom: 20px;';
    content.appendChild(row);

    // The row keeps the height it had as a top-level row — the clip changes
    // nothing about how it measures, which is what lets its size prior carry
    // over — and `overflow-y: auto` makes the clip a BFC, so the trailing
    // margin lands in the scrolled content instead of collapsing out through
    // the run and into the timeline row's measured height.
    expect(row.offsetHeight).toBe(100);
    expect(clip.clientHeight).toBe(120);
    expect(clip.scrollHeight).toBe(120);
    expect(content.offsetHeight).toBe(120);
  });
});
