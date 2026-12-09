// The Codex card's reset button placement (src/test/helpers/resetsPlacement.ts
// says what each case checks): the desktop cases of the matrix, the extra
// layouts, and what belongs to the card rather than to the limits under it,
// an open menu and confirmation, and where Tab takes focus from the menu.
// The compact cases run in ProviderAccountResetsPlacement.compactSettings and
// .compactSwitcher, on pages of their own.
import { expect, it } from 'vitest';
import { userEvent } from 'vitest/browser';
import { cleanup, waitFor } from '@testing-library/svelte';
import { getBindingMock, setBindingMock } from '../../../test/mocks/bindings-app';
import { setProviderRateLimits } from '../../stores/rateLimitsInfo.svelte';
import { CASES, FONTS, RESETS, account, cases, frames, isCompactCase, setupResetsPlacement, usageFor } from '../../../test/helpers/resetsPlacement';

const { freshHost, mountSettings, mountSwitcher, checkCase } = setupResetsPlacement();
const DESKTOP = CASES.filter((c) => !isCompactCase(c));

it.each(DESKTOP)('settings: %s', async (...c) => {
  await checkCase('settings', ...c);
});

it.each(DESKTOP)('switcher: %s', async (...c) => {
  await checkCase('switcher', ...c);
});

// A last limit with no countdown leaves no text on the line: the box takes
// a line of its own, with and without resets.
const NO_COUNTDOWN = cases([['usage without a countdown', { usage: 'no countdown' }]], [320, 1280], [13, 20], () => ['geist']);
// The narrowest viewport with two limit columns, at the largest text size,
// in every font: the box beside the last column's countdown.
const NARROW_COLUMNS = cases(
  [['active with usage', { usage: 'countdowns' }], ['usage without a countdown', { usage: 'no countdown' }]],
  [640],
  [20],
  () => FONTS,
);
it.each(NARROW_COLUMNS)('settings, two narrow columns: %s', async (...c) => {
  await checkCase('settings', ...c);
});
it.each(NARROW_COLUMNS)('switcher, two narrow columns: %s', async (...c) => {
  await checkCase('switcher', ...c);
});
it.each(NO_COUNTDOWN)('settings: %s', async (...c) => {
  await checkCase('settings', ...c);
});
it.each(NO_COUNTDOWN)('switcher: %s', async (...c) => {
  await checkCase('switcher', ...c);
});

it('gives Claude cards no box, on the Accounts page and in the switcher', async () => {
  const claude = { ...account({ provider: 'claude' }), ...RESETS };
  setBindingMock('ListProviderAccounts', async () => [claude]);
  setBindingMock('RefreshProviderAccountUsage', () => new Promise<void>(() => {}));
  usageFor('claude', 'acct-1', 'countdowns');
  const settingsCard = await mountSettings(1280, 'claude');
  expect(settingsCard.querySelector('[data-limits-last-line]')).toBeNull();
  expect(settingsCard.querySelector('[data-testid^="provider-account-resets"]')).toBeNull();
  cleanup();
  freshHost();
  const row = await mountSwitcher(1280);
  expect(row.querySelector('[data-limits-last-line]')).toBeNull();
  expect(row.querySelector('[data-testid^="provider-account-resets"]')).toBeNull();
});

const triggerOf = (mounted: HTMLElement) => waitFor(() => {
  const el = mounted.querySelector<HTMLElement>('[data-testid="provider-account-resets-acct-1"]');
  if (!el) throw new Error('no button');
  return el;
});
const resetsMenu = () => document.querySelector<HTMLElement>('[data-testid="provider-account-resets-list-acct-1"]');
const confirmDialog = () => [...document.querySelectorAll<HTMLElement>('[role="dialog"]')].find((el) => el.textContent?.includes('Use a Full reset?'));

async function mountCard(where: 'settings' | 'switcher'): Promise<HTMLElement> {
  setBindingMock('ListProviderAccounts', async () => [account(RESETS)]);
  setBindingMock('RefreshProviderAccountUsage', () => new Promise<void>(() => {}));
  setBindingMock('SpendProviderAccountReset', async () => ({ message: 'Reset used.', spent: true, readingLanded: true }));
  return where === 'settings' ? mountSettings(1280) : mountSwitcher(1280);
}

// What the person has open belongs to the card: limits appearing, changing
// and going away under an open menu or confirmation leave it open, and the
// confirmation still spends what it showed.
it.each(['settings', 'switcher'] as const)('%s: an open menu and confirmation outlive the limits under them', async (where) => {
  const mounted = await mountCard(where);
  const trigger = await triggerOf(mounted);
  trigger.click();
  const menu = await waitFor(() => resetsMenu() ?? Promise.reject(new Error('no menu')));
  for (const usage of ['countdowns', 'no countdown', null] as const) {
    if (usage === null) setProviderRateLimits({ provider: 'codex', accountId: 'acct-1', updatedAt: Date.now(), limits: [] });
    else usageFor('codex', 'acct-1', usage);
    await frames();
    expect(resetsMenu(), `the menu with limits ${usage ?? 'gone'}`).toBe(menu);
    expect(mounted.querySelector('[data-testid="provider-account-resets-acct-1"]'), 'the button').toBe(trigger);
  }
  menu.querySelector<HTMLElement>('[data-testid="provider-account-reset-use"]')!.click();
  const dialog = await waitFor(() => confirmDialog() ?? Promise.reject(new Error('no confirm')));
  for (const usage of ['countdowns', null, 'countdowns'] as const) {
    if (usage === null) setProviderRateLimits({ provider: 'codex', accountId: 'acct-1', updatedAt: Date.now(), limits: [] });
    else usageFor('codex', 'acct-1', usage);
    await frames();
    expect(confirmDialog(), `the confirmation with limits ${usage ?? 'gone'}`).toBe(dialog);
  }
  [...dialog.querySelectorAll('button')].find((el) => el.textContent?.trim() === 'Use reset')!.click();
  await waitFor(() => expect(getBindingMock('SpendProviderAccountReset')).toHaveBeenCalledWith('codex', 'acct-1', 'a', 1));
});

// The menu is portaled out of the card, so Tab from it would walk out of a
// modal around the card (the switcher); Tab and Shift+Tab close it onto its
// button instead.
it.each(['settings', 'switcher'] as const)('%s: Tab and Shift+Tab from the menu close it onto its button', async (where) => {
  const mounted = await mountCard(where);
  const trigger = await triggerOf(mounted);
  if (where === 'switcher') {
    // The switcher focuses its list as it opens.
    await waitFor(() => expect(document.activeElement?.getAttribute('data-testid')).toBe('account-switcher'));
  }
  for (const key of ['{Tab}', '{Shift>}{Tab}{/Shift}']) {
    trigger.focus();
    await userEvent.keyboard('{Enter}');
    await waitFor(() => expect(resetsMenu()?.contains(document.activeElement)).toBe(true));
    await userEvent.keyboard(key);
    await waitFor(() => expect(resetsMenu(), key).toBeNull());
    expect(document.activeElement, key).toBe(trigger);
  }
});
