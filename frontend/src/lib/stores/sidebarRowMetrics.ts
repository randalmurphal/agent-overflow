// The numbers and the time label the sidebar's 24px rows share.
//
// ThreadRow and ThreadGroupRow are siblings in one list: a group row and the
// member rows under it have to line their content up to the pixel, and the
// group's relative time has to read exactly like a thread's. Two copies of
// these constants is how that drifts, so they have one home here.

import { getSettings } from './settings.svelte';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { relativeTime } from '../utils/format';

// Every length below is px at 100% Interface scale and renders in rem, as the
// rows' own boxes, gaps and icons do, so a pin never grows into the title
// beside it at another scale. The member rail is a 1px border and stays 1px.

/** A length of `px` at 100% scale, plus `fixedPx` that does not scale. */
function rowLength(px: number, fixedPx = 0): string {
  const scaled = `${px / 16}rem`;
  if (fixedPx === 0) return scaled;
  return `calc(${scaled} ${fixedPx < 0 ? '-' : '+'} ${Math.abs(fixedPx)}px)`;
}

/**
 * Indent scale by row depth. Depth 0-1 (a project's top-level rows, and a
 * group's members) sit flush against the rail container's padding — the rail
 * itself is the visual nesting cue. Deeper levels step 8px, with the last
 * entry clamping so a malformed deep chain can't push titles off-screen.
 */
const INDENT_PX = [0, 0, 8, 16];

/**
 * The leading gutter between the rail and a top-level thread row's first flex
 * child, reserved for the pin affordance (the row's w-6 pin slot). Rows that
 * render a pin centre it inside; rows that don't leave it empty so titles
 * stay aligned.
 */
const PIN_SLOT_PX = 24;

function indentStepPx(indent: number): number {
  return INDENT_PX[Math.min(Math.max(indent, 0), INDENT_PX.length - 1)]!;
}

/** Thread row padding-left for an indent level: the pin gutter plus the indent step. */
export function sidebarRowPaddingLeft(indent: number): string {
  return rowLength(PIN_SLOT_PX + indentStepPx(indent));
}

/** `length` plus `px` at 100% scale: a line set in from the row's content. */
export function sidebarRowInset(length: string, px: number): string {
  return `calc(${length} + ${rowLength(px)})`;
}

// ── Group geometry ─────────────────────────────────────────────────────────
//
// A group is never pinned, so its row spends no gutter. Instead its chevron
// is centred on the top-level pin column, and its members' pins are centred
// under its folder glyph. Every number below is measured from the left edge
// of the project's thread list and derives from the row grammar ThreadGroupRow
// renders: chevron (w-4), gap-1.5, folder glyph (11px), gap-1.5, name.

const CHEVRON_PX = 16;
const ROW_GAP_PX = 6;
const FOLDER_GLYPH_PX = 11;

const GROUP_ROW_PADDING_LEFT_PX = (PIN_SLOT_PX - CHEVRON_PX) / 2;

/** Group row padding-left: centres the chevron on the top-level pin column. */
export const GROUP_ROW_PADDING_LEFT = rowLength(GROUP_ROW_PADDING_LEFT_PX);

const GROUP_RAIL_LEFT_PX = GROUP_ROW_PADDING_LEFT_PX + CHEVRON_PX / 2;

/** The member rail drops from the chevron's centre (it is a 1px border). */
export const GROUP_RAIL_LEFT = rowLength(GROUP_RAIL_LEFT_PX);

const GROUP_FOLDER_CENTRE_PX = GROUP_ROW_PADDING_LEFT_PX + CHEVRON_PX + ROW_GAP_PX + FOLDER_GLYPH_PX / 2;

const GROUP_NAME_LEFT_PX = GROUP_ROW_PADDING_LEFT_PX + CHEVRON_PX + ROW_GAP_PX + FOLDER_GLYPH_PX + ROW_GAP_PX;

// A member row's box starts just right of the rail: GROUP_RAIL_LEFT plus
// the rail's 1px, which is why the two member offsets subtract a fixed 1px.

/**
 * Left offset, inside a member row, of its pin slot, so the pin centres
 * under the group's folder glyph.
 */
export const GROUP_MEMBER_PIN_SLOT_LEFT = rowLength(
  Math.round(GROUP_FOLDER_CENTRE_PX - PIN_SLOT_PX / 2 - GROUP_RAIL_LEFT_PX),
  -1,
);

/**
 * Member row padding-left: its title lines up with the group's name.
 */
export function sidebarGroupMemberPaddingLeft(indent: number): string {
  return rowLength(GROUP_NAME_LEFT_PX - GROUP_RAIL_LEFT_PX + indentStepPx(indent) - indentStepPx(2), -1);
}

/**
 * The right-slot relative time. Shortened against the app-wide `relativeTime`
 * (no trailing "ago", "just now" becomes "now") because the slot is ~7 chars
 * wide, and only for the locale format — the absolute formats are already the
 * width the user asked for.
 *
 * Callers must read `getMinuteNow()` in the same derived: this function has no
 * clock dependency of its own, so an idle row would otherwise never re-render.
 *
 * `backendId` is the machine whose clock minted `timestampMs`
 * (`transport/backendClock.ts`); omitting it means home, which is what a
 * single-backend page has always meant.
 */
export function sidebarTimeLabel(timestampMs: number, backendId: BackendKey = HOME_BACKEND): string {
  const format = getSettings().timestampFormat;
  const label = relativeTime(timestampMs, format, backendId);
  if (format !== 'locale') return label;
  return label === 'just now' ? 'now' : label.replace(/ ago$/, '');
}
