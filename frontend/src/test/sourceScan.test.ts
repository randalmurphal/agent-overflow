import { join } from 'node:path';
import { describe, expect, it } from 'vitest';
import { SRC_ROOT, expectSiteAllowlistExact, scannedSources } from './sourceScan';

describe('scannedSources', () => {
  it('reads the files a glob loaded, by absolute path', () => {
    const scanned = scannedSources({ '/src/lib/a.ts': 'a', '/src/lib/b.svelte': 'b' });
    expect(scanned.files(/\.ts$/)).toEqual([join(SRC_ROOT, 'lib', 'a.ts')]);
    expect(scanned.text(join(SRC_ROOT, 'lib', 'b.svelte'))).toBe('b');
    expect(() => scanned.files(/\.css$/)).toThrow('no source files found; the rules would pass vacuously');
  });

  it('rejects a glob that loaded a test, an operator driver or the test tree', () => {
    for (const key of ['/src/lib/a.test.ts', '/src/lib/a.spec.js', '/src/lib/a.manual.ts', '/src/test/helpers/x.ts']) {
      expect(() => scannedSources({ [key]: '' })).toThrow(`${key}: a tripwire's glob must exclude tests and /src/test/, and manual drivers unless opted in`);
    }
    expect(scannedSources({ '/src/lib/a.manual.ts': 'driver' }, { includeManual: true }).files(/\.ts$/))
      .toEqual([join(SRC_ROOT, 'lib', 'a.manual.ts')]);
    expect(() => scannedSources({ '/src/lib/a.test.ts': '' }, { includeManual: true })).toThrow('must exclude tests');
    expect(() => scannedSources({ './a.ts': '' })).toThrow("./a.ts: a tripwire's glob names files from /src/");
  });
});

describe('expectSiteAllowlistExact', () => {
  const ledger = { 'lib/a.ts': { count: 1, reason: 'one exception' } };

  it('rejects an additional finding in an exempt file and a new file', () => {
    expect(() => expectSiteAllowlistExact(new Map([['lib/a.ts', ['first', 'second']]]), ledger, 'New violations.', 'Fix them.')).toThrow('New violations.');
    expect(() => expectSiteAllowlistExact(new Map([['lib/b.ts', ['first']]]), ledger, 'New violations.', 'Fix them.')).toThrow('New violations.');
  });

  it('rejects a reduced count and a removed file as stale', () => {
    const two = { 'lib/a.ts': { count: 2, reason: 'two exceptions' } };
    expect(() => expectSiteAllowlistExact(new Map([['lib/a.ts', ['first']]]), two, 'New violations.', 'Fix them.')).toThrow('shrink-only');
    expect(() => expectSiteAllowlistExact(new Map(), ledger, 'New violations.', 'Fix them.')).toThrow('shrink-only');
  });

  it('rejects empty and invalid ledger counts', () => {
    for (const count of [0, -1, 1.5]) {
      expect(() => expectSiteAllowlistExact(new Map(), { 'lib/a.ts': { count, reason: 'invalid' } }, 'New violations.', 'Fix them.')).toThrow('positive integers');
    }
  });

  it('accepts exactly the recorded findings', () => {
    expectSiteAllowlistExact(new Map([['lib/a.ts', ['first']]]), ledger, 'New violations.', 'Fix them.');
  });
});
