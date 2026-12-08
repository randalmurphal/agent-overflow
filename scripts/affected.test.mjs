import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, unlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { AffectedError, TREECHECK, changedPaths, describe, findReaders, goPackages, parseGoList, plan, runSteps } from './affected.mjs';
import { harnessTestPackages, suites, vitestCheckRuns, vitestChecks } from './ci-suites.mjs';

// The temporary repositories read no user or system git configuration.
process.env.GIT_CONFIG_GLOBAL = '/dev/null';
process.env.GIT_CONFIG_NOSYSTEM = '1';

const root = fileURLToPath(new URL('..', import.meta.url));
const source = readFileSync(new URL('./affected.mjs', import.meta.url), 'utf8');
const makefile = readFileSync(join(root, 'Makefile'), 'utf8');
const harness = harnessTestPackages('E2E_TEST_PACKAGES := ./internal/frontendclient ./internal/store\n');

// The fixture graph: store is imported by app, testutil and cmd/tool; app
// by the root package; testutil only by tests; ui's tests import app, and
// uiuser imports ui.
const graph = new Map(Object.entries({
  '.': { imports: ['internal/app'], testImports: [] },
  'internal/app': { imports: ['internal/store'], testImports: ['internal/testutil'] },
  'internal/store': { imports: [], testImports: ['internal/testutil'] },
  'internal/testutil': { imports: ['internal/store'], testImports: [] },
  'internal/ui': { imports: [], testImports: ['internal/app'] },
  'internal/uiuser': { imports: ['internal/ui'], testImports: [] },
  'cmd/tool': { imports: ['internal/store'], testImports: [] },
  // A package under a root other than cmd/ and internal/.
  'tools/gen': { imports: [], testImports: [] },
  [TREECHECK]: { imports: [], testImports: [] },
}).map(([dir, { imports, testImports }]) => [dir, { imports: new Set(imports), testImports: new Set(testImports) }]));

const select = (paths, readers = []) => goPackages({ paths, graph, readers, harnessPackages: harness });
const fixturePlan = (paths, { readers = [], distBuilt = true } = {}) => plan({
  paths, mergeBase: 'abc123', harnessPackages: harness,
  listGraph: () => graph, listReaders: () => readers, distBuilt: () => distBuilt,
});
const goals = steps => steps.map(({ goal }) => goal);

function git(cwd, ...args) {
  return execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.com', '-c', 'commit.gpgsign=false', ...args],
    { cwd, encoding: 'utf8' });
}

function tempRepo(t) {
  const temp = mkdtempSync(join(tmpdir(), 'ao-affected-'));
  t.after(() => rmSync(temp, { recursive: true, force: true }));
  const repo = join(temp, 'work tree');
  mkdirSync(repo);
  git(repo, 'init', '-q', '-b', 'main');
  return { temp, repo };
}

function write(repo, path, text = `${path}\n`) {
  mkdirSync(dirname(join(repo, path)), { recursive: true });
  writeFileSync(join(repo, path), text);
}

test('the frontend and Vitest steps are ci-suites rule for every class', () => {
  const samples = {
    docs: 'docs/x.md', e2e: 'e2e/tests/a.spec.ts', frontend: 'frontend/src/lib/a.ts', 'frontend-test': 'frontend/src/lib/a.test.ts',
    go: 'internal/store/store.go', 'go-test': 'internal/app/app_test.go', other: 'Makefile',
  };
  for (const [kind, path] of Object.entries(samples)) {
    const want = suites([path], harness);
    const steps = goals(fixturePlan([path]));
    for (const goal of ['frontend-lint', 'frontend-deadcode', 'svelte-check', 'frontend-build']) {
      assert.equal(steps.includes(goal), want.frontend, `${kind} ${path} ${goal}`);
    }
    for (const goal of ['vitest-unit', 'vitest-browser']) assert.equal(steps.includes(goal), want.vitest, `${kind} ${path} ${goal}`);
  }
  for (const path of [...Object.values(samples), 'frontend/vitest.config.ts', 'frontend/scripts/vitest-changed.check.mjs',
    'frontend/scripts/check-stalled-page-watchdog.mjs', 'frontend/src/test/stalledPage/x.ts', 'frontend/scripts/check-browser-files.mjs']) {
    const want = vitestCheckRuns('pull_request', [path], harness);
    const steps = goals(fixturePlan([path]));
    for (const check of Object.keys(vitestChecks)) assert.equal(steps.includes(`vitest-${check}`), want[check], `${path} ${check}`);
  }
  assert.ok(goals(fixturePlan(['frontend/scripts/check-stalled-page-watchdog.mjs'])).includes('vitest-stall-watchdog'));
  assert.ok(goals(fixturePlan(['frontend/scripts/vitest-changed.check.mjs'])).includes('vitest-test-selection'));
  assert.ok(goals(fixturePlan(['frontend/scripts/check-browser-files.mjs'])).includes('vitest-browser-files'));
});

