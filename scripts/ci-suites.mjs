// Plans a CI run: which of ci.yml's jobs it runs and which languages
// codeql.yml analyzes, from the event and, for a pull request, the paths
// it changes, and afterwards whether the run passed. These rules live only
// here; docs/architecture/development.md points at this file.
//
//   node scripts/ci-suites.mjs plan EVENT [PATHS_FILE]
//       (the toolchain job) prints plan=JSON for GITHUB_OUTPUT: every job
//       of ci.yml but toolchain and ci-result, each true or false;
//       vitest-checks=JSON: each check of the Vitest tooling (vitestChecks
//       below), true or false, which a step of the vitest job reads; and
//       e2e-shards=JSON: the spec files each runner of the e2e job runs,
//       less the tooling specs the change cannot reach (e2eShards below). A pull request needs PATHS_FILE; a push or a
//       manual run runs every suite, every spec and every check.
//   node scripts/ci-suites.mjs codeql EVENT [PATHS_FILE]   (the languages
//       job of codeql.yml) prints languages=JSON, the languages the run
//       analyzes (codeqlLanguages below). A pull request needs PATHS_FILE.
//   node scripts/ci-suites.mjs shard N   (each runner of the e2e job, with
//       the plan's e2e-shards in SHARDS) prints the spec files of shard N,
//       one per line, for AO_E2E_SHARD_FILE (e2e/src/shard-filter.ts).
//   node scripts/ci-suites.mjs chromium N   (each runner of the e2e job,
//       with SHARDS) prints true when a spec file of shard N starts the
//       regular Chromium build (launchesChromium below), else false.
//   node scripts/ci-suites.mjs timings LISTING LOG...   writes
//       e2e/shard-timings.json from the logs of a green run's e2e shards
//       (`gh run view --job ID --log`) and LISTING, the output of
//       `pnpm exec playwright test --list --reporter=json` in e2e/ on the
//       commit that run tested.
//   node scripts/ci-suites.mjs verdict   (the CI result job, with PLAN and
//       NEEDS in the environment) fails unless every job the plan selected
//       succeeded and every job it excluded was skipped.
//
// Each job's `if` reads its own key of the plan, and the verdict holds each
// job to it, so a job the plan selected cannot pass the run by being
// skipped; scripts/ci-suites.test.mjs holds ci.yml to that shape.
//
// The Go test shards always run: the Go test cache decides which packages
// a change reaches, through the files each test reads. A change to the
// Playwright suite runs all of it: Playwright's --only-changed misses a
// spec that reaches a changed helper through another helper
// (review-diff-reading.spec.ts through review-diff-reading-flow.ts to
// review-comment-actions-flow.ts). The exceptions are the checks of the
// suites' own tooling (toolingSpecs and vitestChecks below), which a change
// skips when none of its paths can change their result.
//
// Every path falls in the first class that matches it, and a suite runs
// when the change holds a path of a class it reads. A path no class
// matches runs every suite. Each class lists only what a suite provably
// does not read, so a new kind of file costs time, never coverage.
import { readdirSync, readFileSync, writeFileSync } from 'node:fs';
import { dirname, join, posix, resolve, sep } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { PROJECT_INPUTS, READERS, TRIGGERS } from '../frontend/scripts/vitest-changed.check.mjs';

const root = join(dirname(fileURLToPath(import.meta.url)), '..');

