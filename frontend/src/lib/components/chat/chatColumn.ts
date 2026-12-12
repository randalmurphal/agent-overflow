// One layout contract for every surface that sits in the chat column, so
// the transcript, the overlays above the composer and the composer share
// their edges at every chat width and Interface scale.
//
//   row       a timeline row shell. Its content box is the chat width; the
//             nav rail's px gutter (40px left, 32px right; 32px left under
//             compact, which has no rail) sits outside it.
//   overlay   the queue preview, shell card, worktree panel and notes above
//             the composer: the row's exact box, so their edges match the
//             transcript text.
//   composer  the composer card and the edit sheet: the row's box plus
//             6rem, its historical relationship to the column. Their
//             wrapper keeps its own outer padding.
//
// The width is px at 100% scale rendered in rem, so the column scales with
// the text; the rail gutter stays px because the rail is px. Full removes
// the cap and keeps the gutter. The result is one `style` string, never a
// custom property: hot timeline rows share it (WebKit inline style cache).

import {
  NAV_RAIL_ROW_LEFT_PADDING_PX,
  NAV_RAIL_ROW_RIGHT_PADDING_PX,
} from './messageNavRail';

export type ChatColumnKind = 'row' | 'overlay' | 'composer';

const ROOT_PX = 16;
const COMPOSER_EXTRA_REM = 6;

/**
 * @param contentPx the column's content width in px at 100% scale, or null
 *   for Full (`utils/chatWidth.ts#chatContentWidthPx`).
 */
export function chatColumnStyle(
  kind: ChatColumnKind,
  contentPx: number | null,
  compact: boolean,
): string {
  const extraRem = kind === 'composer' ? COMPOSER_EXTRA_REM : 0;
  const left = compact ? NAV_RAIL_ROW_RIGHT_PADDING_PX : NAV_RAIL_ROW_LEFT_PADDING_PX;
  const right = NAV_RAIL_ROW_RIGHT_PADDING_PX;
  const maxWidth = contentPx === null
    ? 'none'
    : `calc(${contentPx / ROOT_PX + extraRem}rem + ${left + right}px)`;
  if (kind === 'composer') return `max-width: ${maxWidth}`;
  return `max-width: ${maxWidth}; padding-left: ${left}px; padding-right: ${right}px`;
}
