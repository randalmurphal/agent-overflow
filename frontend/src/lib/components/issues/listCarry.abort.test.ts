import { afterEach, describe, expect, it, vi } from 'vitest';
import { startCarry, type CarryHost } from './listCarry';

function makeRect(left: number, top: number): DOMRect {
  return {
    left, top, right: left + 100, bottom: top + 40, width: 100, height: 40, x: left, y: top,
    toJSON: () => ({}),
  } as DOMRect;
}

describe('listCarry abort lifecycle', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = '';
  });

  it('cancels a post-drop landing glide, removes the carried copy, and skips host.end on abort', async () => {
    const queued = new Map<number, FrameRequestCallback>();
    let nextId = 1;
    vi.spyOn(window, 'requestAnimationFrame').mockImplementation((cb) => {
      const id = nextId++;
      queued.set(id, cb);
      return id;
    });
    const cafSpy = vi.spyOn(window, 'cancelAnimationFrame').mockImplementation((id) => {
      queued.delete(id);
    });

    const card = document.createElement('div');
    card.textContent = 'PROJ-1';
    document.body.appendChild(card);

    const end = vi.fn();
    let resolveDrop!: (rect: DOMRect | null) => void;
    const host: CarryHost = {
      from: 'col:0',
      layout: {
        at: () => ({ list: 'col:0', slot: 0 }),
        edgeScroll: () => {},
      },
      over: () => {},
      drop: () => new Promise((resolve) => { resolveDrop = resolve; }),
      end,
    };

    const carry = startCarry(card, 10, 10, 12, 12, { grab: false, flat: true }, host);
    expect(document.querySelector('[data-testid="issues-card-carried"]')).not.toBeNull();

    carry.up(20, 20);
    resolveDrop(makeRect(100, 100));
    await Promise.resolve();
    await Promise.resolve();

    expect(queued.size).toBe(1);
    expect(document.querySelector('[data-testid="issues-card-carried"]')).not.toBeNull();

    carry.abort();
    expect(cafSpy).toHaveBeenCalled();
    expect(queued.size).toBe(0);
    expect(document.querySelector('[data-testid="issues-card-carried"]')).toBeNull();
    expect(end).not.toHaveBeenCalled();
  });
});