test('script-tests runs for the paths the scripts read', () => {
  for (const path of ['Makefile', 'scripts/ci-suites.mjs', 'build/test-inputs.mk', '.github/workflows/ci.yml',
    'frontend/vitest.config.ts', 'frontend/scripts/vitest-changed.mjs', 'e2e/tests/stalled-page-capture.spec.ts',
    // The e2e shard plan reads the spec files and their timings.
    'e2e/shard-timings.json', 'e2e/tests/shard-plan.spec.ts', 'e2e/tests/pane-find.spec.ts']) {
    assert.ok(goals(fixturePlan([path])).includes('script-tests'), path);
  }
  for (const path of ['internal/app/testdata/x.json', 'tools/gen/testdata/x.json', 'frontend/src/lib/a.ts', 'e2e/tests/pane-find-helpers.ts', 'internal/app/app.go']) {
    assert.ok(!goals(fixturePlan([path])).includes('script-tests'), path);
  }
});

test('Go selection follows imports, test imports and owners', () => {
  const pkgs = (...dirs) => ({ all: false, packages: dirs });
  // A source change reaches its importers and the packages whose tests
  // import them, not the importers of those test importers.
  assert.deepEqual(select(['internal/store/store.go']),
    pkgs('.', './cmd/tool', './internal/app', './internal/store', './internal/testutil', `./${TREECHECK}`, './internal/ui'));
  // A test fixture package reaches the tests that import it, not their
  // packages' importers.
  assert.deepEqual(select(['internal/testutil/fixture.go']),
    pkgs('./internal/app', './internal/store', './internal/testutil', `./${TREECHECK}`));
  assert.deepEqual(select(['internal/store/store_test.go']), pkgs('./internal/store', `./${TREECHECK}`));
  // testdata belongs to its package's tests; a non-Go path runs no treecheck.
  assert.deepEqual(select(['internal/app/testdata/deep/x.json']), pkgs('./internal/app'));
  // A file in a directory that is no package belongs to the nearest package.
  assert.deepEqual(select(['internal/store/schema/v1.sql']),
    pkgs('.', './cmd/tool', './internal/app', './internal/store', './internal/testutil', './internal/ui'));
  assert.deepEqual(select(['main.go']), pkgs('.', `./${TREECHECK}`));
  assert.deepEqual(select(['build/config.yml', 'frontend/src/lib/a.ts', 'internal/AGENTS.md']), pkgs());
  assert.deepEqual(select(['frontend/src/lib/a.ts'], ['internal/app/mirror_test.go', 'e2e/x_test.go']), pkgs('./internal/app'));
  assert.deepEqual(select(['go.sum', 'internal/app/app.go']), { all: true, packages: [] });
  // The owner is whatever package go list lists, under any root.
  assert.deepEqual(select(['tools/gen/testdata/x.json']), pkgs('./tools/gen'));
  assert.deepEqual(select(['e2e/helpers/x.go', 'scripts/x/testdata/y.json']), pkgs(`./${TREECHECK}`));
});

