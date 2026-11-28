import { describe, expect, it } from 'vitest';
import { findPopoverSurfaceFindings, findPopoverUses } from './popoverSurfaceSourceScan';

describe('popover surface scan', () => {
  it('reads an opening tag past the arrows and braces in its attributes', () => {
    const [use] = findPopoverUses('<p>x</p>\n<Popover anchor={a} onClose={() => { open = a > b; }} title="a > b" panel>\n  <form></form>\n</Popover>');
    expect(use.line).toBe(2);
    expect(use.tag.endsWith('panel>')).toBe(true);
    expect(use.body.trim()).toBe('<form></form>');
  });

  it('reports content with no surface and accepts each way of having one', () => {
    const bare = '<Popover {anchor} open onClose={() => { o = false; }}>\n<form class="p-3"></form>\n</Popover>';
    expect(findPopoverSurfaceFindings(bare)).toEqual(['line 1: a Popover whose content has no surface']);
    expect(findPopoverSurfaceFindings(bare.replace('}}>', '}} panel>'))).toEqual([]);
    expect(findPopoverSurfaceFindings(bare.replace('class="p-3"', 'class="p-3 shadow-menu"'))).toEqual([]);
    expect(findPopoverSurfaceFindings('<Popover {anchor} open {onClose}><Menu ariaLabel="x">…</Menu></Popover>')).toEqual([]);
  });

  it('does not take a word inside an attribute value for the panel attribute', () => {
    expect(findPopoverSurfaceFindings('<Popover {anchor} open {onClose} ariaLabel="Side panel">\n<p>x</p>\n</Popover>'))
      .toEqual(['line 1: a Popover whose content has no surface']);
  });

  it('reports an embedded Menu outside a panel popover', () => {
    const embedded = '<Popover {anchor} open {onClose}>\n<input />\n<Menu ariaLabel="x" embedded>…</Menu>\n</Popover>';
    expect(findPopoverSurfaceFindings(embedded)).toEqual(['line 1: an embedded Menu paints no surface, and its Popover has no panel']);
    expect(findPopoverSurfaceFindings(embedded.replace('{onClose}>', '{onClose} panel>'))).toEqual([]);
  });
});
