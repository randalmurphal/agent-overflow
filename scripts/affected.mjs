// Runs the checks a branch's diff can affect, each as a Make goal.
//
//   make affected [BASE=origin/main]        runs them, stopping at the first failure
//   make affected-plan [BASE=origin/main]   prints them and runs nothing
//
// which run `node scripts/affected.mjs [--plan] BASE` with GO_PACKAGE_ROOTS
// and AO_MAKE from the Makefile.
//
// The diff is the working tree against the merge base of BASE and HEAD,
// plus the untracked files git does not ignore: commits, staged and
// unstaged edits, deletions and both sides of a rename. Which frontend and
// Vitest checks a path reaches is scripts/ci-suites.mjs's rule, the one CI
// plans with. The Go packages are chosen here (goPackages): the packages
// that own a changed path, the packages that import them, the packages
// whose tests import those, and the packages whose tests name a changed
// file in a string literal. docs/architecture/development.md lists what
// the selection does not reach.
//
// A step is a Make goal and its variables, never a command line, so the
// Makefile's -trimpath, nice level and network namespace apply to every
// check. This script itself starts only git, `go list` and make.
import { spawnSync } from 'node:child_process';
import { existsSync } from 'node:fs';
import { dirname, join, posix, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { classify, harnessTestPackages, suites, toolingSpecs, vitestCheckRuns, vitestChecks } from './ci-suites.mjs';

const root = join(dirname(fileURLToPath(import.meta.url)), '..');

// TREECHECK holds the tests that read the whole Go tree, so every Go
// change runs it.
export const TREECHECK = 'internal/treecheck';

export class AffectedError extends Error {
  constructor(message, status = 2) {
    super(message);
    this.status = status;
  }
}

function git(cwd, args, { input, okStatus = [0] } = {}) {
  const result = spawnSync('git', args, { cwd, input, encoding: 'utf8', maxBuffer: 256 * 1024 * 1024 });
  if (result.error) throw new AffectedError(`git ${args[0]}: ${result.error.message}`);
  if (!okStatus.includes(result.status)) {
    throw new AffectedError(`git ${args[0]} failed (${result.status ?? result.signal}): ${result.stderr.trim()}`);
  }
  return result;
}

const nulSeparated = text => text.split('\0').filter(Boolean);

// changedPaths answers the merge base of base and HEAD and the paths the
// working tree changes since it, sorted.
export function changedPaths(cwd, base) {
  if (!base || base.startsWith('-')) throw new AffectedError(`BASE must name a commit, got '${base ?? ''}'`);
  let mergeBase;
  try {
    mergeBase = git(cwd, ['merge-base', base, 'HEAD']).stdout.trim();
  } catch (error) {
    throw new AffectedError(`no merge base of ${base} and HEAD: ${error.message}; fetch it or pass BASE=<ref>`);
  }
  const diff = git(cwd, ['diff', '--name-only', '--no-renames', '-z', mergeBase, '--']).stdout;
  const untracked = git(cwd, ['ls-files', '--others', '--exclude-standard', '-z']).stdout;
  const paths = [...new Set([...nulSeparated(diff), ...nulSeparated(untracked)])].sort();
  return { mergeBase, paths };
}

// GO_LIST_FORMAT prints one package a line: its import path, its module's
// path, then its imports, its test imports and its external test imports.
export const GO_LIST_FORMAT = '{{.ImportPath}}\t{{with .Module}}{{.Path}}{{end}}\t{{join .Imports " "}}\t{{join .TestImports " "}}\t{{join .XTestImports " "}}';

// parseGoList reads GO_LIST_FORMAT lines into a map from each package's
// directory, relative to the module root ('.' for the root package), to
// the module packages it imports and its tests import.
export function parseGoList(text) {
  const graph = new Map();
  for (const line of text.split('\n').filter(Boolean)) {
    const [importPath, module, imports = '', testImports = '', xtestImports = ''] = line.split('\t');
    if (!module) throw new AffectedError(`go list: ${importPath} is in no module`);
    const dir = path => (path === module ? '.' : path.startsWith(`${module}/`) ? path.slice(module.length + 1) : null);
    const own = list => new Set(list.split(' ').map(dir).filter(name => name !== null));
    const key = dir(importPath);
    if (key === null) throw new AffectedError(`go list: ${importPath} is outside module ${module}`);
    graph.set(key, { imports: own(imports), testImports: new Set([...own(testImports), ...own(xtestImports)]) });
  }
  return graph;
}

function listGoGraph() {
  const roots = (process.env.GO_PACKAGE_ROOTS ?? '').split(/\s+/).filter(Boolean);
  if (roots.length === 0) throw new AffectedError('GO_PACKAGE_ROOTS is unset; run this through make affected');
  // -e lists a package that fails to load (the root package before
  // frontend/dist is built) with its imports, so go vet reports the error.
  const result = spawnSync('go', ['list', '-e', '-f', GO_LIST_FORMAT, ...roots],
    { cwd: root, encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'], maxBuffer: 64 * 1024 * 1024 });
  if (result.error) throw new AffectedError(`go list: ${result.error.message}`);
  if (result.status !== 0) throw new AffectedError(`go list failed (${result.status ?? result.signal})`);
  return parseGoList(result.stdout);
}

// findReaders lists the Go test files, tracked or untracked, that name one
// of paths in a string literal: the file's repository path followed by a
// closing quote, so a path relative to another directory matches too. A
// directory is never matched: it ends every import path of a package under
// it. Docs paths are left out: every docs literal in a Go test is fixture
// data.
export function findReaders(cwd, paths, harnessPackages) {
  const patterns = paths.filter(path => classify(path, harnessPackages) !== 'docs').map(path => `${path}"`);
  if (patterns.length === 0) return [];
  const result = git(cwd, ['grep', '-l', '-z', '--untracked', '-F', '-f', '-', '--', '*_test.go'],
    { input: `${patterns.join('\n')}\n`, okStatus: [0, 1] });
  return nulSeparated(result.stdout);
}

const isTestInput = path => path.endsWith('_test.go') || /(^|\/)testdata\//.test(path);

// owner names the package directory a path belongs to: the nearest
// ancestor directory go list lists, or the root package for a top-level Go
// file. Embedded files, testdata and files a build tag excludes all belong
// to the package around them.
function owner(path, graph) {
  if (!path.includes('/')) return path.endsWith('.go') && graph.has('.') ? '.' : null;
  for (let dir = posix.dirname(path); dir !== '.'; dir = posix.dirname(dir)) {
    if (graph.has(dir)) return dir;
  }
  return null;
}

// goPackages selects the Go packages whose vet or tests the paths can
// change:
//   1. built: the owners of changed non-test files and every package that
//      imports one of them, directly or not;
//   2. the owners of changed test files and testdata;
//   3. every package whose tests import a built package;
//   4. the owners of readers, the test files that name a changed file;
//   5. TREECHECK, when any Go file changed.
// A changed Go file whose directory go list does not list was the last
// file of a deleted package: the packages that still import it are built.
// A test import does not reach the importers of the test's package, so a
// change to a test fixture package runs the tests that use it and no more.
// A change to go.mod or go.sum selects every package ({ all: true }).
export function goPackages({ paths, graph, readers, harnessPackages }) {
  if (paths.some(path => path === 'go.mod' || path === 'go.sum')) return { all: true, packages: [] };
  const importedBy = new Map();
  for (const [dir, { imports }] of graph) {
    for (const imported of imports) {
      if (!importedBy.has(imported)) importedBy.set(imported, []);
      importedBy.get(imported).push(dir);
    }
  }
  const built = new Set();
  const selected = new Set();
  const visit = dir => {
    if (built.has(dir)) return;
    built.add(dir);
    for (const importer of importedBy.get(dir) ?? []) visit(importer);
  };
  const deleted = new Set();
  for (const path of paths) {
    if (classify(path, harnessPackages) === 'docs') continue;
    if (path.endsWith('.go') && path.includes('/') && !graph.has(posix.dirname(path))) deleted.add(posix.dirname(path));
    const dir = owner(path, graph);
    if (dir === null) continue;
    if (isTestInput(path)) selected.add(dir);
    else visit(dir);
  }
  for (const dir of deleted) {
    for (const importer of importedBy.get(dir) ?? []) visit(importer);
  }
  for (const dir of built) selected.add(dir);
  for (const [dir, { testImports }] of graph) {
    if ([...testImports].some(imported => built.has(imported) || deleted.has(imported))) selected.add(dir);
  }
  for (const reader of readers) {
    const dir = owner(reader, graph);
    if (dir !== null) selected.add(dir);
  }
  if (paths.some(path => path.endsWith('.go'))) {
    if (!graph.has(TREECHECK)) throw new AffectedError(`go list did not list ${TREECHECK}, which every Go change runs`);
    selected.add(TREECHECK);
  }
  const packages = [...selected].sort().map(dir => (dir === '.' ? '.' : `./${dir}`));
  for (const pkg of packages) {
    // The packages reach the Makefile's recipes as unquoted shell words.
    if (!/^[\w./-]+$/.test(pkg)) throw new AffectedError(`package directory ${pkg} is not a plain path`);
  }
  return { all: false, packages };
}

// readsScripts tells whether a path can change the result of make
// script-tests: a path no class matches that no Go package owns (the
// Makefile, scripts/, build/, .github/), a file a ci-suites table names, or
// the e2e shard timings and spec files the shard plan reads.
function readsScripts(path, harnessPackages, graph) {
  if (classify(path, harnessPackages) === 'other' && owner(path, graph) === null) return true;
  return path in toolingSpecs || Object.values(vitestChecks).some(reads => reads(path)) ||
    path === 'e2e/shard-timings.json' || /^e2e\/tests\/.+\.spec\.ts$/.test(path);
}

// plan lists the steps, { goal, vars }, that check paths, the cheap static
// checks before the builds and tests. listGraph and listReaders are called
// only when a path outside the docs class changed.
export function plan({ paths, mergeBase, harnessPackages, listGraph, listReaders, distBuilt }) {
  const steps = [];
  const add = (goal, vars = {}) => steps.push({ goal, vars });
  const suite = suites(paths, harnessPackages);
  let go = { all: false, packages: [] };
  // Every path outside the docs class, and so every path readsScripts
  // reads the graph for, lists it.
  let graph = null;
  if (paths.some(path => classify(path, harnessPackages) !== 'docs')) {
    graph = listGraph();
    go = goPackages({ paths, graph, readers: listReaders(paths), harnessPackages });
  }
  const goSelected = go.all || go.packages.length > 0;
  const packages = name => (go.all ? {} : { [name]: go.packages.join(' ') });

  if (paths.some(path => path.endsWith('.go'))) add('fmt-check');
  if (go.all) add('tidy-check');
  if (suite.frontend) {
    add('frontend-lint');
    add('frontend-deadcode');
    add('svelte-check');
  }
  // The root package embeds frontend/dist.
  if (suite.frontend || ((go.all || go.packages.includes('.')) && !distBuilt())) add('frontend-build');
  if (goSelected) add('go-vet', packages('GO_VET_PKGS'));
  if (paths.some(path => readsScripts(path, harnessPackages, graph))) add('script-tests');
  if (goSelected) add('go-test', packages('GO_TEST_PKGS'));
  if (suite.vitest) {
    add('vitest-unit', { VITEST_BASE: mergeBase });
    add('vitest-browser', { VITEST_BASE: mergeBase });
  }
  // The checks of the Vitest tooling, as a pull request's vitest job runs
  // them.
  const checks = vitestCheckRuns('pull_request', paths, harnessPackages);
  if (checks['test-selection']) add('vitest-test-selection');
  if (checks['stall-watchdog']) add('vitest-stall-watchdog');
  if (checks['browser-files']) add('vitest-browser-files');
  return steps;
}

const shellWord = value => (/^[\w./:=@+-]+$/.test(value) ? value : `'${value.replaceAll("'", `'\\''`)}'`);

// describe prints a step as the command that runs it.
export function describe({ goal, vars }) {
  return ['make', goal, ...Object.entries(vars).map(([name, value]) => `${name}=${shellWord(value)}`)].join(' ');
}

// runSteps runs the steps in order and stops at the first failure,
// answering its exit status. run(step) answers a step's exit status.
export function runSteps(steps, { run, log, planOnly = false }) {
  for (const [index, step] of steps.entries()) {
    log(`affected: [${index + 1}/${steps.length}] ${describe(step)}`);
    if (planOnly) continue;
    const status = run(step);
    if (status !== 0) {
      const rest = steps.slice(index + 1).map(({ goal }) => goal);
      log(`affected: FAILED at ${step.goal} (exit ${status})${rest.length > 0 ? `; not run: ${rest.join(', ')}` : ''}`);
      return status;
    }
  }
  if (!planOnly) log(`affected: ok (${steps.length} steps)`);
  return 0;
}

function runMake({ goal, vars }) {
  const make = process.env.AO_MAKE;
  if (!make) throw new AffectedError('AO_MAKE is unset; run this through make affected');
  const args = ['--no-print-directory', goal, ...Object.entries(vars).map(([name, value]) => `${name}=${value}`)];
  const result = spawnSync(make, args, { cwd: root, stdio: 'inherit' });
  if (result.error) throw new AffectedError(`${make} ${goal}: ${result.error.message}`);
  return result.status ?? 1;
}

const count = (n, noun) => `${n} ${noun}${n === 1 ? '' : 's'}`;

function main(argv) {
  const planOnly = argv[0] === '--plan';
  const args = planOnly ? argv.slice(1) : argv;
  if (args.length !== 1) throw new AffectedError('usage: affected.mjs [--plan] BASE');
  const [base] = args;
  const { mergeBase, paths } = changedPaths(root, base);
  if (paths.length === 0) {
    console.log(`affected: no changes against ${base}`);
    return 0;
  }
  const harnessPackages = harnessTestPackages();
  const steps = plan({
    paths, mergeBase, harnessPackages,
    listGraph: listGoGraph,
    listReaders: changed => findReaders(root, changed, harnessPackages),
    distBuilt: () => existsSync(join(root, 'frontend/dist/index.html')),
  });
  if (steps.length === 0) {
    console.log(`affected: ${count(paths.length, 'changed path')}, none read by a check`);
    return 0;
  }
  console.log(`affected: ${count(paths.length, 'changed path')} against ${base} (merge base ${mergeBase.slice(0, 12)})`);
  return runSteps(steps, { run: runMake, log: line => console.log(line), planOnly });
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  try {
    process.exitCode = main(process.argv.slice(2));
  } catch (error) {
    if (!(error instanceof AffectedError)) throw error;
    console.error(`affected: ${error.message}`);
    process.exitCode = error.status;
  }
}
