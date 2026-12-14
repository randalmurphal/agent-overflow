// Phone toolbar density, thread options popover, combined model+effort picker,
// and dictation mic alignment across phone (412/360/320) and desktop (900px).
import { test, expect } from './fixtures.js';
import { seedAgentThread } from './agent-visibility-helpers.js';
import { expectDesktopMicAligned, expectPhoneMicAligned, setUpDictation, waitForToolbarFit } from './dictation-helpers.js';

for (const provider of ['claude', 'codex'] as const) {
  test(`${provider} keeps the draft full width and the picker reachable across phone widths`, async ({ harness, page }) => {
    await seedAgentThread(harness, 'model-label', 'Model label', provider);
    await setUpDictation(harness);
    await harness.open(page);
    await page.getByTestId('thread-row').click();
    const toolbar = page.getByTestId('composer-toolbar');
    const model = page.getByTestId('composer-model-menu-trigger');
    const label = model.locator(':scope > span.truncate');
    const input = page.getByLabel('Message Input');
    for (const width of [412, 360, 320, 900, 412]) {
      await page.setViewportSize({ width, height: 850 });
      await expect(model).toBeVisible();
      await expect(model).toHaveAccessibleName(/Model: .+ · Effort: .+/);
      if (width <= 412) {
        await expect(label).toBeVisible();
        await expect.poll(() => input.evaluate((el) => {
          const style = getComputedStyle(el);
          return el.clientWidth - parseFloat(style.paddingLeft) - parseFloat(style.paddingRight);
        })).toBeGreaterThanOrEqual(width - 112);
      } else {
        await expect(label).toBeVisible();
        await expect.poll(() => label.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
      }
      await expect.poll(() => toolbar.evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
      await expect(page.getByTestId('composer-options-trigger')).toHaveCount(0);
      await expect(page.getByTestId('composer-dictate')).toBeVisible();
      if (width <= 412) {
        await expectPhoneMicAligned(page);
        await input.fill('First line of a longer message that wraps and keeps going\nsecond line\nthird line\nfourth line');
        await expectPhoneMicAligned(page);
        await input.fill('');
      } else {
        await expectDesktopMicAligned(page);
      }
    }

    const optionsTrigger = page.getByTestId('composer-options-trigger');
    const optionsPopover = page.getByTestId('composer-options-popover');
    for (const width of [412, 360, 320]) {
      await page.setViewportSize({ width, height: 850 });
      await waitForToolbarFit(page);
      await model.tap();
      const selection = page.getByTestId('composer-selection');
      await expect(selection).toContainText((await label.textContent())!.trim());
      await expect(selection).toContainText((await page.getByTestId('composer-effort-label').textContent())!.trim());
      await optionsTrigger.tap();
      await expect(optionsPopover).toBeVisible();
      await expect(optionsPopover.getByTestId('composer-options-access-row')).toBeVisible();
      await expect(optionsPopover.getByTestId('composer-options-mcp-row')).toBeVisible();
      const box = (await optionsPopover.boundingBox())!;
      expect(box.x).toBeGreaterThanOrEqual(0);
      expect(box.x + box.width).toBeLessThanOrEqual(width);
      await page.getByTestId('chat-header-title').tap();
      await expect(optionsPopover).toHaveCount(0);
    }

    // Combined Model & Effort popover lets the user switch effort cleanly.
    await model.tap();
    await expect(page.getByTestId('composer-model-effort-popover')).toBeVisible();
    await page.getByTestId('composer-effort-option-low').tap();
    await expect(model).toHaveAccessibleName(/Effort: Low/);
  });
}
