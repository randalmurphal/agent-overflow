// Real-Chromium suite for a ticket's comments: a sent comment is brought
// beside the comment box in either order, and a comment's menu offers
// Edit and Delete on the person's own comments only.

import { afterEach, describe, expect, it } from 'vitest';
import { userEvent } from 'vitest/browser';
import { flushSync, mount, unmount } from 'svelte';
import { SvelteMap } from 'svelte/reactivity';
import '../../../app.css';
import TicketComments from './TicketComments.svelte';
import { ticketWriteSurfaceContext } from './ticketWriteSurface';
import type { CommentView, DetailView, WriteView } from '../../../../bindings/agent-overflow/internal/trackerapp/models';
import type { CommentOrder } from '../../stores/trackerTicketModel';
import { HOME_BACKEND } from '../../transport/backendKey';
import { setBindingMock } from '../../../test/mocks/bindings-app';
import { waitFor } from '../../../test/helpers/browserFrames';

const mounted: { app: object; host: HTMLElement }[] = [];
afterEach(() => {
  for (const { app, host } of mounted.splice(0)) {
    unmount(app);
    host.remove();
  }
});

const comment = (n: number, author = 'u1'): CommentView => ({
  id: `c${n}`, author: { id: author, name: author === 'u1' ? 'User 1' : 'User 2' }, body: [`Comment ${n}`, 'Two', 'Three', 'Four', 'Five'].join('\n\n'), created: n * 1_000,
}) as CommentView;

const SENT = 'c99';

/** The comments (newest first, as a ticket's view holds them) in a 400 tall scroller between `above` and `below` px of
 * other content. The tracker answers a sent comment as made, and the
 * ticket's detail then holds it. */
function open(order: CommentOrder, me: string | null = 'u1', comments = [5, 4, 3, 2, 1].map((n) => comment(n)), around = { above: 300, below: 0 }) {
  const host = document.createElement('div');
  host.dataset.paneScroller = '';
  host.style.cssText = 'position: fixed; top: 0; left: 0; width: 600px; height: 400px; overflow-y: auto;';
  const above = document.createElement('div');
  above.style.height = `${around.above}px`;
  const below = document.createElement('div');
  below.style.height = `${around.below}px`;
  const target = document.createElement('div');
  host.append(above, target, below);
  document.body.appendChild(host);
  const held = new SvelteMap<string, CommentView[]>([['comments', comments]]);
  setBindingMock('AddTrackerComment', async (_connection: string, input: { markdown: string }): Promise<WriteView> => {
    held.set('comments', [{ ...comment(99), id: SENT, body: input.markdown }, ...held.get('comments')!]);
    return { parts: [{ step: 'comment', state: 'applied' }] } as WriteView;
  });
  const app = mount(TicketComments, {
    target,
    context: ticketWriteSurfaceContext(() => true),
    props: {
      ctx: { key: 'ticket', ref: { backend: HOME_BACKEND, connection: 'c1', issue: '1' }, label: 'WEB-1' },
      get detail() { return { comments: held.get('comments') } as unknown as DetailView; },
      earlier: { pages: [], next: null, loading: false, error: null },
      order, onOrder: () => {}, fieldName: (id: string) => id, me,
    },
  });
  mounted.push({ app, host });
  flushSync();
  return host;
}

const box = (host: HTMLElement) => host.querySelector<HTMLElement>('[data-testid="ticket-comment-box"]')!;
const row = (host: HTMLElement, id: string) => host.querySelector<HTMLElement>(`[data-comment="${id}"]`);

async function send(host: HTMLElement): Promise<void> {
  await userEvent.fill(host.querySelector<HTMLElement>('[data-testid="ticket-comment-input"]')!, 'Sent now');
  await userEvent.click(host.querySelector<HTMLElement>('[data-testid="ticket-comment-send"]')!);
  await waitFor(() => row(host, SENT) !== null, 'the sent comment');
}

describe('a sent comment', () => {
  it('is brought over the comment box when comments run oldest first', async () => {
    const host = open('oldest');
    // The box is at the foot of the scroller, over comments the list goes on with.
    expect(row(host, 'c5')!.getBoundingClientRect().bottom).toBeGreaterThan(box(host).getBoundingClientRect().top);
    await send(host);
    await waitFor(() => Math.abs(box(host).getBoundingClientRect().top - row(host, SENT)!.getBoundingClientRect().bottom - 8) <= 1, 'the sent comment over the box');
  });

  it('is brought under the comment box when comments run newest first', async () => {
    const host = open('newest');
    host.scrollTop = host.scrollHeight;
    expect(row(host, 'c5')!.getBoundingClientRect().top).toBeLessThan(box(host).getBoundingClientRect().bottom);
    await send(host);
    await waitFor(() => Math.abs(row(host, SENT)!.getBoundingClientRect().top - box(host).getBoundingClientRect().bottom - 8) <= 1, 'the sent comment under the box');
  });

  it('leaves the scroll alone when it is already in view', async () => {
    const host = open('oldest', 'u1', [{ ...comment(1), body: 'Short' }], { above: 0, below: 600 });
    await send(host);
    await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    expect(host.scrollTop).toBe(0);
  });
});

describe("a comment's menu", () => {
  const rows = () => [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].map((el) => el.textContent?.trim());

  async function menuOf(host: HTMLElement, id: string): Promise<(string | undefined)[]> {
    row(host, id)!.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 50, clientY: 50 }));
    await waitFor(() => rows().length > 0, 'the comment menu');
    const shown = rows();
    await userEvent.keyboard('{Escape}');
    await waitFor(() => rows().length === 0, 'the menu closed');
    return shown;
  }

  it("offers Edit and Delete on the person's own comment and Copy alone on another's", async () => {
    const host = open('oldest', 'u1', [comment(2, 'u2'), comment(1, 'u1')]);
    expect(await menuOf(host, 'c1')).toEqual(['Edit', 'Delete', 'Copy text']);
    expect(await menuOf(host, 'c2')).toEqual(['Copy text']);
  });

  it('offers Edit and Delete on every comment while the account is not known', async () => {
    const host = open('oldest', null, [comment(2, 'u2')]);
    expect(await menuOf(host, 'c2')).toEqual(['Edit', 'Delete', 'Copy text']);
  });
});
