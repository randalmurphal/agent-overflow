import { execFileSync, spawn, type ChildProcess } from 'node:child_process';
import { createHash } from 'node:crypto';
import { once } from 'node:events';
import { constants } from 'node:fs';
import { access, chmod, mkdir, mkdtemp, open, readdir, readFile, readlink, rm, writeFile } from 'node:fs/promises';
import { createInterface } from 'node:readline';
import { createServer } from 'node:http';
import { createServer as createNetServer, type AddressInfo, type Socket } from 'node:net';
import { tmpdir } from 'node:os';
import * as path from 'node:path';
import { pathToFileURL } from 'node:url';
import type { Duplex } from 'node:stream';
import { test, expect } from './base-test.js';
import { HARNESS_TIMING, launchHarness, type HarnessLaunchRecord } from '../src/harness.js';
import { HarnessApp } from '../src/harness-app.js';
import { BackendConsoleLog } from '../src/harness-console-log.js';
import { launchEnvironment } from '../src/harness-env.js';
import {
  captureProcessGroupMemberProof,
  captureProcessIdentity,
  captureProcessTreeProof,
  ownedProcessTreeAlive,
  processHoldState,
  processTreeRSS,
  terminateChildTreeAndWaitVerified,
} from '../src/harness-process.js';
import { FALLBACK_MEMORY_LIMIT_BYTES, HarnessWatchdog } from '../src/harness-watchdog.js';
import { LAUNCH_CLEANUP_MS, LAUNCH_STEP_MS, launchBudgetMs, launchStep } from '../src/harness-launch-step.js';
import { HARNESS_WORKER_TIMEOUT_MS } from './fixtures.js';
import { connectedAfterConfirm } from './headless-pairing-helpers.js';

async function fakeBinary(source: string): Promise<{ root: string; binary: string; pidFile: string }> {
  const root = await mkdtemp(path.join(tmpdir(), 'ao-harness-lifecycle-'));
  const binary = path.join(root, 'fake-harness.mjs');
  const pidFile = path.join(root, 'child.pid');
  await writeFile(binary, `#!/usr/bin/env node\n${source}\n`, 'utf8');
  await chmod(binary, 0o700);
  return { root, binary, pidFile };
}

async function processExists(pid: number): Promise<boolean> {
  try {
    process.kill(pid, 0);
    return true;
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === 'ESRCH') return false;
    throw error;
  }
}

// A backend runs in a process group of its own, so the group teardown that
// stops a killed worker never reaches it. It must end itself once the worker
// that launched it is gone, or an interrupted run leaves it serving.
test('a backend stops itself when the worker that launched it dies', async () => {
  test.skip(process.platform === 'win32', "Windows teardown uses the launcher's Job Object");
  const root = await mkdtemp(path.join(tmpdir(), 'ao-harness-orphan-'));
  const script = path.join(root, 'worker.mts');
  const harnessModule = new URL('../src/harness.ts', import.meta.url).href;
  // The worker hands the backend's output pipes to a holder before it dies,
  // so the backend's next log line cannot end it by SIGPIPE: only its own
  // watch of its parent can.
  await writeFile(
    script,
    `import { spawn } from 'node:child_process';\n` +
      `import { launchHarness } from ${JSON.stringify(harnessModule)};\n` +
      `const harness = await launchHarness();\n` +
      `const { child } = harness as unknown as { child: import('node:child_process').ChildProcess };\n` +
      `const holder = spawn('sleep', ['120'], { stdio: ['ignore', child.stdout!, child.stderr!], detached: true });\n` +
      `console.log(JSON.stringify({ pid: harness.bootstrap.pid, dataRoot: harness.bootstrap.dataRoot, holder: holder.pid }));\n` +
      `setInterval(() => {}, 1 << 30);\n`,
    'utf8',
  );
  const worker = spawn(process.execPath, ['--experimental-transform-types', script], {
    env: process.env,
    stdio: ['ignore', 'pipe', 'inherit'],
  });
  let backend = 0;
  let holder = 0;
  let dataRoot = '';
  try {
    const [line] = (await once(createInterface({ input: worker.stdout! }), 'line')) as [string];
    ({ pid: backend, dataRoot, holder } = JSON.parse(line) as { pid: number; dataRoot: string; holder: number });
    expect(await processExists(backend), 'the backend must be serving before its worker dies').toBe(true);

    worker.kill('SIGKILL');
    await expect
      .poll(() => processExists(backend), {
        message: 'the backend must stop once its worker is gone',
        timeout: 15_000,
      })
      .toBe(false);
  } finally {
    worker.kill('SIGKILL');
    if (backend > 0 && (await processExists(backend))) process.kill(backend, 'SIGKILL');
    if (holder > 0 && (await processExists(holder))) process.kill(holder, 'SIGKILL');
    await rm(root, { recursive: true, force: true });
    if (dataRoot !== '') await rm(dataRoot, { recursive: true, force: true });
  }
});

test('refuses a launch when the caller tree is not supervised', async () => {
  const contained = process.env.AO_E2E_CONTAINED;
  const functional = process.env.AO_E2E_FUNCTIONAL_MANAGED;
  delete process.env.AO_E2E_CONTAINED;
  delete process.env.AO_E2E_FUNCTIONAL_MANAGED;
  try {
    await expect(launchHarness()).rejects.toThrow('requires the fixed ao-harness-e2e launcher');
  } finally {
    if (contained === undefined) delete process.env.AO_E2E_CONTAINED;
    else process.env.AO_E2E_CONTAINED = contained;
    if (functional === undefined) delete process.env.AO_E2E_FUNCTIONAL_MANAGED;
    else process.env.AO_E2E_FUNCTIONAL_MANAGED = functional;
  }
});

test('captures the process group a Unix identity is signalled through', async () => {
  test.skip(process.platform === 'win32', 'Windows teardown uses a Job Object, not a process group');
  // Every Unix escalation path authenticates through the group. An identity
  // that omits its group silently declines every member proof, so pin the
  // field itself rather than only the paths that read it.
  const expected = Number(execFileSync('ps', ['-o', 'pgid=', '-p', String(process.pid)], { encoding: 'utf8' }).trim());
  const identity = await captureProcessIdentity(process.pid);
  expect(identity.groupId).toBe(expected);
  expect(identity.executable).not.toBe('');
});