test('deleting the last file of a package selects the packages that still import it', () => {
  // internal/gone had one file, now deleted: go list lists its importers,
  // with the import, but not the package.
  const deletedGraph = new Map([
    ['.', { imports: new Set(['internal/client']), testImports: new Set() }],
    ['internal/client', { imports: new Set(['internal/gone']), testImports: new Set() }],
    ['internal/fixtures', { imports: new Set(), testImports: new Set(['internal/gone']) }],
    ['internal/other', { imports: new Set(), testImports: new Set() }],
    [TREECHECK, { imports: new Set(), testImports: new Set() }],
  ]);
  assert.deepEqual(goPackages({ paths: ['internal/gone/gone.go'], graph: deletedGraph, readers: [], harnessPackages: harness }),
    { all: false, packages: ['.', './internal/client', './internal/fixtures', `./${TREECHECK}`] });
});

test('Go selection refuses what it cannot pass on', () => {
  const withoutTreecheck = new Map([...graph].filter(([dir]) => dir !== TREECHECK));
  assert.throws(() => goPackages({ paths: ['internal/app/app.go'], graph: withoutTreecheck, readers: [], harnessPackages: harness }),
    /did not list internal\/treecheck/);
  const odd = new Map([...graph, ['internal/we ird', { imports: new Set(), testImports: new Set() }]]);
  assert.throws(() => goPackages({ paths: ['internal/we ird/x_test.go'], graph: odd, readers: [], harnessPackages: harness }),
    /not a plain path/);
});

test('go list output becomes a graph of module directories', () => {
  const text = 'agent-overflow\tagent-overflow\tagent-overflow/internal/app fmt\t\t\n' +
    'agent-overflow/internal/app\tagent-overflow\tagent-overflow/internal/store\tagent-overflow/internal/testutil testing\tagent-overflow/internal/app\n';
  const parsed = parseGoList(text);
  assert.deepEqual([...parsed.keys()], ['.', 'internal/app']);
  assert.deepEqual([...parsed.get('.').imports], ['internal/app']);
  assert.deepEqual([...parsed.get('internal/app').testImports], ['internal/testutil', 'internal/app']);
  assert.throws(() => parseGoList('other/x\tagent-overflow\t\t\t\n'), /outside module/);
});

test('a docs-only change plans nothing and starts no go or git', () => {
  const steps = plan({
    paths: ['docs/x.md', 'internal/app/AGENTS.md', 'README.md'], mergeBase: 'abc123', harnessPackages: harness,
    listGraph: () => { throw new Error('go list ran'); },
    listReaders: () => { throw new Error('git grep ran'); },
    distBuilt: () => { throw new Error('dist checked'); },
  });
  assert.deepEqual(steps, []);
});

test('the plan for a mixed change', () => {
  const lines = [];
  const status = runSteps(fixturePlan(['docs/x.md', 'frontend/src/lib/a.ts', 'internal/testutil/fixture.go', 'main_test.go'], { distBuilt: false }),
    { run: () => { throw new Error('a plan runs nothing'); }, log: line => lines.push(line), planOnly: true });
  assert.equal(status, 0);
  const pkgs = `'. ./internal/app ./internal/store ./internal/testutil ./${TREECHECK}'`;
  assert.deepEqual(lines, [
    'affected: [1/9] make fmt-check',
    'affected: [2/9] make frontend-lint',
    'affected: [3/9] make frontend-deadcode',
    'affected: [4/9] make svelte-check',
    'affected: [5/9] make frontend-build',
    `affected: [6/9] make go-vet GO_VET_PKGS=${pkgs}`,
    `affected: [7/9] make go-test GO_TEST_PKGS=${pkgs}`,
    'affected: [8/9] make vitest-unit VITEST_BASE=abc123',
    'affected: [9/9] make vitest-browser VITEST_BASE=abc123',
  ]);
});

