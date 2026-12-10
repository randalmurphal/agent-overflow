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
