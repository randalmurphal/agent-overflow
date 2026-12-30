import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

const script = fileURLToPath(new URL('./deploy-push-relay.sh', import.meta.url));

function parseJson(mode, payload) {
  return execFileSync('bash', [script, '--parse-json', mode], {
    input: JSON.stringify(payload),
    encoding: 'utf8',
  }).trim();
}

test('extracts serving revision, AO_SOURCE_HASH env, and verify-tagged zero-traffic candidate', () => {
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

  // Reject a stale verify tag that does not match latestCreatedRevisionName.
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
