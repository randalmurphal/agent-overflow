import type { Locator, Page } from '@playwright/test';
import { expect } from './fixtures.js';

/**
 * Expands every collapsed activity run currently rendered inside `scope`
 * (a Page or Locator), clicking or tapping each header until open.
 */
export async function expandActivityRuns(
  scope: Page | Locator,
  options?: { compact?: boolean; hasText?: string | RegExp },
): Promise<void> {
  let collapsed = scope
    .locator('[data-testid="activity-run"][data-collapsed="true"]')
    .filter({ visible: true });
  if (options?.hasText !== undefined) {
    collapsed = collapsed.filter({ hasText: options.hasText });
  }
  for (;;) {
    if ((await collapsed.count()) === 0) break;
    const header = collapsed.first().getByTestId('activity-run-header');
    const controls = await header.getAttribute('aria-controls');
    expect(controls).not.toBeNull();
    if (options?.compact) await header.tap();
    else await header.click();
    await expect(scope.locator(`[data-testid="activity-run-header"][aria-controls="${controls}"]`))
      .toHaveAttribute('aria-expanded', 'true');
  }
}

/**
 * Repeatedly expands collapsed activity runs inside `scope` until `check` passes.
 */
export async function expandActivityRunsUntil(
  scope: Page | Locator,
  check: () => Promise<void>,
  options?: { compact?: boolean; hasText?: string | RegExp; timeout?: number },
): Promise<void> {
  await expect(async () => {
    await expandActivityRuns(scope, options);
    await check();
  }).toPass({ timeout: options?.timeout ?? 30_000 });
}

/**
 * Expands collapsed activity runs inside `scope` until `target` becomes visible.
 */
export async function expandActivityRunsFor(
  scope: Page | Locator,
  target: Locator,
  options?: { compact?: boolean; hasText?: string | RegExp; timeout?: number },
): Promise<void> {
  await expandActivityRunsUntil(
    scope,
    () => expect(target).toBeVisible({ timeout: 1_000 }),
    options,
  );
}

/**
 * The activity run inside `scope` that holds `member`, once its header
 * counts read `counts` while it is collapsed. Expands it, then returns it.
 * A posts turn's run renders collapsed, so its members are counted in the
 * header and mounted only once the run is open.
 */
export async function expandRunHolding(
  scope: Page | Locator,
  member: Locator,
  counts: string,
  options?: { compact?: boolean },
): Promise<Locator> {
  // A filter's inner locator is matched from the row it filters, so it is
  // built off the page, never off a scoped locator.
  const page = 'goto' in scope ? scope : scope.page();
  const header = scope
    .locator('[data-testid="activity-run"][data-collapsed="true"]')
    .getByTestId('activity-run-header')
    .filter({ has: page.getByTestId('activity-run-header-counts').filter({ hasText: counts }) });
  await expect(header).toHaveCount(1);
  await expect(header.getByTestId('activity-run-header-counts')).toHaveText(counts);
  const controls = await header.getAttribute('aria-controls');
  expect(controls).not.toBeNull();
  if (options?.compact) await header.tap();
  else await header.click();
  const run = scope.locator('[data-testid="activity-run"]').filter({ has: page.locator(`[data-testid="activity-run-header"][aria-controls="${controls}"]`) });
  await expect(run.getByTestId('activity-run-header')).toHaveAttribute('aria-expanded', 'true');
  await expect(run.locator(member)).toHaveCount(1);
  return run;
}
