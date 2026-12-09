import { afterEach, describe, expect, it, vi } from 'vitest';
import '../../../app.css';
import { render } from '@testing-library/svelte';
import { parseReviewFiles, type ReviewFile } from '../../utils/patchParser';
import { waitFor } from '../../../test/helpers/browserFrames';
import PatchLinesBlock from './PatchLinesBlock.svelte';

const disposers: ReviewFile[][] = [];

afterEach(() => {
  for (const files of disposers.splice(0)) files[0]?.body.segments[0]?.store.dispose();
});

function fileWithLongLine(): ReviewFile {
  const long = `+${'x'.repeat(400)}`;
  const files = parseReviewFiles(`diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,2 @@\n same\n${long}\n`);
  disposers.push(files);
  return files[0];
}

describe('PatchLinesBlock width', () => {
  for (const tint of [false, true]) {
    it(`reports the width of its longest line once the read text renders${tint ? ' (tinted)' : ''}`, async () => {
      const host = document.createElement('div');
      host.style.width = '120px';
      document.body.append(host);
      const file = fileWithLongLine();
      const onWidth = vi.fn<(px: number) => void>();
      const view = render(PatchLinesBlock, {
        target: host,
        props: { file, start: 0, end: file.body.lineCount, padTop: 0, padBottom: 0, onWidth, tint },
      });
      try {
        await waitFor(() => onWidth.mock.calls.length > 0, 'the block to report its width');
        const pre = host.querySelector('pre')!;
        expect(pre.textContent).toContain('x'.repeat(400));
        // Measured against the rendered text: far wider than the box, and
        // reported once, by the read.
        expect(onWidth.mock.calls).toEqual([[pre.scrollWidth]]);
        expect(pre.scrollWidth).toBeGreaterThan(1000);
      } finally {
        view.unmount();
        host.remove();
      }
    });
  }
});
