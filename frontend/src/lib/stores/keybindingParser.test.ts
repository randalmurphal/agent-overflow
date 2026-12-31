import { describe, expect, it } from 'vitest';
import {
  chordMatches,
  encodeChord,
  evaluateWhen,
  tryParseChord,
  tryParseWhen,
} from './keybindingParser';
import { KEYBINDING_DEFAULTS } from '../generated/keybindingDefaults';

describe('keybindingParser — chords', () => {
  // Modifier aliases, mod+ as the platform modifier, a trailing + as the "+"
  // key, and the space and esc aliases.
  it.each([
    ['k', { key: 'k', metaKey: false, ctrlKey: false, shiftKey: false, altKey: false, modKey: false }],
    ['cmd+k', { key: 'k', metaKey: true }],
    ['meta+k', { key: 'k', metaKey: true }],
    ['ctrl+k', { key: 'k', ctrlKey: true }],
    ['control+k', { key: 'k', ctrlKey: true }],
    ['alt+k', { key: 'k', altKey: true }],
    ['option+k', { key: 'k', altKey: true }],
    ['shift+k', { key: 'k', shiftKey: true }],
    ['mod+j', { key: 'j', modKey: true }],
    ['shift++', { key: '+', shiftKey: true }],
    ['space', { key: ' ' }],
    ['esc', { key: 'escape' }],
  ])('parses %s', (spelling, expected) => {
    expect(tryParseChord(spelling)).toMatchObject(expected);
  });

  it('returns null for unparseable input', () => {
    expect(tryParseChord('')).toBeNull();
    // Two non-modifier tokens.
    expect(tryParseChord('j+k')).toBeNull();
    // Internal whitespace — not a valid single key token.
    expect(tryParseChord('garbage garbage')).toBeNull();
    // Explicit empty middle token via double-plus.
    expect(tryParseChord('cmd++j')).toBeNull();
  });

  it('encodes back to a canonical form', () => {
    expect(encodeChord(tryParseChord('mod+shift+p')!)).toBe('mod+shift+p');
    expect(encodeChord(tryParseChord('cmd+k')!)).toBe('cmd+k');
    expect(encodeChord(tryParseChord('space')!)).toBe('space');
  });
});

