import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import AccountSwitcher from './AccountSwitcher.svelte';
import { getToasts, removeToast } from '../../stores/toast.svelte';
import {
  getSettingsSection,
  isSettingsOpen,
  resetSettingsOverlayForTest,
} from '../../stores/settingsOverlay.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { account } from '../../../test/helpers/providerAccounts';
import type { ManagedProviderAccount } from '../../stores/bindings';
import { loadProviderAccounts } from '../../stores/providerAccounts.svelte';
import { resetStagedBackends, stageBackend } from '../../../test/helpers/backends';

const LISTING: ManagedProviderAccount[] = [
  account({ id: 'claude-a', displayName: 'Work', active: true }),
  account({ id: 'claude-b', displayName: 'Personal' }),
  account({ id: 'codex-a', provider: 'codex', displayName: 'Codex Team' }),
];

beforeEach(() => {
  for (const toast of getToasts()) removeToast(toast.id);
  setBindingMock('ListProviderAccounts', async () => LISTING);
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('<AccountSwitcher> — visibility', () => {
  it('renders nothing while closed and does not load', () => {
    const listMock = setBindingMock('ListProviderAccounts', async () => LISTING);
    const { queryByTestId } = render(AccountSwitcher, { open: false, onClose: () => {} });

    expect(queryByTestId('account-switcher')).toBeNull();
    expect(listMock).not.toHaveBeenCalled();
  });

  it('loads a fresh listing when opened and sections it per provider', async () => {
    const listMock = setBindingMock('ListProviderAccounts', async () => LISTING);
    const { findByTestId, getByTestId } = render(AccountSwitcher, {
      open: true,
      onClose: () => {},
    });

    await findByTestId('account-switcher-group-claude');
    expect(listMock).toHaveBeenCalledOnce();
    expect(getByTestId('account-switcher-group-codex')).toBeTruthy();
    expect(getByTestId('account-switcher-row-claude-a').getAttribute('data-active')).toBe('true');
    expect(getByTestId('account-switcher-row-claude-b').getAttribute('data-active')).toBe('false');
  });

  it('opens the first provider page when nothing is saved', async () => {
    setBindingMock('ListProviderAccounts', async () => []);
    resetSettingsOverlayForTest();
    const onClose = vi.fn();
    const { findByTestId } = render(AccountSwitcher, { open: true, onClose });

    const empty = await findByTestId('account-switcher-empty');
    await fireEvent.click(empty.querySelector('button') as HTMLButtonElement);

    expect(onClose).toHaveBeenCalled();
    expect(isSettingsOpen()).toBe(true);
    expect(getSettingsSection()).toBe('claude');
  });
});

describe('<AccountSwitcher> — selection', () => {
  it('switches and closes when a non-active account is picked', async () => {
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const onClose = vi.fn();
    const { findByTestId } = render(AccountSwitcher, { open: true, onClose });

    const row = await findByTestId('account-switcher-row-claude-b');
    await fireEvent.click(row.querySelector('button') as HTMLButtonElement);

    await waitFor(() => expect(switchMock).toHaveBeenCalledWith('claude', 'claude-b'));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
  });

  it('stays open when the switch fails, with the error surfaced', async () => {
    setBindingMock('SwitchProviderAccount', async () => {
      throw new Error('credential slot locked');
    });
    const onClose = vi.fn();
    const { findByTestId } = render(AccountSwitcher, { open: true, onClose });

    const row = await findByTestId('account-switcher-row-claude-b');
    await fireEvent.click(row.querySelector('button') as HTMLButtonElement);

    await waitFor(() =>
      expect(getToasts().some((t) => t.message.includes('Credential slot locked'))).toBe(true),
    );
    expect(onClose).not.toHaveBeenCalled();
  });

  it('starts a sign-in instead of a switch for a needs-login account, and shows its link', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', displayName: 'Work', active: true }),
      account({ id: 'claude-b', displayName: 'Stale', needsLogin: true }),
    ]);
    const loginMock = setBindingMock('StartProviderLogin', async () => ({
      provider: 'claude',
      phase: 'awaiting_code',
      method: 'remote',
      authorizeUrl: 'https://claude.ai/oauth/authorize?state=abc',
    }));
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const onClose = vi.fn();
    const { findByTestId } = render(AccountSwitcher, { open: true, onClose });

    const row = await findByTestId('account-switcher-row-claude-b');
    await fireEvent.click(row.querySelector('button') as HTMLButtonElement);

    await waitFor(() => expect(loginMock).toHaveBeenCalledWith('claude', expect.any(String)));
    // The picker stays open around the flow: the link it just produced is the
    // only thing that can finish the sign-in.
    const flow = await findByTestId('provider-login-flow-claude');
    expect((flow.querySelector('[data-testid="provider-login-url"]') as HTMLInputElement).value)
      .toBe('https://claude.ai/oauth/authorize?state=abc');
    expect(switchMock).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
  });

  it('shows the login countdown only for accounts near their deadline', async () => {
    const day = 24 * 60 * 60 * 1000;
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', displayName: 'Work', active: true, refreshTokenExpiresAt: Date.now() + 2 * day + 30_000 }),
      account({ id: 'claude-b', displayName: 'Personal', refreshTokenExpiresAt: Date.now() + 20 * day }),
      account({ id: 'codex-a', provider: 'codex', displayName: 'Codex Team' }),
    ]);
    const { findByTestId, queryByTestId } = render(AccountSwitcher, {
      open: true,
      onClose: () => {},
    });

    const expiring = await findByTestId('account-switcher-login-expiry-claude-a');
    expect(expiring.textContent?.trim()).toBe('Login expires in 2d');
    expect(expiring.className).toContain('text-warning');
    // Three weeks out is not news, and a countdown on every row would teach
    // people to ignore the one that matters.
    expect(queryByTestId('account-switcher-login-expiry-claude-b')).toBeNull();
    expect(queryByTestId('account-switcher-login-expiry-codex-a')).toBeNull();
  });

  it('does not open the sign-in flow when the backend declines the pick as expired', async () => {
    // The row still looks switchable (its credential is present), so the
    // verdict arrives from the switch reply. The picker reports it and stays
    // open on the now-marked row; the sign-in is the user's next click.
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', displayName: 'Work', active: true }),
      account({ id: 'claude-b', displayName: 'Personal', refreshTokenExpiresAt: 10 }),
    ]);
    const switchMock = setBindingMock('SwitchProviderAccount', async () =>
      account({ id: 'claude-b', needsLogin: true, signInRequired: true }),
    );
    const loginMock = setBindingMock('StartProviderLogin', async () => ({
      provider: 'claude',
      phase: 'awaiting_code',
      method: 'remote',
      authorizeUrl: 'https://claude.ai/oauth/authorize?state=expired',
    }));
    const onClose = vi.fn();
    const { findByTestId } = render(AccountSwitcher, { open: true, onClose });

    const row = await findByTestId('account-switcher-row-claude-b');
    await fireEvent.click(row.querySelector('button') as HTMLButtonElement);

    await waitFor(() =>
      expect(
        getToasts().some((t) => t.message.includes('The Claude login for Personal expired.')),
      ).toBe(true),
    );
    expect(switchMock).toHaveBeenCalledWith('claude', 'claude-b');
    expect(loginMock).not.toHaveBeenCalled();
    // Nothing switched, so the picker stays open on the row that now says
    // "Sign in again".
    expect(onClose).not.toHaveBeenCalled();
  });

  it('closes without an RPC when the already-active account is picked', async () => {
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const onClose = vi.fn();
    const { findByTestId } = render(AccountSwitcher, { open: true, onClose });

    const row = await findByTestId('account-switcher-row-claude-a');
    await fireEvent.click(row.querySelector('button') as HTMLButtonElement);

    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(switchMock).not.toHaveBeenCalled();
  });

  it('refreshes one account’s usage without leaving the picker', async () => {
    const refreshMock = setBindingMock('RefreshProviderAccountUsage', async () => undefined);
    // The refresh then probes who the account is.
    setBindingMock('RecheckClaudeAccount', async () => ({}));
    const onClose = vi.fn();
    const { findByTestId } = render(AccountSwitcher, { open: true, onClose });

    await fireEvent.click(await findByTestId('account-switcher-refresh-claude-b'));

    await waitFor(() => expect(refreshMock).toHaveBeenCalledWith('claude', 'claude-b'));
    expect(onClose).not.toHaveBeenCalled();
  });
  it('closes cleanly without switching when a single-account Antigravity row is picked, and still supports refresh and sign-in', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'agy-a', provider: 'agy', email: 'agy@example.com', active: true }),
    ]);
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const refreshMock = setBindingMock('RefreshProviderAccountUsage', async () => undefined);
    setBindingMock('RecheckAgyAccount', async () => ({}));
    const onClose = vi.fn();
    const view = render(AccountSwitcher, { open: true, onClose });

    const row = await view.findByTestId('account-switcher-row-agy-a');
    expect(row.querySelector('button')?.getAttribute('aria-label')).toBe('agy@example.com is active');
    await fireEvent.click(await view.findByTestId('account-switcher-refresh-agy-a'));
    await waitFor(() => expect(refreshMock).toHaveBeenCalledWith('agy', 'agy-a'));
    expect(onClose).not.toHaveBeenCalled();

    await fireEvent.click(row.querySelector('button') as HTMLButtonElement);
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(switchMock).not.toHaveBeenCalled();
    view.unmount();

    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'agy-a', provider: 'agy', email: 'agy@example.com', active: true, needsLogin: true }),
    ]);
    const loginMock = setBindingMock('StartProviderLogin', async () => ({
      provider: 'agy',
      phase: 'waiting_browser',
      method: 'browser',
    }));
    const onCloseNeedsLogin = vi.fn();
    const expiredView = render(AccountSwitcher, { open: true, onClose: onCloseNeedsLogin });
    await expiredView.findByTestId('account-switcher-sign-in-agy-a');
    const expiredRow = expiredView.getByTestId('account-switcher-row-agy-a');
    await fireEvent.click(expiredRow.querySelector('button') as HTMLButtonElement);
    await waitFor(() => expect(loginMock).toHaveBeenCalledWith('agy', expect.any(String)));
    expect(switchMock).not.toHaveBeenCalled();
    expect(onCloseNeedsLogin).not.toHaveBeenCalled();
  });
});

