// Text dimming, derived from every built-in UI theme in each mode
// it ships, through the real cascade: app.css, the theme's style element,
// the canvas probe and the CSS that consumes the result. Real Chromium,
// because the probe needs a canvas and the default palette is oklch.
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import '../../app.css';
import { render } from '@testing-library/svelte';
import ComposerInputSurface from '../components/composer/ComposerInputSurface.svelte';
import { createComposerDraftStore } from '../stores/composerDraft.svelte';
import { createThreadPane } from '../stores/thread.svelte';
import { rgbChannels, toConcreteColor } from '../utils/cssColorProbe';
import { applyThemeClass } from '../utils/theme';
import { BUILTIN_THEMES } from './builtins';
import {
  TEXT_DIM_STYLE_ID,
  TEXT_CONTRAST_FLOOR,
  REASONING_TEXT_ALPHA,
  applyTextDim,
  dimmedContrast,
  readTextDimInputs,
} from './textDim';
import { USER_THEME_STYLE_ID, applyTheme } from './themeApply.svelte';
import type { ResolvedMode } from './themeResolve';

let priorClass = '';

beforeEach(() => {
  priorClass = document.documentElement.className;
});

afterEach(() => {
  document.documentElement.className = priorClass;
  document.getElementById(USER_THEME_STYLE_ID)?.remove();
  document.getElementById(TEXT_DIM_STYLE_ID)?.remove();
});

const CASES: { themeId: string; mode: ResolvedMode }[] = BUILTIN_THEMES.filter((theme) => theme.axes.ui).flatMap(
  (theme) => {
    const modes = (['dark', 'light'] as const).filter((mode) => theme.id === 'default' || theme.variants[mode]);
    return modes.map((mode) => ({ themeId: theme.id, mode }));
  },
);

function applyBuiltin(themeId: string, mode: ResolvedMode): void {
  applyThemeClass(mode);
  applyTheme({ mode, appearance: { uiTheme: themeId, codeTheme: 'github' }, themes: [], filesStamp: 'test' });
}

function computedOpacity(className: string): string {
  const el = document.createElement('div');
  el.className = className;
  document.body.appendChild(el);
  try {
    return getComputedStyle(el).opacity;
  } finally {
    el.remove();
  }
}

describe('discarded-row dim per built-in theme', () => {
  it('covers every built-in UI theme in each mode it ships', () => {
    expect(CASES.length).toBe(15);
    expect(CASES).toContainEqual({ themeId: 'gruvbox', mode: 'dark' });
    expect(CASES).toContainEqual({ themeId: 'default', mode: 'light' });
  });

  it.each(CASES)('$themeId $mode keeps both row kinds at the floor, or undimmed', ({ themeId, mode }) => {
    applyBuiltin(themeId, mode);
    applyTextDim();
    const { fgMuted, ground } = readTextDimInputs();
    if (!fgMuted || !ground) throw new Error('Missing discarded row colors');
    const kinds = [
      { name: 'text', text: fgMuted, opacity: Number(computedOpacity('discarded-row')) },
      { name: 'reasoning', text: { ...fgMuted, a: fgMuted.a * REASONING_TEXT_ALPHA }, opacity: Number(computedOpacity('discarded-reasoning')) },
    ];
    for (const kind of kinds) {
      const undimmed = dimmedContrast(kind.text, ground, 1);
      const dimmed = dimmedContrast(kind.text, ground, kind.opacity);
      if (undimmed <= TEXT_CONTRAST_FLOOR) {
        expect(kind.opacity, `${kind.name}: ${undimmed.toFixed(2)}:1 undimmed`).toBe(1);
      } else {
        expect(dimmed, `${kind.name} at ${kind.opacity}`).toBeGreaterThanOrEqual(TEXT_CONTRAST_FLOOR);
        if (kind.opacity < 1) {
          expect(dimmedContrast(kind.text, ground, kind.opacity - 0.01), `${kind.name} is the least dim`).toBeLessThan(
            TEXT_CONTRAST_FLOOR,
          );
        }
      }
    }
  });

  it('re-derives when the theme or the mode changes', () => {
    applyBuiltin('default', 'dark');
    applyTextDim();
    const defaultDark = computedOpacity('discarded-row');
    applyBuiltin('gruvbox', 'dark');
    applyTextDim();
    const gruvboxDark = computedOpacity('discarded-row');
    applyBuiltin('default', 'light');
    applyTextDim();
    const defaultLight = computedOpacity('discarded-row');
    expect(gruvboxDark).not.toEqual(defaultDark);
    expect(defaultLight).not.toEqual(defaultDark);
    // One element, rewritten in place.
    expect(document.querySelectorAll(`#${TEXT_DIM_STYLE_ID}`).length).toBe(1);
  });

  it('dims nothing until the derivation has run', () => {
    applyBuiltin('default', 'dark');
    expect(computedOpacity('discarded-row')).toBe('1');
    expect(computedOpacity('discarded-reasoning')).toBe('1');
  });
});

it('dims only the pending draft text and keeps it readable on every built-in card', async () => {
  const view = render(ComposerInputSurface, { props: {
    pane: createThreadPane(), draft: createComposerDraftStore(), value: 'Continue the review',
    readOnly: true, disabled: false, placeholder: 'Message', attachAccess: 'granted',
    oninput: () => {}, onSubmitEnter: () => {},
  } });
  const input = view.getByLabelText('Message Input');
  for (const { themeId, mode } of CASES) {
    applyBuiltin(themeId, mode);
    applyTextDim();
    const { card } = readTextDimInputs();
    if (!card) throw new Error('Missing card color');
    const text = rgbChannels(toConcreteColor(getComputedStyle(input).color))!;
    const name = themeId + ' ' + mode;
    expect(text.a, name).toBeLessThan(1);
    if (themeId === 'default') expect(text.a, name).toBeCloseTo(0.65, 2);
    expect(dimmedContrast(text, card, 1), name).toBeGreaterThanOrEqual(TEXT_CONTRAST_FLOOR);
    expect(getComputedStyle(input).opacity, name).toBe('1');
  }
  await view.rerender({ readOnly: false });
  expect(rgbChannels(toConcreteColor(getComputedStyle(input).color))!.a).toBe(1);
});
