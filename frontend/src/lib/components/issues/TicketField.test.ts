// A ticket field's row: a value that is a web address opens it, as the
// value itself when the field takes no edit and beside the value when it
// does, and a warning is said after a value.

import { render, waitFor } from '@testing-library/svelte';
import { flushSync, mount, unmount } from 'svelte';
import { SvelteMap } from 'svelte/reactivity';
import { describe, expect, it } from 'vitest';
import TicketField, { type FieldEditor } from './TicketField.svelte';
import { ticketWriteSurfaceContext } from './ticketWriteSurface';

const URL = 'https://example.com/runbook';
const typed: FieldEditor = { kind: 'type', text: URL, input: 'text', onSave: () => {} };

function field(props: { value?: string; href?: string | null; warning?: string; editor?: FieldEditor | null; form?: boolean; emptyText?: string }) {
  const { container } = render(TicketField, {
    context: ticketWriteSurfaceContext(() => true),
    props: { label: 'Runbook', field: 'customfield_10080', value: URL, editor: null, ticketKey: 'ticket', target: 'field:customfield_10080', fieldName: (id: string) => id, ...props },
  });
  const one = (id: string) => container.querySelector<HTMLElement>(`[data-testid="${id}"]`);
  return { value: one('ticket-field-value')!, link: one('ticket-field-link') as HTMLAnchorElement | null, warning: one('ticket-field-warning') };
}

describe('a field whose value is a web address', () => {
  it('is the link when the field takes no edit', () => {
    const { value, link } = field({ href: URL });
    expect(link?.getAttribute('href')).toBe(URL);
    expect(link?.textContent).toBe(URL);
    expect(value.contains(link)).toBe(true);
  });

  it('keeps the value as the edit control and carries the link beside it', () => {
    const { value, link } = field({ href: URL, editor: typed });
    expect(value.tagName).toBe('BUTTON');
    expect(link?.getAttribute('href')).toBe(URL);
    expect(value.contains(link)).toBe(false);
    expect(link?.getAttribute('aria-label')).toBe('Open the link in Runbook');
  });

  it('shows no link for any other value', () => {
    expect(field({ value: 'Plain' }).link).toBeNull();
  });
});

describe('a field with a warning', () => {
  it('says it after the value, and not on an empty value', () => {
    expect(field({ value: 'Nov 27, 2026', warning: 'Past due' }).warning?.textContent).toBe('Past due');
    expect(field({ value: '', warning: 'Past due' }).warning).toBeNull();
  });
});

describe('a field of a form', () => {
  const pick: FieldEditor = { kind: 'pick', checked: new Set<string>(), load: async () => ({ items: [], more: false }), onPick: () => {} };

  it('draws its pick list as a control: a border and a caret', () => {
    const { value } = field({ value: '', emptyText: 'Required', editor: pick, form: true });
    expect(value.textContent?.trim()).toBe('Required');
    expect(value.className).toContain('border');
    expect(value.querySelector('.lucide-chevron-down')).not.toBeNull();
  });

  it('draws a rail field with neither', () => {
    const { value } = field({ value: '', editor: pick });
    expect(value.className).not.toContain('border');
    expect(value.querySelector('.lucide-chevron-down')).toBeNull();
  });

  it('draws a typed field with a border and no caret', () => {
    const { value } = field({ value: 'x', editor: typed, form: true });
    expect(value.className).toContain('border');
    expect(value.querySelector('.lucide-chevron-down')).toBeNull();
  });
});

describe('a field\'s pick list', () => {
  it('closes when a write disables the field, and stays open over a new value', async () => {
    const pick: FieldEditor = { kind: 'pick', checked: new Set<string>(), load: async () => ({ items: [], more: false }), onPick: () => {} };
    // Each prop is its own signal, as a parent's props are.
    const live = new SvelteMap<string, unknown>([['value', 'To Do'], ['disabled', false]]);
    const host = document.body.appendChild(document.createElement('div'));
    const app = mount(TicketField, {
      target: host,
      context: ticketWriteSurfaceContext(() => true),
      props: {
        label: 'Status', field: 'status', editor: pick, ticketKey: 'ticket', target: 'status', fieldName: (id: string) => id,
        get value() { return live.get('value') as string; },
        get disabled() { return live.get('disabled') as boolean; },
      },
    });
    try {
      const list = () => document.querySelector('[data-testid="ticket-picker-find"]');
      host.querySelector<HTMLElement>('[data-testid="ticket-field-value"]')!.click();
      flushSync();
      await waitFor(() => expect(list()).not.toBeNull());
      live.set('value', 'In Progress');
      flushSync();
      expect(list()).not.toBeNull();
      live.set('disabled', true);
      flushSync();
      expect(list()).toBeNull();
      live.set('disabled', false);
      flushSync();
      expect(list()).toBeNull();
    } finally {
      unmount(app);
      host.remove();
    }
  });
});
