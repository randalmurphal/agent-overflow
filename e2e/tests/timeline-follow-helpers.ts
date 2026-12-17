import { expect, type Locator, type Page } from '@playwright/test';

/**
 * The timeline scroller that holds `element`. The thread and an open agent
 * pane each mount their own, so a row's scroll and follow state is its
 * nearest one.
 */
export function timelineOf(element: Locator): Locator {
  return element.locator('xpath=ancestor::*[@data-testid="message-timeline-scroll"][1]');
}

/**
 * Leaves a timeline's bottom-follow as a reader does, with an upward key
 * on the timeline itself. A wheel is no substitute: over an activity run's
 * clip it scrolls the clip and leaves the timeline following, so a row then
 * opened is carried up with the bottom it follows. A timeline with room to
 * move must move.
 */
export async function escapeTimelineFollow(timeline: Locator): Promise<void> {
  await timeline.focus();
  // Capture scrollTop at the exact moment ArrowUp reaches the scroller so any
  // follow-spring frames that ran during focus/CDP dispatch do not skew the
  // baseline upward of the post-key position.
  await timeline.evaluate((el) => {
    let atKey: number | null = null;
    (el as HTMLElement & { __escapeAtKey?: () => number }).__escapeAtKey = () => atKey ?? el.scrollTop;
    el.addEventListener('keydown', () => { atKey = el.scrollTop; }, { once: true, capture: true });
  });
  await timeline.page().keyboard.press('ArrowUp');
  const before = await timeline.evaluate((el) => {
    const holder = el as HTMLElement & { __escapeAtKey?: () => number };
    const value = holder.__escapeAtKey ? holder.__escapeAtKey() : el.scrollTop;
    delete holder.__escapeAtKey;
    (el as HTMLElement).blur();
    return value;
  });
  if (before > 0) {
    await expect.poll(() => timeline.evaluate((el) => el.scrollTop), {
      message: `the timeline did not leave ${Math.round(before)} for the upward key`,
    }).toBeLessThan(before);
  }
}

// Holds the flowchart renderer's code, which mermaid imports on its first
// flowchart render, until released. The diagram keeps its placeholder
// height until then.
export async function holdDiagramRender(page: Page) {
  let requested = false;
  let release!: () => void;
  const released = new Promise<void>((resolve) => { release = resolve; });
  await page.route(/\/flowDiagram-[\w-]+\.js(?:\?|$)/, async (route) => {
    requested = true;
    await released;
    await route.continue();
  });
  return { requested: () => requested, release: () => release() };
}