test('sweeps /proc by name so an ordinary exit cannot fail the scan', async () => {
  test.skip(process.platform !== 'linux', 'Linux /proc sweep');
  // A withFileTypes scan lstats every entry procfs leaves untyped, so a
  // process exiting mid-scan raises ENOENT out of the whole readdir. The
  // watchdog reads that as a backend fault and takes the run down with it.
  const source = await readFile(new URL('../src/harness-process.ts', import.meta.url), 'utf8');
  expect(source).toContain("await readdir('/proc')");
  expect(source).not.toMatch(/readdir\('\/proc',/);
});

test('rejects a reused process-group member identity', async () => {
  const identity = await captureProcessIdentity(process.pid);
  await expect(processHoldState({ ...identity, birth: identity.birth + '-reused' })).resolves.toBe('changed');
});

test('reaps an owned helper after the process-group leader exits during graceful teardown', async () => {
  test.skip(process.platform === 'win32', 'Unix process-group regression');
  const fake = await fakeBinary(`
    const { spawn } = await import('node:child_process');
    const { writeFileSync } = await import('node:fs');
    const child = spawn(process.execPath, ['-e', 'process.on("SIGTERM", () => {}); setInterval(() => {}, 1000)'], { stdio: 'ignore' });
    writeFileSync(process.env.AO_PID_FILE, String(child.pid));
    process.on('SIGTERM', () => process.exit(0));
    setInterval(() => {}, 1000);
  `);
  const leader = spawn(fake.binary, [], {
    detached: true,
    env: { ...process.env, AO_PID_FILE: fake.pidFile },
    stdio: 'ignore',
  });
  try {
    await expect.poll(async () => {
      try {
        return Number(await readFile(fake.pidFile, 'utf8'));
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code === 'ENOENT') return 0;
        throw error;
      }
    }).toBeGreaterThan(0);
    const helperPID = Number(await readFile(fake.pidFile, 'utf8'));
    const identity = await captureProcessIdentity(leader.pid);
    const memberProof = await captureProcessGroupMemberProof(identity);
    expect(memberProof?.pid).toBe(helperPID);

    await terminateChildTreeAndWaitVerified(leader, identity, 'SIGTERM', memberProof);
    await expect.poll(() => processExists(helperPID), { timeout: 5_000 }).toBe(false);
  } finally {
    if (leader.pid) {
      try {
        process.kill(-leader.pid, 'SIGKILL');
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code !== 'ESRCH') throw error;
      }
    }
    await rm(fake.root, { recursive: true, force: true });
  }
});

test('escalates through a tree-proof member after the leader exits during the grace window', async () => {
  test.skip(process.platform === 'win32', 'Unix process-group regression');
  // The lifecycle browser passes only a tree proof. The leader exits on
  // SIGTERM while a helper ignores it, so escalation must authenticate the
  // group through the helper's tree-proof identity.
  const fake = await fakeBinary(`
    const { spawn } = await import('node:child_process');
    const { writeFileSync } = await import('node:fs');
    const child = spawn(process.execPath, ['-e', 'process.on("SIGTERM", () => {}); setInterval(() => {}, 1000)'], { stdio: 'ignore' });
    writeFileSync(process.env.AO_PID_FILE, String(child.pid));
    process.on('SIGTERM', () => process.exit(0));
    setInterval(() => {}, 1000);
  `);
  const leader = spawn(fake.binary, [], {
    detached: true,
    env: { ...process.env, AO_PID_FILE: fake.pidFile },
    stdio: 'ignore',
  });
  try {
    await expect.poll(async () => {
      try {
        return Number(await readFile(fake.pidFile, 'utf8'));
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code === 'ENOENT') return 0;
        throw error;
      }
    }).toBeGreaterThan(0);
    const helperPID = Number(await readFile(fake.pidFile, 'utf8'));
    const identity = await captureProcessIdentity(leader.pid);
    const treeProof = await captureProcessTreeProof(identity);
    expect(treeProof.descendants.map((proof) => proof.pid)).toContain(helperPID);

    await terminateChildTreeAndWaitVerified(leader, identity, 'SIGTERM', undefined, treeProof);
    expect(await processExists(helperPID)).toBe(false);
  } finally {
    if (leader.pid) {
      try {
        process.kill(-leader.pid, 'SIGKILL');
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code !== 'ESRCH') throw error;
      }
    }
    await rm(fake.root, { recursive: true, force: true });
  }
});

test('an exiting process still holds its pid while its exe link is gone', async () => {
  test.skip(process.platform !== 'linux', 'Linux exe link');
  // A process mid-exit or a zombie has no readable exe link, but its stat
  // still carries the captured birth and group. Treating that as a changed
  // identity refused escalation for a Chromium leader that was only exiting.
  // The shell reports the child's pid at its fork, and the child leads its
  // own group only once it calls setsid, here after a pause, so the capture
  // waits for that. The exec'd parent never reaps, so the child killed
  // below stays a zombie.
  const child = 'import os, time; time.sleep(0.3); os.setsid(); os.execvp("sleep", ["sleep", "60"])';
  const parent = spawn('/bin/sh', ['-c', 'python3 -c "$0" & echo $!; exec sleep 30', child], {
    stdio: ['ignore', 'pipe', 'ignore'],
  });
  try {
    const pid = Number((await once(parent.stdout!, 'data'))[0].toString().trim());
    await expect.poll(async () => (await captureProcessIdentity(pid)).groupId).toBe(pid);
    const identity = await captureProcessIdentity(pid);
    process.kill(pid, 'SIGKILL');
    await expect.poll(async () => (await readFile(`/proc/${pid}/stat`, 'utf8')).split(') ')[1]?.[0]).toBe('Z');
    await expect(readlink(`/proc/${pid}/exe`)).rejects.toThrow();

    await expect(processHoldState(identity)).resolves.toBe('held');
    await expect(processHoldState({ ...identity, birth: `${identity.birth}1` })).resolves.toBe('changed');
    // Teardown liveness applies the same rule: an exiting process can still
    // hold files, so its data root is not reclaimed yet.
    const exited = { pid, exitCode: 0, signalCode: null } as unknown as ChildProcess;
    await expect(ownedProcessTreeAlive(exited, identity)).resolves.toBe(true);
    parent.kill('SIGKILL');
    await expect.poll(() => processHoldState(identity), { timeout: 5_000 }).toBe('released');
    await expect(ownedProcessTreeAlive(exited, identity)).resolves.toBe(false);
  } finally {
    parent.kill('SIGKILL');
  }
});