// harnessTestPackages are the packages whose test binaries the Playwright
// suite runs (E2E_TEST_PACKAGES in build/test-inputs.mk), whose test files
// are therefore Playwright inputs.
export function harnessTestPackages(declaration = readFileSync(join(root, 'build/test-inputs.mk'), 'utf8')) {
  const line = /^E2E_TEST_PACKAGES :=(.*)$/m.exec(declaration);
  if (!line) throw new Error('build/test-inputs.mk no longer sets E2E_TEST_PACKAGES');
  const packages = line[1].trim().split(/\s+/).filter(Boolean).map(pkg => pkg.replace(/^\.\//, ''));
  if (packages.length === 0 || packages.some(pkg => !/^[\w./-]+$/.test(pkg) || pkg.includes('...'))) {
    throw new Error(`E2E_TEST_PACKAGES names no plain package directories: ${line[1].trim()}`);
  }
  return packages;
}

// classify names a path's class. Searched before each class was added,
// over every suite's sources for what they read outside their own
// directory: no Go package embeds, and no Vitest, Playwright or lint source
// reads, a Markdown file under docs/ or a guide file; Vitest and
// Playwright read no _test.go file but those of
// the harness test packages; svelte-check and the bundle read nothing
// outside frontend/. Vitest and Playwright read testdata under internal/
// and cmd/, which falls through to "other". Markdown elsewhere is no prose
// class: Go embeds some (internal/workflow/starters/content, assets/).
export function classify(path, harnessPackages) {
  const base = path.slice(path.lastIndexOf('/') + 1);
  // The prose class, and the only one: Markdown under docs/ and the guide
  // files. No suite reads anything under docs/.
  if ((path.startsWith('docs/') && path.endsWith('.md')) || base === 'AGENTS.md' || base === 'CLAUDE.md' || path === 'README.md') return 'docs';
  if (path.startsWith('e2e/')) return 'e2e';
  if (path.startsWith('frontend/')) {
    if (/^frontend\/src\/(test\/|.+\.(test|spec)\.[tj]s$|.+\.manual\.ts$)/.test(path)) return 'frontend-test';
    return 'frontend';
  }
  if (path.endsWith('_test.go')) {
    return harnessPackages.includes(dirname(path)) ? 'go' : 'go-test';
  }
  if (path.endsWith('.go') || path === 'go.mod' || path === 'go.sum') return 'go';
  return 'other';
}

// reads lists the classes each suite reads.
const reads = {
  'go-checks': ['go', 'go-test', 'frontend'],
  'go-lint': ['go', 'go-test'],
  // knip reads the Playwright suite's imports of frontend source.
  frontend: ['frontend', 'frontend-test', 'e2e'],
  vitest: ['frontend', 'frontend-test', 'go'],
  e2e: ['frontend', 'go', 'e2e'],
};

// upgradeLineage matches what the upgrade lineage check can break on: the
// store; the launcher's update commands the check migrates through
// (internal/boot/update*.go, __update-snapshot and __update-trial-run) and the
// reports they write (internal/supervise); the check, its corpus and its
// update driver (e2e/tests/update-launcher-helpers.ts); and the version
// bump.
const upgradeLineage = /^(internal\/store\/|internal\/supervise\/|internal\/boot\/update[^/]*\.go$|e2e\/tests\/upgrade-corpus|e2e\/tests\/update-launcher-helpers\.ts$|scripts\/release-upgrade-check\.sh$|build\/config\.yml$|frontend\/package\.json$)/;

export function suites(paths, harnessPackages) {
  const classes = new Set(paths.map(path => classify(path, harnessPackages)));
  const runs = suite => classes.has('other') || reads[suite].some(name => classes.has(name));
  return {
    'go-checks': runs('go-checks'),
    'go-lint': runs('go-lint'),
    frontend: runs('frontend'),
    vitest: runs('vitest'),
    e2e: runs('e2e'),
    'upgrade-lineage': paths.some(path => upgradeLineage.test(path)),
  };
}

// toolingSpecs names each Playwright spec that tests the suite's own
// tooling rather than the app, with the classes of path that cannot change
// its result. A pull request whose every path is in those classes leaves
// the spec out of every shard; any other path, a new kind of file
// included, runs it. Class gate-spec is another gate spec, which cannot
// reach a tooling spec: Playwright refuses a test file that imports another
// test file of the run. A shard runs only its own files, so only the
// unsharded listing of shard-plan.spec.ts applies that refusal across
// shards and to the skipped specs, and a gate spec runs it. A manual spec
// is no test file of the gate run, so it is not exempt.
export const toolingSpecs = {
  // A nested Playwright run, spawned with node, of tests/stalled-page/
  // against a synthetic page server: it boots no backend and opens no app
  // page. It reads e2e/ (the fixtures, src/page-stall.ts, Playwright's
  // version in e2e/package.json and the lockfile) and the browsers, which
  // are in class other.
  'e2e/tests/stalled-page-capture.spec.ts': ['docs', 'frontend', 'frontend-test', 'go', 'go-test', 'gate-spec'],
  // They take no page: the store, the update commands, the mock scenarios
  // and their e2e helpers decide them.
  'e2e/tests/upgrade-corpus-recovery.spec.ts': ['docs', 'frontend', 'frontend-test', 'gate-spec'],
  'e2e/tests/upgrade-corpus-coverage.spec.ts': ['docs', 'frontend', 'frontend-test', 'gate-spec'],
  // Nested Playwright listings that start nothing: the suite's files and
  // config (e2e/), and this planner and its timings. Every gate spec is
  // one of its files.
  'e2e/tests/shard-plan.spec.ts': ['docs', 'frontend', 'frontend-test', 'go', 'go-test'],
};

const gateSpec = path => /^e2e\/tests\/.+\.spec\.ts$/.test(path) && !path.endsWith('.manual.spec.ts');

// skippedSpecs lists the tooling specs a pull request with these paths
// cannot change.
export function skippedSpecs(paths, harnessPackages) {
  return Object.entries(toolingSpecs)
    .filter(([spec, classes]) => paths.every(path => path !== spec && classes.includes(gateSpec(path) ? 'gate-spec' : classify(path, harnessPackages))))
    .map(([spec]) => spec);
}

// E2E_SHARDS is the number of runners the e2e job of ci.yml splits the
// Playwright suite across, its matrix. Ten brings the slowest shard level
// with the longest Go test shard, which bounds a pull request's run, while
// a run's peak stays under 20 concurrent Linux jobs.
export const E2E_SHARDS = 10;
const TIMINGS = 'e2e/shard-timings.json';
// A spec file a shard names: a path under e2e/tests/, no `..` and no spaces.
const SHARD_SPEC = /^[\w-]+(\.[\w-]+)*(\/[\w-]+(\.[\w-]+)*)*\.spec\.ts$/;

// gateSpecs lists the gate's spec files, relative to e2e/tests/.
function gateSpecs() {
  return readdirSync(join(root, 'e2e/tests'), { recursive: true })
    .map(file => `e2e/tests/${file.split(sep).join('/')}`)
    .filter(gateSpec)
    .map(path => path.slice('e2e/tests/'.length))
    .sort();
}

// e2eShards splits the gate's spec files, less the tooling specs a pull
// request skips, into E2E_SHARDS lists of about equal time, by the seconds
// each file took in a recent run (e2e/shard-timings.json). Each file runs
// whole on one runner: its tests share the worker's backend in order. A
// file the timings do not name counts as the median of the files they do.
// Longest first, each file goes to the shard with the least time so far.
export function e2eShards(event, paths, harnessPackages, specs = gateSpecs(),
  timings = JSON.parse(readFileSync(join(root, TIMINGS), 'utf8'))) {
  const skipped = new Set(event === 'pull_request' ? skippedSpecs(paths, harnessPackages) : []);
  const planned = specs.filter(spec => !skipped.has(`e2e/tests/${spec}`));
  const timed = planned.filter(spec => spec in timings).map(spec => timings[spec]).sort((a, b) => a - b);
  const median = timed.length > 0 ? timed[Math.floor(timed.length / 2)] : 1;
  const files = planned.map(spec => ({ spec, seconds: timings[spec] ?? median }))
    .sort((a, b) => b.seconds - a.seconds || (a.spec < b.spec ? -1 : 1));
  const shards = Array.from({ length: E2E_SHARDS }, () => ({ seconds: 0, specs: [] }));
  for (const { spec, seconds } of files) {
    const lightest = shards.reduce((least, shard) => (shard.seconds < least.seconds ? shard : least));
    lightest.seconds += seconds;
    lightest.specs.push(spec);
  }
  const result = shards.map(shard => shard.specs.sort());
  validateShards(result);
  return result;
}

// CHROMIUM_LAUNCHER is the one module of the suite that starts the regular
// Chromium build (`chromium` in E2E_BROWSERS); the projects run the headless
// shell and WebKit, which the image carries. launchesChromium is whether
// spec files of e2e/tests/ load it, so a shard installs that build only when
// it runs one (ci.yml). scripts/ci-suites.test.mjs fails for another module
// that starts a browser build the image does not carry.
export const CHROMIUM_LAUNCHER = 'e2e/tests/browser-lifecycle-helpers.ts';
export function launchesChromium(specs, read) {
  return specs.some(spec => loadedBy(`e2e/tests/${spec}`, read).has(CHROMIUM_LAUNCHER));
}

// validateShards fails unless shards is E2E_SHARDS non-empty lists of spec
// files under e2e/tests/, each file in one list only.
export function validateShards(shards) {
  if (!Array.isArray(shards) || shards.length !== E2E_SHARDS) throw new Error(`the e2e shards are not ${E2E_SHARDS} lists: ${JSON.stringify(shards)?.slice(0, 200)}`);
  const seen = new Set();
  for (const [index, specs] of shards.entries()) {
    if (!Array.isArray(specs) || specs.length === 0) throw new Error(`e2e shard ${index + 1} names no spec files`);
    for (const spec of specs) {
      if (typeof spec !== 'string' || !SHARD_SPEC.test(spec)) throw new Error(`e2e shard ${index + 1} names ${JSON.stringify(spec)}, not a spec file under e2e/tests/`);
      if (seen.has(spec)) throw new Error(`${spec} is in more than one e2e shard`);
      seen.add(spec);
    }
  }
}

// timingsFromLogs reads the seconds each spec file took from the logs of
// a run's e2e shards: the list reporter's line for each test, `[project] ›
// tests/<file>:<line>:<column> › <titles> <tags> (<duration>)`. The file
// there is where the test is declared, which for a shared flow is the flow,
// so the listing (`playwright test --list --reporter=json` over the same
// tree) names the spec file that runs each test. A test that ran in several
// logs, or that several spec files run, counts its mean time in each file.
export function timingsFromLogs(listing, texts) {
  const owners = new Map();
  const visit = (suite, spec, titles) => {
    for (const child of suite.specs ?? []) {
      for (const run of child.tests) {
        const title = `${run.projectName} › ${child.file}:${child.line}:${child.column} › ${[...titles, child.title].join(' › ')}`;
        // The reporter appends each tag the line does not already hold.
        const tags = (child.tags ?? []).map(tag => `@${tag}`).filter(tag => !title.includes(tag));
        const key = [title, ...tags].join(' ');
        owners.set(key, [...(owners.get(key) ?? []), spec]);
      }
    }
    for (const child of suite.suites ?? []) visit(child, spec, [...titles, child.title]);
  };
  for (const file of listing.suites) visit(file, file.file, []);
  const runs = new Map();
  const unit = { ms: 0.001, s: 1, m: 60 };
  for (const text of texts) {
    for (const [, project, test, amount, scale] of text.matchAll(/[✓✘] +\d+ \[([\w-]+)\] › tests\/(.+) \((\d+(?:\.\d+)?)(ms|s|m)\)\r?$/gm)) {
      const key = `${project} › ${test}`;
      runs.set(key, [...(runs.get(key) ?? []), Number(amount) * unit[scale]]);
    }
  }
  const seconds = {};
  for (const [key, durations] of runs) {
    const mean = durations.reduce((sum, value) => sum + value, 0) / durations.length;
    for (const spec of owners.get(key) ?? []) seconds[spec] = (seconds[spec] ?? 0) + mean;
  }
  const specs = Object.keys(seconds).sort();
  if (specs.length === 0) throw new Error('no test of the listing is in the logs');
  return Object.fromEntries(specs.map(spec => [spec, Math.max(1, Math.round(seconds[spec]))]));
}

// vitestChecks names each check of the Vitest tooling that the vitest job
// runs as a step, with the paths that can change its result. A pull
// request runs a check when it runs the vitest job and changes one of
// those paths, or a path no class matches; a push or a manual run runs
// every check.
const fromFrontend = path => posix.normalize(`frontend/${path}`);
const selectionInputs = new Set([
  ...READERS.flatMap(({ changed, reader, via = [] }) => [changed, reader, ...via]),
  ...PROJECT_INPUTS.map(({ changed }) => changed),
  ...TRIGGERS.filter(({ all }) => all).map(({ changed }) => changed),
].map(fromFrontend));
// loadedBy is entry and every file Node loads with it: the relative
// imports that are not type-only, followed from the tree the plan runs in.
// A specifier that names no file is listed and not followed; the check that
// loads it reports it. A missing .js file is followed to its .ts source.
export function loadedBy(entry, read = path => readFileSync(join(root, path), 'utf8'), loaded = new Set()) {
  if (loaded.has(entry)) return loaded;
  loaded.add(entry);
  let source;
  try {
    source = read(entry);
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
    // A TypeScript source imports another by the name it compiles to.
    return entry.endsWith('.js') ? loadedBy(`${entry.slice(0, -3)}.ts`, read, loaded) : loaded;
  }
  const imports = /^(?:import\s+(?!type\b)|export\s*(?:\*|\{))[^'";]*?\bfrom\s*['"](\.[^'"]+)['"]|^import\s*['"](\.[^'"]+)['"]|\bimport\(\s*['"](\.[^'"]+)['"]/gm;
  for (const [, from, bare, dynamic] of source.matchAll(imports)) {
    loadedBy(posix.join(posix.dirname(entry), from ?? bare ?? dynamic), read, loaded);
  }
  return loaded;
}

// Both checks load frontend/vitest.config.ts: the config and what it
// imports, the Vitest and Playwright versions, and the TypeScript config.
const vitestConfigModules = loadedBy('frontend/vitest.config.ts');
const vitestConfig = path => vitestConfigModules.has(path) || /^frontend\/(package\.json$|pnpm-lock\.yaml$|tsconfig[^/]*\.json$)/.test(path);
export const vitestChecks = {
  // frontend/scripts/vitest-changed.check.mjs: the config, the selector and
  // the check, and the files its tables name, each reader's bridge to the
  // file it reads included (`via`). It does not select a frontend file that
  // starts importing a file the check expects to select no test
  // (../package.json, ../e2e/package.json).
  'test-selection': path => vitestConfig(path) || selectionInputs.has(path) ||
    /^frontend\/scripts\/vitest-changed(\.check)?\.mjs$/.test(path),
  // frontend/scripts/check-stalled-page-watchdog.mjs: the config, the
  // check, and its fixtures and child config. The browsers come from paths
  // no class matches.
  'stall-watchdog': path => vitestConfig(path) ||
    /^frontend\/(scripts\/check-stalled-page-watchdog\.mjs$|src\/test\/stalledPage\/)/.test(path),
  // frontend/scripts/check-browser-files.mjs: the config, the check, its
  // fixtures and child config, and the browser project's file lifecycle.
  'browser-files': path => vitestConfig(path) ||
    /^frontend\/(scripts\/check-browser-files\.mjs$|src\/test\/browserFiles\/|src\/test\/(setup\.browser|browserFiles|browserFonts|sharedWorker|sharedGlobals|resetRegistry)\.ts$)/.test(path),
};

export function vitestCheckRuns(event, paths, harnessPackages) {
  const pullRequest = event === 'pull_request';
  const runsVitest = !pullRequest || suites(paths, harnessPackages).vitest;
  return Object.fromEntries(Object.entries(vitestChecks).map(([check, reads]) => [check,
    runsVitest && (!pullRequest || paths.some(path => classify(path, harnessPackages) === 'other' || reads(path)))]));
}

export const everything = { 'go-checks': true, 'go-lint': true, frontend: true, vitest: true, e2e: true, 'upgrade-lineage': true };

// jobs maps each job of ci.yml the plan decides, but toolchain and
// ci-result, to whether a run of event with these suites runs it.
export const jobs = {
  'go-checks': (suite) => suite['go-checks'],
  // Only WKWebView exposes the native scroll layers to the spring check.
  'build-macos': (suite, event, paths) => suite['go-lint'] || paths.some(path =>
    path.startsWith('frontend/src/lib/utils/scroll/') ||
    path === 'frontend/src/test/nativeScroll.ts' || path === 'frontend/scripts/check-native-scroll.mjs'),
  'go-lint': (suite) => suite['go-lint'],
  frontend: (suite) => suite.frontend,
  'go-test': () => true,
  vitest: (suite) => suite.vitest,
  'harness-build': (suite, event) => suite.e2e || (suite['upgrade-lineage'] && event !== 'push'),
  e2e: (suite) => suite.e2e,
  // A push to main does not repeat the lineage check its pull request ran.
  'upgrade-lineage': (suite, event) => suite['upgrade-lineage'] && event !== 'push',
  'dependency-review': (suite, event) => event === 'pull_request',
  'cache-cleanup': (suite, event) => event === 'push',
};

const events = ['pull_request', 'push', 'workflow_dispatch'];

export function plan(event, paths, harnessPackages) {
  if (!events.includes(event)) throw new Error(`no plan for event ${event}; ci.yml runs on ${events.join(', ')}`);
  if (event === 'pull_request' && paths === undefined) throw new Error('a pull request plan needs its changed paths');
  const suite = event === 'pull_request' ? suites(paths, harnessPackages) : everything;
  const result = Object.fromEntries(Object.entries(jobs).map(([job, runs]) => [job, runs(suite, event, paths)]));
  validatePlan(result);
  return result;
}

// validatePlan fails unless plan names exactly the jobs, each true or false.
export function validatePlan(plan) {
  const keys = Object.keys(plan ?? {}).sort();
  const want = Object.keys(jobs).sort();
  if (keys.join() !== want.join()) throw new Error(`the plan names ${keys.join(', ') || 'no jobs'}, want ${want.join(', ')}`);
  for (const [job, value] of Object.entries(plan)) {
    if (typeof value !== 'boolean') throw new Error(`the plan's ${job} is ${JSON.stringify(value)}, not true or false`);
  }
}

// verdict answers what is wrong with a run, one line per job, or nothing:
// toolchain succeeded, every job the plan selected succeeded and every job
// it excluded was skipped.
export function verdict(planText, needs) {
  if (needs.toolchain?.result !== 'success') return [`toolchain: ${needs.toolchain?.result ?? 'missing'}; there is no plan to hold the run to`];
  let selected;
  try {
    selected = JSON.parse(planText);
    validatePlan(selected);
  } catch (error) {
    return [`the toolchain job published no valid plan: ${error.message}`];
  }
  const problems = [];
  for (const [job, runs] of Object.entries(selected)) {
    const result = needs[job]?.result ?? 'missing from the result job\'s needs';
    const want = runs ? 'success' : 'skipped';
    if (result !== want) problems.push(`${job}: ${result}, the plan ${runs ? 'selected it' : 'excluded it'}`);
  }
  for (const job of Object.keys(needs)) {
    if (job !== 'toolchain' && !(job in selected)) problems.push(`${job}: the result job needs it but the plan does not decide it`);
  }
  return problems;
}

// codeqlSkips names, for each language codeql.yml analyzes, the classes of
// path its analysis cannot read: Go analyzes the Go code its build
// compiles; javascript-typescript extracts the source outside the config's
// paths-ignore, which holds e2e. A pull request whose every path is in a
// language's classes skips that language; any other path, a new kind of
// file included, analyzes it. A push and the weekly schedule analyze every
// language, so the default branch's alerts stay complete.
export const codeqlSkips = {
  go: ['docs', 'e2e', 'frontend', 'frontend-test'],
  'javascript-typescript': ['docs', 'e2e', 'go', 'go-test'],
};
export const codeqlEvents = ['pull_request', 'push', 'schedule'];

export function codeqlLanguages(event, paths, harnessPackages) {
  if (!codeqlEvents.includes(event)) throw new Error(`no CodeQL plan for event ${event}; codeql.yml runs on ${codeqlEvents.join(', ')}`);
  if (event !== 'pull_request') return Object.keys(codeqlSkips);
  if (paths === undefined) throw new Error('a pull request plan needs its changed paths');
  return Object.entries(codeqlSkips)
    .filter(([, skips]) => paths.some(path => !skips.includes(classify(path, harnessPackages))))
    .map(([language]) => language);
}

// shardSpecs is the spec files of shard N of the plan in SHARDS.
function shardSpecs(arg) {
  const index = Number(arg);
  if (!Number.isInteger(index) || index < 1 || index > E2E_SHARDS) throw new Error(`no e2e shard ${arg}; there are ${E2E_SHARDS}`);
  let shards;
  try {
    shards = JSON.parse(process.env.SHARDS ?? '');
  } catch (error) {
    throw new Error(`SHARDS holds no e2e shards: ${error.message}`);
  }
  validateShards(shards);
  return shards[index - 1];
}

function main([command, ...args]) {
  if (command === 'plan' && (args.length === 1 || args.length === 2)) {
    const [event, pathsFile] = args;
    const paths = pathsFile === undefined ? undefined : readFileSync(pathsFile, 'utf8').split('\n').filter(Boolean);
    const harness = harnessTestPackages();
    console.log(`plan=${JSON.stringify(plan(event, paths, harness))}`);
    console.log(`vitest-checks=${JSON.stringify(vitestCheckRuns(event, paths, harness))}`);
    console.log(`e2e-shards=${JSON.stringify(e2eShards(event, paths, harness))}`);
    return;
  }
  if (command === 'codeql' && (args.length === 1 || args.length === 2)) {
    const [event, pathsFile] = args;
    const paths = pathsFile === undefined ? undefined : readFileSync(pathsFile, 'utf8').split('\n').filter(Boolean);
    console.log(`languages=${JSON.stringify(codeqlLanguages(event, paths, harnessTestPackages()))}`);
    return;
  }
  if (command === 'shard' && args.length === 1) {
    console.log(shardSpecs(args[0]).join('\n'));
    return;
  }
  if (command === 'chromium' && args.length === 1) {
    console.log(launchesChromium(shardSpecs(args[0])));
    return;
  }
  if (command === 'timings' && args.length >= 2) {
    const [listing, ...logs] = args;
    const timings = timingsFromLogs(JSON.parse(readFileSync(listing, 'utf8')), logs.map(log => readFileSync(log, 'utf8')));
    writeFileSync(join(root, TIMINGS), `${JSON.stringify(timings, null, 2)}\n`);
    return;
  }
  if (command === 'verdict' && args.length === 0) {
    const needs = JSON.parse(process.env.NEEDS ?? '{}');
    for (const [job, { result }] of Object.entries(needs)) console.log(`${job}: ${result}`);
    const problems = verdict(process.env.PLAN ?? '', needs);
    if (problems.length > 0) throw new Error(problems.join('; '));
    return;
  }
  throw new Error('usage: ci-suites.mjs plan EVENT [PATHS_FILE] | codeql EVENT [PATHS_FILE] | shard N | chromium N | timings LISTING LOG... | verdict');
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  try {
    main(process.argv.slice(2));
  } catch (error) {
    console.error(`::error title=CI plan::${error.message}`);
    process.exitCode = 1;
  }
}
