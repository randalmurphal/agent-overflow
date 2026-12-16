import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import '../../../app.css';
import { cleanup, fireEvent, render, waitFor } from '@testing-library/svelte';
import SessionDivider from './SessionDivider.svelte';
import { makeItem } from '../../../test/helpers/chat';
import { resetBindingMocks, setBindingMock } from '../../../test/mocks/bindings-app';

describe('session opening disclosure', () => {
  beforeEach(resetBindingMocks);
  afterEach(cleanup);

  it('bounds a long opening block and scrolls it in place', async () => {
    const opening = Array.from({ length: 120 }, (_, index) => `- fact ${index}`).join('\n');
    setBindingMock('GetPayloadData', async () => ({ data: opening }));
    const item = makeItem({
      kind: 'session',
      role: 'system',
      status: 'completed',
      summary: 'New session: claude claude-opus-4-7 -> codex gpt-5.4',
      meta: JSON.stringify({ from: { provider: 'claude', model: 'claude-opus-4-7' }, to: { provider: 'codex', model: 'gpt-5.4' } }),
      payloadId: 'session-row',
      payloadKind: 'session_facts',
    });

    const { getByTestId } = render(SessionDivider, { props: { item } });
    await fireEvent.click(getByTestId('session-toggle'));
    await waitFor(() => expect(getByTestId('session-opening').textContent).toContain('fact 119'));

    const detail = getByTestId('session-detail');
    expect(detail.clientHeight).toBeLessThanOrEqual(240);
    expect(detail.scrollHeight).toBeGreaterThan(detail.clientHeight);
    expect(getComputedStyle(detail).overflowY).toBe('auto');
  });

  it('wraps a long unbroken model name inside a narrow pane', () => {
    const host = document.createElement('div');
    host.style.width = '200px';
    document.body.append(host);
    const item = makeItem({
      kind: 'session',
      role: 'system',
      status: 'completed',
      summary: 'New session',
      meta: JSON.stringify({ from: { provider: 'claude', model: 'claude-opus-4-7' }, to: { provider: 'codex', model: `gpt-${'x'.repeat(80)}` } }),
      payloadId: 'session-row',
      payloadKind: 'session_facts',
    });

    const { getByTestId } = render(SessionDivider, { target: host, props: { item } });

    const divider = getByTestId('session-divider');
    expect(divider.scrollWidth).toBeLessThanOrEqual(divider.clientWidth);
    expect(getByTestId('session-label').getBoundingClientRect().right).toBeLessThanOrEqual(host.getBoundingClientRect().right);
    host.remove();
  });
});
