import { afterEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { render } from '@testing-library/svelte';
import { parseReviewFiles, type ReviewFile } from '../../utils/patchParser';
import { waitFor } from '../../../test/helpers/browserFrames';
import PatchLines from './PatchLines.svelte';

const disposers: ReviewFile[][] = [];

afterEach(() => {
  for (const files of disposers.splice(0)) files[0]?.body.segments[0]?.store.dispose();
});

function longFile(lines: number): ReviewFile {
  const body = Array.from({ length: lines }, (_, index) => `+line ${index}`).join('\n');
  const files = parseReviewFiles(`diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -0,0 +1,${lines} @@\n${body}\n`);
  disposers.push(files);
  return files[0];
}

describe('PatchLines mount', () => {
  it('opens a file longer than its box at the top, with the first lines rendered', async () => {
    const view = render(PatchLines, { props: { file: longFile(2000) } });
    const box = view.getByTestId('patch-lines');
    await waitFor(() => (box.textContent ?? '').includes('+line 0\n'), 'the first block to render');
    expect(box.scrollTop).toBe(0);
    expect(box.textContent).not.toContain('+line 1999');
  });
});
