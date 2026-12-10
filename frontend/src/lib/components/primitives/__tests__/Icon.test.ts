// Verifies the Icon primitive's contract:
//   - renders the @lucide/svelte component it's handed via `icon`
//   - forwards size (as inline px) and strokeWidth (into the sprite mask)
//   - merges opacity-80 default with caller's additional classes
//   - swaps icon when the prop changes (via re-render)
//
// Since the mask-icons patch (frontend/patches, see frontend/AGENTS.md "Tests
// and dependencies"), a lucide icon renders as a CSS-mask <span>, not an
// <svg> root. The shape is an inline `mask-image: url(#ao-lucide-N)` into the
// patch's hidden <svg data-mask-sprite="lucide"> of <mask> elements (a
// data-URI image would cost an isolated SVG document per distinct URI) and
// the box size is inline width/height. These assertions pin that patched
// contract; if they fail against an unpatched @lucide/svelte, the patch was
// dropped or failed to apply.

import { describe, expect, it } from 'vitest';
import { render } from '@testing-library/svelte';
import Search from '@lucide/svelte/icons/search';
import X from '@lucide/svelte/icons/x';
import Icon from '../Icon.svelte';

describe('<Icon>', () => {
  it('renders the passed lucide component as a mask span, not an svg root', () => {
    const { container } = render(Icon, { props: { icon: Search } });
    expect(container.querySelector('svg')).toBeNull();
    const span = container.querySelector('span.lucide-icon');
    expect(span).not.toBeNull();
    expect(span!.classList.contains('lucide-search')).toBe(true);
    expect(span!.getAttribute('style') ?? '').toMatch(/mask-image:\s*url\(/);
  });

  it.each([
    { name: 'defaults to size=16', props: { icon: Search }, px: 16 },
    { name: 'forwards a custom size as inline px width/height', props: { icon: Search, size: 12 }, px: 12 },
  ])('$name', ({ props, px }) => {
    const { container } = render(Icon, { props });
    const style = container.querySelector('span.lucide-icon')!.getAttribute('style') ?? '';
    expect(style).toContain(`width: ${px}px`);
    expect(style).toContain(`height: ${px}px`);
  });

  it('forwards a custom strokeWidth into the registered sprite mask', () => {
    const { container } = render(Icon, { props: { icon: Search, strokeWidth: 1.5 } });
    const style = container.querySelector('span.lucide-icon')!.getAttribute('style') ?? '';
    const ref = /mask-image:\s*url\(\s*["']?#(ao-lucide-\d+)/.exec(style);
    expect(ref).not.toBeNull();
    const mask = document.getElementById(ref![1]);
    expect(mask).not.toBeNull();
    expect(mask!.closest('[data-mask-sprite="lucide"]')).not.toBeNull();
    expect(mask!.querySelector('g')!.getAttribute('stroke-width')).toBe('1.5');
  });

  it('reuses one sprite mask across mounts of the same icon', () => {
    const a = render(Icon, { props: { icon: Search } });
    const b = render(Icon, { props: { icon: Search } });
    const refOf = (c: Element) =>
      /mask-image:\s*url\(\s*["']?(#ao-lucide-\d+)/.exec(
        c.querySelector('span.lucide-icon')!.getAttribute('style') ?? '',
      )?.[1];
    expect(refOf(a.container)).toBeDefined();
    expect(refOf(a.container)).toBe(refOf(b.container));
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
