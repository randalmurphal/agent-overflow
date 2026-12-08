// The CI shards against the files and tests Playwright itself runs. The
// toolchain job splits the gate's spec files across runners
// (scripts/ci-suites.mjs, e2eShards) and each runner names its share in
// AO_E2E_SHARD_FILE (src/shard-filter.ts). This lists the suite with nested
// `playwright test --list` runs: unsharded, the files are exactly the
// plan's; given every file of the plan, every test of each file is kept in
// each of its projects, shared *-flow.ts tests and the mobile-webkit
// project's files included; given one shard, only its files run; and a
// shard file that names nothing, or a file that is not there, or a
// --shard on top of a shard file, fails the run.
import { execFile } from 'node:child_process';
import { writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import path from 'node:path';
import { promisify } from 'node:util';
import { expect, test } from './base-test.js';

const run = promisify(execFile);
const E2E = path.resolve(import.meta.dirname, '..');
const ROOT = path.resolve(E2E, '..');

interface ListedSpec {
  tests: Array<{ projectName: string }>;
}
interface ListedSuite {
  file: string;
  specs?: ListedSpec[];
  suites?: ListedSuite[];
}

/** Tests per `project file`, for each spec file of the run. */
function counts(suites: ListedSuite[]): Map<string, number> {
  const found = new Map<string, number>();
  const visit = (suite: ListedSuite, file: string) => {
    for (const spec of suite.specs ?? []) {
      for (const { projectName } of spec.tests) {
        const key = `${projectName} ${file}`;
        found.set(key, (found.get(key) ?? 0) + 1);
      }
    }
    for (const child of suite.suites ?? []) visit(child, file);
  };
  for (const suite of suites) visit(suite, suite.file);
  return found;
}

/** Lists the suite in a nested run, sharded by `shardFile` when it is set. */
async function list(shardFile?: string, args: string[] = []): Promise<{ files: string[]; counts: Map<string, number> }> {
  const cli = createRequire(import.meta.url).resolve('@playwright/test/cli');
  // The parent run's worker identity and its own shard must not reach the
  // nested runner.
  const env = Object.fromEntries(
    Object.entries(process.env).filter(
      ([key]) => !key.startsWith('TEST_') && !key.startsWith('PW_') && key !== 'AO_E2E_SHARD_FILE',
    ),
  );
  const { stdout } = await run(process.execPath, [cli, 'test', '--list', '--reporter=json', ...args], {
    cwd: E2E,
    env: { ...env, FORCE_COLOR: '0', ...(shardFile ? { AO_E2E_SHARD_FILE: shardFile } : {}) },
    maxBuffer: 64 * 1024 * 1024,
  });
  const report = JSON.parse(stdout) as { suites: ListedSuite[]; errors: unknown[] };
  expect(report.errors).toEqual([]);
  return { files: report.suites.map((suite) => suite.file).sort(), counts: counts(report.suites) };
}

/** The plan's shards for a push, which runs every spec. */
async function pushShards(): Promise<string[][]> {
  const { stdout } = await run(process.execPath, ['scripts/ci-suites.mjs', 'plan', 'push'], { cwd: ROOT });
  const line = /^e2e-shards=(.*)$/m.exec(stdout);
  expect(line, stdout).not.toBeNull();
  return JSON.parse(line![1]!) as string[][];
}

test('the shards run every test of the suite, each file on one runner', async () => {
  test.setTimeout(120_000);
  const shardFile = (name: string) => test.info().outputPath(name);
  const shards = await pushShards();
  const one = shards[0]!;
  await writeFile(shardFile('all'), shards.flat().join('\n'));
  await writeFile(shardFile('one'), one.join('\n'));
  const [whole, all, first] = await Promise.all([list(), list(shardFile('all')), list(shardFile('one'))]);

  // Every file Playwright runs is in the plan, once.
  expect(shards.flat().sort()).toEqual(whole.files);
  // A shard file keeps every test of the files it names in every project,
  // and drops the files it does not name.
  expect(all.counts).toEqual(whole.counts);
  expect(first.files).toEqual([...one].sort());
  expect(first.counts).toEqual(new Map([...whole.counts].filter(([key]) => one.includes(key.slice(key.indexOf(' ') + 1)))));
  // The cases the filter must get right: a shared flow's tests, which a
  // flow file declares, and a file that runs in two projects.
  const projects = (file: string) => [...all.counts.keys()].filter((key) => key.endsWith(` ${file}`)).sort();
  expect(projects('compact-review-diff-reading.spec.ts')).toEqual(['compact compact-review-diff-reading.spec.ts']);
  expect(projects('compact-browser-lock.spec.ts')).toEqual([
    'compact compact-browser-lock.spec.ts',
    'mobile-webkit compact-browser-lock.spec.ts',
  ]);
});

test('a shard file that names no spec, or one that is not there, or a --shard of it, fails the run', async () => {
  for (const [name, content, error, args] of [
    ['empty', '\n', /names no spec files/, []],
    ['missing', 'pane-find.spec.ts\nno-such.spec.ts\n', /names no-such\.spec\.ts, which is not in/, []],
    ['outside', '../outside.spec.ts\n', /not a spec file under/, []],
    ['sharded', 'pane-find.spec.ts\n', /--shard would split again/, ['--shard=1/2']],
    ['sharded-apart', 'pane-find.spec.ts\n', /--shard would split again/, ['--shard', '1/2']],
  ] as const) {
    const file = test.info().outputPath(name);
    await writeFile(file, content);
    const failure = await list(file, [...args]).then(
      () => null,
      (err: { stderr?: string; stdout?: string }) => `${err.stdout}${err.stderr}`,
    );
    expect(failure, name).toMatch(error);
  }
});