describe('keybindingParser — chordMatches', () => {
  const ev = (
    key: string,
    mods: Partial<{ code: string; metaKey: boolean; ctrlKey: boolean; shiftKey: boolean; altKey: boolean }> = {},
  ) => ({
    key,
    code: mods.code,
    metaKey: false,
    ctrlKey: false,
    shiftKey: false,
    altKey: false,
    ...mods,
  });

  it.each([
    ['on macOS against cmd', true, { metaKey: true }, { ctrlKey: true }],
    ['on non-mac against ctrl', false, { ctrlKey: true }, { metaKey: true }],
  ])('matches mod+k %s', (_name, isMac, held, other) => {
    const chord = tryParseChord('mod+k')!;
    expect(chordMatches(chord, ev('k', held), isMac)).toBe(true);
    expect(chordMatches(chord, ev('k', other), isMac)).toBe(false);
  });

  it('rejects when an unwanted modifier is held', () => {
    const chord = tryParseChord('mod+k')!;
    expect(chordMatches(chord, ev('k', { metaKey: true, shiftKey: true }), true)).toBe(false);
  });

  it('matches case-insensitively', () => {
    const chord = tryParseChord('mod+k')!;
    expect(chordMatches(chord, ev('K', { metaKey: true }), true)).toBe(true);
  });

  it('matches macOS Option-letter and Option-digit chords by physical key code when event.key is the produced glyph', () => {
    expect(chordMatches(tryParseChord('alt+h')!, ev('˙', { code: 'KeyH', altKey: true }), true))
      .toBe(true);
    expect(chordMatches(tryParseChord('alt+l')!, ev('¬', { code: 'KeyL', altKey: true }), true))
      .toBe(true);
    expect(chordMatches(tryParseChord('alt+shift+l')!, ev('Ò', { code: 'KeyL', altKey: true, shiftKey: true }), true))
      .toBe(true);
    for (const [digit, glyph] of [
      ['0', 'º'], ['1', '¡'], ['2', '™'], ['3', '£'], ['4', '¢'],
      ['5', '∞'], ['6', '§'], ['7', '¶'], ['8', '•'], ['9', 'ª'],
    ] as const) {
      expect(
        chordMatches(tryParseChord(`alt+${digit}`)!, ev(glyph, { code: `Digit${digit}`, altKey: true }), true),
        `alt+${digit}`,
      ).toBe(true);
    }
  });

  it('does not use physical-key fallback off macOS', () => {
    expect(chordMatches(tryParseChord('alt+h')!, ev('˙', { code: 'KeyH', altKey: true }), false))
      .toBe(false);
    expect(chordMatches(tryParseChord('alt+1')!, ev('¡', { code: 'Digit1', altKey: true }), false))
      .toBe(false);
  });

  // The default terminal.newPane chord is `mod+shift+~` — the SHIFTED glyph,
  // not the bare backtick. On Chromium platforms Ctrl/Cmd+Shift+` produces
  // event.key="~" (the shift layer) and matches literally. On macOS WebKit
  // the layout's command-modifier table strips Shift, so Cmd+Shift+` arrives
  // as event.key="`" — the chord matches via the code-based Cmd+Shift
  // fallback instead. This pins all three shapes so neither the glyph
  // spelling nor the fallback can regress.
  describe('terminal.newPane glyph (mod+shift+~)', () => {
    it('parses to the tilde glyph with mod+shift and no other modifiers', () => {
      expect(tryParseChord('mod+shift+~')).toMatchObject({
        key: '~',
        modKey: true,
        shiftKey: true,
        metaKey: false,
        ctrlKey: false,
        altKey: false,
      });
    });

    it('matches Ctrl+Shift+Backtick (event.key="~") on non-mac', () => {
      const chord = tryParseChord('mod+shift+~')!;
      expect(chordMatches(chord, ev('~', { ctrlKey: true, shiftKey: true }), false)).toBe(true);
    });

    it('matches Cmd+Shift+Backtick (event.key="~") on mac — Chromium shape', () => {
      const chord = tryParseChord('mod+shift+~')!;
      expect(chordMatches(chord, ev('~', { metaKey: true, shiftKey: true }), true)).toBe(true);
    });

    it('matches Cmd+Shift+Backtick (event.key="`") on mac — WKWebView shape', () => {
      // The real WKWebView event: Cmd+Shift stripping means key is the
      // UNSHIFTED backtick; only code carries the physical key. Verified
      // against the live layout via UCKeyTranslate (cmd|shift + keycode 50
      // → "`").
      const chord = tryParseChord('mod+shift+~')!;
      expect(chordMatches(chord, ev('`', { metaKey: true, shiftKey: true, code: 'Backquote' }), true)).toBe(true);
    });

    it('does NOT match the bare backtick glyph off mac', () => {
      // On Chromium platforms "`" with shift means the layout genuinely
      // produced a backtick — the tilde chord must not fire, and the mac
      // Cmd+Shift fallback must stay unreachable there.
      const chord = tryParseChord('mod+shift+~')!;
      expect(chordMatches(chord, ev('`', { ctrlKey: true, shiftKey: true, code: 'Backquote' }), false)).toBe(false);
    });

    it('does NOT use the Cmd+Shift fallback without meta or without shift', () => {
      const chord = tryParseChord('mod+shift+~')!;
      // mac, ctrl+shift (no meta): no stripping occurs in reality, and the
      // fallback must not fire for a key the layout says is a backtick.
      expect(chordMatches(chord, ev('`', { ctrlKey: true, shiftKey: true, code: 'Backquote' }), true)).toBe(false);
      // mac, meta without shift: modifier mismatch, and no fallback either.
      expect(chordMatches(chord, ev('`', { metaKey: true, code: 'Backquote' }), true)).toBe(false);
    });
  });

  // A shifted punctuation chord names the glyph Shift produces, the key
  // Chromium reports; WKWebView's unshifted report reaches it through the
  // Cmd+Shift fallback.
  describe('shifted punctuation defaults (mod+shift+> and mod+shift+?)', () => {
    for (const [spelling, shifted, unshifted, code] of [
      ['mod+shift+>', '>', '.', 'Period'],
      ['mod+shift+?', '?', '/', 'Slash'],
    ] as const) {
      it(`${spelling} matches Chromium on every platform and WKWebView on mac`, () => {
        const chord = tryParseChord(spelling)!;
        expect(chordMatches(chord, ev(shifted, { ctrlKey: true, shiftKey: true, code }), false)).toBe(true);
        expect(chordMatches(chord, ev(shifted, { metaKey: true, shiftKey: true, code }), true)).toBe(true);
        expect(chordMatches(chord, ev(unshifted, { metaKey: true, shiftKey: true, code }), true)).toBe(true);
      });
    }

    it('no default spells a shifted chord with the unshifted key, which Chromium never reports', () => {
      const unshiftedKeys = new Set(['`', '-', '=', '[', ']', '\\', ';', "'", ',', '.', '/', '1', '2', '3', '4', '5', '6', '7', '8', '9', '0']);
      const unreachable = KEYBINDING_DEFAULTS.filter((rule) => {
        const chord = tryParseChord(rule.key);
        return chord !== null && chord.shiftKey && unshiftedKeys.has(chord.key);
      }).map((rule) => `${rule.command}: ${rule.key}`);
      expect(unreachable).toEqual([]);
    });
  });

  // Tab switching uses LITERAL ctrl+tab / ctrl+shift+tab — NOT mod+tab. On macOS
  // mod is Cmd, and Cmd+Tab is the OS app switcher (unreachable); ctrl+tab is the
  // cross-platform tab-cycle convention. Pin that the chord parses as literal
  // ctrl (no mod normalization) so a future "tidy to mod" can't silently break
  // it on macOS.
  describe('terminal tab-switch chords (literal ctrl+tab)', () => {
    it.each([
      ['ctrl+tab', { key: 'tab', ctrlKey: true, modKey: false, metaKey: false, shiftKey: false, altKey: false }],
      ['ctrl+shift+tab', { key: 'tab', ctrlKey: true, shiftKey: true, modKey: false }],
    ])('parses %s as literal ctrl, not mod', (spelling, expected) => {
      expect(tryParseChord(spelling)).toMatchObject(expected);
    });

    it('matches Ctrl+Tab on both mac and non-mac, but never Cmd+Tab', () => {
      const chord = tryParseChord('ctrl+tab')!;
      expect(chordMatches(chord, ev('Tab', { ctrlKey: true }), false)).toBe(true);
      expect(chordMatches(chord, ev('Tab', { ctrlKey: true }), true)).toBe(true);
      // Cmd+Tab must NOT match a literal-ctrl chord (it's the OS app switcher).
      expect(chordMatches(chord, ev('Tab', { metaKey: true }), true)).toBe(false);
    });
  });
});

