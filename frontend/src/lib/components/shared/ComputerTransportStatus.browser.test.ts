// An offline paired computer's strip in a real browser at a phone's width:
// with Connection details and Retry beside it, the sentence keeps the row's
// width instead of being squeezed into a narrow column beside the buttons.

import { afterEach, expect, it, vi } from 'vitest';
import { page } from 'vitest/browser';
import { render } from '@testing-library/svelte';
import '../../../app.css';
import ComputerTransportStatus from './ComputerTransportStatus.svelte';
import { __setBackendStatusForTest, UNREACHABLE_SETTLE_MS } from '../../stores/transportStatus.svelte';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';

const WIDTH = 360;

afterEach(() => {
  vi.useRealTimers();
  resetStagedBackends();
});

it('keeps an offline computer\'s sentence the width of the strip on a phone', async () => {
  // The strip waits out the settle time on a timer, and only that is faked.
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  await page.viewport(WIDTH, 800);
  stageBackend({ name: 'The GPU workstation in the office' });
  __setBackendStatusForTest('laptop', { status: 'reconnecting', nextAttemptAt: Date.now() + 4_000, lastConnectedAt: Date.now() - 3 * 86_400_000 });
  const host = document.createElement('div');
  host.className = 'layout-compact';
  host.style.width = `${WIDTH}px`;
  document.body.append(host);
  const view = render(ComputerTransportStatus, { target: host, props: { backend: 'laptop' } });
  await vi.advanceTimersByTimeAsync(UNREACHABLE_SETTLE_MS);
  const banner = view.getByTestId('transport-status-banner');
  const sentence = banner.querySelector('p')!;
  const details = view.getByTestId('transport-status-connection-details');
  const retry = view.getByTestId('transport-status-retry');
  const row = banner.getBoundingClientRect();
  const text = sentence.getBoundingClientRect();
  // The sentence has the row (less its padding); the buttons wrap below it.
  expect(text.width).toBeGreaterThan(row.width * 0.8);
  expect(details.getBoundingClientRect().top).toBeGreaterThanOrEqual(text.bottom);
  expect(retry.getBoundingClientRect().right).toBeLessThanOrEqual(row.right);
  expect(row.right).toBeLessThanOrEqual(WIDTH);
});
