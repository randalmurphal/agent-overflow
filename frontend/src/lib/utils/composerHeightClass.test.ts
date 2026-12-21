import { describe, expect, it } from 'vitest';
import { activityHeightClass, composerHeightClass, composerJumpHeightClass } from './composerHeightClass';

describe('composerHeightClass', () => {
  it('registers one shared stylesheet rule per rounded pixel height and reuses it', () => {
    const first = composerHeightClass(132.4);
    const second = composerHeightClass(132);
    const clamped = composerHeightClass(-15);

    expect(first).toBe('ao-ch-132');
    expect(second).toBe(first);
    expect(clamped).toBe('ao-ch-0');

    const roots = document.querySelectorAll('style[data-composer-height-styles=""]');
    expect(roots).toHaveLength(1);

    const rule132 = '.ao-ch-132{--composer-height:132px}';
    const rule0 = '.ao-ch-0{--composer-height:0px}';
    const text = roots[0]?.textContent ?? '';
    expect(text.split(rule132).length).toBe(2);
    expect(text.split(rule0).length).toBe(2);
  });

  it('keeps composer, jump, and activity limits independent at the same pixel height', () => {
    const composer = composerHeightClass(180);
    const jump = composerJumpHeightClass(180);
    const activity = activityHeightClass(180);
    expect(activity).not.toBe(composer);
    expect(jump).not.toBe(composer);
    expect(jump).not.toBe(activity);
    expect(composerJumpHeightClass(180.3)).toBe(jump);
    expect(activityHeightClass(180.3)).toBe(activity);
    const css = document.querySelector('style[data-composer-height-styles]')!.textContent!;
    expect(css.split(`.${activity}{--activity-height:180px}`)).toHaveLength(2);
    expect(css.split(`.${jump}{--composer-jump-height:180px}`)).toHaveLength(2);
    expect(css).toContain(`.${composer}{--composer-height:180px}`);
  });

  it('rebuilds the stylesheet after detachment without duplicating rules', () => {
    const existing = composerHeightClass(184);
    document.querySelector('style[data-composer-height-styles=""]')?.remove();
    expect(document.querySelector('style[data-composer-height-styles=""]')).toBeNull();

    const added = composerHeightClass(216);

    const roots = document.querySelectorAll('style[data-composer-height-styles=""]');
    expect(roots).toHaveLength(1);
    const text = roots[0]?.textContent ?? '';
    const existingRule = `.${existing}{--composer-height:184px}`;
    const addedRule = `.${added}{--composer-height:216px}`;
    expect(text.split(existingRule).length).toBe(2);
    expect(text.split(addedRule).length).toBe(2);

    // Cached lookup after detachment also restores the stylesheet.
    document.querySelector('style[data-composer-height-styles=""]')?.remove();
    expect(composerHeightClass(184)).toBe(existing);
    const healed = document.querySelector('style[data-composer-height-styles=""]')?.textContent ?? '';
    expect(healed.split(existingRule).length).toBe(2);
    expect(healed.split(addedRule).length).toBe(2);
  });
});
