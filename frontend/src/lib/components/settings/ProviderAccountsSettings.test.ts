import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, waitFor } from '@testing-library/svelte';
import ProviderAccountsSettings from './ProviderAccountsSettings.svelte';
import { setBindingMock } from '../../../test/mocks/bindings-app';

interface FakeAnimation {
  readonly cardId: string;
  effect: AnimationEffect | null;
  timeline: AnimationTimeline | null;
  onfinish: ((this: Animation, ev: Event) => unknown) | null;
  oncancel: ((this: Animation, ev: Event) => unknown) | null;
  cancelled: number;
  cancel(): void;
  finish(): void;
}

const FAKE_TIMELINE = { currentTime: 0 } as unknown as AnimationTimeline;
let created: FakeAnimation[] = [];

function account(id: string, overrides: Record<string, unknown> = {}) {
  return {
    id,
    provider: 'codex',
    email: `${id}@agent-overflow.test`,
    orgName: 'northwind',
    addedAt: 1,
    active: id === 'acct-1',
    generation: 1,
    needsLogin: false,
    signInRequired: false,
    autoSwitch: false,
    ...overrides,
  };
}

function expectReleased(anim: FakeAnimation, label: string): void {
  expect(anim.cancelled, `${label}: cancel()`).toBeGreaterThanOrEqual(1);
  expect(anim.effect, `${label}: effect`).toBeNull();
  expect(anim.timeline, `${label}: timeline`).toBeNull();
  expect(anim.onfinish, `${label}: onfinish`).toBeNull();
  expect(anim.oncancel, `${label}: oncancel`).toBeNull();
}

beforeEach(() => {
  created = [];
  setBindingMock('ListProviderAccounts', async () => [account('acct-1'), account('acct-2')]);
  setBindingMock('ReorderProviderAccounts', async () => undefined);

  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    const parent = this.parentElement;
    const idx = parent ? Array.prototype.indexOf.call(parent.children, this) : 0;
    return new DOMRect(0, idx * 80, 400, 72);
  });

  vi.spyOn(Element.prototype, 'animate').mockImplementation(function (this: Element) {
    const cardId = this.getAttribute('data-account-card') ?? this.tagName.toLowerCase();
    const anim: FakeAnimation = {
      cardId,
      effect: { target: this } as unknown as AnimationEffect,
      timeline: FAKE_TIMELINE,
      onfinish: null,
      oncancel: null,
      cancelled: 0,
      cancel() {
        this.cancelled += 1;
      },
      finish() {
        if (typeof this.onfinish === 'function') {
          this.onfinish.call(this as unknown as Animation, new Event('finish'));
        }
      },
    };
    created.push(anim);
    return anim as unknown as Animation;
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe('ProviderAccountsSettings reorder WAAPI release', () => {
  it('releases card settle animations on finish, on re-trigger, and on unmount', async () => {
    const view = render(ProviderAccountsSettings, { props: { provider: 'codex' } });
    const handle1 = await view.findByTestId('provider-account-reorder-acct-1');

    // 1. Reorder once and let animations complete: every animation is released.
    await fireEvent.keyDown(handle1, { key: 'ArrowDown' });
    await waitFor(() => expect(created).toHaveLength(2));
    const wave1 = created.slice();
    for (const anim of wave1) anim.finish();
    for (const anim of wave1) expectReleased(anim, `wave1 ${anim.cardId}`);

    // 2. Reorder again, then re-trigger mid-flight: wave2 is cancelled and
    // released immediately before wave3 finishes.
    await fireEvent.keyDown(handle1, { key: 'ArrowUp' });
    await waitFor(() => expect(created).toHaveLength(4));
    const wave2 = created.slice(2, 4);
    expect(wave2.every((a) => a.cancelled === 0)).toBe(true);

    await fireEvent.keyDown(handle1, { key: 'ArrowDown' });
    await waitFor(() => expect(created).toHaveLength(6));
    for (const anim of wave2) expectReleased(anim, `wave2 interrupted ${anim.cardId}`);

    // 3. Unmount while wave3 is still in flight: onDestroy cancels and releases
    // every in-flight animation.
    const wave3 = created.slice(4, 6);
    expect(wave3.every((a) => a.cancelled === 0)).toBe(true);
    view.unmount();
    for (const anim of wave3) expectReleased(anim, `wave3 unmount ${anim.cardId}`);
  });
});

describe('ProviderAccountsSettings needsLogin copy', () => {
  it('distinguishes a provider sign-out husk from missing saved credentials', async () => {
    setBindingMock('ListProviderAccounts', async () => [
      account('signed-out', { provider: 'claude', active: true, needsLogin: true, signedOut: true }),
      account('missing', { provider: 'claude', active: false, needsLogin: true, signedOut: false }),
    ]);

    const view = render(ProviderAccountsSettings, { props: { provider: 'claude' } });
    expect(await view.findByText('Claude signed out of this account.')).toBeTruthy();
    expect(await view.findByText('Its saved Claude credentials are gone.')).toBeTruthy();
  });
});
