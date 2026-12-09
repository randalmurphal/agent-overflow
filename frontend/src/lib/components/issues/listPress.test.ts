import { afterEach, describe, expect, it, vi } from 'vitest';
import type { Carry } from './listCarry';
import { createListPress, type ListPressScreen } from './listPress';

function fakeCarry(): Carry {
  return { move: vi.fn(), up: vi.fn(), cancel: vi.fn(), abort: vi.fn() };
}

function setup(carry: Carry | null = fakeCarry()) {
  const card = document.createElement('div');
  document.body.appendChild(card);
  const pickUp = vi.fn(() => carry);
  const screen: ListPressScreen<string> = {
    off: () => false,
    pressed: (target) => (card.contains(target) ? { el: card, item: 'T-1' } : null),
    pickUp,
    loadFailed: 'Could not load',
  };
  const press = createListPress(screen);
  card.addEventListener('pointerdown', (event) => press.down(event as PointerEvent));
  return { card, press, pickUp };
}

const pointer = (type: string, x: number, y = 0) =>
  new PointerEvent(type, { pointerId: 1, pointerType: 'mouse', button: 0, clientX: x, clientY: y, bubbles: true });

// A press that has moved far enough and whose carry has been picked up.
async function carrying(card: HTMLElement, pickUp: ReturnType<typeof vi.fn>): Promise<void> {
  card.dispatchEvent(pointer('pointerdown', 0));
  window.dispatchEvent(pointer('pointermove', 20));
  await vi.waitFor(() => expect(pickUp).toHaveBeenCalledTimes(1));
}

describe('createListPress', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('swallows only the click a carry release raises', async () => {
    const { card, press, pickUp } = setup();
    await carrying(card, pickUp);
    window.dispatchEvent(pointer('pointerup', 20));

    const raised = new MouseEvent('click', { bubbles: true, cancelable: true });
    card.dispatchEvent(raised);
    expect(raised.defaultPrevented).toBe(true);

    const next = new MouseEvent('click', { bubbles: true, cancelable: true });
    card.dispatchEvent(next);
    expect(next.defaultPrevented).toBe(false);
    press.destroy();
  });

  it('stops swallowing at the next task when the release raises no click', async () => {
    const { card, press, pickUp } = setup();
    await carrying(card, pickUp);
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    window.dispatchEvent(pointer('pointerup', 20));
    vi.runOnlyPendingTimers();
    vi.useRealTimers();

    const later = new MouseEvent('click', { bubbles: true, cancelable: true });
    card.dispatchEvent(later);
    expect(later.defaultPrevented).toBe(false);
    press.destroy();
  });

  it('releases every window listener when the press ends and when the screen goes', async () => {
    const add = vi.spyOn(window, 'addEventListener');
    const remove = vi.spyOn(window, 'removeEventListener');
    const { card, press, pickUp } = setup();
    const live = () => add.mock.calls.length - remove.mock.calls.length;

    card.dispatchEvent(pointer('pointerdown', 0));
    expect(live()).toBe(3);
    window.dispatchEvent(pointer('pointerup', 0));
    expect(live()).toBe(0);

    await carrying(card, pickUp);
    window.dispatchEvent(pointer('pointerup', 20));
    // The release's click swallow is still armed until the next task.
    expect(live()).toBe(1);
    press.destroy();
    expect(live()).toBe(0);

    card.dispatchEvent(pointer('pointerdown', 0));
    expect(live()).toBe(0);
  });
});