test('the root package builds the bundle it embeds when it is missing', () => {
  assert.ok(goals(fixturePlan(['main.go'], { distBuilt: false })).includes('frontend-build'));
  assert.ok(!goals(fixturePlan(['main.go'], { distBuilt: true })).includes('frontend-build'));
  assert.ok(!goals(fixturePlan(['internal/testutil/x.go'], { distBuilt: false })).includes('frontend-build'));
  // go.mod selects every package, the root's included, and checks tidiness.
  assert.deepEqual(fixturePlan(['go.mod'], { distBuilt: false }).filter(({ goal }) => goal !== 'vitest-unit' && goal !== 'vitest-browser'),
    [{ goal: 'tidy-check', vars: {} }, { goal: 'frontend-build', vars: {} }, { goal: 'go-vet', vars: {} }, { goal: 'go-test', vars: {} }]);
});

test('the changed set is the same committed or not', t => {
  const { repo } = tempRepo(t);
  for (const path of ['keep.txt', 'del.txt', 'ren-old.txt', 'staged.txt', 'unstaged.txt']) write(repo, path);
  write(repo, '.gitignore', 'ignored.txt\n');
  git(repo, 'add', '-A');
  git(repo, 'commit', '-qm', 'base');
  const base = git(repo, 'rev-parse', 'HEAD').trim();
  git(repo, 'checkout', '-qb', 'topic');
  write(repo, 'committed.txt');
  git(repo, 'add', 'committed.txt');
  git(repo, 'commit', '-qm', 'topic');
  unlinkSync(join(repo, 'del.txt'));
  git(repo, 'mv', 'ren-old.txt', 'ren-new.txt');
  write(repo, 'staged.txt', 'changed\n');
  git(repo, 'add', 'staged.txt');
  write(repo, 'unstaged.txt', 'changed\n');
  write(repo, 'dir with space/new file.txt');
  write(repo, 'ignored.txt');
  const want = ['committed.txt', 'del.txt', 'dir with space/new file.txt', 'ren-new.txt', 'ren-old.txt', 'staged.txt', 'unstaged.txt'];
  assert.deepEqual(changedPaths(repo, 'main'), { mergeBase: base, paths: want });
  git(repo, 'add', '-A');
  git(repo, 'commit', '-qm', 'everything');
  assert.deepEqual(changedPaths(repo, 'main'), { mergeBase: base, paths: want });
  git(repo, 'checkout', '-q', 'main');
  assert.deepEqual(changedPaths(repo, 'main'), { mergeBase: base, paths: [] });
});

test('a base that names no commit stops with status 2', t => {
  const { repo } = tempRepo(t);
  write(repo, 'a.txt');
  git(repo, 'add', '-A');
  git(repo, 'commit', '-qm', 'base');
  for (const [base, message] of [['origin/nope', /no merge base of origin\/nope.*fetch it or pass BASE=<ref>/], ['--all', /BASE must name a commit/], ['', /BASE must name a commit/]]) {
    assert.throws(() => changedPaths(repo, base), error => error instanceof AffectedError && error.status === 2 && message.test(error.message), base);
  }
});

test('the readers are the test files that name a changed file', t => {
  const { repo } = tempRepo(t);
  write(repo, 'internal/x/x_test.go', 'package x\nvar p = "../../frontend/src/a.ts"\n');
  write(repo, 'internal/z/z_test.go', 'package z\nimport _ "agent-overflow/internal/provider"\nvar d = "docs/a.md"\n');
  write(repo, 'internal/w/w.go', 'package w\nvar m = "Makefile"\n');
  // A longer name that starts with a changed path names another file.
  write(repo, 'internal/v/v_test.go', 'package v\nvar p = "frontend/src/a.tsx"\nvar m = "Makefile.orig"\n');
  git(repo, 'add', '-A');
  git(repo, 'commit', '-qm', 'base');
  write(repo, 'internal/y/y_test.go', 'package y\nfunc init() { observe("Makefile") }\n');
  const readers = findReaders(repo, ['frontend/src/a.ts', 'Makefile', 'internal/provider/provider.go', 'docs/a.md'], harness);
  assert.deepEqual(readers.sort(), ['internal/x/x_test.go', 'internal/y/y_test.go']);
  assert.deepEqual(findReaders(join(repo, 'no such directory'), ['docs/a.md', 'internal/AGENTS.md'], harness), []);
});