test('the watchdog samples a backend that is mid-exit and stops once it is reaped', async () => {
  test.skip(process.platform !== 'linux', 'Linux exe link and VmRSS');
  // An exiting backend has no exe link and no VmRSS but still holds its pid.
  // Reading that as a changed identity tripped the watchdog with a false
  // reason and tore the backend down. As in the test above, the backend
  // leads its own group only once it calls setsid, here after a pause, so
  // the watchdog starts once it does. The exec'd parent never reaps, so the
  // backend killed below stays a zombie until the parent is killed.
  const root = await mkdtemp(path.join(tmpdir(), 'ao-watchdog-exit-'));
  const backend = 'import os, time; time.sleep(0.3); os.setsid(); os.execvp("sleep", ["sleep", "60"])';
  const parent = spawn('/bin/sh', ['-c', 'python3 -c "$0" & echo $!; exec sleep 30', backend], {
    stdio: ['ignore', 'pipe', 'ignore'],
  });
  let closed = false;
  let watchdog: HarnessWatchdog | undefined;
  try {
    const pid = Number((await once(parent.stdout!, 'data'))[0].toString().trim());
    await expect.poll(async () => (await captureProcessIdentity(pid)).groupId).toBe(pid);
    const child = { pid, exitCode: null, signalCode: null } as unknown as ChildProcess;
    watchdog = new HarnessWatchdog({
      child,
      dataRoot: root,
      dataDir: root,
      isClosed: () => closed,
      markClosed: () => { closed = true; },
      shutdown: async () => undefined,
      closeSocket: () => undefined,
      socketOpen: () => false,
    });
    await watchdog.start(FALLBACK_MEMORY_LIMIT_BYTES);
    // Drive samples directly so each assertion covers one known state; an
    // interval sample in flight would make a direct one return early.
    watchdog.stop();
    const sampled = watchdog as unknown as {
      sample(limit: number): Promise<void>;
      timer?: ReturnType<typeof setInterval>;
    };
    process.kill(pid, 'SIGKILL');
    await expect.poll(async () => (await readFile(`/proc/${pid}/stat`, 'utf8')).split(') ')[1]?.[0], { timeout: 5_000 }).toBe('Z');
    await sampled.sample(FALLBACK_MEMORY_LIMIT_BYTES);
    expect(closed).toBe(false);

    parent.kill('SIGKILL');
    await expect.poll(() => processHoldState(watchdog!.processIdentity!), { timeout: 5_000 }).toBe('released');
    sampled.timer = setInterval(() => undefined, 60_000);
    await sampled.sample(FALLBACK_MEMORY_LIMIT_BYTES);
    expect(closed).toBe(false);
    expect(sampled.timer).toBeUndefined();
  } finally {
    watchdog?.stop();
    parent.kill('SIGKILL');
    await rm(root, { recursive: true, force: true });
  }
});

test('reaps a child that prints malformed bootstrap JSON', async () => {
  const fake = await fakeBinary(`
    const { writeFileSync } = await import('node:fs');
    writeFileSync(process.env.AO_PID_FILE, String(process.pid));
    process.stdout.write('__AO_HARNESS__:{not-json}\\n');
    setInterval(() => {}, 1000);
  `);
  try {
    await expect(launchHarness({ binary: fake.binary, dataDir: path.join(fake.root, 'data'), timeoutMs: 1_000, env: { AO_PID_FILE: fake.pidFile } })).rejects.toThrow('unparseable harness bootstrap');
    const pid = Number(await readFile(fake.pidFile, 'utf8'));
    await expect.poll(() => processExists(pid), { timeout: 5_000 }).toBe(false);
  } finally {
    await rm(fake.root, { recursive: true, force: true });
  }
});

test('reaps a child when the bootstrap WebSocket cannot connect', async () => {
  const fake = await fakeBinary(`
    const { writeFileSync } = await import('node:fs');
    const dataDirIndex = process.argv.indexOf('--data-dir');
    const dataRoot = dataDirIndex >= 0 ? process.argv[dataDirIndex + 1] : '';
    writeFileSync(process.env.AO_PID_FILE, String(process.pid));
    process.stdout.write(JSON.stringify({url:'http://127.0.0.1:1/?token=t',port:1,token:'t',dataRoot,dataDir:dataRoot+'/agent-overflow',mockProvider:'mock',pid:process.pid,version:'test'}) + '\\n');
    setInterval(() => {}, 1000);
  `);
  try {
    await expect(launchHarness({ binary: fake.binary, dataDir: path.join(fake.root, 'data'), timeoutMs: 1_000, env: { AO_PID_FILE: fake.pidFile } })).rejects.toThrow();
    const pid = Number(await readFile(fake.pidFile, 'utf8'));
    await expect.poll(() => processExists(pid), { timeout: 5_000 }).toBe(false);
  } finally {
    await rm(fake.root, { recursive: true, force: true });
  }
});

test('a launch step that never settles fails naming the step inside its bound', async () => {
  const started = Date.now();
  await expect(launchStep('connect', 200, () => new Promise<never>(() => undefined), () => 'backend pid 7: alive'))
    .rejects.toThrow(/^harness launch: connect did not finish in 0\.2 s\nbackend pid 7: alive$/);
  const elapsed = Date.now() - started;
  expect(elapsed).toBeGreaterThanOrEqual(200);
  expect(elapsed).toBeLessThan(2_000);
  await expect(launchStep('connect', 1_000, async () => 'connected')).resolves.toBe('connected');
  await expect(launchStep('connect', 1_000, async () => { throw new Error('refused'); })).rejects.toThrow(/^refused$/);
});

