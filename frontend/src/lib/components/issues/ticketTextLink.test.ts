// A ticket's address in ticket text reads as the ticket's key, and a
// ticket's screen takes a press on a link it opens in place.

import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import TicketMarkdown from './TicketMarkdown.svelte';
import { ticketTextLinkContext } from './ticketTextLink';
import { lex } from '../../markdown';
import { installExternalLinkDelegate } from '../../stores/externalLinks';
import { ticketLinkOf, trackerTicketLinkExtension } from '../../utils/trackerTicketLink';
import { setBindingMock } from '../../../test/mocks/bindings-app';

const JIRA = 'https://example.atlassian.net/browse/WEB-2';
const LINEAR = 'https://linear.app/example/issue/LIN-7/fix-the-thing';

function links(source: string): { raw: string; href: string; text: string }[] {
  const found: { raw: string; href: string; text: string }[] = [];
  const walk = (tokens: readonly { type: string; raw: string; href?: string; text?: string; tokens?: unknown }[]) => {
    for (const t of tokens) {
      if (t.type === 'link') found.push({ raw: t.raw, href: t.href ?? '', text: t.text ?? '' });
      else if (Array.isArray(t.tokens)) walk(t.tokens as { type: string; raw: string }[]);
    }
  };
  walk(lex(source, [trackerTicketLinkExtension]) as unknown as { type: string; raw: string }[]);
  return found;
}

describe('a ticket\'s address', () => {
  it('names its key and the address before it', () => {
    expect(ticketLinkOf(`${JIRA}#icft=WEB-2`)).toEqual({ key: 'WEB-2', base: 'https://example.atlassian.net/browse/' });
    expect(ticketLinkOf(LINEAR)).toEqual({ key: 'LIN-7', base: 'https://linear.app/example/issue/' });
    for (const other of ['https://example.com/page', 'https://example.atlassian.net/browse/', 'https://example.atlassian.net/browse/WEB-2/more', `see ${JIRA}`]) {
      expect(ticketLinkOf(other)).toBeNull();
    }
  });

  it('reads as the key when it is the whole link: a card, a bare address, or its own words', () => {
    expect(links(`See <${JIRA}#icft=WEB-2> first.`)).toEqual([{ raw: `<${JIRA}#icft=WEB-2>`, href: `${JIRA}#icft=WEB-2`, text: 'WEB-2' }]);
    expect(links(`See ${JIRA}. Then ${LINEAR}, done`)).toEqual([
      { raw: JIRA, href: JIRA, text: 'WEB-2' },
      { raw: LINEAR, href: LINEAR, text: 'LIN-7' },
    ]);
    expect(links(`[${JIRA}](${JIRA})`)).toEqual([{ raw: `[${JIRA}](${JIRA})`, href: JIRA, text: 'WEB-2' }]);
  });

  it('leaves a link with its own words, any other address, and code as written', () => {
    expect(links(`[the fix](${JIRA})`)).toEqual([{ raw: `[the fix](${JIRA})`, href: JIRA, text: 'the fix' }]);
    expect(links('<https://example.com/browse>').map((l) => l.text)).toEqual(['https://example.com/browse']);
    expect(links(`\`${JIRA}\``)).toEqual([]);
    expect(links(`${JIRA}/attachments`).map((l) => l.text)).not.toContain('WEB-2');
  });
});

describe('a link pressed in a ticket\'s text', () => {
  let uninstall: (() => void) | null = null;
  afterEach(() => {
    uninstall?.();
    uninstall = null;
  });

  async function text(take: (href: string, ownPane: boolean) => boolean): Promise<HTMLElement> {
    uninstall = installExternalLinkDelegate();
    const { container } = render(TicketMarkdown, { context: ticketTextLinkContext(take), props: { source: `Blocked by <${JIRA}> and [the docs](https://example.com/docs).` } });
    await waitFor(() => expect(container.querySelectorAll('a[href]')).toHaveLength(2));
    return container;
  }

  it('is the screen\'s when the screen takes it, and never reaches the opener of web links', async () => {
    const external = setBindingMock('OpenExternalURL', async () => {});
    const take = vi.fn((href: string) => href === JIRA);
    const container = await text(take);
    const [ticket, docs] = [...container.querySelectorAll<HTMLAnchorElement>('a[href]')];
    expect(ticket.textContent).toBe('WEB-2');
    await fireEvent.click(ticket);
    expect(take).toHaveBeenCalledWith(JIRA, false);
    expect(external).not.toHaveBeenCalled();
    await fireEvent.click(docs);
    await waitFor(() => expect(external).toHaveBeenCalledTimes(1));
    expect(external.mock.calls[0][0]).toBe('https://example.com/docs');
  });
});
