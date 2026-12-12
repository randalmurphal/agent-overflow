import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { existsSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { sep } from 'node:path';
import { CHROMIUM_LAUNCHER, E2E_SHARDS, codeqlEvents, codeqlLanguages, codeqlSkips, e2eShards, harnessTestPackages, jobs, launchesChromium, loadedBy, plan, skippedSpecs, suites, timingsFromLogs, toolingSpecs, validateShards, verdict, vitestCheckRuns, vitestChecks } from './ci-suites.mjs';
import { PROJECT_INPUTS, READERS, TRIGGERS } from '../frontend/scripts/vitest-changed.check.mjs';
import { vitestSlots } from './ci-cache.mjs';

const harness = harnessTestPackages('# packages\nE2E_TEST_PACKAGES := ./internal/frontendclient ./internal/store\n');
const run = paths => suites(paths, harness);
const none = { 'go-checks': false, 'go-lint': false, frontend: false, vitest: false, e2e: false, 'upgrade-lineage': false };

test('the run declaration names the harness test packages', () => {
  assert.deepEqual(harness, ['internal/frontendclient', 'internal/store']);
  assert.ok(harnessTestPackages().length > 0);
  assert.throws(() => harnessTestPackages('E2E_BROWSERS := x\n'), /no longer sets E2E_TEST_PACKAGES/);
  assert.throws(() => harnessTestPackages('E2E_TEST_PACKAGES := ./internal/...\n'), /no plain package directories/);
});

test('each change runs the suites that read it', () => {
  const cases = [
    [['docs/architecture/development.md', 'internal/app/AGENTS.md', 'frontend/CLAUDE.md', 'README.md'], none],
    [['e2e/playwright.config.ts'], { ...none, frontend: true, e2e: true }],
    [['e2e/package.json'], { ...none, frontend: true, e2e: true }],
    [['e2e/tests/pane-find.spec.ts', 'e2e/src/harness.ts'], { ...none, frontend: true, e2e: true }],
    [['e2e/tests/pane-find.spec.ts', 'docs/specs/x.md'], { ...none, frontend: true, e2e: true }],
    [['frontend/src/lib/components/chat/AGENTS.md', 'internal/app/CLAUDE.md'], none],
    [['e2e/tests/pane-find.spec.ts', 'e2e/scripts/android-smoke.sh'], { ...none, frontend: true, e2e: true }],
    [['frontend/src/lib/a.test.ts', 'frontend/src/lib/b.browser.test.ts', 'frontend/src/test/setup.ts', 'frontend/src/lib/c.manual.ts'],
      { ...none, frontend: true, vitest: true }],
    [['frontend/src/lib/stores/x.svelte.ts'], { ...none, 'go-checks': true, frontend: true, vitest: true, e2e: true }],
    [['frontend/bindings/agent-overflow/app.ts'], { ...none, 'go-checks': true, frontend: true, vitest: true, e2e: true }],
    [['internal/app/app_test.go'], { ...none, 'go-checks': true, 'go-lint': true }],
    [['internal/store/store_test.go'], { ...none, 'go-checks': true, 'go-lint': true, vitest: true, e2e: true, 'upgrade-lineage': true }],
    [['internal/frontendclient/client_test.go'], { ...none, 'go-checks': true, 'go-lint': true, vitest: true, e2e: true }],
    [['internal/frontendclient/sub/x_test.go'], { ...none, 'go-checks': true, 'go-lint': true }],
    [['internal/app/app.go'], { ...none, 'go-checks': true, 'go-lint': true, vitest: true, e2e: true }],
    [['go.sum'], { ...none, 'go-checks': true, 'go-lint': true, vitest: true, e2e: true }],
    [['e2e/tests/pane-find.spec.ts', 'internal/app/app.go'], { ...none, 'go-checks': true, 'go-lint': true, frontend: true, vitest: true, e2e: true }],
    [[], none],
  ];
  for (const [paths, want] of cases) assert.deepEqual(run(paths), want, paths.join(' '));
});

test('a path no class matches runs everything', () => {
  for (const path of ['Makefile', 'internal/app/testdata/agent_message_labels.json', 'internal/harness/scenario/library/x.json',
    // Playwright replays these captures; Go embeds the starter prompts.
    'internal/provider/wirecaptures/claude/cron_create_fire_20261010.ndjson', 'internal/workflow/starters/content/build-and-validate/implement.md',
    'scripts/perfprobe/probe', '.github/workflows/ci.yml', 'ci/Dockerfile', 'mobile/package.json', 'build/config.yml']) {
    const result = run(['docs/x.md', path]);
    assert.deepEqual({ ...result, 'upgrade-lineage': false },
      { 'go-checks': true, 'go-lint': true, frontend: true, vitest: true, e2e: true, 'upgrade-lineage': false }, path);
  }
});

test('the upgrade lineage check runs for the store, its corpus, the check and the version', () => {
  for (const path of ['internal/store/migrations.go', 'e2e/tests/upgrade-corpus-config.ts', 'scripts/release-upgrade-check.sh',
    'build/config.yml', 'frontend/package.json', 'internal/boot/update.go', 'internal/boot/update_apply.go', 'internal/supervise/events.go',
    'e2e/tests/update-launcher-helpers.ts']) {
    assert.equal(run([path])['upgrade-lineage'], true, path);
  }
  for (const path of ['internal/storex/x.go', 'e2e/tests/pane-find.spec.ts', 'frontend/package-lock.json', 'internal/boot/updatex/x.go', 'internal/boot/boot.go', 'main_update.go', 'main.go']) {
    assert.equal(run([path])['upgrade-lineage'], false, path);
  }
});

const stalled = 'e2e/tests/stalled-page-capture.spec.ts';
const recovery = 'e2e/tests/upgrade-corpus-recovery.spec.ts';
const coverage = 'e2e/tests/upgrade-corpus-coverage.spec.ts';
const shardPlan = 'e2e/tests/shard-plan.spec.ts';
const skipped = paths => skippedSpecs(paths, harness);

test('the tooling specs are the Playwright specs the table names', () => {
  for (const spec of Object.keys(toolingSpecs)) assert.ok(existsSync(new URL(`../${spec}`, import.meta.url)), `${spec} exists`);
});

test('a pull request skips a tooling spec only when no path it changes can change the spec', () => {
  const cases = [
    [['frontend/src/lib/stores/x.svelte.ts', 'frontend/src/lib/a.test.ts', 'frontend/package.json', 'docs/x.md'], [stalled, recovery, coverage, shardPlan]],
    // Another gate spec is in no spec's imports, which the shard plan
    // spec's unsharded listing checks.
    [['e2e/tests/pane-find.spec.ts', 'e2e/tests/compact-pane-find.spec.ts', 'frontend/src/lib/x.ts'], [stalled, recovery, coverage]],
    [['internal/app/app.go', 'internal/app/app_test.go', 'internal/store/store_test.go', 'cmd/ao-harness-e2e/main.go', 'go.sum'], [stalled, shardPlan]],
    [['internal/store/migrations.go', 'e2e/tests/pane-find.spec.ts'], [stalled]],
  ];
  for (const [paths, want] of cases) assert.deepEqual(skipped(paths).sort(), want.sort(), paths.join(' '));
});

test('each path that can change the stalled-page capture spec runs it', () => {
  for (const path of [stalled, 'e2e/package.json', 'e2e/pnpm-lock.yaml', 'e2e/src/page-stall.ts', 'e2e/src/harness.ts',
    'e2e/tests/base-test.ts', 'e2e/tests/fixtures.ts', 'e2e/tests/stalled-page/blocked-page.fixture.ts', 'e2e/tests/stalled-page/blocked-page.ts',
    'e2e/tests/stalled-page/playwright.config.ts', 'e2e/playwright.config.ts', 'e2e/test-files.ts', 'e2e/tests/x.manual.spec.ts',
    'build/test-inputs.mk', 'scripts/playwright-browsers.sh', 'ci/Dockerfile', 'Makefile']) {
    assert.ok(!skipped(['frontend/src/lib/x.ts', path]).includes(stalled), path);
  }
});

test('each path that can change the shard plan spec runs it', () => {
  for (const path of [shardPlan, 'e2e/tests/pane-find.spec.ts', 'e2e/tests/nested/x.spec.ts', 'e2e/shard-timings.json',
    'e2e/playwright.config.ts', 'e2e/test-files.ts', 'e2e/src/shard-filter.ts',
    'e2e/package.json', 'e2e/tests/base-test.ts', 'scripts/ci-suites.mjs', 'build/test-inputs.mk', 'Makefile']) {
    assert.ok(!skipped(['frontend/src/lib/x.ts', path]).includes(shardPlan), path);
  }
});

test('each path outside frontend/ and the other specs runs the upgrade-corpus specs', () => {
  for (const spec of [recovery, coverage]) {
    for (const path of [spec, 'internal/store/migrations.go', 'internal/app/app.go', 'internal/boot/update.go', 'internal/store/store_test.go', 'go.sum',
      'internal/harness/scenario/library/x.json', 'build/config.yml', 'e2e/tests/upgrade-corpus-config.ts', 'e2e/tests/update-launcher-helpers.ts',
      'e2e/tests/fixtures.ts', 'e2e/src/harness.ts', 'e2e/package.json', 'e2e/tests/upgrade-corpus.manual.spec.ts', 'Makefile']) {
      assert.ok(!skipped(['frontend/src/lib/x.ts', path]).includes(spec), `${spec}: ${path}`);
    }
  }
});

const timings = JSON.parse(readFileSync(new URL('../e2e/shard-timings.json', import.meta.url), 'utf8'));
const liveSpecs = readdirSync(new URL('../e2e/tests/', import.meta.url), { recursive: true })
  .filter(file => file.endsWith('.spec.ts') && !file.endsWith('.manual.spec.ts')).sort();
const shardSeconds = shards => shards.map(specs => specs.reduce((sum, spec) => sum + (timings[spec] ?? 0), 0));

test('the e2e shards split every gate spec but the skipped tooling specs into lists of about equal time', () => {
  for (const [event, paths, skips] of [['push', undefined, []], ['workflow_dispatch', undefined, []],
    ['pull_request', ['frontend/src/lib/x.ts'], [stalled, recovery, coverage, shardPlan]], ['pull_request', ['Makefile'], []]]) {
    const shards = e2eShards(event, paths, harness);
    assert.equal(shards.length, E2E_SHARDS, event);
    const want = liveSpecs.filter(spec => !skips.includes(`e2e/tests/${spec}`));
    assert.deepEqual(shards.flat().sort(), want, `${event} ${paths}: every spec in one shard`);
    for (const specs of shards) assert.deepEqual(specs, [...specs].sort(), 'each shard lists its files in order');
    const seconds = shardSeconds(shards);
    const mean = seconds.reduce((sum, value) => sum + value, 0) / seconds.length;
    assert.ok(Math.max(...seconds) <= 1.15 * mean, `${event} ${paths}: shard seconds ${seconds}`);
  }
});

test('the shard timings name the gate specs in seconds', () => {
  const names = Object.keys(timings);
  assert.deepEqual(names, [...names].sort(), 'sorted');
  for (const [spec, seconds] of Object.entries(timings)) assert.ok(Number.isInteger(seconds) && seconds > 0, `${spec}: ${seconds}`);
  // A spec added since the timings were taken counts as their median; a
  // run of `ci-suites.mjs timings` brings them up to date.
  const timed = liveSpecs.filter(spec => spec in timings);
  assert.ok(timed.length >= 0.8 * liveSpecs.length, `${timed.length} of ${liveSpecs.length} gate specs are timed`);
});

test('the longest spec file goes to the shard with the least time, and an untimed one counts as the median', () => {
  const specs = Array.from({ length: E2E_SHARDS + 2 }, (_, i) => `s${String(i).padStart(2, '0')}.spec.ts`);
  const weights = { 's00.spec.ts': 100, 's01.spec.ts': 90, 's02.spec.ts': 80, 's03.spec.ts': 70, 's04.spec.ts': 60, 's05.spec.ts': 50,
    's06.spec.ts': 40, 's07.spec.ts': 30, 's08.spec.ts': 20, 's09.spec.ts': 15, 's10.spec.ts': 5, 'gone.spec.ts': 1000 };
  // s11 counts as 50, the median of s00 to s10, after s05 by name. The ten
  // longest fill the shards; s09 joins the 20 seconds of s08, and s10 the
  // 30 of s07. A file the timings name that is gone takes no shard.
  assert.deepEqual(e2eShards('push', undefined, harness, specs, weights),
    [['s00.spec.ts'], ['s01.spec.ts'], ['s02.spec.ts'], ['s03.spec.ts'], ['s04.spec.ts'], ['s05.spec.ts'], ['s11.spec.ts'],
      ['s06.spec.ts'], ['s07.spec.ts', 's10.spec.ts'], ['s08.spec.ts', 's09.spec.ts']]);
  assert.throws(() => e2eShards('push', undefined, harness, specs.slice(0, E2E_SHARDS - 1), weights), new RegExp(`shard ${E2E_SHARDS} names no spec files`));
  assert.throws(() => e2eShards('push', undefined, harness, [...specs, 'a b.spec.ts'], weights), /not a spec file under e2e\/tests/);
});

test('a shard list is the shard count of non-empty lists of spec files, each in one list', () => {
  const good = Array.from({ length: E2E_SHARDS }, (_, i) => [`dir/s${i}.spec.ts`]);
  validateShards(good);
  for (const [shards, error] of [
    [good.slice(1), new RegExp(`not ${E2E_SHARDS} lists`)],
    [{}, new RegExp(`not ${E2E_SHARDS} lists`)],
    [[[], ...good.slice(1)], /shard 1 names no spec files/],
    [[['dir/s1.spec.ts'], ...good.slice(1)], /dir\/s1.spec.ts is in more than one e2e shard/],
    [[['../x.spec.ts'], ...good.slice(1)], /not a spec file/],
    [[['/abs/x.spec.ts'], ...good.slice(1)], /not a spec file/],
    [[['x.ts'], ...good.slice(1)], /not a spec file/],
    [[[7], ...good.slice(1)], /not a spec file/],
  ]) assert.throws(() => validateShards(shards), error, JSON.stringify(shards).slice(0, 60));
});

test('the shard command prints the files of one shard from the plan, and refuses anything else', () => {
  const cwd = new URL('..', import.meta.url);
  const shards = e2eShards('push', undefined, harness);
  const printed = execFileSync('node', ['scripts/ci-suites.mjs', 'plan', 'push'], { cwd, encoding: 'utf8' });
  assert.equal(/^e2e-shards=(.*)$/m.exec(printed)[1], JSON.stringify(shards));
  const shard = (index, SHARDS) => execFileSync('node', ['scripts/ci-suites.mjs', 'shard', index], { cwd, encoding: 'utf8', stdio: 'pipe', env: { ...process.env, SHARDS } });
  for (let index = 1; index <= E2E_SHARDS; index++) assert.equal(shard(String(index), JSON.stringify(shards)), `${shards[index - 1].join('\n')}\n`);
  const past = String(E2E_SHARDS + 1);
  for (const [index, SHARDS, error] of [['0', JSON.stringify(shards), /no e2e shard 0/], [past, JSON.stringify(shards), new RegExp(`no e2e shard ${past}`)],
    ['1.5', JSON.stringify(shards), /no e2e shard 1.5/], ['1', '', /SHARDS holds no e2e shards/], ['1', JSON.stringify(shards.slice(1)), new RegExp(`not ${E2E_SHARDS} lists`)]]) {
    assert.throws(() => shard(index, SHARDS), err => error.test(err.stderr), `${index} ${SHARDS.slice(0, 20)}`);
  }
});

test('the timings are each spec file\'s mean seconds per run, a shared flow\'s tests counted in the spec file that runs them', () => {
  const listing = { suites: [
    { file: 'a.spec.ts', specs: [{ file: 'a.spec.ts', line: 3, column: 1, title: 'one', tests: [{ projectName: 'desktop' }] }],
      suites: [{ title: 'group', specs: [{ file: 'a.spec.ts', line: 9, column: 3, title: 'two', tests: [{ projectName: 'desktop' }] }] }] },
    { file: 'b.spec.ts', specs: [{ file: 'b-flow.ts', line: 5, column: 5, title: 'flow', tests: [{ projectName: 'desktop' }] }] },
    { file: 'c.spec.ts', specs: [{ file: 'b-flow.ts', line: 5, column: 5, title: 'flow', tests: [{ projectName: 'desktop' }] }] },
    { file: 'compact-b.spec.ts', specs: [{ file: 'b-flow.ts', line: 5, column: 5, title: 'flow', tests: [{ projectName: 'compact' }, { projectName: 'mobile-webkit' }] }] },
    { file: 'quiet.spec.ts', specs: [{ file: 'quiet.spec.ts', line: 1, column: 1, title: 'never ran', tests: [{ projectName: 'desktop' }] }] },
    // The reporter appends a tag the title does not hold, and the listing
    // names it without its @.
    { file: 'tagged.spec.ts', specs: [{ file: 'tagged.spec.ts', line: 2, column: 1, title: 'lifecycle', tags: ['chromium-lifecycle'], tests: [{ projectName: 'compact' }] },
      { file: 'tagged.spec.ts', line: 8, column: 1, title: 'slow @slow', tags: ['slow', 'fast'], tests: [{ projectName: 'compact' }] }] },
  ] };
  const line = (project, test, duration) => `Job\tUNKNOWN STEP\t2026-12-08T12:56:12.9Z   ✓    2 [${project}] › tests/${test} (${duration})`;
  const first = [line('desktop', 'a.spec.ts:3:1 › one', '1.5s'), line('desktop', 'a.spec.ts:9:3 › group › two', '2m'),
    line('desktop', 'b-flow.ts:5:5 › flow', '10s'), line('desktop', 'b-flow.ts:5:5 › flow', '20s'),
    line('compact', 'b-flow.ts:5:5 › flow', '400ms'), line('mobile-webkit', 'b-flow.ts:5:5 › flow', '3.2s'),
    line('desktop', 'removed.spec.ts:1:1 › gone', '9s'), '  -    4 [desktop] › tests/a.spec.ts:3:1 › one',
    line('compact', 'tagged.spec.ts:2:1 › lifecycle @chromium-lifecycle', '13.4s'), line('compact', 'tagged.spec.ts:8:1 › slow @slow @fast', '7s')].join('\n');
  const second = [line('desktop', 'a.spec.ts:3:1 › one', '2.5s'), `  ✘   7 [desktop] › tests/a.spec.ts:9:3 › group › two (60s)\r`].join('\n');
  assert.deepEqual(timingsFromLogs(listing, [first, second]), {
    'a.spec.ts': 92, // 2 + 90
    'b.spec.ts': 15,
    'c.spec.ts': 15,
    'compact-b.spec.ts': 4, // 0.4 + 3.2
    'tagged.spec.ts': 20, // 13.4 + 7
  });
  assert.throws(() => timingsFromLogs(listing, ['no tests here']), /no test of the listing is in the logs/);
});

// Where each Vitest tooling check runs, and the package script a person
// runs it with.
const vitestCheckSteps = {
  'test-selection': { leg: 'unit', script: 'check:test-selection', file: 'frontend/scripts/vitest-changed.check.mjs' },
  'stall-watchdog': { leg: 'browser', script: 'check:stall-watchdog', file: 'frontend/scripts/check-stalled-page-watchdog.mjs' },
  'browser-files': { leg: 'browser', script: 'check:browser-files', file: 'frontend/scripts/check-browser-files.mjs' },
};
const checksRun = paths => vitestCheckRuns('pull_request', paths, harness);
const selects = (check, path) => checksRun(['frontend/src/lib/x.ts', path])[check];

test('the Vitest tooling checks are the ones the table names, and every run but a pull request runs them all', () => {
  assert.deepEqual(Object.keys(vitestChecks).sort(), Object.keys(vitestCheckSteps).sort());
  for (const event of ['push', 'workflow_dispatch']) {
    assert.deepEqual(vitestCheckRuns(event, undefined, harness), { 'test-selection': true, 'stall-watchdog': true, 'browser-files': true }, event);
  }
  const printed = execFileSync('node', ['scripts/ci-suites.mjs', 'plan', 'push'], { cwd: new URL('..', import.meta.url), encoding: 'utf8' });
  assert.match(printed, /^vitest-checks=\{"test-selection":true,"stall-watchdog":true,"browser-files":true\}$/m);
});

test('each path that can change the affected-test selection check runs it', () => {
  // The check's tables name its readers, the files they read, and the
  // inputs every file or every file of a project reads.
  const named = [...READERS.flatMap(({ changed, reader }) => [changed, reader]), ...PROJECT_INPUTS.map(({ changed }) => changed),
    ...TRIGGERS.filter(({ all }) => all).map(({ changed }) => changed)];
  assert.ok(named.includes('../internal/notify/testdata/gate_cases.json'));
  for (const path of [...named.map(path => path.startsWith('../') ? path.slice(3) : `frontend/${path}`),
    'frontend/scripts/vitest-changed.mjs', 'frontend/scripts/vitest-changed.check.mjs', 'frontend/tsconfig.json', 'frontend/tsconfig.node.json',
    'frontend/src/test/config/rawImportsPlugin.ts', 'frontend/scripts/bundleId.ts', 'frontend/src/test/stalledPageWatchdog.ts',
    'frontend/src/lib/markdown/parseBlockRetention.workload.ts', 'Makefile', 'build/test-inputs.mk', '.github/workflows/ci.yml']) {
    assert.equal(selects('test-selection', path), true, path);
  }
});

test('each path that can change the stalled-page watchdog check runs it', () => {
  for (const path of ['frontend/scripts/check-stalled-page-watchdog.mjs', 'frontend/src/test/stalledPageWatchdog.ts',
    'frontend/src/test/stalledPage/blocked-test.fixture.ts', 'frontend/src/test/stalledPage/vitest.config.ts', 'frontend/vitest.config.ts',
    'frontend/src/test/config/rawImportsPlugin.ts', 'frontend/scripts/bundleId.ts',
    'frontend/package.json', 'frontend/pnpm-lock.yaml', 'frontend/tsconfig.json', 'build/test-inputs.mk', 'scripts/playwright-browsers.sh',
    'ci/Dockerfile', '.github/actions/setup/action.yml']) {
    assert.equal(selects('stall-watchdog', path), true, path);
  }
});

test('each path that can change the browser file lifecycle check runs it', () => {
  for (const path of ['frontend/scripts/check-browser-files.mjs', 'frontend/src/test/browserFiles/leavesPage.fixture.ts',
    'frontend/src/test/browserFiles/vitest.config.ts', 'frontend/src/test/setup.browser.ts', 'frontend/src/test/browserFiles.ts',
    'frontend/src/test/browserFonts.ts', 'frontend/src/test/sharedWorker.ts', 'frontend/src/test/sharedGlobals.ts', 'frontend/vitest.config.ts',
    'frontend/package.json', 'frontend/pnpm-lock.yaml', 'scripts/playwright-browsers.sh']) {
    assert.equal(selects('browser-files', path), true, path);
  }
});

test('the files a config loads are its relative imports that are not type-only, followed through each file', () => {
  const files = {
    'a/config.ts': "import { x } from './plugins/x.ts';\nimport type { T } from '../lib/types.ts';\nimport {\n  y,\n} from '../scripts/y.ts';\nimport 'pkg';\nexport const load = () => import('./lazy.ts');\n",
    'a/plugins/x.ts': "import './side.ts';\nexport * from './again.ts';\nexport { z } from '../config.ts';\n",
    'a/plugins/side.ts': "import { gone } from './gone';\n",
    'a/plugins/again.ts': '',
    'scripts/y.ts': "import { type T, v } from '../lib/v.ts';\n",
    'lib/v.ts': '',
    'a/lazy.ts': '',
    'lib/types.ts': "import { never } from './never.ts';\n",
  };
  const read = path => {
    if (path in files) return files[path];
    throw Object.assign(new Error(path), { code: 'ENOENT' });
  };
  assert.deepEqual([...loadedBy('a/config.ts', read)].sort(), ['a/config.ts', 'a/lazy.ts', 'a/plugins/again.ts', 'a/plugins/gone',
    'a/plugins/side.ts', 'a/plugins/x.ts', 'lib/v.ts', 'scripts/y.ts']);
});

test('a missing .js import is followed to its TypeScript source', () => {
  const files = {
    'e/spec.ts': "import { a } from './flow.js';\n",
    'e/flow.ts': "import { b } from './launcher.js';\nimport { c } from './gone.js';\n",
    'e/launcher.ts': '',
  };
  const read = path => {
    if (path in files) return files[path];
    throw Object.assign(new Error(path), { code: 'ENOENT' });
  };
  assert.deepEqual([...loadedBy('e/spec.ts', read)].sort(), ['e/flow.js', 'e/flow.ts', 'e/gone.js', 'e/gone.ts', 'e/launcher.js', 'e/launcher.ts', 'e/spec.ts']);
});

test('a shard launches the regular Chromium build when a spec file loads the launcher, through any helper', () => {
  assert.equal(launchesChromium(['compact-browser-lock.spec.ts']), true);
  assert.equal(launchesChromium(['functional-flow.spec.ts']), false);
  const files = {
    'e2e/tests/a.spec.ts': "import { flow } from './a-flow.js';\n",
    'e2e/tests/a-flow.ts': "import { launchLifecycleBrowser } from './browser-lifecycle-helpers.js';\n",
    [CHROMIUM_LAUNCHER]: '',
    'e2e/tests/b.spec.ts': "import type { T } from './browser-lifecycle-helpers.js';\n",
  };
  const read = path => {
    if (path in files) return files[path];
    throw Object.assign(new Error(path), { code: 'ENOENT' });
  };
  assert.equal(launchesChromium(['b.spec.ts', 'a.spec.ts'], read), true);
  assert.equal(launchesChromium(['b.spec.ts'], read), false);
});

// The projects run the headless shell and WebKit, which the image carries.
// A module that starts another build (an executable path, a channel, a
// headed launch) is CHROMIUM_LAUNCHER, or a shard without the regular
// Chromium build fails on it. product-launch.spec.ts names the call only in
// a sample its scanner reads.
test('the Chromium launcher is the one suite module that starts a browser build the image does not carry', () => {
  const starts = /\bexecutablePath\(|\bchannel\s*:\s*['"`](chrome|chromium|msedge)|\bheadless\s*:\s*false/;
  const found = ['e2e/src', 'e2e/tests']
    .flatMap(dir => readdirSync(new URL(`../${dir}/`, import.meta.url), { recursive: true }).map(file => `${dir}/${file.split(sep).join('/')}`))
    .filter(path => /\.[cm]?[jt]s$/.test(path) && starts.test(readFileSync(new URL(`../${path}`, import.meta.url), 'utf8')))
    .sort();
  assert.deepEqual(found, [CHROMIUM_LAUNCHER, 'e2e/tests/product-launch.spec.ts']);
});

test('the chromium command prints whether one shard of the plan launches the regular Chromium build', () => {
  const cwd = new URL('..', import.meta.url);
  const shards = e2eShards('push', undefined, harness);
  const chromium = index => execFileSync('node', ['scripts/ci-suites.mjs', 'chromium', index], { cwd, encoding: 'utf8', stdio: 'pipe', env: { ...process.env, SHARDS: JSON.stringify(shards) } });
  const printed = shards.map((_, i) => chromium(String(i + 1)));
  assert.deepEqual(printed, shards.map(specs => `${specs.includes('compact-browser-lock.spec.ts')}\n`));
  assert.throws(() => chromium(String(E2E_SHARDS + 1)), err => new RegExp(`no e2e shard ${E2E_SHARDS + 1}`).test(err.stderr));
});

test('a pull request skips a Vitest tooling check when no path it changes can change the check', () => {
  const none = { 'test-selection': false, 'stall-watchdog': false, 'browser-files': false };
  for (const path of ['frontend/src/test/mocks/bindings-app.ts', 'frontend/src/test/helpers/nodeWorkload.ts', 'frontend/src/test/setup.ts',
    'frontend/vite.config.ts', 'frontend/src/lib/a.test.ts', 'internal/app/app.go', 'internal/stringsx/findfold.go']) {
    assert.deepEqual(checksRun(['frontend/src/lib/x.ts', path]), none, path);
  }
  assert.equal(selects('stall-watchdog', 'frontend/src/lib/markdown/parseBlockRetention.workload.ts'), false);
  assert.equal(selects('test-selection', 'frontend/src/test/stalledPage/quick.fixture.ts'), false);
  // A change the vitest job does not run for runs none of its checks.
  for (const paths of [['docs/x.md'], ['internal/app/app_test.go'], ['e2e/package.json']]) assert.deepEqual(checksRun(paths), none, paths.join(' '));
});

test('the vitest job runs each tooling check in its leg, as the plan says, with the package script the check names', () => {
  const found = ciJobs();
  assert.match(found.toolchain.outputs, /^      vitest-checks: \$\{\{ steps\.plan\.outputs\.vitest-checks \}\}$/m);
  const scripts = JSON.parse(readFileSync(new URL('../frontend/package.json', import.meta.url), 'utf8')).scripts;
  for (const [check, { leg, script, file }] of Object.entries(vitestCheckSteps)) {
    const steps = found.vitest.steps.filter(step => step.includes(`pnpm run ${script}`));
    assert.equal(steps.length, 1, `the vitest job runs ${script} once`);
    assert.match(steps[0], new RegExp(`^        if: matrix\\.project == '${leg}' && fromJSON\\(needs\\.toolchain\\.outputs\\.vitest-checks\\)\\['${check}'\\]$`, 'm'), check);
    assert.match(steps[0], new RegExp(`^        working-directory: frontend\\n        run: \\.\\./bin/ao-netns pnpm run ${script}$`, 'm'), check);
    assert.equal(scripts[script], `node scripts/${file.slice('frontend/scripts/'.length)}`, script);
  }
  for (const [id, job] of Object.entries(found)) {
    if (id !== 'vitest' && id !== 'toolchain') assert.doesNotMatch(job.steps.join('\n') + job.env, /vitest-checks/, id);
  }
});

const all = Object.fromEntries(Object.keys(jobs).map(job => [job, true]));

test('the plan names every job, from the event', () => {
  assert.deepEqual(plan('push', undefined, harness), { ...all, 'upgrade-lineage': false, 'dependency-review': false });
  assert.deepEqual(plan('workflow_dispatch', undefined, harness), { ...all, 'dependency-review': false, 'cache-cleanup': false });
  const docsOnly = plan('pull_request', ['docs/x.md'], harness);
  assert.deepEqual(Object.entries(docsOnly).filter(([, runs]) => runs).map(([job]) => job), ['go-test', 'dependency-review']);
  for (const path of ['frontend/src/lib/utils/scroll/ledger.ts', 'frontend/src/test/nativeScroll.ts', 'frontend/scripts/check-native-scroll.mjs']) {
    assert.equal(plan('pull_request', [path], harness)['build-macos'], true, path);
  }
  const store = plan('pull_request', ['internal/store/migrations.go'], harness);
  assert.equal(store['upgrade-lineage'], true);
  assert.equal(store['harness-build'], true);
  assert.throws(() => plan('pull_request', undefined, harness), /needs its changed paths/);
  assert.throws(() => plan('schedule', undefined, harness), /no plan for event schedule/);
});

test('the verdict holds each job to the plan', () => {
  const selected = plan('pull_request', ['docs/x.md'], harness);
  const needs = { toolchain: { result: 'success' } };
  for (const [job, runs] of Object.entries(selected)) needs[job] = { result: runs ? 'success' : 'skipped' };
  assert.deepEqual(verdict(JSON.stringify(selected), needs), []);
  // A selected job that was skipped, by a typo in its if or a missing
  // output, fails the run, as a failed one does.
  assert.deepEqual(verdict(JSON.stringify(selected), { ...needs, 'go-test': { result: 'skipped' } }),
    ['go-test: skipped, the plan selected it']);
  assert.deepEqual(verdict(JSON.stringify(selected), { ...needs, e2e: { result: 'success' } }), ['e2e: success, the plan excluded it']);
  assert.match(verdict(JSON.stringify({ ...selected, e2e: 'yes' }), needs)[0], /not true or false/);
  assert.match(verdict('', needs)[0], /no valid plan/);
  assert.match(verdict(JSON.stringify(selected), { ...needs, toolchain: { result: 'failure' } })[0], /toolchain: failure/);
  const { vitest: _, ...withoutVitest } = needs;
  assert.deepEqual(verdict(JSON.stringify(selected), withoutVitest), ["vitest: missing from the result job's needs, the plan excluded it"]);
});

// workflowJobs reads a workflow's jobs: each one's id, needs, if, env,
// permissions and steps, by the indentation ci.yml keeps.
function workflowJobs(file) {
  const text = readFileSync(new URL(`../.github/workflows/${file}`, import.meta.url), 'utf8');
  const body = text.slice(text.indexOf('\njobs:\n'));
  const found = {};
  for (const block of body.split(/\n(?=  [a-z0-9-]+:\n)/).slice(1)) {
    const id = /^  ([a-z0-9-]+):/.exec(block)[1];
    const needs = /\n    needs: (\[[^\]]*\]|[a-z0-9-]+)\n/.exec(block)?.[1] ?? '';
    const section = name => new RegExp(`\\n    ${name}:\\n((?:      .*\\n|\\s*\\n)*)`).exec(block + '\n')?.[1] ?? '';
    found[id] = {
      name: /\n    name: (.*)\n/.exec(block)?.[1] ?? '',
      needs: needs.replace(/[[\]\s]/g, '').split(',').filter(Boolean),
      if: /\n    if: (.*)\n/.exec(block)?.[1] ?? '',
      env: section('env'),
      permissions: section('permissions'),
      outputs: section('outputs'),
      strategy: section('strategy'),
      steps: section('steps').split(/\n(?=      - )/).filter(step => step.trim()),
    };
  }
  return found;
}
const ciJobs = () => workflowJobs('ci.yml');

test('every job ci.yml runs follows its own key of the plan, and the result job needs them all', () => {
  const found = ciJobs();
  const decided = Object.keys(found).filter(id => id !== 'toolchain' && id !== 'ci-result').sort();
  assert.deepEqual(decided, Object.keys(jobs).sort());
  for (const id of decided) {
    assert.ok(found[id].needs.includes('toolchain'), `${id} needs toolchain`);
    assert.ok(found[id].if.includes(`fromJSON(needs.toolchain.outputs.plan || '{}')['${id}']`), `${id}: if: ${found[id].if}`);
  }
  assert.deepEqual(found['ci-result'].needs.sort(), ['toolchain', ...decided].sort());
  // It runs whatever the others did, and it is the verdict that fails it.
  assert.equal(found['ci-result'].if, 'always()');
  assert.ok(found['ci-result'].steps.some(step => /run: node scripts\/ci-suites\.mjs verdict\n/.test(step + '\n')), 'ci-result runs the verdict');
});

test('every Playwright shard runs the spec files the plan gives it, and only those', () => {
  const found = ciJobs();
  assert.match(found.toolchain.outputs, /^      e2e-shards: \$\{\{ steps\.plan\.outputs\.e2e-shards \}\}$/m);
  assert.equal(found.e2e.name, `Playwright harness suite (shard \${{ matrix.shard }} of ${E2E_SHARDS})`);
  const matrix = /^        shard: \[(.*)\]$/m.exec(found.e2e.strategy);
  assert.deepEqual(matrix?.[1].split(',').map(Number), Array.from({ length: E2E_SHARDS }, (_, i) => i + 1));
  const runs = found.e2e.steps.filter(launches);
  assert.equal(runs.length, 1);
  // The regular Chromium build is installed before the run, and only on a
  // shard whose spec files launch it.
  const installs = found.e2e.steps.map((step, i) => (/e2e-browsers|playwright-browsers/.test(step) ? i : -1)).filter(i => i >= 0);
  assert.equal(installs.length, 1);
  assert.match(found.e2e.steps[installs[0]], /\n          launches=\$\(node scripts\/ci-suites\.mjs chromium \$\{\{ matrix\.shard \}\}\)\n          if \[\[ "\$launches" == true \]\]; then make e2e-browsers; fi\n/);
  assert.match(found.e2e.steps[installs[0]], /^          SHARDS: \$\{\{ needs\.toolchain\.outputs\.e2e-shards \}\}$/m);
  assert.ok(installs[0] < found.e2e.steps.indexOf(runs[0]), 'the shard installs the build before it runs');
  // The plan reaches the step through its environment, never the script's
  // text, and the launcher runs only the files of the shard file.
  assert.match(runs[0], /\n        run: \|\n          node scripts\/ci-suites\.mjs shard \$\{\{ matrix\.shard \}\} > "\$RUNNER_TEMP\/e2e-shard\.txt"\n          AO_E2E_SHARD_FILE="\$RUNNER_TEMP\/e2e-shard\.txt" bin\/ao-harness-e2e\n/);
  assert.match(runs[0], /^          SHARDS: \$\{\{ needs\.toolchain\.outputs\.e2e-shards \}\}$/m);
  for (const [id, job] of Object.entries(found)) {
    const text = job.steps.join('\n') + job.env;
    assert.doesNotMatch(text, /--shard|grep-invert/, id);
    if (id !== 'e2e' && id !== 'toolchain') assert.doesNotMatch(text, /e2e-shards|AO_E2E_SHARD_FILE/, id);
  }
});

// launches names a step that starts the Playwright launcher, directly or
// through the script that does.
const launches = step => /bin\/ao-harness-e2e(?! --typecheck)|release-upgrade-check\.sh|make e2e(?!-browsers)/.test(step);

// runsArtifact is whether a job downloads the harness build's artifact.
const runsArtifact = job => job.steps.some(step => step.includes('uses: actions/download-artifact') && step.includes('name: harness-bin'));

test('a job that runs the harness build unpacks it first and runs it once', () => {
  const found = ciJobs();
  const runners = Object.keys(found).filter(id => runsArtifact(found[id]));
  assert.deepEqual(runners.sort(), ['e2e', 'upgrade-lineage']);
  for (const id of runners) {
    assert.ok(found[id].needs.includes('harness-build'), `${id} needs harness-build`);
    const unpack = found[id].steps.findIndex(step => step.includes('tar --zstd -xf'));
    const runs = found[id].steps.map((step, i) => launches(step) ? i : -1).filter(i => i >= 0);
    assert.ok(unpack >= 0, `${id} unpacks the harness build`);
    assert.equal(runs.length, 1, `${id} runs the launcher once: ${runs}`);
    assert.ok(runs[0] > unpack, `${id} runs the launcher at step ${runs[0]}, before the unpack at ${unpack}`);
  }
});

test('make e2e-browsers installs and runs nothing; the run targets run their own specs', () => {
  const dry = target => execFileSync('make', ['-s', '-n', target], { cwd: new URL('..', import.meta.url), encoding: 'utf8' });
  assert.doesNotMatch(dry('e2e-browsers'), /ao-harness-e2e/);
  const launch = target => dry(target).split('\n').filter(line => line.startsWith('bin/ao-harness-e2e'));
  const mobile = launch('e2e-mobile-browser');
  assert.equal(mobile.length, 1);
  assert.match(mobile[0], /tests\/compact-browser-lock\.spec\.ts$/);
  const full = launch('e2e');
  assert.equal(full.length, 1);
  assert.doesNotMatch(full[0], /\.spec\.ts/);
  // A local run has no change to select from: it runs every spec.
  assert.doesNotMatch(full[0], /--shard|AO_E2E_SHARD_FILE/);
});

test('only the jobs that run the typechecked artifact skip the typecheck, and the build checks before it packs', () => {
  const found = ciJobs();
  for (const [id, job] of Object.entries(found)) {
    const named = /AO_E2E_TYPECHECKED/.test(job.env) || job.steps.some(step => step.includes('AO_E2E_TYPECHECKED'));
    if (named) {
      assert.ok(job.needs.includes('harness-build') && runsArtifact(job), `${id} sets AO_E2E_TYPECHECKED without running the harness build's artifact`);
      assert.match(job.env, /^      AO_E2E_TYPECHECKED: "1"$/m, `${id} sets it at job level`);
    } else {
      assert.ok(!runsArtifact(job), `${id} runs the artifact and typechecks again`);
    }
  }
  const steps = found['harness-build'].steps;
  const check = steps.findIndex(step => step.includes('bin/ao-harness-e2e --typecheck'));
  const pack = steps.findIndex(step => step.includes('tar --zstd -cf'));
  assert.ok(check >= 0 && pack > check, `harness-build typechecks at step ${check} and packs at ${pack}`);
});

test('no job a pull request can run holds actions: write', () => {
  const writers = [];
  for (const file of readdirSync(new URL('../.github/workflows/', import.meta.url)).filter(name => name.endsWith('.yml'))) {
    for (const [id, job] of Object.entries(workflowJobs(file))) {
      if (/actions: write/.test(job.permissions)) writers.push(`${file}:${id}`);
    }
  }
  assert.deepEqual(writers, ['ci.yml:cache-cleanup']);
  assert.equal(plan('pull_request', ['Makefile'], harness)['cache-cleanup'], false);
});

test('each Vitest project job restores its own Vitest caches, and a push cuts and saves them', () => {
  const found = ciJobs();
  const projects = [...found.vitest.strategy.matchAll(/^          - project: (\S+)$/gm)].map(match => match[1]);
  assert.deepEqual(projects, vitestSlots);
  const setups = Object.entries(found).flatMap(([id, job]) => job.steps.filter(step => step.includes('uses: ./.github/actions/setup')).map(step => [id, step]));
  const passing = setups.filter(([, step]) => /^          vitest: /m.test(step));
  assert.deepEqual(passing.map(([id]) => id), ['vitest']);
  assert.match(passing[0][1], /^          vitest: \$\{\{ matrix\.project \}\}$/m);
  assert.equal(found.vitest.steps.at(-1).trim(), '- uses: ./.github/actions/cache-save');
  assert.ok(found['cache-cleanup'].needs.includes('vitest'), 'cache-cleanup runs after the jobs that save');

  const action = name => readFileSync(new URL(`../.github/actions/${name}/action.yml`, import.meta.url), 'utf8').split(/\n(?=    - )/);
  const step = (steps, name) => {
    const i = steps.findIndex(text => text.includes(`name: ${name}\n`));
    assert.ok(i >= 0, name);
    return [i, steps[i]];
  };
  const setup = action('setup');
  const [named, naming] = step(setup, 'Name the caches');
  assert.match(naming, /flags\+=\(--vitest "\$VITEST"\)/);
  const [restored, restore] = step(setup, 'Restore the Vitest caches');
  for (const field of ['path: ${{ env.AO_CACHE_VITEST_PATH }}', 'key: ${{ env.AO_CACHE_VITEST_KEY }}', 'restore-keys: ${{ env.AO_CACHE_VITEST_RESTORE }}']) assert.ok(restore.includes(field), field);
  const [aged, age] = step(setup, 'Age the restored Vitest module cache');
  assert.match(age, /if: env\.AO_CACHE_VITEST_KEY != '' && github\.event_name == 'push'/);
  assert.match(age, /node scripts\/ci-vitest-cache\.mjs backdate "\$RUNNER_TEMP\/vitest-cache-state\.json"/);
  const [installed] = step(setup, 'Install frontend dependencies');
  assert.ok(named < restored && restored < aged && aged < installed, 'named, restored, then aged before the install');

  const save = action('cache-save');
  const [cut, pruning] = step(save, 'Cut the Vitest module cache to what this job read');
  const [saved, saving] = step(save, 'Save the Vitest caches');
  assert.ok(cut < saved);
  assert.match(pruning, /node scripts\/ci-vitest-cache\.mjs prune "\$RUNNER_TEMP\/vitest-cache-state\.json"/);
  for (const text of [pruning, saving]) assert.match(text, /if: github\.event_name == 'push' && env\.AO_CACHE_VITEST_KEY != ''/);
  for (const field of ['path: ${{ env.AO_CACHE_VITEST_PATH }}', 'key: ${{ env.AO_CACHE_VITEST_KEY }}']) assert.ok(saving.includes(field), field);
});

// The whole-tree gates run on every run of their job: a change selects the
// job, and the gate's finding need not be in the change.
const wholeTreeGates = { frontend: ['make frontend-deadcode', 'make frontend-lint'], 'go-lint': ['make go-lint'] };

test('each whole-tree gate is a step of its job with no condition of its own', () => {
  const found = ciJobs();
  for (const [id, targets] of Object.entries(wholeTreeGates)) {
    for (const target of targets) {
      const steps = found[id].steps.filter(step => new RegExp(`^\\s*(- )?run: ${target}$`, 'm').test(step));
      assert.equal(steps.length, 1, `${id} runs ${target} once`);
      assert.doesNotMatch(steps[0], /^\s*(- )?if:/m, `${id} runs ${target} on a condition`);
    }
  }
});

// The lint job compiles the root package against a one-file stand-in for
// frontend/dist, written before the lint, instead of building the bundle.
test('the lint job stands in for the embedded bundle instead of building it', () => {
  const steps = ciJobs()['go-lint'].steps;
  const setup = steps.findIndex(step => step.includes('uses: ./.github/actions/setup'));
  const stub = steps.findIndex(step => step.includes('frontend/dist/index.html'));
  const lint = steps.findIndex(step => /^\s*(- )?run: make go-lint$/m.test(step));
  assert.ok(setup >= 0 && stub > setup && lint > stub, `setup ${setup}, stand-in ${stub}, lint ${lint}`);
  assert.doesNotMatch(steps[setup], /frontend-dist|frontend-deps|node:/);
  assert.ok(!steps.some(step => /GO_LINT_FLAGS|new-from/.test(step)), 'CI lints the whole tree');
});

test('a pull request analyzes the CodeQL languages its paths can reach; a push and the schedule analyze every one', () => {
  const both = ['go', 'javascript-typescript'];
  assert.deepEqual(Object.keys(codeqlSkips), both);
  for (const event of ['push', 'schedule']) assert.deepEqual(codeqlLanguages(event, undefined, harness), both, event);
  const cases = [
    [['docs/architecture/development.md', 'internal/app/AGENTS.md', 'README.md'], []],
    [['e2e/tests/pane-find.spec.ts', 'e2e/src/harness.ts', 'e2e/package.json'], []],
    [['frontend/src/lib/x.svelte', 'frontend/src/lib/x.test.ts', 'frontend/package.json', 'docs/x.md'], ['javascript-typescript']],
    [['frontend/src/test/setup.ts', 'e2e/tests/x.spec.ts'], ['javascript-typescript']],
    [['internal/app/app.go', 'internal/app/app_test.go', 'internal/store/store_test.go', 'go.mod', 'go.sum', 'docs/x.md'], ['go']],
    [['main.go', 'e2e/tests/x.spec.ts'], ['go']],
    [['internal/app/app.go', 'frontend/src/lib/x.ts'], both],
    // A path no class decides reaches both: the workflow, the setup
    // action, scripts, the Makefile, testdata, assets, a new kind of file.
    ...['.github/workflows/codeql.yml', '.github/actions/setup/action.yml', 'scripts/ci-suites.mjs', 'Makefile',
      'internal/harness/scenario/library/x.json', 'internal/theme/assets/x.css', 'mobile/src/x.ts', 'x.unknown'].map(path => [[path], both]),
  ];
  for (const [paths, want] of cases) assert.deepEqual(codeqlLanguages('pull_request', paths, harness), want, paths.join(' '));
  assert.throws(() => codeqlLanguages('pull_request', undefined, harness), /needs its changed paths/);
  assert.throws(() => codeqlLanguages('workflow_dispatch', undefined, harness), /no CodeQL plan for event workflow_dispatch/);
});

test('the codeql command prints the languages a run analyzes', () => {
  const cwd = new URL('..', import.meta.url);
  const codeql = (...args) => execFileSync('node', ['scripts/ci-suites.mjs', 'codeql', ...args], { cwd, encoding: 'utf8', stdio: 'pipe' });
  assert.equal(codeql('push'), 'languages=["go","javascript-typescript"]\n');
  const dir = mkdtempSync(join(tmpdir(), 'ci-suites-'));
  try {
    const paths = join(dir, 'paths');
    writeFileSync(paths, 'frontend/src/lib/x.ts\ndocs/x.md\n');
    assert.equal(codeql('pull_request', paths), 'languages=["javascript-typescript"]\n');
    writeFileSync(paths, 'docs/x.md\n');
    assert.equal(codeql('pull_request', paths), 'languages=[]\n');
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  assert.throws(() => codeql('pull_request'), err => /needs its changed paths/.test(err.stderr));
});

test('codeql.yml analyzes the languages the plan names, and a skipped language runs no job', () => {
  const text = readFileSync(new URL('../.github/workflows/codeql.yml', import.meta.url), 'utf8');
  const on = /\non:\n((?:  .*\n)+)/.exec(text)[1];
  assert.deepEqual([...on.matchAll(/^  ([a-z_]+):/gm)].map(match => match[1]).sort(), [...codeqlEvents].sort());
  const found = workflowJobs('codeql.yml');
  assert.deepEqual(Object.keys(found).sort(), ['analyze', 'languages']);
  assert.match(found.languages.outputs, /^      languages: \$\{\{ steps\.plan\.outputs\.languages \}\}$/m);
  const plans = found.languages.steps.filter(step => step.includes('scripts/ci-suites.mjs codeql'));
  assert.equal(plans.length, 1);
  assert.match(plans[0], /id: plan\n/);
  assert.match(plans[0], /scripts\/ci-change\.sh "\$RUNNER_TEMP\/change"\n\s+paths=\("\$RUNNER_TEMP\/change\/paths"\)/);
  assert.match(plans[0], /node scripts\/ci-suites\.mjs codeql "\$GITHUB_EVENT_NAME" "\$\{paths\[@\]\}" \| tee -a "\$GITHUB_OUTPUT"/);
  // An empty list skips the job before its matrix expands.
  assert.deepEqual(found.analyze.needs, ['languages']);
  assert.equal(found.analyze.if, "needs.languages.outputs.languages != '[]'");
  assert.match(found.analyze.strategy, /^      matrix:\n        language: \$\{\{ fromJSON\(needs\.languages\.outputs\.languages\) \}\}\n$/m);
  assert.doesNotMatch(found.analyze.strategy, /include:/, 'the plan alone names the languages');
  // javascript-typescript skips e2e paths because its config ignores them.
  assert.match(text, /\n            paths-ignore:\n(?:              - .*\n)*              - e2e\n/);
  // The Go build embeds a one-file stand-in for frontend/dist instead of
  // building the bundle, written before the traced build.
  const steps = found.analyze.steps;
  const setup = steps.findIndex(step => step.includes('uses: ./.github/actions/setup'));
  const stub = steps.findIndex(step => step.includes('frontend/dist/index.html'));
  const build = steps.findIndex(step => step.includes('name: Build for the Go extractor'));
  assert.ok(setup >= 0 && stub > setup && build > stub, `setup ${setup}, stand-in ${stub}, build ${build}`);
  assert.doesNotMatch(steps[setup], /frontend-dist|frontend-deps/);
  for (const index of [setup, stub, build]) assert.match(steps[index], /if: matrix\.language == 'go'\n/);
  assert.match(text, /build-mode: \$\{\{ matrix\.language == 'go' && 'manual' \|\| 'none' \}\}/);
});
