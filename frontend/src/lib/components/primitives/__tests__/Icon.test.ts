// Verifies the Icon primitive's contract:
//   - renders the @lucide/svelte component it's handed via `icon`
//   - forwards size (as inline rem, size / 16) and strokeWidth (into the sprite mask)
//   - merges opacity-80 default with caller's additional classes
//   - swaps icon when the prop changes (via re-render)
//
// Since the mask-icons patch (frontend/patches, see frontend/AGENTS.md "Tests
// and dependencies"), a lucide icon renders as a CSS-mask <span>, not an
// <svg> root. The shape is a stylesheet class (`ao-lucide-N` in
// `<style data-mask-sprite-styles="lucide">`) referencing the patch's hidden
// `<svg data-mask-sprite="lucide">` `<mask>` element, and the box size is
// inline width/height (with zero inline `mask-image`). These assertions pin
// that patched contract; if they fail against an unpatched @lucide/svelte,
// the patch was dropped or failed to apply.

import { describe, expect, it } from 'vitest';
import { render } from '@testing-library/svelte';
import Search from '@lucide/svelte/icons/search';
import X from '@lucide/svelte/icons/x';
import Icon from '../Icon.svelte';

function lucideMaskClassOf(span: Element): string | undefined {
  return Array.from(span.classList).find((cls) => /^ao-lucide-\d+$/.test(cls));
}

describe('<Icon>', () => {
  it('renders the passed lucide component as a stylesheet-masked span with no inline mask-image', () => {
    const { container } = render(Icon, { props: { icon: Search } });
    expect(container.querySelector('svg')).toBeNull();
    const span = container.querySelector('span.lucide-icon');
    expect(span).not.toBeNull();
    expect(span!.classList.contains('lucide-search')).toBe(true);
    const maskClass = lucideMaskClassOf(span!);
    expect(maskClass).toBeDefined();
    expect(span!.getAttribute('style') ?? '').not.toMatch(/mask-image/i);
    const sheet = document.querySelector('style[data-mask-sprite-styles="lucide"]');
    expect(sheet).not.toBeNull();
    expect(sheet!.textContent).toContain(`.${maskClass}{-webkit-mask-image:url(#${maskClass});mask-image:url(#${maskClass})}`);
  });

  it.each([
    { name: 'defaults to size=16', props: { icon: Search }, px: 16 },
    { name: 'forwards a custom size as inline rem width/height', props: { icon: Search, size: 12 }, px: 12 },
  ])('$name', ({ props, px }) => {
    const { container } = render(Icon, { props });
    const style = container.querySelector('span.lucide-icon')!.getAttribute('style') ?? '';
    expect(style).toContain(`width:${px / 16}rem`);
    expect(style).toContain(`height:${px / 16}rem`);
  });

  it('forwards a custom strokeWidth into the registered sprite mask', () => {
    const { container } = render(Icon, { props: { icon: Search, strokeWidth: 1.5 } });
    const span = container.querySelector('span.lucide-icon')!;
    const maskId = lucideMaskClassOf(span);
    expect(maskId).toBeDefined();
    const mask = document.getElementById(maskId!);
    expect(mask).not.toBeNull();
    expect(mask!.closest('[data-mask-sprite="lucide"]')).not.toBeNull();
    expect(mask!.querySelector('g')!.getAttribute('stroke-width')).toBe('1.5');
  });

  it('reuses one sprite mask class across mounts of the same icon', () => {
    const a = render(Icon, { props: { icon: Search } });
    const b = render(Icon, { props: { icon: Search } });
    const classOf = (c: Element) => lucideMaskClassOf(c.querySelector('span.lucide-icon')!);
    expect(classOf(a.container)).toBeDefined();
    expect(classOf(a.container)).toBe(classOf(b.container));
  });

  it('rebuilds the lucide stylesheet if detached from document.head', () => {
    const first = render(Icon, { props: { icon: Search } });
    const maskClass = lucideMaskClassOf(first.container.querySelector('span.lucide-icon')!)!;
    document.querySelector('style[data-mask-sprite-styles="lucide"]')?.remove();
    expect(document.querySelector('style[data-mask-sprite-styles="lucide"]')).toBeNull();

    render(Icon, { props: { icon: Search } });
    const rebuilt = document.querySelector('style[data-mask-sprite-styles="lucide"]');
    expect(rebuilt).not.toBeNull();
    expect(rebuilt!.textContent).toContain(`.${maskClass}{`);
  });

  it('applies opacity-80 by default and merges caller classes', () => {
    const { container } = render(Icon, {
      props: { icon: Search, class: 'rotate-90 custom-bonus' },
    });
    const span = container.querySelector('span.lucide-icon')!;
    expect(span.classList.contains('opacity-80')).toBe(true);
    expect(span.classList.contains('rotate-90')).toBe(true);
    expect(span.classList.contains('custom-bonus')).toBe(true);
  });

  it('renders a different lucide icon when the icon prop changes', () => {
    const { container, rerender } = render(Icon, { props: { icon: Search } });
    expect(container.querySelector('span.lucide-search')).not.toBeNull();
    rerender({ icon: X });
    expect(container.querySelector('span.lucide-x')).not.toBeNull();
  });

  it('probes each lucide component once and renders subsequent mounts directly without re-instantiating it', () => {
    let calls = 0;
    const SpyIcon = ((anchor: unknown, props: Record<string, unknown>) => {
      calls += 1;
      return (Search as unknown as (a: unknown, p: Record<string, unknown>) => unknown)(anchor, props);
    }) as typeof Search;

    for (let i = 0; i < 10; i += 1) {
      const view = render(Icon, { props: { icon: SpyIcon, size: 12 + i } });
      const span = view.container.querySelector('span.lucide-icon');
      expect(span).not.toBeNull();
      expect(span!.classList.contains('lucide-search')).toBe(true);
    }
    expect(calls).toBe(1);
  });
});
