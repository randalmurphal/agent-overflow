// The asset label records the native inputs that actually shipped. Comparing
// with the last commit would miss changes after a failed or skipped CI run.
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';

function git(...args) {
  return execFileSync('git', args, { encoding: 'utf8' }).trim();
}

export function nativeInputs() {
  const tree = git('ls-files', '--stage', '--', 'mobile', '.github/workflows/android-main.yml',
    'scripts/android-main.mjs', ':!mobile/*.md', ':!mobile/android/app/src/test', ':!mobile/android/app/src/debug');
  return createHash('sha256').update(tree).digest('hex');
}

export function mainBuild(base, distance) {
  // sync-release-version.sh reserves the next 10,000 for the next stable
  // release. The release merge itself is distance zero and can ship an APK.
  if (!Number.isSafeInteger(base) || base < 18 || base % 10000 !== 18 ||
      !Number.isSafeInteger(distance) || distance < 0 || distance >= 9999) {
    throw new Error('Invalid Android build range. Check the release bump and full main history.');
  }
  return base + distance + 1;
}

export function plan(release, code, hash) {
  if (release && (!release.prerelease || release.draft || release.tag_name !== 'android-main')) {
    throw new Error('android-main must be a published prerelease');
  }
  const apks = (release?.assets ?? []).flatMap(asset => {
    const match = /^agent-overflow-android-([1-9]\d*)\.apk$/.exec(asset.name);
    return match && asset.state === 'uploaded' ? [{ ...asset, code: Number(match[1]) }] : [];
  }).sort((a, b) => b.code - a.code);
  const latest = apks[0];
  if (latest && (latest.code > code || latest.label === hash)) return null;
  if (latest?.code === code) throw new Error('Android build number already published with different inputs');
  return { code, hash, create: !release, remove: apks.slice(2).map(asset => asset.name) };
}

export function checkoutBuild() {
  if (git('rev-parse', '--is-shallow-repository') !== 'false') throw new Error('Need full main history');
  const file = 'mobile/shell-build.txt';
  const base = Number(readFileSync(file, 'utf8'));
  const start = git('log', '--first-parent', '-1', '--format=%H', '--', file);
  const distance = Number(git('rev-list', '--first-parent', '--count', start + '..HEAD'));
  return mainBuild(base, distance);
}

async function main() {
  const code = checkoutBuild();
  const url = 'https://api.github.com/repos/' + process.env.GITHUB_REPOSITORY + '/releases/tags/android-main';
  const response = await fetch(url, { headers: { Authorization: 'Bearer ' + process.env.GH_TOKEN } });
  if (!response.ok && response.status !== 404) throw new Error('GitHub answered HTTP ' + response.status);
  const result = plan(response.ok ? await response.json() : null, code, nativeInputs());
  if (result) {
    console.log('code=' + result.code);
    console.log('hash=' + result.hash);
    console.log('create=' + result.create);
    console.log('remove=' + result.remove.join(' '));
  }
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) await main();
