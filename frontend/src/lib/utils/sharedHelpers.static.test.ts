import { describe, expect, it } from 'vitest';
import { repoPath, scannedSources } from '../../test/sourceScan';

const sources = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,js,svelte}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}'],
  { query: '?raw', import: 'default', eager: true },
), { includeManual: true });

describe('shared helper declarations', () => {
  it('keeps HTML escaping and three-argument clamps in their canonical modules', () => {
    const offenders: string[] = [];
    for (const file of sources.files(/\.(?:ts|js|svelte)$/)) {
      const path = repoPath(file);
      const source = sources.text(file);
      if (path !== 'lib/utils/html.ts' && /\b(?:function\s+escapeHtml\s*\(|const\s+escapeHtml\s*=)/.test(source)) {
        offenders.push(`${path}: escapeHtml`);
      }
      if (path !== 'lib/utils/math.ts' && /\b(?:function\s+clamp\s*\(|const\s+clamp\s*=\s*(?:function\s*)?\()\s*[^(),]*,[^(),]*,[^(),]*\)/s.test(source)) {
        offenders.push(`${path}: three-argument clamp`);
      }
    }
    expect(offenders).toEqual([]);
  });
});
