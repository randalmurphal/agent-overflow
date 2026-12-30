import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { chmodSync, copyFileSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

const script = fileURLToPath(new URL('./deploy-push-relay.sh', import.meta.url));

function parseJson(mode, payload) {
  return execFileSync('bash', [script, '--parse-json', mode], {
    input: JSON.stringify(payload),
    encoding: 'utf8',
  }).trim();
}

test('extracts 100%-serving revision, AO_SOURCE_HASH env, and verify-tagged zero-traffic candidate', () => {
  const service = {
    status: {
      url: 'https://ao-push-relay-123.us-central1.run.app',
      latestCreatedRevisionName: 'ao-push-relay-00004-new',
      traffic: [
        { revisionName: 'ao-push-relay-00003-old', percent: 100, latestRevision: false },
        { revisionName: 'ao-push-relay-00004-new', tag: 'verify', url: 'https://verify---ao-push-relay-123.us-central1.run.app' },
      ],
    },
  };
  assert.equal(parseJson('serving-rev', service), 'ao-push-relay-00003-old');
  assert.equal(parseJson('service-url', service), 'https://ao-push-relay-123.us-central1.run.app');
  assert.equal(
    parseJson('verify-candidate', service),
    'ao-push-relay-00004-new\thttps://verify---ao-push-relay-123.us-central1.run.app',
  );

  // Split traffic (e.g. 5% new / 95% old) must NOT report a 100% serving revision.
  const split = {
    status: {
      traffic: [
        { revisionName: 'ao-push-relay-00004-new', percent: 5 },
        { revisionName: 'ao-push-relay-00003-old', percent: 95 },
      ],
    },
  };
  assert.equal(parseJson('serving-rev', split), '');

  // Reject a stale verify tag or missing latestCreatedRevisionName.
  const stale = {
    status: {
      latestCreatedRevisionName: 'ao-push-relay-00005-newer',
      traffic: [
        { revisionName: 'ao-push-relay-00003-old', percent: 100 },
        { revisionName: 'ao-push-relay-00004-oldtag', tag: 'verify', url: 'https://verify---ao-push-relay-123.us-central1.run.app' },
      ],
    },
  };
  assert.equal(parseJson('verify-candidate', stale), '');
  assert.equal(parseJson('verify-candidate', {
    status: {
      traffic: [{ revisionName: 'ao-push-relay-00004-new', tag: 'verify', url: 'https://verify---ao-push-relay-123.us-central1.run.app' }],
    },
  }), '');

  const revision = {
    spec: {
      containers: [
        {
          env: [
            { name: 'GCP_PROJECT_ID', value: 'agent-overflow-f6b7e' },
            { name: 'AO_SOURCE_HASH', value: 'abc123def4567890' },
          ],
        },
      ],
    },
  };
  assert.equal(parseJson('env-hash', revision), 'abc123def4567890');
});

test('aborts without deploying when gcloud describe fails with a transient error', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'ao-fake-gcloud-'));
  const fakeBin = join(dir, 'bin');
  const logFile = join(dir, 'calls.log');
  t.after(() => rmSync(dir, { recursive: true, force: true }));

  // Run inside an isolated clean git checkout so the test works even when the
  // developer's working tree has uncommitted edits.
  mkdirSync(fakeBin, { recursive: true });
  mkdirSync(join(dir, 'scripts'), { recursive: true });
  mkdirSync(join(dir, 'cmd', 'ao-push-relay'), { recursive: true });
  mkdirSync(join(dir, 'third_party', 'modernc-memory'), { recursive: true });
  copyFileSync(script, join(dir, 'scripts', 'deploy-push-relay.sh'));
  writeFileSync(join(dir, 'go.mod'), 'module example.com/test\n');
  writeFileSync(join(dir, 'go.sum'), '');
  writeFileSync(join(dir, 'third_party', 'modernc-memory', 'go.mod'), 'module example.com/mem\n');
  writeFileSync(join(dir, 'cmd', 'ao-push-relay', 'Dockerfile'), 'FROM scratch\n');
  execFileSync('git', ['init', '-q'], { cwd: dir });
  execFileSync('git', ['add', '.'], { cwd: dir });
  execFileSync('git', ['-c', 'user.name=test', '-c', 'user.email=test@example.org', '-c', 'commit.gpgSign=false', 'commit', '-q', '-m', 'init'], { cwd: dir });

  const fakeGcloud = join(fakeBin, 'gcloud');
  writeFileSync(fakeGcloud, `#!/usr/bin/env bash
echo "$@" >> "${logFile}"
if [[ "$*" == *"services describe"* ]]; then
  echo "ERROR: (gcloud.run.services.describe) HTTP 503 Service Unavailable" >&2
  exit 1
fi
echo "UNEXPECTED DEPLOY CALL" >&2
exit 99
`);
  chmodSync(fakeGcloud, 0o755);

  let failed = false;
  try {
    execFileSync('bash', [join(dir, 'scripts', 'deploy-push-relay.sh'), '--if-changed'], {
      cwd: dir,
      env: { ...process.env, PATH: `${fakeBin}:${process.env.PATH}` },
      encoding: 'utf8',
      stdio: 'pipe',
    });
  } catch (err) {
    failed = true;
    assert.notEqual(err.status, 0);
    assert.match(String(err.stderr), /503|refusing to fall back/);
  }
  assert.equal(failed, true);
  const calls = execFileSync('cat', [logFile], { encoding: 'utf8' });
  assert.match(calls, /services describe/);
  assert.doesNotMatch(calls, /run deploy/);
});
