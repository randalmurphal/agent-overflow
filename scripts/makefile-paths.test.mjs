import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

test('Makefile quotes path-derived tool invocations', () => {
  const makefile = readFileSync(new URL('../Makefile', import.meta.url), 'utf8');
  for (const match of makefile.matchAll(/\$\((?:GOCACHE_TRIM|NETNS)\)/g)) {
    const line = makefile.slice(0, match.index).split('\n').length;
    assert.equal(makefile[match.index - 1], '"', `Makefile:${line}: ${match[0]} needs double quotes`);
    assert.equal(makefile[match.index + match[0].length], '"', `Makefile:${line}: ${match[0]} needs double quotes`);
  }
});

test('linter install passes the complete worktree path as GOBIN', () => {
  const root = fileURLToPath(new URL('..', import.meta.url));
  const makefile = readFileSync(join(root, 'Makefile'), 'utf8');
  const version = makefile.match(/^GOLANGCI_LINT_VERSION := (\S+)$/m)?.[1];
  assert.ok(version, 'Makefile must declare the linter version');
  const temp = mkdtempSync(join(tmpdir(), 'ao-makefile-paths-'));
  try {
    const worktree = join(temp, 'work tree');
    mkdirSync(join(worktree, 'build'), { recursive: true });
    writeFileSync(join(worktree, 'Makefile'), makefile);
    for (const file of ['go-build-tool.mk', 'test-inputs.mk']) {
      copyFileSync(join(root, 'build', file), join(worktree, 'build', file));
    }
    const capture = join(temp, 'gobin');
    writeFileSync(join(temp, 'go'), '#!/bin/sh\nif [ "$1" = install ]; then printf "%s" "$GOBIN" > "$CAPTURE"; fi\n', { mode: 0o755 });
    const target = `bin/golangci-lint-${version}/golangci-lint`;
    execFileSync('make', [target], { cwd: worktree, env: { ...process.env, PATH: `${temp}:${process.env.PATH}`, CAPTURE: capture } });
    assert.equal(readFileSync(capture, 'utf8'), join(realpathSync(worktree), `bin/golangci-lint-${version}`));
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
});

function setupUpdateServiceWorktree(temp, version, fakeUname, preflightExit = 0, fakeSha = 'abc1234') {
  const root = fileURLToPath(new URL('..', import.meta.url));
  const worktree = join(temp, 'checkout');
  mkdirSync(join(worktree, 'build'), { recursive: true });
  mkdirSync(join(worktree, 'frontend', 'node_modules', '.pnpm'), { recursive: true });
  copyFileSync(join(root, 'Makefile'), join(worktree, 'Makefile'));
  for (const file of ['go-build-tool.mk', 'test-inputs.mk']) {
    copyFileSync(join(root, 'build', file), join(worktree, 'build', file));
  }
  writeFileSync(join(worktree, 'build', 'config.yml'), `info:\n  version: "${version}"\n`);
  writeFileSync(join(worktree, 'frontend', 'pnpm-lock.yaml'), 'lock\n');
  writeFileSync(join(worktree, 'frontend', 'node_modules', '.pnpm', 'lock.yaml'), 'lock\n');

  const binDir = join(temp, 'fakebin');
  mkdirSync(binDir, { recursive: true });
  const logFile = join(temp, 'events.log');
  writeFileSync(join(binDir, 'uname'), `#!/bin/sh\necho "${fakeUname}"\n`, { mode: 0o755 });
  writeFileSync(join(binDir, 'git'), `#!/bin/sh\nif [ "$1" = rev-parse ]; then echo "${fakeSha}"; exit 0; fi\nexit 1\n`, { mode: 0o755 });
  writeFileSync(join(binDir, 'pnpm'), `#!/bin/sh\necho "pnpm $*" >> "${logFile}"\n`, { mode: 0o755 });
  writeFileSync(
    join(binDir, 'go'),
    `#!/bin/sh
if [ "$1" = env ]; then
  if [ "$2" = GOFLAGS ]; then exit 0; fi
  if [ "$2" = GOHOSTOS ]; then echo linux; exit 0; fi
  if [ "$2" = GOHOSTARCH ]; then echo amd64; exit 0; fi
fi
echo "go $*" >> "${logFile}"
out=""
ver=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-o" ]; then out="$arg"; prev=""; continue; fi
  case "$arg" in
    -o) prev="-o" ;;
    -ldflags=*) ver=$(printf '%s' "$arg" | sed -n 's/.*-X main.version=\\([^ ]*\\).*/\\1/p') ;;
  esac
done
if [ -n "$out" ]; then
  cat > "$out" <<EOF
#!/bin/sh
echo "bin:\\$0:\\$*:$ver" >> "${logFile}"
if [ "\\$1" = "__service-preflight" ]; then
  if [ "${preflightExit}" -ne 0 ]; then
    echo "preflight failed" >&2
    exit ${preflightExit}
  fi
  echo '{"protocolVersion":1,"version":"$ver"}'
fi
EOF
  chmod 0755 "$out"
fi
`,
    { mode: 0o755 },
  );
  return { worktree, binDir, logFile };
}

test('make update-service fails fast on non-Linux hosts', () => {
  const temp = mkdtempSync(join(tmpdir(), 'ao-update-service-darwin-'));
  try {
    const { worktree, binDir } = setupUpdateServiceWorktree(temp, '0.0.22', 'Darwin');
    assert.throws(
      () => execFileSync('make', ['update-service'], {
        cwd: worktree,
        env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` },
        stdio: 'pipe',
      }),
      (err) => {
        assert.match(String(err.stderr), /Linux headless serve host/);
        return true;
      },
    );
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
});

test('make update-service builds, preflights, installs atomically, and updates service', () => {
  for (const [configVersion, fakeSha, wantVersion] of [
    ['0.0.22', 'abc1234', '0.0.23-dev.gabc1234'],
    ['0.1.0', '0123456', '0.1.1-dev.g0123456'],
  ]) {
    const temp = mkdtempSync(join(tmpdir(), 'ao-update-service-linux-'));
    try {
      const { worktree, binDir, logFile } = setupUpdateServiceWorktree(temp, configVersion, 'Linux', 0, fakeSha);
      const serviceBin = join(temp, 'localbin', 'agent-overflow');
      execFileSync('make', ['update-service', `SERVICE_BIN=${serviceBin}`], {
        cwd: worktree,
        env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` },
        stdio: 'pipe',
      });
      const events = readFileSync(logFile, 'utf8').trim().split('\n');
      assert.ok(events.some((line) => line === 'pnpm run build'), `missing frontend build: ${events}`);
      assert.ok(
        events.some((line) => line.includes('-tags production,nogui') && line.includes(`-X main.version=${wantVersion}`)),
        `missing nogui build with ${wantVersion}: ${events}`,
      );
      const preflightIdx = events.findIndex((line) => line.startsWith('bin:./bin/agent-overflow-headless:__service-preflight:'));
      const updateIdx = events.findIndex((line) => line === `bin:${serviceBin}:service update:${wantVersion}`);
      assert.ok(preflightIdx >= 0 && updateIdx > preflightIdx, `want preflight before service update: ${events}`);
    } finally {
      rmSync(temp, { recursive: true, force: true });
    }
  }
});