test('every launch step and its cleanup fit inside the worker fixture timeout', () => {
  expect(launchBudgetMs()).toBeLessThan(HARNESS_WORKER_TIMEOUT_MS);
});

test('a connect that stalls fails as a labeled launch step, not a fixture timeout', async () => {
  // Accepts the upgrade's connection and never answers it.
  const sockets = new Set<Socket>();
  const stalled = createNetServer((socket) => sockets.add(socket));
  await new Promise<void>((resolve) => stalled.listen(0, '127.0.0.1', resolve));
  const { port } = stalled.address() as AddressInfo;
  const fake = await fakeBinary(`
    const { writeFileSync } = await import('node:fs');
    const dataDirIndex = process.argv.indexOf('--data-dir');
    const dataRoot = dataDirIndex >= 0 ? process.argv[dataDirIndex + 1] : '';
    writeFileSync(process.env.AO_PID_FILE, String(process.pid));
    const port = Number(process.env.AO_STALL_PORT);
    process.stderr.write('fake backend waiting\\n');
    process.stdout.write('__AO_HARNESS__:' + JSON.stringify({url:'http://127.0.0.1:' + port + '/?token=t',port,token:'t',dataRoot,dataDir:dataRoot+'/agent-overflow',mockProvider:'mock',pid:process.pid,version:'test'}) + '\\n');
    setInterval(() => {}, 1000);
  `);
  try {
    const started = Date.now();
    const launch = launchHarness({
      binary: fake.binary,
      dataDir: path.join(fake.root, 'data'),
      env: { AO_PID_FILE: fake.pidFile, AO_STALL_PORT: String(port) },
    });
    await expect(launch).rejects.toThrow(
      new RegExp(`^harness launch: connect did not finish in ${LAUNCH_STEP_MS / 1000} s\\nbackend pid \\d+: alive\\n[^]*fake backend waiting`),
    );
    expect(Date.now() - started).toBeLessThan(LAUNCH_STEP_MS + LAUNCH_CLEANUP_MS);
    const pid = Number(await readFile(fake.pidFile, 'utf8'));
    await expect.poll(() => processExists(pid), { timeout: 5_000 }).toBe(false);
  } finally {
    for (const socket of sockets) socket.destroy();
    await new Promise<void>((resolve) => stalled.close(() => resolve()));
    await rm(fake.root, { recursive: true, force: true });
  }
});

test('reconciles an owned descendant after the bootstrap process exits', async () => {
  const fake = await fakeBinary(`
    const { spawn } = await import('node:child_process');
    const { writeFileSync } = await import('node:fs');
    const child = spawn(process.execPath, ['-e', 'setInterval(() => {}, 1000)'], { stdio: 'ignore' });
    writeFileSync(process.env.AO_PID_FILE, String(child.pid));
    const dataDirIndex = process.argv.indexOf('--data-dir');
    const dataRoot = dataDirIndex >= 0 ? process.argv[dataDirIndex + 1] : '';
    process.stdout.write(JSON.stringify({url:'http://127.0.0.1:1/?token=t',port:1,token:'t',dataRoot,dataDir:dataRoot+'/agent-overflow',mockProvider:'mock',pid:process.pid,version:'test'}) + '\\n');
  `);
  try {
    await expect(launchHarness({ binary: fake.binary, dataDir: path.join(fake.root, 'data'), timeoutMs: 1_000, env: { AO_PID_FILE: fake.pidFile } })).rejects.toThrow();
    const pid = Number(await readFile(fake.pidFile, 'utf8'));
    await expect.poll(() => processExists(pid), { timeout: 5_000 }).toBe(false);
  } finally {
    await rm(fake.root, { recursive: true, force: true });
  }
});

// The per-pid identity and the process-tree snapshot come from two
// different `ps` invocations on darwin, and the watchdog kills a harness
// whose birth marker disagrees between them. This runs both against the
// test's own process, so a parser that spells the marker differently
// (2026-09-03: `lstart` pads a single-digit day with two spaces, and the
// tree parser rejoined the split fields with one) fails here instead of
// killing every backend the suite launches.
test('the tree snapshot recognises the identity the per-pid capture took', async () => {
  const identity = await captureProcessIdentity(process.pid);
  await expect(processTreeRSS(identity)).resolves.toBeGreaterThan(0);
});

function consoleLogPath(dataRoot: string): string {
  return path.join(dataRoot, 'agent-overflow', 'logs', BackendConsoleLog.fileName);
}

// Descriptors this worker holds on `file`, removed or not. Windows cannot
// remove a root holding one, so every removal path must close it first.
async function descriptorsOn(file: string): Promise<number> {
  let count = 0;
  for (const fd of await readdir('/proc/self/fd')) {
    const target = await readlink(`/proc/self/fd/${fd}`).catch(() => '');
    if (target === file || target === `${file} (deleted)`) count += 1;
  }
  return count;
}

// launchHarness registers the console log's readline on the backend's
// stderr first. A listener added later sees each chunk after it, so once
// this one has seen `text` and the newline ending its line, the console log
// has been handed that line, which need not be in the file yet. `child` is
// private to HarnessApp; only this spec reaches it.
function stderrLine(harness: HarnessApp, text: string): Promise<void> {
  const stderr = (harness as unknown as { child: ChildProcess }).child.stderr!;
  return new Promise((resolve, reject) => {
    let pending = '';
    let seen = false;
    const finish = (error?: Error) => {
      stderr.off('data', onData);
      stderr.off('end', onEnd);
      if (error) reject(error);
      else resolve();
    };
    const onData = (chunk: Buffer) => {
      pending += chunk.toString('latin1');
      if (!seen) {
        const at = pending.indexOf(text);
        if (at === -1) {
          pending = pending.slice(-text.length);
          return;
        }
        seen = true;
        pending = pending.slice(at + text.length);
      }
      if (pending.includes('\n')) finish();
      else pending = '';
    };
    const onEnd = () => finish(new Error(`backend stderr ended before a line holding ${text}`));
    stderr.on('data', onData);
    stderr.once('end', onEnd);
  });
}