test('the runner stops at the first failure with its status', () => {
  const steps = [{ goal: 'fmt-check', vars: {} }, { goal: 'go-vet', vars: { GO_VET_PKGS: './a ./b' } },
    { goal: 'go-test', vars: {} }, { goal: 'vitest-unit', vars: { VITEST_BASE: 'abc' } }];
  const ran = [];
  const lines = [];
  const status = runSteps(steps, { run: step => { ran.push(step.goal); return step.goal === 'go-vet' ? 3 : 0; }, log: line => lines.push(line) });
  assert.equal(status, 3);
  assert.deepEqual(ran, ['fmt-check', 'go-vet']);
  assert.equal(lines.at(-1), 'affected: FAILED at go-vet (exit 3); not run: go-test, vitest-unit');
  lines.length = 0;
  assert.equal(runSteps(steps.slice(0, 1), { run: () => 0, log: line => lines.push(line) }), 0);
  assert.deepEqual(lines, ['affected: [1/1] make fmt-check', 'affected: ok (1 steps)']);
  assert.equal(describe({ goal: 'go-test', vars: { GO_TEST_PKGS: "./a b'" } }), `make go-test GO_TEST_PKGS='./a b'\\'''`);
});

test('steps can only be Make goals', () => {
  const steps = fixturePlan(['Makefile', 'go.mod', 'main.go', 'frontend/src/lib/a.ts'], { distBuilt: false });
  assert.ok(steps.length > 0);
  for (const step of steps) assert.deepEqual(Object.keys(step), ['goal', 'vars'], JSON.stringify(step));
  // The script starts git, `go list` and make, and nothing else: every
  // check runs through a Make goal, under its -trimpath, nice level and
  // network namespace.
  const calls = [...source.matchAll(/\b(spawnSync|spawn|execFileSync|execFile|execSync|exec|fork)\s*\(\s*([^,)]*)(?:,\s*(\S+))?/g)];
  assert.ok(calls.length >= 3, 'the scan found the spawns');
  for (const [call, , command, args] of calls) {
    if (command === "'git'") continue;
    if (command === "'go'" && args === "['list',") continue;
    if (command === 'make' && /const make = process\.env\.AO_MAKE;/.test(source)) continue;
    assert.fail(`affected.mjs starts something other than git, go list or make: ${call}`);
  }
  assert.match(source, /^import \{ spawnSync \} from 'node:child_process';$/m);
});

test('every goal a plan holds is a Makefile target', () => {
  const targets = new Set();
  for (const [, names] of makefile.matchAll(/^([\w-]+(?:[ \t]+[\w-]+)*)[ \t]*:(?!=)/gm)) {
    for (const name of names.split(/\s+/)) targets.add(name);
  }
  const added = [...source.matchAll(/\badd\('([^']+)'/g)].map(([, goal]) => goal);
  assert.ok(added.length >= 10, 'the scan found the steps');
  for (const goal of added) assert.ok(targets.has(goal), `the Makefile has no ${goal} target`);
  // Every check of the Vitest tooling ci-suites names has a goal.
  for (const check of Object.keys(vitestChecks)) assert.ok(added.includes(`vitest-${check}`), `no goal runs the ${check} check`);
});

test('the selection reuses the ci-suites classification', () => {
  assert.match(source, /^import \{[^}]*\bclassify\b[^}]*\bsuites\b[^}]*\} from '\.\/ci-suites\.mjs';$/m);
  assert.doesNotMatch(source, /function (classify|suites)\b|\breads\s*=\s*\{/);
});

