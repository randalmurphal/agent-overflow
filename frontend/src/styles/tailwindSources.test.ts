// Pins which files Tailwind scans for class candidates when it builds the
// shipped stylesheet. A class named only by a test, a test helper or an
// operator driver would otherwise be emitted into the render-blocking
// index.css (app.css `@source not`).
import appCss from '../app.css?raw';
import { createRequire } from 'node:module';
import path from 'node:path';
import { compile } from '@tailwindcss/node';
import { expect, it } from 'vitest';

const srcDir = path.resolve(import.meta.dirname, '..');
const frontendDir = path.dirname(srcDir);

// The scanner the Vite plugin runs, resolved from the plugin so the two stay
// the same version.
type Source = { base: string; pattern: string; negated: boolean };
const { Scanner } = createRequire(import.meta.resolve('@tailwindcss/vite'))('@tailwindcss/oxide') as {
  Scanner: new (options: { sources: Source[] }) => { scan(): string[]; readonly files: string[] };
};

const TEST_ONLY = /(?:\.(?:test|spec)\.[tj]s|\.manual\.ts)$/;

it('scans the app sources and no test, test helper or manual driver', async () => {
  const compiler = await compile(appCss, { base: srcDir, from: path.join(srcDir, 'app.css'), onDependency: () => {} });
  // As @tailwindcss/vite builds it: the project root, then app.css's @source rules.
  const scanner = new Scanner({ sources: [{ base: frontendDir, pattern: '**/*', negated: false }, ...compiler.sources] });
  scanner.scan();
  const files = scanner.files.map((file) => path.relative(srcDir, file).split(path.sep).join('/'));
  expect(files).toContain('App.svelte');
  expect(files).toContain('lib/components/chat/MessageTimeline.svelte');
  expect(files.filter((file) => TEST_ONLY.test(file) || file.startsWith('test/'))).toEqual([]);
});