// tests/fixtures.ts calls writeDiagnostics when a test fails while holding
// the worker backend. This pins what lands beside the trace.
test('writes a backend console, launch record and own logs as diagnostics', async ({}, testInfo) => {
  const marker = `diagnostics-probe-${process.pid}-${Date.now()}`;
  const harness = await launchHarness({ env: { DIAGNOSTICS_PROBE: marker } });
  try {
    // An RPC error is logged with its text. Diagnostics start the moment
    // that line is handed to the console log, before the call's reply, and
    // a 12 MiB name (under the 16 MiB WS inbound read limit) keeps its
    // write to the file in flight then, so backend.log holds it only
    // because diagnostics flush first.
    const dir = testInfo.outputPath('diagnostics');
    const logged = stderrLine(harness, `/${marker}`);
    const rejected = expect(harness.rpc('HarnessReplayBundle', `${'x'.repeat(12 << 20)}/${marker}`, {})).rejects.toThrow(marker);
    await logged;
    await harness.writeDiagnostics(dir);
    await rejected;

    const backendLog = await readFile(path.join(dir, 'backend.log'), 'utf8');
    expect(backendLog).toContain(`/${marker}" must be a plain directory name`);
    expect(backendLog).toContain(`"pid":${harness.bootstrap.pid}`);
    expect(backendLog).toMatch(/^\[stdout\] __AO_HARNESS__:/m);
    expect(backendLog).toContain(`transport: harness mode (data dir ${harness.bootstrap.dataDir})`);

    const record = JSON.parse(await readFile(path.join(dir, 'backend-launch.json'), 'utf8')) as HarnessLaunchRecord & {
      pid: number;
      dataRoot: string;
      dataDir: string;
    };
    expect(record.pid).toBe(harness.bootstrap.pid);
    expect(record.dataRoot).toBe(harness.bootstrap.dataRoot);
    expect(record.dataDir).toBe(harness.bootstrap.dataDir);
    expect(record.args).toEqual(expect.arrayContaining(['--harness', '--data-dir', harness.bootstrap.dataRoot]));
    expect(record.harnessTiming).toBe(HARNESS_TIMING);
    // The record is the environment the backend was given, not a rebuild.
    expect(record.env).toEqual(launchEnvironment({ AO_HARNESS_TIMING: HARNESS_TIMING, DIAGNOSTICS_PROBE: marker }));
    expect(record.env.AO_HARNESS_TIMING).toBe(HARNESS_TIMING);
    expect(record.env.DIAGNOSTICS_PROBE).toBe(marker);
    expect(record.env.AO_E2E_CONTAINED).toBe('1');
    expect(record.env.PATH).toBe(process.env.PATH);

    const ownLogs = await readdir(path.join(dir, 'backend-logs'));
    expect(ownLogs).toContainEqual(expect.stringMatching(/^engine-\d{4}-\d{2}-\d{2}\.ndjson$/));
    expect(ownLogs).not.toContain(BackendConsoleLog.fileName);
    if (process.platform === 'linux') expect(await descriptorsOn(consoleLogPath(harness.bootstrap.dataRoot))).toBe(1);
  } finally {
    await harness.close();
  }
  await expect(access(harness.bootstrap.dataRoot)).rejects.toMatchObject({ code: 'ENOENT' });
  if (process.platform === 'linux') expect(await descriptorsOn(consoleLogPath(harness.bootstrap.dataRoot))).toBe(0);
});

// An agent session running the suite exports AO_IN_SESSION, and a
// developer's shell holds provider and service keys. None may reach a
// backend the suite starts.
test('a launched backend inherits only the allowlisted environment', async ({}, testInfo) => {
  // AO_HARNESS_KEEP_HOME would make the backend keep HOME. HOME is a
  // throwaway directory here, so even a backend that kept it would never
  // see the real one.
  const fakeHome = await mkdtemp(path.join(tmpdir(), 'ao-harness-fake-home-'));
  const canaries = { AO_IN_SESSION: 'canary-in-session', AO_TOKEN: 'canary-token', FAKE_SECRET: 'canary-secret', AO_HARNESS_KEEP_HOME: '1', HOME: fakeHome };
  const previous = Object.fromEntries(Object.keys(canaries).map((name) => [name, process.env[name]]));
  Object.assign(process.env, canaries);
  let harness: Awaited<ReturnType<typeof launchHarness>>;
  try {
    harness = await launchHarness();
  } finally {
    for (const [name, value] of Object.entries(previous)) {
      if (value === undefined) delete process.env[name];
      else process.env[name] = value;
    }
  }
  try {
    // The backend isolated its home rather than keeping HOME.
    expect(harness.bootstrap.homeDir).toBe(path.join(harness.bootstrap.dataRoot, 'home'));
    if (process.platform === 'linux') {
      // The backend's own exec-time environment, not the launcher's intent.
      const environ = (await readFile(`/proc/${harness.bootstrap.pid}/environ`, 'utf8')).split('\0');
      expect(environ.filter((entry) => entry.includes('canary'))).toEqual([]);
      expect(environ.filter((entry) => entry.startsWith('AO_HARNESS_KEEP_HOME='))).toEqual([]);
      expect(environ).toContain(`AO_HARNESS_TIMING=${HARNESS_TIMING}`);
      expect(environ).toContain(`PATH=${process.env.PATH}`);
    }
    const dir = testInfo.outputPath('diagnostics');
    await harness.writeDiagnostics(dir);
    const record = await readFile(path.join(dir, 'backend-launch.json'), 'utf8');
    expect(record).not.toContain('canary');
    expect((JSON.parse(record) as HarnessLaunchRecord).env.AO_HARNESS_KEEP_HOME).toBeUndefined();
  } finally {
    await harness.close();
    await rm(fakeHome, { recursive: true, force: true });
  }
});

