// Derive text dimming once per applied theme. Discarded rows sit on the
// window ground. Pending drafts sit on the composer card above that ground.
// Both use the live cascade so custom themes need no extra tokens.

import { readTokenColors, rgbChannels, type RgbChannels } from '../utils/cssColorProbe';
import { WINDOW_GROUND_KEY, cssVarName } from './tokenRegistry';

/** WCAG AA body text. */
export const TEXT_CONTRAST_FLOOR = 4.5;

/** Reasoning text is `--fg-muted` at 70% (TailClampedText's `text-fg-muted/70`). */
export const REASONING_TEXT_ALPHA = 0.7;

export const TEXT_DIM_STYLE_ID = 'text-dim';

/** Text-row prose color (AssistantMessage's body) and the ground it sits on. */
const DISCARDED_TEXT_TOKEN = cssVarName('fg-muted');
const DISCARDED_GROUND_TOKEN = cssVarName(WINDOW_GROUND_KEY);

const PRIMARY = cssVarName('text-primary');
const CARD = cssVarName('card');

type Rgb = readonly [number, number, number];

function luminance([red, green, blue]: Rgb): number {
  const linear = (channel: number): number => {
    const value = channel / 255;
    return value <= 0.03928 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * linear(red) + 0.7152 * linear(green) + 0.0722 * linear(blue);
}

function contrast(a: Rgb, b: Rgb): number {
  const la = luminance(a);
  const lb = luminance(b);
  return (Math.max(la, lb) + 0.05) / (Math.min(la, lb) + 0.05);
}

/** The 8-bit pixel `fg` at `alpha` paints over `ground`. */
function composite(fg: Rgb, ground: Rgb, alpha: number): Rgb {
  const mix = (f: number, g: number): number => Math.round(alpha * f + (1 - alpha) * g);
  return [mix(fg[0], ground[0]), mix(fg[1], ground[1]), mix(fg[2], ground[2])];
}

/** Contrast of `text` (with its own alpha) on `ground`, inside a group at `opacity`. */
export function dimmedContrast(text: RgbChannels, ground: RgbChannels, opacity: number): number {
  const bg: Rgb = [ground.r, ground.g, ground.b];
  return contrast(composite([text.r, text.g, text.b], bg, text.a * opacity), bg);
}

/**
 * The least opacity, in hundredths, at which `text` on `ground` still meets
 * `floor`. 1 when no dim meets it, including text that is at or under the
 * floor undimmed. Contrast rises monotonically with opacity (the composite
 * moves channel by channel from the ground toward the text), so the first
 * step that meets the floor is the least.
 */
export function solveDimOpacity(
  text: RgbChannels,
  ground: RgbChannels,
  floor: number = TEXT_CONTRAST_FLOOR,
): number {
  for (let hundredths = 1; hundredths < 100; hundredths++) {
    const opacity = hundredths / 100;
    if (dimmedContrast(text, ground, opacity) >= floor) return opacity;
  }
  return 1;
}

export interface DiscardedDim {
  /** `.discarded-row` opacity: prose in `--fg-muted`. */
  readonly text: number;
  /** `.discarded-reasoning` opacity: `--fg-muted` at {@link REASONING_TEXT_ALPHA}. */
  readonly reasoning: number;
}

/** Both strengths for one resolved text color and ground. */
export function deriveDiscardedDim(fgMuted: RgbChannels, ground: RgbChannels): DiscardedDim {
  return {
    text: solveDimOpacity(fgMuted, ground),
    reasoning: solveDimOpacity({ ...fgMuted, a: fgMuted.a * REASONING_TEXT_ALPHA }, ground),
  };
}

// Leave the draft at 65% strength unless readability needs more. Only its
// foreground fades, so the selection, scrollbar and Stop button stay intact.
export function pendingTextStrength(primary: RgbChannels, card: RgbChannels, ground: RgbChannels): number {
  const [r, g, b] = composite([card.r, card.g, card.b], [ground.r, ground.g, ground.b], card.a);
  // Leave one step for rounding when the browser paints the mixed color.
  const minimum = solveDimOpacity(primary, { r, g, b, a: 1 });
  return Math.min(1, Math.max(0.65, minimum + 0.01));
}

export function readTextDimInputs() {
  const colors = readTokenColors([DISCARDED_TEXT_TOKEN, DISCARDED_GROUND_TOKEN, PRIMARY, CARD]);
  const fgMuted = rgbChannels(colors[DISCARDED_TEXT_TOKEN]);
  const ground = rgbChannels(colors[DISCARDED_GROUND_TOKEN]);
  const primary = rgbChannels(colors[PRIMARY]);
  const card = rgbChannels(colors[CARD]);
  return { fgMuted, ground, primary, card };
}

/** Reuse one style element across theme changes. Unresolved colors keep the CSS defaults. */
export function applyTextDim(): void {
  if (typeof document === 'undefined') return;
  const { fgMuted, ground, primary, card } = readTextDimInputs();
  const dim = fgMuted && ground ? deriveDiscardedDim(fgMuted, ground) : undefined;
  const declarations = [];
  if (dim) declarations.push(`--fade-discarded:${dim.text};--fade-discarded-reasoning:${dim.reasoning}`);
  if (primary && card && ground) {
    const strength = pendingTextStrength(primary, card, ground);
    declarations.push(`--pending-text-strength:${Math.round(strength * 100)}%`);
  }
  const cssText = declarations.length ? `:root{${declarations.join(';')}}` : '';
  let element = document.getElementById(TEXT_DIM_STYLE_ID);
  if (!element) {
    if (!cssText) return;
    element = document.createElement('style');
    element.id = TEXT_DIM_STYLE_ID;
    (document.body ?? document.head)?.appendChild(element);
  }
  if (element.textContent !== cssText) element.textContent = cssText;
}
