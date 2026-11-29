// What a ticket's screen does with a link pressed in its text: it takes
// a link to a ticket of its own tracker and opens that ticket in place,
// and leaves every other link to the app's one opener of web links.

import { getContext, setContext } from 'svelte';

const KEY = Symbol('ticket-text-link');

/** Takes the link at `href` when it is the screen's to open; `ownPane`
 * asks for the ticket in a pane of its own. False leaves the link alone. */
export type TicketTextLink = (href: string, ownPane: boolean) => boolean;

/** Called by a ticket's screen during its init. */
export function setTicketTextLink(take: TicketTextLink): void {
  setContext(KEY, take);
}

/** The screen's taker for the text under it; none outside a ticket's screen. */
export function ticketTextLink(): TicketTextLink | undefined {
  return getContext<TicketTextLink | undefined>(KEY);
}

/** The context a ticket's screen sets, for mounting its text alone
 * (`mount`'s `context`). */
export function ticketTextLinkContext(take: TicketTextLink): Map<symbol, unknown> {
  return new Map([[KEY, take]]);
}