test('the launch environment keeps the allowlist and every override', async () => {
  const source = {
    PATH: '/bin',
    HOME: '/home/dev',
    LC_ALL: 'C.UTF-8',
    AO_E2E_WORKERS: '2',
    AO_HARNESS_DEBUG: '1',
    AO_HARNESS_KEEP_HOME: '1',
    AO_MOCKPROVIDER: '/mock',
    AO_IN_SESSION: 'canary',
    AO_TOKEN: 'canary',
    AO_ENDPOINT: 'canary',
    AO_THREAD_ID: 'canary',
    AO_PROJECT: 'canary',
    ATLASSIAN_API_TOKEN: 'canary',
    ANTHROPIC_API_KEY: 'canary',
    SHELL: '/bin/zsh',
    WSL_DISTRO_NAME: 'canary',
    XDG_CONFIG_HOME: '/home/dev/.config',
    AGENT_OVERFLOW_WIN_APPDATA: 'canary',
    SystemRoot: 'C:\\Windows',
  };
  expect(launchEnvironment({ AO_PID_FILE: '/pid', HOME: '/harness-home' }, source, 'linux')).toEqual({
    PATH: '/bin',
    HOME: '/harness-home',
    LC_ALL: 'C.UTF-8',
    AO_E2E_WORKERS: '2',
    AO_HARNESS_DEBUG: '1',
    AO_MOCKPROVIDER: '/mock',
    AO_PID_FILE: '/pid',
  });
  // AO_HARNESS_KEEP_HOME would hand the backend the real HOME, so only a
  // launcher that names it passes it.
  expect(launchEnvironment({ AO_HARNESS_KEEP_HOME: '1' }, source, 'linux').AO_HARNESS_KEEP_HOME).toBe('1');
  // Windows names fold case and keep the spelling Node reports.
  const windows = launchEnvironment(
    { PATH: 'C:\\fixture;C:\\Windows' },
    { Path: 'C:\\Windows', SystemRoot: 'C:\\Windows', Temp: 'C:\\Temp', AO_TOKEN: 'canary', Ao_Harness_Keep_Home: '1' },
    'win32',
  );
  expect(windows).toEqual({ SystemRoot: 'C:\\Windows', Temp: 'C:\\Temp', PATH: 'C:\\fixture;C:\\Windows' });
});

