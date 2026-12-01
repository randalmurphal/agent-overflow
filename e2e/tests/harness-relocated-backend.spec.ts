// A launch of this build's backend runs this build's mock tools wherever the
// backend is. The release workflow points AO_HARNESS_BIN at the release's own
// headless binary, which sits in the release directory with no ao-mockprovider
// or ao-mockforge beside it, and the release upgrade check launches backends
// there without naming the tools (the top-up's paired-spawn peer). The spec
// boots a copy of the backend from a directory that holds nothing else.
import { copyFile, mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import * as path from 'node:path';
import { launchHarness, type HarnessApp } from '../src/harness.js';
import { productBinary } from '../src/product-process.js';
import { expect, test } from './base-test.js';

test('a backend outside bin boots on the mock tools this build wrote to bin', async () => {
  test.setTimeout(120_000);
  const dir = await mkdtemp(path.join(tmpdir(), 'ao-relocated-backend-'));
  const relocated = path.join(dir, 'agent-overflow');
  const previous = process.env.AO_HARNESS_BIN;
  let harness: HarnessApp | undefined;
  try {
    await copyFile(productBinary('agent-overflow'), relocated);
    process.env.AO_HARNESS_BIN = relocated;
    harness = await launchHarness();
    expect(harness.bootstrap.mockProvider).toBe(productBinary('ao-mockprovider'));
    expect(harness.bootstrap.mockForge).toBe(productBinary('ao-mockforge'));
  } finally {
    if (previous === undefined) delete process.env.AO_HARNESS_BIN;
    else process.env.AO_HARNESS_BIN = previous;
    await harness?.close();
    await rm(dir, { recursive: true, force: true });
  }
});
