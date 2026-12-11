// Regression suite for the "set-style-attr" hunk of the Svelte pnpm patch
// (frontend/patches/README.md).
//
// Pristine svelte: `set_css_text(element, value)` writes `element.style.cssText = value`.
// Accessing `element.style` allocates a per-element WebCore::InlineCSSStyleProperties
// wrapper and converts the element's inline style storage to MutableStyleProperties in
// WebKit, bypassing both inlineStyleCache and MatchedDeclarationsCache. Writing the
// `style` attribute via `element.setAttribute('style', value)` keeps WebKit on the
// immutable, deduplicated inlineStyleCache path.
//
// Drop the hunk when this suite passes on an unpatched release.
import { expect, it, vi } from 'vitest';
import { setSvelteStyle } from './svelte-patch-fixtures/svelteInternalRuntime';

it('writes style strings through setAttribute without accessing element.style', () => {
  // Use a plain stub instead of a happy-dom HTMLElement because happy-dom's
  // own setAttribute('style', ...) implementation reads `this.style` internally.
  const attrs = new Map<string, string>();
  const setAttribute = vi.fn((name: string, value: string) => {
    attrs.set(name, value);
  });
  const removeAttribute = vi.fn((name: string) => {
    attrs.delete(name);
  });
  const styleGetter = vi.fn(() => {
    throw new Error('set_style accessed element.style instead of setAttribute("style", ...)');
  });
  const fakeEl = {
    setAttribute,
    removeAttribute,
    getAttribute: (name: string) => attrs.get(name) ?? null,
    get style() {
      return styleGetter();
    },
  } as unknown as HTMLElement;

  setSvelteStyle(fakeEl, 'width:14px;height:14px');
  expect(styleGetter).not.toHaveBeenCalled();
  expect(setAttribute).toHaveBeenCalledWith('style', 'width:14px;height:14px');
  expect(attrs.get('style')).toBe('width:14px;height:14px');

  setSvelteStyle(fakeEl, 'top:120px');
  expect(styleGetter).not.toHaveBeenCalled();
  expect(setAttribute).toHaveBeenCalledWith('style', 'top:120px');
  expect(attrs.get('style')).toBe('top:120px');

  setSvelteStyle(fakeEl, null);
  expect(styleGetter).not.toHaveBeenCalled();
  expect(removeAttribute).toHaveBeenCalledWith('style');
  expect(attrs.has('style')).toBe(false);
});