describe('keybindingParser — when expressions', () => {
  it('parses a plain identifier', () => {
    expect(tryParseWhen('terminalOpen')).toEqual({ type: 'identifier', name: 'terminalOpen' });
  });

  it('parses NOT', () => {
    expect(tryParseWhen('!paletteOpen')).toEqual({
      type: 'not',
      node: { type: 'identifier', name: 'paletteOpen' },
    });
  });

  it('parses AND / OR with correct precedence', () => {
    // a || b && c should parse as (a || (b && c)).
    const ast = tryParseWhen('a || b && c')!;
    expect(ast).toEqual({
      type: 'or',
      left: { type: 'identifier', name: 'a' },
      right: {
        type: 'and',
        left: { type: 'identifier', name: 'b' },
        right: { type: 'identifier', name: 'c' },
      },
    });
  });

  it('respects parentheses', () => {
    const ast = tryParseWhen('(a || b) && c');
    expect(ast).toEqual({
      type: 'and',
      left: {
        type: 'or',
        left: { type: 'identifier', name: 'a' },
        right: { type: 'identifier', name: 'b' },
      },
      right: { type: 'identifier', name: 'c' },
    });
  });

  it('returns null on malformed input', () => {
    expect(tryParseWhen('')).toBeNull();
    expect(tryParseWhen('a &&')).toBeNull();
    expect(tryParseWhen('(a')).toBeNull();
    expect(tryParseWhen('!! ')).toBeNull();
  });

  it('evaluateWhen treats missing identifiers as false', () => {
    const ast = tryParseWhen('!paletteOpen && terminalOpen')!;
    expect(evaluateWhen(ast, { terminalOpen: true })).toBe(true);
    expect(evaluateWhen(ast, { terminalOpen: true, paletteOpen: true })).toBe(false);
    expect(evaluateWhen(ast, {})).toBe(false);
  });
});