test('the Makefile wires affected and affected-plan', () => {
  const phony = makefile.match(/^\.PHONY: (.*)$/m)[1].split(' ');
  for (const goal of ['affected', 'affected-plan', 'svelte-check', 'frontend-build']) assert.ok(phony.includes(goal), `.PHONY lacks ${goal}`);
  const noVcs = makefile.match(/^(.*): override GOFLAGS := \$\(filter-out -buildvcs=false,\$\(GOFLAGS\)\) -buildvcs=false$/m)[1].split(' ');
  for (const goal of ['affected', 'affected-plan', 'go-test']) assert.ok(noVcs.includes(goal), `${goal} keeps VCS stamping on`);
  assert.match(makefile, /'Affected: make affected \[BASE=origin\/main\] \| make affected-plan'/);
  const recipe = makefile.match(/^affected affected-plan:\n\t(.*)$/m)[1];
  assert.match(recipe, /AO_MAKE="\$\(MAKE\)"/);
  assert.match(recipe, /GO_PACKAGE_ROOTS="\$\(GO_PACKAGE_ROOTS\)"/);
  assert.match(recipe, / "\$\(BASE\)"$/);
  assert.match(makefile, /^BASE \?= origin\/main$/m);
});

// checkout copies the Makefile and what make affected loads into a new
// repository under a directory named `work tree`, with a fake go first on
// PATH when goScript is given, and commits it on main.
function checkout(t, goScript) {
  const { temp, repo } = tempRepo(t);
  for (const file of ['Makefile', 'build/go-build-tool.mk', 'build/test-inputs.mk', 'scripts/affected.mjs', 'scripts/ci-suites.mjs',
    'frontend/scripts/vitest-changed.check.mjs', 'frontend/scripts/vitest-changed.mjs']) {
    mkdirSync(dirname(join(repo, file)), { recursive: true });
    copyFileSync(join(root, file), join(repo, file));
  }
  git(repo, 'add', '-A');
  git(repo, 'commit', '-qm', 'base');
  const bin = join(temp, 'bin');
  mkdirSync(bin);
  if (goScript) writeFileSync(join(bin, 'go'), `#!/bin/sh\n${goScript}`, { mode: 0o755 });
  const capture = join(temp, 'capture');
  // A make running these tests passes its own goals and variables.
  const inherited = Object.entries(process.env).filter(([name]) => !['MAKEFLAGS', 'MFLAGS', 'MAKELEVEL', 'GOFLAGS', 'BASE'].includes(name));
  const env = { ...Object.fromEntries(inherited), PATH: `${bin}:${process.env.PATH}`, CAPTURE: capture, AO_RENICE_FAILED: '1' };
  const make = (args, extra = {}) => execFileSync('make', ['--no-print-directory', ...args],
    { cwd: repo, encoding: 'utf8', env: { ...env, ...extra }, stdio: ['ignore', 'pipe', 'pipe'] });
  return { repo, capture, make };
}

test('make affected-plan runs in a checkout whose path has a space', t => {
  const { repo, capture, make } = checkout(t, `[ "$1" = list ] || exit 0
{ printf 'GOFLAGS=%s\\n' "$GOFLAGS"; printf '%s\\n' "$@"; } > "$CAPTURE"
printf 'agent-overflow\\tagent-overflow\\t\\t\\t\\n'
printf 'agent-overflow/internal/a\\tagent-overflow\\tfmt\\t\\t\\n'
printf 'agent-overflow/internal/b\\tagent-overflow\\tagent-overflow/internal/a\\t\\t\\n'
printf 'agent-overflow/internal/treecheck\\tagent-overflow\\t\\t\\t\\n'
`);
  const base = git(repo, 'rev-parse', 'HEAD').trim();
  git(repo, 'checkout', '-qb', 'topic');
  write(repo, 'internal/a/a.go', 'package a\n');
  write(repo, 'docs/x.md');
  const pkgs = `'./internal/a ./internal/b ./${TREECHECK}'`;
  assert.deepEqual(make(['affected-plan', 'BASE=main']).trim().split('\n'), [
    `affected: 2 changed paths against main (merge base ${base.slice(0, 12)})`,
    'affected: [1/5] make fmt-check',
    `affected: [2/5] make go-vet GO_VET_PKGS=${pkgs}`,
    `affected: [3/5] make go-test GO_TEST_PKGS=${pkgs}`,
    `affected: [4/5] make vitest-unit VITEST_BASE=${base}`,
    `affected: [5/5] make vitest-browser VITEST_BASE=${base}`,
  ]);
  const [goflags, ...args] = readFileSync(capture, 'utf8').trim().split('\n');
  assert.match(goflags, /-buildvcs=false/);
  assert.deepEqual(args.slice(-3), ['.', './cmd/...', './internal/...']);
  git(repo, 'add', '-A');
  git(repo, 'commit', '-qm', 'docs and Go');
  git(repo, 'rm', '-q', 'internal/a/a.go');
  git(repo, 'commit', '-qm', 'drop the Go file');
  assert.equal(make(['affected', 'BASE=main']).trim(), 'affected: 1 changed path, none read by a check');
});

