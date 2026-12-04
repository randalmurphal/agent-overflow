import { describe, expect, it } from 'vitest';
import { render } from '@testing-library/svelte';
import APIErrorRow from './APIErrorRow.svelte';
import TimelineLeaf from './TimelineLeaf.svelte';
import type { ThreadPane } from '../../stores/thread.svelte';
import type { Item } from '../../types/models';

function makeErrorItem(
  summary: string,
  meta: Record<string, unknown>,
): Item {
  return {
    id: 'error:0:0',
    threadId: 'thread-1',
    turnIndex: 0,
    itemIndex: 1,
    kind: 'api_error',
    role: 'system',
    status: 'completed',
    summary,
    meta: JSON.stringify({ fatal: true, ...meta }),
    createdAt: 0,
    updatedAt: 0,
  } as Item;
}

describe('<APIErrorRow>', () => {
  const ANTHROPIC_BILLING = 'https://console.anthropic.com/settings/billing';

  it.each([
    { provider: 'claude', error: 'rate_limit', summary: 'Rate limit reached', copy: 'Add credits', href: ANTHROPIC_BILLING },
    { provider: 'claude', error: 'billing_error', summary: 'Billing error', copy: 'Add credits', href: ANTHROPIC_BILLING },
    { provider: 'claude', error: 'authentication_failed', summary: 'Authentication failed', copy: 'Run /login', href: undefined },
    { provider: 'claude', error: 'server_error', summary: 'Upstream 529', copy: 'Anthropic API server error', href: undefined },
    { provider: 'claude', error: 'max_output_tokens', summary: 'Reached max output tokens', copy: 'max-output-tokens cap', href: undefined },
    { provider: 'claude', error: 'unknown', summary: 'API error', copy: 'API error', href: undefined },
    { provider: 'claude-tui', error: 'server_error', summary: 'Upstream 529', copy: 'Anthropic API server error', href: undefined },
    { provider: 'claude-tui', error: 'rate_limit', summary: 'Rate limit reached', copy: 'Add credits', href: ANTHROPIC_BILLING },
  ])('renders $provider $error with Claude copy and link', ({ provider, error, summary, copy, href }) => {
    const { getByTestId } = render(APIErrorRow, {
      props: { item: makeErrorItem(summary, { api_error_enum: error }), provider },
    });
    const row = getByTestId('api-error-row');
    expect(row.dataset.errorEnum).toBe(error);
    expect(row.getAttribute('role')).toBe('alert');
    expect(row.textContent).toContain(summary);
    expect(row.textContent).toContain(copy);
    expect(row.querySelector('a')?.getAttribute('href')).toBe(href);
  });

  it.each([
    { provider: 'agy', error: 'server_error', summary: 'UNAVAILABLE (code 503)', copy: 'Antigravity API server error' },
    { provider: 'agy', error: 'rate_limit', summary: 'QUOTA_EXHAUSTED', copy: 'Quota or rate limit reached' },
    { provider: 'agy', error: 'authentication_failed', summary: 'Auth expired', copy: 'Sign in again in Settings' },
    { provider: 'agy', error: 'billing_error', summary: 'Billing issue', copy: 'Billing issue' },
    { provider: undefined, error: 'server_error', summary: 'HTTP 503', copy: 'API server error' },
    { provider: 'unknown-provider', error: 'rate_limit', summary: '429', copy: '429' },
    { provider: null, error: 'authentication_failed', summary: 'Unauthorized', copy: 'Reauthenticate to continue.' },
  ])('renders $provider $error without Anthropic copy or billing link', ({ provider, error, summary, copy }) => {
    const { getByTestId } = render(APIErrorRow, {
      props: { item: makeErrorItem(summary, { api_error_enum: error }), provider },
    });
    const row = getByTestId('api-error-row');
    expect(row.dataset.errorEnum).toBe(error);
    expect(row.textContent).toContain(summary);
    expect(row.textContent).toContain(copy);
    expect(row.textContent).not.toContain('Anthropic');
    expect(row.textContent).not.toContain('/login');
    expect(row.querySelector('a')).toBeNull();
  });

  it('prefers api_error_enum over legacy meta.error and falls back when absent', () => {
    const legacy = render(APIErrorRow, {
      props: { item: makeErrorItem('HTTP 503', { error: 'server_error' }), provider: 'agy' },
    });
    expect(legacy.getByTestId('api-error-row').dataset.errorEnum).toBe('server_error');
    expect(legacy.getByTestId('api-error-row').textContent).toContain('Antigravity API server error');
    legacy.unmount();

    const canonical = render(APIErrorRow, {
      props: {
        item: makeErrorItem('Rate limited', { api_error_enum: 'rate_limit', error: 'server_error' }),
        provider: 'agy',
      },
    });
    expect(canonical.getByTestId('api-error-row').dataset.errorEnum).toBe('rate_limit');
    expect(canonical.getByTestId('api-error-row').textContent).toContain('Quota or rate limit reached');
  });

  it('forwards thread provider from TimelineLeaf to APIErrorRow', () => {
    const item = makeErrorItem(
      'UNAVAILABLE (code 503): No capacity available for model gemini-4-neon-xhigh on the server',
      { api_error_enum: 'server_error' },
    );
    const pane = {
      thread: { id: 'thread-1', provider: 'agy' },
      items: [item],
      getItemById: (id: string) => (id === item.id ? item : undefined),
    } as unknown as ThreadPane;

    const { getByTestId } = render(TimelineLeaf, { props: { pane, item } });
    const row = getByTestId('api-error-row');
    expect(row.textContent).toContain('Antigravity API server error');
    expect(row.textContent).not.toContain('Anthropic');
  });
});
