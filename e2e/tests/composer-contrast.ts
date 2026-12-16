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
      // A clear pixel in each column avoids sampling the glyphs.
      return points.map(x => {
        const column = ctx.getImageData(Math.round(x - row.x), 0, 1, canvas.height);
        return Math.max(...column.data.filter((_, i) => i % 4 === 0)) / 255;
      });
    }, { images: [dark.bar, light.bar], points, row });
  } finally {
    await timeline.evaluate((el, bg) => el.style.backgroundColor = bg, original);
  }
}