describe('<AccountSwitcher> — sign in again', () => {
  it('offers a sign-in in a login\'s last week and after it, without switching', async () => {
    const now = Date.now();
    setBindingMock('ListProviderAccounts', async () => [
      account({ id: 'claude-a', displayName: 'Work', active: true, needsLogin: true, refreshTokenExpiresAt: now - 60_000 }),
      account({ id: 'claude-b', displayName: 'Personal', refreshTokenExpiresAt: now + 2 * 86_400_000 }),
      account({ id: 'claude-c', displayName: 'Spare', refreshTokenExpiresAt: now + 20 * 86_400_000 }),
    ]);
    const loginMock = setBindingMock('StartProviderLogin', async () => ({
      provider: 'claude',
      phase: 'awaiting_code',
      method: 'remote',
      authorizeUrl: 'https://claude.ai/oauth/authorize?state=renew',
    }));
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const onClose = vi.fn();
    const { findByTestId, queryByTestId, getByTestId } = render(AccountSwitcher, { open: true, onClose });

    await findByTestId('account-switcher-sign-in-claude-b');
    expect(queryByTestId('account-switcher-sign-in-claude-a')).not.toBeNull();
    expect(queryByTestId('account-switcher-sign-in-claude-c')).toBeNull();
    // The selected account keeps its Active tag while it needs a sign-in.
    expect(getByTestId('account-switcher-row-claude-a').textContent).toContain('Active');

    await fireEvent.click(getByTestId('account-switcher-sign-in-claude-b'));
    await waitFor(() => expect(loginMock).toHaveBeenCalledWith('claude', expect.any(String)));
    expect(switchMock).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
  });
});

