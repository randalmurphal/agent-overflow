// Pure data for the chat column width preference (`chatWidth`,
// `chatWidthCustomPx` in ClientPreferences). Widths are the transcript's
// content width in px at 100% Interface scale; the column renders them in
// rem (`components/chat/chatColumn.ts`) so it scales with the text.

import type { ChatWidthMode } from '../types/settings';

export const CHAT_WIDTH_PRESET_PX = {
  narrow: 740,
  standard: 920,
  wide: 1200,
} as const satisfies Record<Exclude<ChatWidthMode, 'full' | 'custom'>, number>;

export const CHAT_WIDTH_CUSTOM_MIN_PX = 480;
export const CHAT_WIDTH_CUSTOM_MAX_PX = 2400;
export const DEFAULT_CHAT_WIDTH_CUSTOM_PX = 1080;

/** Content width in px at 100% scale, or null for Full (no cap). */
export function chatContentWidthPx(mode: ChatWidthMode, customPx: number): number | null {
  switch (mode) {
    case 'full':
      return null;
    case 'custom':
      return Number.isFinite(customPx)
        ? Math.min(CHAT_WIDTH_CUSTOM_MAX_PX, Math.max(CHAT_WIDTH_CUSTOM_MIN_PX, Math.round(customPx)))
        : DEFAULT_CHAT_WIDTH_CUSTOM_PX;
    case 'narrow':
    case 'wide':
      return CHAT_WIDTH_PRESET_PX[mode];
    default:
      return CHAT_WIDTH_PRESET_PX.standard;
  }
}