test('make update-service validates explicit SERVICE_VERSION safely', () => {
  const temp = mkdtempSync(join(tmpdir(), 'ao-update-service-ver-'));
  try {
    const { worktree, binDir } = setupUpdateServiceWorktree(temp, '0.1.0', 'Linux');
    assert.throws(
      () => execFileSync('make', ['update-service', 'SERVICE_VERSION=bad version $(id)'], {
        cwd: worktree,
        env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` },
        stdio: 'pipe',
      }),
      (err) => {
        assert.match(String(err.stderr), /invalid SERVICE_VERSION/);
        return true;
      },
    );
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
});

test('make update-service aborts before touching SERVICE_BIN when preflight fails', () => {
  const temp = mkdtempSync(join(tmpdir(), 'ao-update-service-fail-'));
  try {
    const { worktree, binDir } = setupUpdateServiceWorktree(temp, '0.1.0', 'Linux', 1);
    const serviceBin = join(temp, 'localbin', 'agent-overflow');
    mkdirSync(join(temp, 'localbin'), { recursive: true });
    writeFileSync(serviceBin, 'original-binary', { mode: 0o755 });
    assert.throws(
      () => execFileSync('make', ['update-service', `SERVICE_BIN=${serviceBin}`], {
        cwd: worktree,
        env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` },
        stdio: 'pipe',
      }),
    );
    assert.equal(readFileSync(serviceBin, 'utf8'), 'original-binary');
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
});