test('a launch that cannot spawn closes its console log', async () => {
  test.skip(process.platform !== 'linux', 'the 1 KiB floor is checked before spawn only on the Linux rlimit path');
  const root = await mkdtemp(path.join(tmpdir(), 'ao-harness-console-'));
  try {
    await expect(launchHarness({ dataDir: root, memoryLimitBytes: 1 })).rejects.toThrow('at least 1 KiB');
    expect(await descriptorsOn(consoleLogPath(root))).toBe(0);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

// The Linux rlimit path execs the backend under prlimit, with no shell
// between them, so the backend itself carries the data limit, soft and hard.
test('a Linux backend runs under the data limit it was launched with', async () => {
  test.skip(process.platform !== 'linux', 'RLIMIT_DATA is applied only on the Linux fallback path');
  const harness = await launchHarness();
  try {
    const limits = await readFile(`/proc/${harness.bootstrap.pid}/limits`, 'utf8');
    const row = limits.split('\n').find((line) => line.startsWith('Max data size'));
    expect(row?.trim().split(/\s+/).slice(3, 5)).toEqual([String(FALLBACK_MEMORY_LIMIT_BYTES), String(FALLBACK_MEMORY_LIMIT_BYTES)]);
    expect(path.basename(await readlink(`/proc/${harness.bootstrap.pid}/exe`))).toBe('agent-overflow');
  } finally {
    await harness.close();
  }
});

test('flush puts every written console line in the file', async () => {
  const root = await mkdtemp(path.join(tmpdir(), 'ao-harness-console-'));
  try {
    const log = await BackendConsoleLog.open(root);
    const lines = Array.from({ length: 5_000 }, (_, index) => `line ${index}`);
    for (const line of lines) log.write(line);
    await log.flush();
    expect(await readFile(log.path, 'utf8')).toBe(`${lines.join('\n')}\n`);
    await log.close();
    log.write('after close');
    await log.flush();
    expect(await readFile(log.path, 'utf8')).toBe(`${lines.join('\n')}\n`);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

// ao-harness writes a managed run's outputs to <root>.artifacts/<runId>
// (internal/harnessrun.ArtifactRoot); harness-bench runs one against the
// worker's root.
async function writeRunArtifact(dataRoot: string): Promise<void> {
  const run = path.join(`${dataRoot}.artifacts`, 'bench-1');
  await mkdir(run, { recursive: true });
  await writeFile(path.join(run, 'bench-report.json'), '{}');
}

test('close removes an owned root and its run artifacts', async () => {
  const harness = await launchHarness();
  const artifacts = `${harness.bootstrap.dataRoot}.artifacts`;
  try {
    await writeRunArtifact(harness.bootstrap.dataRoot);
  } finally {
    await harness.close();
  }
  try {
    await expect(access(harness.bootstrap.dataRoot)).rejects.toMatchObject({ code: 'ENOENT' });
    await expect(access(artifacts)).rejects.toMatchObject({ code: 'ENOENT' });
  } finally {
    await rm(artifacts, { recursive: true, force: true });
  }
});

test('close leaves a kept data root, its console and its run artifacts in place', async () => {
  const kept = await launchHarness();
  const artifacts = `${kept.bootstrap.dataRoot}.artifacts`;
  try {
    await writeRunArtifact(kept.bootstrap.dataRoot);
    kept.keepDataRoot();
    await kept.close();
    const consoleText = await readFile(consoleLogPath(kept.bootstrap.dataRoot), 'utf8');
    expect(consoleText).toContain(`"pid":${kept.bootstrap.pid}`);
    expect(consoleText).toContain('received terminated, shutting down');
    await access(path.join(artifacts, 'bench-1', 'bench-report.json'));
  } finally {
    await rm(kept.bootstrap.dataRoot, { recursive: true, force: true });
    await rm(artifacts, { recursive: true, force: true });
  }
});

// close() returns only once the console log has written every line the
// backend printed and closed its file. Teardown's wait proves only that the
// process exited; the log's writes can still be queued. A FIFO at the
// console path holds those writes until the test reads it.
test('close waits for the console log to write every line and close', async () => {
  test.skip(process.platform === 'win32', 'holds the console log on a FIFO');
  const root = await mkdtemp(path.join(tmpdir(), 'ao-harness-drain-'));
  const fifo = consoleLogPath(root);
  await mkdir(path.dirname(fifo), { recursive: true });
  execFileSync('mkfifo', [fifo]);
  // An open reader lets the console log open the FIFO; nothing reads it yet.
  const reader = await open(fifo, constants.O_RDONLY | constants.O_NONBLOCK);
  const reported: string[] = [];
  const consoleError = console.error;
  console.error = (...args: unknown[]) => {
    reported.push(args.map(String).join(' '));
    consoleError(...args);
  };
  let harness: HarnessApp | undefined;
  try {
    harness = await launchHarness({ dataDir: root });
    const marker = `drain-probe-${process.pid}-${Date.now()}`;
    // A line longer than the FIFO's buffer leaves the console's writes waiting.
    await expect(harness.rpc('HarnessReplayBundle', `${'x'.repeat(1 << 20)}/${marker}`, {})).rejects.toThrow(marker);
    expect(await harness.stop()).toBe(true);
    let returned = false;
    const closing = harness.close().then(() => {
      returned = true;
    });
    // After a completed stop(), everything close() does on a root it does
    // not own, other than waiting for the console, settles in microtasks.
    await new Promise((resolve) => setImmediate(resolve));
    expect(returned).toBe(false);
    const drained = readFile(fifo, 'latin1');
    await closing;
    const text = await drained;
    expect(text).toContain(`/${marker}" must be a plain directory name`);
    expect(text).toContain('received terminated, shutting down');
    // launchHarness ends the log when the child's pipes close; without that,
    // close() waits out its bound and reports the drain as timed out.
    expect(reported.filter((line) => line.includes('timed out'))).toEqual([]);
  } finally {
    console.error = consoleError;
    await reader.close();
    await harness?.close();
    await rm(root, { recursive: true, force: true });
  }
});

// Runs `body` in a separate Node process that imports the harness, so what
// happens at that process's exit can be observed. `body` ends by printing
// one JSON line and calling process.exit, as a Playwright worker exits.
async function harnessScript(body: string): Promise<{ result: { root: string; pid: number }; stderr: string }> {
  const dir = await mkdtemp(path.join(tmpdir(), 'ao-harness-exit-'));
  try {
    const script = path.join(dir, 'script.mts');
    const harness = pathToFileURL(path.resolve(import.meta.dirname, '..', 'src', 'harness.ts')).href;
    await writeFile(script, `import { launchHarness } from ${JSON.stringify(harness)};\n${body}\n`);
    const child = spawn(process.execPath, ['--experimental-transform-types', '--no-warnings', script], {
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    let stdout = '';
    let stderr = '';
    child.stdout!.on('data', (chunk: Buffer) => (stdout += chunk.toString()));
    child.stderr!.on('data', (chunk: Buffer) => (stderr += chunk.toString()));
    const code = await new Promise<number | null>((resolve, reject) => {
      child.once('error', reject);
      child.once('close', resolve);
    });
    if (code !== 0) throw new Error(`harness script exited ${code}: ${stderr}`);
    return { result: JSON.parse(stdout.trim().split('\n').at(-1)!), stderr };
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

test('an owned root a spec only stopped is removed with its run artifacts when the process exits', async () => {
  const { result } = await harnessScript(`
    import { mkdirSync } from 'node:fs';
    const harness = await launchHarness();
    mkdirSync(harness.bootstrap.dataRoot + '.artifacts/bench-1', { recursive: true });
    if (!(await harness.stop())) throw new Error('stop failed');
    console.log(JSON.stringify({ root: harness.bootstrap.dataRoot, pid: harness.bootstrap.pid }));
    process.exit(0);
  `);
  try {
    await expect(access(result.root)).rejects.toMatchObject({ code: 'ENOENT' });
    await expect(access(`${result.root}.artifacts`)).rejects.toMatchObject({ code: 'ENOENT' });
  } finally {
    await rm(result.root, { recursive: true, force: true });
    await rm(`${result.root}.artifacts`, { recursive: true, force: true });
  }
});

test('an owned root whose backend was never stopped is left and reported at exit', async () => {
  test.skip(process.platform === 'win32', 'stops the orphaned backend through its Unix process group');
  const { result, stderr } = await harnessScript(`
    const harness = await launchHarness();
    console.log(JSON.stringify({ root: harness.bootstrap.dataRoot, pid: harness.bootstrap.pid }));
    process.exit(0);
  `);
  try {
    await access(result.root);
    expect(stderr).toContain(`harness data root ${result.root} left at exit: backend`);
  } finally {
    // The backend outlived the script in its own process group.
    try {
      process.kill(-result.pid, 'SIGKILL');
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== 'ESRCH') throw error;
    }
    await rm(result.root, { recursive: true, force: true });
  }
});

type ShutdownAnswer = 'close' | 'error-reply';

/**
 * A backend stand-in on a real WebSocket. On HarnessShutdown it either closes
 * the socket without a reply, as the real backend does when its shutdown wins
 * the race against the reply write, or replies with an RPC error. After a
 * close its owned process exits on its own one second later: longer than the
 * half second an unacknowledged shutdown waits before signalling, shorter than
 * the wait an acknowledged one gets.
 */
async function fakeShutdownBackend(answer: ShutdownAnswer): Promise<{
  app: HarnessApp;
  child: ChildProcess;
  close: () => Promise<void>;
}> {
  const child = spawn(
    process.execPath,
    ['-e', 'process.on("message", () => process.exit(0)); setInterval(() => {}, 1000)'],
    { detached: process.platform !== 'win32', stdio: ['ignore', 'ignore', 'ignore', 'ipc'] },
  );
  const server = createServer();
  let exitTimer: ReturnType<typeof setTimeout> | undefined;
  const sockets = new Set<Duplex>();
  server.on('upgrade', (request, socket) => {
    sockets.add(socket);
    const key = String(request.headers['sec-websocket-key']);
    const accept = createHash('sha1').update(`${key}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`).digest('base64');
    socket.write(
      'HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n' +
        `Sec-WebSocket-Accept: ${accept}\r\n\r\n`,
    );
    let buffered = Buffer.alloc(0);
    socket.on('data', (chunk: Buffer) => {
      buffered = Buffer.concat([buffered, chunk]);
      for (;;) {
        if (buffered.length < 2) return;
        let length = buffered[1] & 0x7f;
        let offset = 2;
        if (length === 126) {
          if (buffered.length < 4) return;
          length = buffered.readUInt16BE(2);
          offset = 4;
        } else if (length === 127) {
          if (buffered.length < 10) return;
          length = Number(buffered.readBigUInt64BE(2));
          offset = 10;
        }
        if (buffered.length < offset + 4 + length) return;
        const mask = buffered.subarray(offset, offset + 4);
        const payload = Buffer.from(buffered.subarray(offset + 4, offset + 4 + length));
        for (let i = 0; i < payload.length; i++) payload[i] ^= mask[i % 4];
        const opcode = buffered[0] & 0x0f;
        buffered = buffered.subarray(offset + 4 + length);
        if (opcode !== 0x1) continue;
        const frame = JSON.parse(payload.toString('utf8')) as { id: string; method: string };
        if (frame.method !== 'HarnessShutdown') continue;
        if (answer === 'error-reply') {
          const reply = Buffer.from(
            JSON.stringify({ type: 'rpc', id: frame.id, error: { code: 'internal', message: 'shutdown refused' } }),
          );
          socket.write(Buffer.concat([Buffer.from([0x81, reply.length]), reply]));
          continue;
        }
        socket.destroy();
        exitTimer = setTimeout(() => child.send('exit'), 1_000);
      }
    });
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address() as AddressInfo;
  const identity = await captureProcessIdentity(child.pid);
  const root = await mkdtemp(path.join(tmpdir(), 'ao-harness-shutdown-'));
  const consoleLog = await BackendConsoleLog.open(root);
  const app = new HarnessApp(
    child,
    {
      url: `http://127.0.0.1:${port}/`,
      port,
      token: 't',
      dataRoot: '',
      dataDir: '',
      mockProvider: '',
      mockForge: '',
      pid: child.pid ?? 0,
      version: 'test',
    },
    consoleLog,
    { binary: process.execPath, args: [], harnessTiming: '', env: {} },
    undefined,
    undefined,
    undefined,
    identity,
  );
  await app.connect();
  return {
    app,
    child,
    close: async () => {
      clearTimeout(exitTimer);
      // Upgraded sockets are no longer the server's; close would wait on them.
      for (const socket of sockets) socket.destroy();
      if (child.exitCode === null && child.signalCode === null) child.kill('SIGKILL');
      await new Promise<void>((resolve) => server.close(() => resolve()));
      await consoleLog.close();
      await rm(root, { recursive: true, force: true });
    },
  };
}

test('stopping a backend inside a test attaches its stderr tail to the test', async () => {
  const app = await launchHarness();
  await app.close();
  const attachment = test.info().attachments.find((entry) => entry.name === `backend ${app.bootstrap.pid} stderr`);
  expect(attachment?.contentType).toBe('text/plain');
  expect(attachment?.body?.toString()).toMatch(/store: schema creation reached v\d+/);
});

test('a pairing wait that times out attaches each side and quotes its slow steps', async () => {
  const slow = '2026/11/15 10:00:00 deviceclient: slow step=renew duration=10.002s outcome=timeout';
  const served = '2026/11/15 10:00:00 transport: slow step=renew duration=10.001s outcome=ok';
  const sides = {
    home: { stderrLines: () => ['transport: listening', slow] },
    remote: { stderrLines: () => ['transport: listening', served] },
  };
  await expect(connectedAfterConfirm(sides, async (wait) => {
    throw new Error(`Timed out ${wait.timeout}ms waiting for Connected`);
  })).rejects.toThrow(`Timed out 20000ms waiting for Connected\n\nslow pairing steps:\nhome: ${slow}\nremote: ${served}`);
  const attached = test.info().attachments.filter((attachment) => attachment.name.endsWith('stderr at pairing timeout'));
  expect(attached.map((attachment) => [attachment.name, attachment.body?.toString()])).toEqual([
    ['home stderr at pairing timeout', `transport: listening\n${slow}`],
    ['remote stderr at pairing timeout', `transport: listening\n${served}`],
  ]);
  await expect(connectedAfterConfirm(sides, async () => undefined)).resolves.toBeUndefined();
});

test('a backend closing the socket on HarnessShutdown is a graceful stop, not a failure', async () => {
  test.skip(process.platform === 'win32', 'Windows teardown reconciles the Job Object tree after any shutdown');
  const backend = await fakeShutdownBackend('close');
  const errors: string[] = [];
  const consoleError = console.error;
  console.error = (...args: unknown[]) => {
    errors.push(args.map(String).join(' '));
  };
  try {
    await expect(backend.app.stop()).resolves.toBe(true);
  } finally {
    console.error = consoleError;
    await backend.close();
  }
  expect(errors).toEqual([]);
  // The backend exited on its own; teardown never signalled it.
  expect(backend.child.signalCode).toBeNull();
  expect(backend.child.exitCode).toBe(0);
});

test('a HarnessShutdown error reply or a socket closed before the request stays a failure', async () => {
  const refusing = await fakeShutdownBackend('error-reply');
  try {
    await expect(refusing.app.requestShutdown()).rejects.toThrow('internal: shutdown refused');
  } finally {
    await refusing.close();
  }

  const closing = await fakeShutdownBackend('close');
  try {
    // The close answers only the shutdown; another call it cuts off fails.
    const unanswered = closing.app.rpc('HarnessInfo');
    await expect(closing.app.requestShutdown()).resolves.toBeUndefined();
    await expect(unanswered).rejects.toThrow('harness WS closed unexpectedly');
    // The socket is gone, so a second request is never written.
    await expect(closing.app.requestShutdown()).rejects.toThrow('rpc HarnessShutdown: WS is not connected');
  } finally {
    await closing.close();
  }
});
