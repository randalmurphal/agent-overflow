#!/usr/bin/env node
// Check of the `browser` project's file lifecycle (src/test/browserFiles.ts):
//
//   cd frontend && ../bin/ao-netns pnpm run check:browser-files
//
// It runs src/test/browserFiles/, under its child config, in one page and
// in order: a file that leaves the document, the viewport, a listener, a
// timer, a frame loop and a DOM prototype member changed, then a file that
// checks the page is clean and kept its modules, fonts and stylesheet. The
// first must fail for the member alone and the second must pass; the timer
// the first leaves between files is reported and fails neither. Then a
// file none of whose tests run and a file that fails while loading, each
// leaving the page changed as it loads, never reach their afterAll: the
// file after each must find the page clean and fail for the member the one
// before it left. It cannot live in the suite: files fail on purpose, and
// the order of the suite's files is not fixed.
import { spawn } from 'node:child_process';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const frontend = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const CHILD_CONFIG = fileURLToPath(new URL('../src/test/browserFiles/vitest.config.ts', import.meta.url));
const DEADLINE_MS = 120_000;

async function run(report) {
  const child = spawn(
    process.execPath,
    [path.join(frontend, 'node_modules/vitest/vitest.mjs'), 'run', '--config', CHILD_CONFIG, '--reporter=default', '--reporter=json', `--outputFile.json=${report}`],
    { cwd: frontend, stdio: ['ignore', 'pipe', 'pipe'], env: { ...process.env, FORCE_COLOR: '0' } },
  );
  let output = '';
  child.stdout.on('data', (chunk) => (output += chunk));
  child.stderr.on('data', (chunk) => (output += chunk));
  let killTimer;
  const deadline = setTimeout(() => {
    child.kill('SIGTERM');
    killTimer = setTimeout(() => child.kill('SIGKILL'), 10_000);
  }, DEADLINE_MS);
  const [code, signal] = await new Promise((resolve) => child.on('exit', (c, s) => resolve([c, s])));
  clearTimeout(deadline);
  clearTimeout(killTimer);
  return { code, signal, output };
}

function problems(result, files) {
  const file = (name) => files.find((entry) => entry.name.endsWith(`/src/test/browserFiles/${name}`));
  const leaves = file('leavesPage.fixture.ts');
  const after = file('afterLeavesPage.fixture.ts');
  const passed = (entry) => entry?.assertionResults.length > 0 && entry.assertionResults.every((test) => test.status === 'passed');
  const failures = [];
  if (result.code !== 1) failures.push(`the run exited ${result.signal ?? result.code}, not 1`);
  if (leaves?.status !== 'failed') failures.push(`leavesPage.fixture.ts ended ${leaves?.status ?? 'unreported'}, not failed`);
  if (!passed(leaves)) failures.push("leavesPage.fixture.ts's own test did not pass");
  if (!leaves?.message.endsWith('vi.stubGlobal: HTMLElement.prototype.aoFixtureLeftover was added')) {
    failures.push(`leavesPage.fixture.ts did not fail for the member it left alone: ${leaves?.message ?? 'no message'}`);
  }
  if (after?.status !== 'passed' || !passed(after)) failures.push(`afterLeavesPage.fixture.ts ended ${after?.status ?? 'unreported'}, not passed`);
  if (!result.output.includes('after src/test/browserFiles/leavesPage.fixture.ts retired and before src/test/browserFiles/afterLeavesPage.fixture.ts started, code installed a resource')) {
    failures.push('the timer leavesPage.fixture.ts left between files was not reported');
  }
  // A file that never reaches its afterAll is retired by the next file's
  // open, which cleans the page and fails for what it left.
  const skipped = file('skipsAll.fixture.ts');
  if (!(skipped?.assertionResults.length > 0 && skipped.assertionResults.every((test) => test.status === 'skipped'))) {
    failures.push(`skipsAll.fixture.ts ran a test or went unreported: ${skipped?.status ?? 'unreported'}`);
  }
  if (file('failsLoading.fixture.ts')?.status !== 'failed') failures.push('failsLoading.fixture.ts did not fail while loading');
  for (const [before, name, member] of [
    ['skipsAll.fixture.ts', 'afterSkipsAll.fixture.ts', 'aoSkippedLeftover'],
    ['failsLoading.fixture.ts', 'afterFailsLoading.fixture.ts', 'aoFailedLeftover'],
  ]) {
    const successor = file(name);
    if (!passed(successor)) failures.push(`${name} did not find the page clean after ${before}`);
    const message = successor?.message ?? '';
    if (successor?.status !== 'failed' || !message.includes(`${before}, which ran before`) || !message.endsWith(`HTMLElement.prototype.${member} was added`)) {
      failures.push(`${name} did not fail for what ${before} left: ${message || 'no message'}`);
    }
  }
  return failures;
}

const scratch = mkdtempSync(path.join(tmpdir(), 'ao-browser-files-'));
let failures;
let output;
try {
  const report = path.join(scratch, 'report.json');
  const result = await run(report);
  output = result.output;
  let files = [];
  try {
    files = JSON.parse(readFileSync(report, 'utf8')).testResults;
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
  }
  failures = problems(result, files);
} finally {
  rmSync(scratch, { recursive: true, force: true });
}
if (failures.length > 0) {
  console.error(`check-browser-files FAILED:\n  ${failures.join('\n  ')}\n${output}`);
  process.exit(1);
}
console.log('check-browser-files passed');
