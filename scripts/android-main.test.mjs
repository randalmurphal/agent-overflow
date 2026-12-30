import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { checkoutBuild, mainBuild, nativeInputs, plan } from './android-main.mjs';

test('publish compares with the highest uploaded main APK and retains two older downloads', () => {
  const asset = (code, label) => ({ name: `agent-overflow-android-${code}.apk`, state: 'uploaded', label });
  const feed = { tag_name: 'android-main', prerelease: true, draft: false,
    assets: [asset(10), asset(13, 'same'), { ...asset(15), state: 'starter' }, asset(11), asset(12)] };
  assert.equal(plan(null, 14, 'new').create, true);
  assert.equal(plan(feed, 14, 'same'), null);
  assert.equal(plan(feed, 12, 'old run'), null);
  assert.throws(() => plan(feed, 13, 'different'), /already published/);
  assert.throws(() => plan({ ...feed, draft: true }, 14, 'new'), /prerelease/);
  assert.deepEqual(plan(feed, 14, 'new'), {
    code: 14, hash: 'new', create: false, remove: [asset(11).name, asset(10).name],
  });
});

test('main never reaches the next release number or accepts an incremental bump', () => {
  assert.equal(mainBuild(18, 9998), 10017);
  assert.throws(() => mainBuild(18, 9999));
  assert.throws(() => mainBuild(19, 0));
});

test('sync bumps once and a release merged from an older commit republishes the native changes', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'android-main-'));
  const repo = process.cwd();
  t.after(() => {
    process.chdir(repo);
    rmSync(dir, { recursive: true, force: true });
  });
  for (const file of ['scripts/sync-release-version.sh', 'build/config.yml', 'build/darwin/Info.plist',
    'build/darwin/Info.dev.plist', 'build/linux/nfpm/nfpm.yaml', 'build/windows/info.json',
    'build/windows/wails.exe.manifest', 'frontend/package.json']) {
    mkdirSync(join(dir, dirname(file)), { recursive: true });
    copyFileSync(new URL('../' + file, import.meta.url), join(dir, file));
  }
  process.chdir(dir);
  const git = (...args) => execFileSync('git', ['-c', 'user.name=test', '-c', 'user.email=test@example.org',
    '-c', 'commit.gpgSign=false', ...args], { stdio: 'pipe' });
  function commit(message) {
    git('add', '.');
    git('commit', '-m', message);
  }
  git('init', '-b', 'main');
  mkdirSync('mobile');
  writeFileSync('mobile/shell-build.txt', '18\n');
  commit('base');
  git('branch', 'stable');
  const base = nativeInputs();
  writeFileSync('mobile/AGENTS.md', 'guide');
  writeFileSync('frontend/index.html', 'ui');
  commit('documentation and web only');
  assert.equal(nativeInputs(), base);
  writeFileSync('mobile/build.gradle', 'new');
  commit('native');
  const published = nativeInputs();
  assert.notEqual(published, base);
  assert.equal(checkoutBuild(), 21);
  git('switch', 'stable');
  for (let i = 0; i < 2; i++) execFileSync('sh', ['scripts/sync-release-version.sh', '99.77.11']);
  assert.equal(readFileSync('mobile/shell-build.txt', 'utf8'), '10018\n');
  commit('release');
  git('switch', 'main');
  git('merge', '--no-edit', 'stable');
  assert.notEqual(nativeInputs(), published);
  assert.equal(checkoutBuild(), 10019);
});

test('repository mobile/shell-build.txt stays on a valid release base', () => {
  const base = Number(readFileSync(new URL('../mobile/shell-build.txt', import.meta.url), 'utf8'));
  assert.equal(mainBuild(base, 0), base + 1);
});
