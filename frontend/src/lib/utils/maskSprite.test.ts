import { describe, expect, it } from 'vitest';
import { maskSpriteClass } from './maskSprite';

describe('maskSpriteClass', () => {
  it('registers one <mask> and one shared stylesheet rule per key and reuses both', () => {
    const first = maskSpriteClass(
      'mask-sprite-unit:a',
      24,
      24,
      'fill="black"',
      '<rect width="24" height="24"/>',
    );
    const second = maskSpriteClass(
      'mask-sprite-unit:a',
      24,
      24,
      'fill="black"',
      '<rect width="24" height="24"/>',
    );

    expect(first).toMatch(/^ao-mi-\d+$/);
    expect(second).toBe(first);

    const spriteRoots = document.querySelectorAll('svg[data-mask-sprite=""]');
    expect(spriteRoots).toHaveLength(1);
    expect(document.getElementById(first)?.closest('svg[data-mask-sprite=""]')).toBe(spriteRoots[0]);

    const styleRoots = document.querySelectorAll('style[data-mask-sprite-styles=""]');
    expect(styleRoots).toHaveLength(1);
    const rule = `.${first}{-webkit-mask-image:url(#${first});mask-image:url(#${first})}`;
    expect(styleRoots[0]?.textContent).toContain(rule);
    expect(styleRoots[0]?.textContent?.split(rule).length).toBe(2);
  });

  it('rebuilds both detached sprite root and stylesheet without duplicating existing entries', () => {
    const existing = maskSpriteClass(
      'mask-sprite-unit:rebuild-a',
      24,
      24,
      'fill="black"',
      '<circle cx="12" cy="12" r="10"/>',
    );
    document.querySelector('svg[data-mask-sprite=""]')?.remove();
    document.querySelector('style[data-mask-sprite-styles=""]')?.remove();

    expect(document.getElementById(existing)).toBeNull();
    expect(document.querySelector('style[data-mask-sprite-styles=""]')).toBeNull();

    // A new registration after detachment rebuilds existing masks/rules once
    // and appends the newly registered entry once.
    const added = maskSpriteClass(
      'mask-sprite-unit:rebuild-b',
      24,
      24,
      'fill="black"',
      '<rect width="12" height="12"/>',
    );

    expect(document.querySelectorAll('svg[data-mask-sprite=""]')).toHaveLength(1);
    expect(document.querySelectorAll('style[data-mask-sprite-styles=""]')).toHaveLength(1);
    expect(document.querySelectorAll(`#${existing}`)).toHaveLength(1);
    expect(document.querySelectorAll(`#${added}`)).toHaveLength(1);

    const sheetText = document.querySelector('style[data-mask-sprite-styles=""]')?.textContent ?? '';
    const existingRule = `.${existing}{-webkit-mask-image:url(#${existing});mask-image:url(#${existing})}`;
    const addedRule = `.${added}{-webkit-mask-image:url(#${added});mask-image:url(#${added})}`;
    expect(sheetText.split(existingRule).length).toBe(2);
    expect(sheetText.split(addedRule).length).toBe(2);

    // Detaching again and calling with a cached key also self-heals.
    document.querySelector('style[data-mask-sprite-styles=""]')?.remove();
    expect(
      maskSpriteClass(
        'mask-sprite-unit:rebuild-a',
        24,
        24,
        'fill="black"',
        '<circle cx="12" cy="12" r="10"/>',
      ),
    ).toBe(existing);
    const healedText = document.querySelector('style[data-mask-sprite-styles=""]')?.textContent ?? '';
    expect(healedText.split(existingRule).length).toBe(2);
    expect(healedText.split(addedRule).length).toBe(2);
  });
});
