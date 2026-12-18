// Mermaid palette bridge — app tokens → `mermaid` `themeVariables`.
//
// Without this, diagrams are the one markdown surface with a palette of
// its own: `Streamdown.svelte` falls back to mermaid's
// built-in `'dark'` / `'default'` themes, whose fills, strokes and label
// colors have no relationship to anything else on screen. We instead
// pin `theme: 'base'` — mermaid's derive-everything-from-variables theme
// — and hand it concrete colors resolved from the same tokens the rest
// of the app paints with.
//
// **Mermaid cannot be handed CSS.** Its internal color math runs through
// `khroma`, which parses hex / `rgb()` / `rgba()` / named colors and
// nothing else. A raw `var(--surface-1)` never resolves (mermaid bakes
// values into the SVG, it does not inherit them) and an `oklch(…)`
// string — which is what our tokens literally are — throws inside
// khroma's parser. Resolving a token to 8-bit sRGB is `utils/cssColorProbe.ts`'s
// job, including the browser facts that make it two hops; this module
// only decides WHICH tokens map to which mermaid variables, and when the
// answer may be reused.

import type { MermaidConfig } from 'mermaid';
import type { ResolvedTheme } from '../../../stores/themeMode.svelte';
import { getSettings } from '../../../stores/settings.svelte';
import { getThemePaletteIdentity } from '../../../theme/themeApply.svelte';
import { readTokenStyles, resetCssColorProbe } from '../../../utils/cssColorProbe';

/** Tokens the diagram palette is derived from. Nothing here is invented:
 *  every entry is an existing app token, so a theme edit moves diagrams
 *  with everything else. */
const TOKENS = {
  surface0: '--surface-0',
  surface1: '--surface-1',
  surface2: '--surface-2',
  textPrimary: '--text-primary',
  textSecondary: '--text-secondary',
  borderStrong: '--border-strong',
} as const;

const FONT_TOKEN = '--font-sans';

type TokenName = keyof typeof TOKENS;
type Palette = Partial<Record<TokenName, string>>;

// A font stack is a list of family names, so the shape is narrow by
// nature: letters, digits, spaces, quotes, commas, hyphens and dots.
// The value is baked verbatim into rendered SVG, so it gets the same
// OMIT-never-pass-through policy the colors get. Theme FILES cannot reach
// `--font-sans` (the token registry is colors-only, deliberately), but
// Settings → Typography can, and a user font name is user input either way.
const SAFE_FONT_FAMILY = /^[A-Za-z0-9 ,"'\-.]{1,256}$/;

const TOKEN_NAMES = Object.values(TOKENS);

function readPalette(): { colors: Palette; fontFamily: string | undefined } {
  const { colors: byToken, fontFamily } = readTokenStyles(TOKEN_NAMES, FONT_TOKEN);
  const colors: Palette = {};
  for (const [name, token] of Object.entries(TOKENS) as [TokenName, string][]) {
    const value = byToken[token];
    if (value) colors[name] = value;
  }
  return {
    colors,
    fontFamily: fontFamily && SAFE_FONT_FAMILY.test(fontFamily) ? fontFamily : undefined,
  };
}

/**
 * The diagram palette for a resolved light/dark mode.
 *
 * Deliberately conservative: diagrams should read as native chrome, not
 * as a second color system. Fills come from the surface ladder, text and
 * lines from the text ladder, and every mermaid variable we do not name
 * is left to `'base'`'s own derivation from those.
 */
function buildConfig(resolved: ResolvedTheme): {
  config: MermaidConfig;
  resolvedAnyColor: boolean;
} {
  const { colors, fontFamily } = readPalette();
  const darkMode = resolved === 'dark';

  const themeVariables: Record<string, string | boolean> = { darkMode };
  const set = (key: string, value: string | undefined): void => {
    if (value) themeVariables[key] = value;
  };

  // Ground the diagram on the same block background its wrapper paints.
  set('background', colors.surface1);
  set('mainBkg', colors.surface1);
  // Node fills sit one elevation step up, the way every other card does.
  set('primaryColor', colors.surface2);
  set('secondaryColor', colors.surface2);
  set('tertiaryColor', colors.surface0);
  set('primaryTextColor', colors.textPrimary);
  set('textColor', colors.textPrimary);
  set('primaryBorderColor', colors.borderStrong);
  set('lineColor', colors.textSecondary);
  set('noteBkgColor', colors.surface2);
  set('noteTextColor', colors.textPrimary);
  if (fontFamily) themeVariables.fontFamily = fontFamily;

  return {
    config: {
      theme: 'base',
      darkMode,
      themeVariables,
      // Vendor's default config hardcodes `fontFamily: 'monospace'` at the
      // top level and spreads ours after it, so this is what actually
      // reaches the labels; the themeVariables copy covers the paths that
      // read the theme instead of the config.
      ...(fontFamily ? { fontFamily } : {}),
    },
    resolvedAnyColor: Object.keys(colors).length > 0,
  };
}

// Both font and theme settings change the concrete styles in a rendered SVG.
export function mermaidPaletteIdentity(resolved: ResolvedTheme): string {
  return `${resolved}|${getSettings().sansFont}|${getThemePaletteIdentity()}`;
}

// Keep only the current palette. Stable object identity avoids redrawing
// every diagram when an unrelated setting changes.
let cachedIdentity: string | undefined;
let cachedConfig: MermaidConfig | undefined;

let warnedUnresolved = false;

// App stamps the mode class before the renderer reads the cascade.
export function resolveMermaidThemeConfig(resolved: ResolvedTheme): MermaidConfig {
  const identity = mermaidPaletteIdentity(resolved);
  if (cachedConfig && cachedIdentity === identity) return cachedConfig;
  // A miss retires the held config before anything replaces it, so the cache
  // holds at most one entry whether or not the rebuild below succeeds.
  cachedIdentity = undefined;
  cachedConfig = undefined;

  const { config, resolvedAnyColor } = buildConfig(resolved);
  if (!resolvedAnyColor) {
    // No canvas, no body, or every token unresolved. Serve this call so
    // diagrams still render (on mermaid's own `base` defaults), but do
    // NOT cache it: a transient failure must not degrade the surface for
    // the rest of the session, and errors are user-facing state rather
    // than silence.
    if (!warnedUnresolved) {
      warnedUnresolved = true;
      console.warn('mermaid palette unresolved; diagrams fall back to built-in theme');
    }
    return config;
  }

  cachedIdentity = identity;
  cachedConfig = config;
  return config;
}

/**
 * Drops the memoized palette AND the probe's canvas-context memo, and re-arms
 * the unresolved-palette warning.
 *
 * TESTS ONLY — production has no caller and needs none: the cache holds one
 * entry keyed on the palette identity, so a theme edit or a font change
 * evicts it by missing.
 */
export function resetMermaidThemeCaches(): void {
  cachedIdentity = undefined;
  cachedConfig = undefined;
  warnedUnresolved = false;
  resetCssColorProbe();
}