// fakeGoList lists agent-overflow/internal/a, around empty lines for the
// packages a template skips, except under SKIP_TAGS; it fails under
// FAIL_TAGS and lists nothing when NONE is set. go vet and go build log
// their arguments.
const fakeGoList = `case "$1" in
list)
  tags=; prev=; for arg; do [ "$prev" = -tags ] && tags=$arg; prev=$arg; done
  [ "$tags" = "\${FAIL_TAGS-none}" ] && { echo "go list failed" >&2; exit 1; }
  echo; [ -z "$NONE" ] && [ "$tags" != "\${SKIP_TAGS-none}" ] && echo agent-overflow/internal/a; echo; exit 0;;
vet|build) echo "$*" >> "$CAPTURE";;
esac
`;

test('make go-vet skips a tag pass that finds no packages and fails when none does', t => {
  const { capture, make } = checkout(t, fakeGoList);
  make(['go-vet', 'GO_VET_PKGS=./internal/a'], { SKIP_TAGS: 'nogui' });
  assert.deepEqual(readFileSync(capture, 'utf8').trim().split('\n'),
    ['vet -tags  agent-overflow/internal/a', 'vet -tags noremote agent-overflow/internal/a']);
  assert.throws(() => make(['go-vet', 'GO_VET_PKGS=./internal/a'], { NONE: '1' }),
    error => /no Go packages to vet in \.\/internal\/a/.test(error.stdout));
  // A go list that fails stops the target; it is not a pass with no packages.
  unlinkSync(capture);
  assert.throws(() => make(['go-vet', 'GO_VET_PKGS=./internal/a'], { FAIL_TAGS: 'nogui' }),
    error => /go list failed/.test(error.stderr));
  assert.deepEqual(readFileSync(capture, 'utf8').trim().split('\n'), ['vet -tags  agent-overflow/internal/a']);
});

test('make go-build stops when a go list fails', t => {
  const { capture, make } = checkout(t, fakeGoList);
  make(['go-build'], { CI: '1' });
  assert.deepEqual(readFileSync(capture, 'utf8').trim().split('\n'), [
    'build agent-overflow/internal/a',
    'build -tags nogui agent-overflow/internal/a',
    'build -tags noremote agent-overflow/internal/a',
    'build -tags nogui,noremote agent-overflow/internal/a',
    'build -tags noremote -o /dev/null ./cmd/agent-overflow-windows',
  ]);
  unlinkSync(capture);
  assert.throws(() => make(['go-build'], { CI: '1', FAIL_TAGS: 'noremote' }), error => /go list failed/.test(error.stderr));
  assert.deepEqual(readFileSync(capture, 'utf8').trim().split('\n'),
    ['build agent-overflow/internal/a', 'build -tags nogui agent-overflow/internal/a']);
});

test('make fmt-check reads untracked Go files', t => {
  const { repo, make } = checkout(t);
  make(['fmt-check']);
  write(repo, 'internal/a/a.go', 'package a\nfunc  F( ) {}\n');
  assert.throws(() => make(['fmt-check']), error => /gofmt needed:\s+internal\/a\/a\.go/.test(error.stdout));
  // A file gofmt cannot parse fails the check with gofmt's error.
  write(repo, 'internal/a/a.go', 'package a\nfunc (\n');
  assert.throws(() => make(['fmt-check']), error => /internal\/a\/a\.go:\d+:\d+: expected/.test(error.stderr));
});