describe('<AccountSwitcher> — keyboard', () => {
  it('walks every provider’s rows with the arrow keys and selects with Enter', async () => {
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const { findByTestId, getByTestId } = render(AccountSwitcher, {
      open: true,
      onClose: () => {},
    });

    await findByTestId('account-switcher-row-codex-a');
    const list = getByTestId('account-switcher');
    // claude-a (0) → claude-b (1) → codex-a (2): arrows cross the section
    // boundary because the index is flat across groups.
    await fireEvent.keyDown(list, { key: 'ArrowDown' });
    await fireEvent.keyDown(list, { key: 'ArrowDown' });
    expect(
      getByTestId('account-switcher-row-codex-a')
        .querySelector('button')
        ?.getAttribute('aria-current'),
    ).toBe('true');

    await fireEvent.keyDown(list, { key: 'Enter' });
    await waitFor(() => expect(switchMock).toHaveBeenCalledWith('codex', 'codex-a'));
  });

  it('leaves Enter to whatever is Tab-focused inside the list', async () => {
    // The highlight stops tracking DOM focus the moment Tab moves into a row,
    // so a list-level Enter handler would switch the account the highlight
    // points at — not the one the user is standing on — and preventDefault
    // would eat the focused button's own activation.
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const refreshMock = setBindingMock('RefreshProviderAccountUsage', async () => undefined);
    // The refresh then probes who the account is.
    setBindingMock('RecheckCodexAccount', async () => ({}));
    const { findByTestId, getByTestId } = render(AccountSwitcher, {
      open: true,
      onClose: () => {},
    });

    // Park the highlight on a switchable row, then Tab away from it: the two
    // now disagree, which is exactly when acting on the highlight is wrong.
    await findByTestId('account-switcher-row-codex-a');
    await fireEvent.mouseEnter(
      getByTestId('account-switcher-row-claude-b').querySelector('button') as HTMLButtonElement,
    );
    const refresh = getByTestId('account-switcher-refresh-codex-a') as HTMLButtonElement;
    refresh.focus();
    await fireEvent.keyDown(refresh, { key: 'Enter', bubbles: true });

    expect(switchMock).not.toHaveBeenCalled();
    // The button's own activation still works.
    await fireEvent.click(refresh);
    await waitFor(() => expect(refreshMock).toHaveBeenCalledWith('codex', 'codex-a'));
  });

  it('mirrors the arrows with j and k', async () => {
    const { findByTestId, getByTestId } = render(AccountSwitcher, {
      open: true,
      onClose: () => {},
    });

    await findByTestId('account-switcher-row-codex-a');
    const list = getByTestId('account-switcher');
    await fireEvent.keyDown(list, { key: 'j' });
    expect(
      getByTestId('account-switcher-row-claude-b')
        .querySelector('button')
        ?.getAttribute('aria-current'),
    ).toBe('true');

    await fireEvent.keyDown(list, { key: 'k' });
    expect(
      getByTestId('account-switcher-row-claude-a')
        .querySelector('button')
        ?.getAttribute('aria-current'),
    ).toBe('true');
  });

  it('wraps from the first row to the last on ArrowUp', async () => {
    const { findByTestId, getByTestId } = render(AccountSwitcher, {
      open: true,
      onClose: () => {},
    });

    await findByTestId('account-switcher-row-codex-a');
    const list = getByTestId('account-switcher');
    await fireEvent.keyDown(list, { key: 'ArrowUp' });

    expect(
      getByTestId('account-switcher-row-codex-a')
        .querySelector('button')
        ?.getAttribute('aria-current'),
    ).toBe('true');
  });

  it('clamps the highlight to the last row when the list shrinks under it', async () => {
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const { findByTestId, getByTestId, queryByTestId } = render(AccountSwitcher, {
      open: true,
      onClose: () => {},
    });

    await findByTestId('account-switcher-row-codex-a');
    const list = getByTestId('account-switcher');
    await fireEvent.keyDown(list, { key: 'ArrowUp' });
    setBindingMock('ListProviderAccounts', async () => LISTING.slice(0, 2));
    await loadProviderAccounts();
    await waitFor(() => expect(queryByTestId('account-switcher-row-codex-a')).toBeNull());

    expect(
      getByTestId('account-switcher-row-claude-b')
        .querySelector('button')
        ?.getAttribute('aria-current'),
    ).toBe('true');
    await fireEvent.keyDown(list, { key: 'Enter' });
    await waitFor(() => expect(switchMock).toHaveBeenCalledWith('claude', 'claude-b'));
  });

  it('keeps the clamped highlight when the list grows back', async () => {
    const switchMock = setBindingMock('SwitchProviderAccount', async () => undefined);
    const { findByTestId, getByTestId, queryByTestId } = render(AccountSwitcher, {
      open: true,
      onClose: () => {},
    });

    await findByTestId('account-switcher-row-codex-a');
    const list = getByTestId('account-switcher');
    await fireEvent.keyDown(list, { key: 'ArrowUp' });
    setBindingMock('ListProviderAccounts', async () => LISTING.slice(0, 2));
    await loadProviderAccounts();
    await waitFor(() => expect(queryByTestId('account-switcher-row-codex-a')).toBeNull());
    setBindingMock('ListProviderAccounts', async () => LISTING);
    await loadProviderAccounts();
    await findByTestId('account-switcher-row-codex-a');

    expect(
      getByTestId('account-switcher-row-claude-b')
        .querySelector('button')
        ?.getAttribute('aria-current'),
    ).toBe('true');
    await fireEvent.keyDown(list, { key: 'Enter' });
    await waitFor(() => expect(switchMock).toHaveBeenCalledWith('claude', 'claude-b'));
  });

  it('puts the highlight back on the first row when it opens again', async () => {
    const view = render(AccountSwitcher, { open: true, onClose: () => {} });

    await view.findByTestId('account-switcher-row-codex-a');
    await fireEvent.keyDown(view.getByTestId('account-switcher'), { key: 'ArrowDown' });
    await view.rerender({ open: false, onClose: () => {} });
    await view.rerender({ open: true, onClose: () => {} });

    await view.findByTestId('account-switcher-row-codex-a');
    expect(
      view.getByTestId('account-switcher-row-claude-a')
        .querySelector('button')
        ?.getAttribute('aria-current'),
    ).toBe('true');
  });
});

describe('<AccountSwitcher> computer', () => {
  afterEach(() => resetStagedBackends());

  it('shows the selected computer again each time it opens', async () => {
    stageBackend({ id: 'laptop', name: 'Laptop' });
    const view = render(AccountSwitcher, { open: true, onClose: () => {} });
    const select = (await view.findByLabelText('Computer')) as HTMLSelectElement;
    expect(select.value).toBe('');

    await fireEvent.change(select, { target: { value: 'laptop' } });
    expect((view.getByLabelText('Computer') as HTMLSelectElement).value).toBe('laptop');
    await view.rerender({ open: false, onClose: () => {} });
    await view.rerender({ open: true, onClose: () => {} });

    expect(((await view.findByLabelText('Computer')) as HTMLSelectElement).value).toBe('');
  });
});
