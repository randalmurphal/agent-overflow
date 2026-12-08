// The Vitest projects' partition (vitest.config.ts): which files leave the
// shared `unit` worker and `browser` page, and the file lifecycles that
// keep app modules evaluated across a worker's or page's files.
import { describe, expect, it } from 'vitest';
import { expectFrozenIsolatedFiles, usesModuleGraphApi } from './config/moduleGraphApi';
import sharedWorker from './sharedWorker.ts?raw';
import sharedWorkerRunner from './sharedWorkerRunner.ts?raw';
import browserFiles from './browserFiles.ts?raw';
import setupBrowser from './setup.browser.ts?raw';

// Built, so this file's own source calls none of the API it names.
const call = (member: string, args = "'a'") => `vi.${member}(${args})`;

describe('the module-graph API scan', () => {
  it('finds a call of each member', () => {
    for (const source of ['mock', 'doMock', 'unmock', 'doUnmock'].map((member) => call(member)).concat(call('resetModules', ''))) {
      expect(usesModuleGraphApi(`import { vi } from 'vitest';\n${source};\n`), source).toBe(true);
    }
  });

  it('ignores a mention in a comment, but not a call after a URL', () => {
    expect(usesModuleGraphApi(`// The happy-dom suites all ${call('mock')}.\n`)).toBe(false);
    expect(usesModuleGraphApi(`/* ${call('resetModules', '')}\n */ const a = 1;\n`)).toBe(false);
    expect(usesModuleGraphApi(`const u = 'https://example.invalid'; ${call('mock')};\n`)).toBe(true);
  });
});

describe('the frozen isolated files', () => {
  it('accept the frozen list in any order and path separator', () => {
    expect(() => expectFrozenIsolatedFiles('unit', ['src\\b.test.ts', 'src/a.test.ts'], ['src/a.test.ts', 'src/b.test.ts'])).not.toThrow();
  });

  it('refuse a file that is not listed, and a listed file that no longer mocks', () => {
    expect(() => expectFrozenIsolatedFiles('unit', ['src/a.test.ts', 'src/new.test.ts'], ['src/a.test.ts'])).toThrow(/src\/new\.test\.ts calls vi\.mock/);
    expect(() => expectFrozenIsolatedFiles('browser', [], ['src/a.browser.test.ts'])).toThrow(/\(browser\):\n {2}src\/a\.browser\.test\.ts no longer calls/);
  });
});

describe('the shared file lifecycles', () => {
  it('never re-evaluate the modules between files', () => {
    for (const [file, source] of Object.entries({ sharedWorker, sharedWorkerRunner, browserFiles })) {
      expect(source, file).not.toMatch(/\bresetModules\b/);
    }
  });

  it('load the shipped fonts once for the browser page', () => {
    expect(setupBrowser).toMatch(/beforeAll\(shippedFontsLoaded\)/);
    expect(setupBrowser).not.toMatch(/SHIPPED_FONT_FACES/);
  });
});
