import type { Locator, Page } from '@playwright/test';
import { expect } from './fixtures.js';

// The difference between white and black behind the same pixels is
// how much of the timeline shows through, regardless of the theme.
export async function composerTransmission(page: Page, bar: Locator, points: number[]): Promise<number[]> {
  const timeline = page.getByTestId('message-timeline-scroll');
  const input = page.getByLabel('Message Input');
  const row = (await bar.boundingBox())!;
  async function capture(color: string) {
    await timeline.evaluate((el, bg) => el.style.backgroundColor = bg, color);
    return { draft: await input.screenshot(), bar: (await bar.screenshot({ scale: 'css' })).toString('base64') };
  }

  const original = await timeline.evaluate(el => el.style.backgroundColor);
  try {
    const dark = await capture('black');
    const light = await capture('white');
    expect(dark.draft.equals(light.draft)).toBe(true);
    return await page.evaluate(async ({ images, points, row }) => {
      const canvas = new OffscreenCanvas(row.width, row.height);
      const ctx = canvas.getContext('2d')!;
      ctx.globalCompositeOperation = 'difference';
      for (const image of images) {
        const bytes = Uint8Array.from(atob(image), char => char.charCodeAt(0));
        const bitmap = await createImageBitmap(new Blob([bytes], { type: 'image/png' }));
        ctx.drawImage(bitmap, 0, 0);
        bitmap.close();
      }
      // Sample inside the control height, away from the feathered edges.
      // The lightest difference in each column avoids sampling glyphs.
      return points.map(x => {
        const column = ctx.getImageData(Math.round(x - row.x), Math.floor(row.height / 4), 1, Math.floor(row.height / 2));
        return Math.max(...column.data.filter((_, i) => i % 4 === 0)) / 255;
      });
    }, { images: [dark.bar, light.bar], points, row });
  } finally {
    await timeline.evaluate((el, bg) => el.style.backgroundColor = bg, original);
  }
}

export async function expectClearToolbar(page: Page) {
  const toolbar = page.getByTestId('composer-toolbar');
  const model = (await page.getByTestId('composer-model-menu-trigger').boundingBox())!;
  const clip = (await page.getByTestId('composer-attach').boundingBox())!;
  const meters = (await page.getByTestId('composer-telemetry').boundingBox())!;
  const end = clip.x + clip.width;
  const [underModel, underClip, edge, gap, underMeters] = await composerTransmission(page, toolbar, [
    model.x + model.width / 2,
    clip.x + clip.width / 2,
    end + 3,
    (end + meters.x) / 2,
    meters.x + meters.width / 2,
  ]);
  for (const control of [underModel, underClip, underMeters]) {
    expect(control).toBeLessThan(0.02);
  }
  expect(edge).toBeGreaterThan(0.1);
  expect(edge).toBeLessThan(0.95);
  expect(gap).toBeGreaterThan(0.98);
  return meters.x - end;
}
