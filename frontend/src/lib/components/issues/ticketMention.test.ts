// A person named in ticket text (`@[Name]`, written by
// internal/tracker/adf/inline_items.go) shows as a chip reading `@Name`,
// with its escapes read back, and is left as written where it is code or
// not a mention.

import { render, waitFor } from '@testing-library/svelte';
import { describe, expect, it } from 'vitest';
import { ticketWriteSurfaceContext } from './ticketWriteSurface';
import TicketText from './TicketText.svelte';
import { lex } from '../../markdown';
import { trackerMentionExtension } from '../../utils/trackerMention';

const TEXT = [
  'Ask @[User 1] and @[Team \\[Web\\] \\\\ Ops], then `@[In Code]`.',
  '',
  'Not one: @[] and @[open and user@example.com.',
  '',
  'The end.',
].join('\n');

describe('a mention in ticket text', () => {
  it('shows as a chip naming the person, nowhere to go', async () => {
    const { container } = render(TicketText, {
      context: ticketWriteSurfaceContext(() => true), props: {
        field: 'description', title: 'Description', markdown: TEXT, editable: false, open: null,
        onSave: async () => null, ticketKey: 'ticket', target: 'field:description', fieldName: (id: string) => id,
      },
    });
    const root = container.querySelector<HTMLElement>('[data-testid="ticket-section-text"]')!;
    await waitFor(() => expect(root.textContent).toContain('The end.'));
    const chips = Array.from(root.querySelectorAll<HTMLElement>('.md-label-chip'));
    expect(chips.map((c) => c.textContent)).toEqual(['@User 1', '@Team [Web] \\ Ops']);
    for (const chip of chips) {
      expect(chip.tagName).toBe('SPAN');
      expect(chip.hasAttribute('href')).toBe(false);
    }
    expect(root.querySelector('code')!.textContent).toBe('@[In Code]');
    expect(root.textContent).toContain('Not one: @[] and @[open and user@example.com.');
  });

  it('claims exactly the source it reads', () => {
    const chips = (source: string) => {
      const found: string[] = [];
      const walk = (tokens: readonly { type: string; raw: string; tokens?: unknown }[]) => {
        for (const t of tokens) {
          if (t.type === 'labelChip') found.push(t.raw);
          if (Array.isArray(t.tokens)) walk(t.tokens as { type: string; raw: string }[]);
        }
      };
      walk(lex(source, [trackerMentionExtension]) as unknown as { type: string; raw: string }[]);
      return found;
    };
    expect(chips('a @[User 1]b @[User\\]2] c')).toEqual(['@[User 1]', '@[User\\]2]']);
    expect(chips('line @[User\n1]')).toEqual([]);
  });
});
