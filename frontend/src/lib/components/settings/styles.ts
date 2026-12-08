// Shared Tailwind class constants for the settings panes. Centralized so
// every section pulls the same controls and the visual rhythm doesn't drift
// between sections. Values come from the design tokens declared in
// styles/tokens.css and app.css's @theme block.

export const CONTROL_BASE =
  'rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 ' +
  'text-fg placeholder:text-fg-hint focus:outline-none focus:border-accent ' +
  'focus-visible:ring-2 focus-visible:ring-accent/40 transition-colors';

// A select is as wide as its longest option; max-w-full keeps one with a
// long option (a system voice name) inside its field.
export const SELECT_CLASS =
  CONTROL_BASE +
  ' min-w-[8rem] max-w-full text-[0.75rem] px-2.5 py-1 cursor-pointer compact:text-base compact:py-2';

export const INPUT_CLASS =
  CONTROL_BASE + ' w-full text-[0.75rem] px-2.5 py-1.5 compact:text-base compact:py-2';

export const NUMBER_CLASS =
  CONTROL_BASE + ' w-14 text-[0.75rem] px-2 py-1 text-right tabular-nums compact:text-base compact:w-20 compact:py-2';

// Buttons never wrap: a label broken across lines reads as broken, and a
// nowrap min-content keeps a flex row from squeezing the button below its
// label. The row wraps or truncates something else instead.
export const PRIMARY_BUTTON_CLASS =
  'whitespace-nowrap rounded-[var(--radius-field)] bg-accent px-3 py-1.5 compact:py-2.5 text-[0.75rem] font-medium ' +
  'text-accent-fg hover:brightness-105 disabled:opacity-50 ' +
  'disabled:cursor-not-allowed cursor-pointer transition focus:outline-none ' +
  'focus-visible:ring-2 focus-visible:ring-accent/50';

export const SECONDARY_BUTTON_CLASS =
  'whitespace-nowrap rounded-[var(--radius-field)] border border-border-subtle bg-surface-0 ' +
  'px-3 py-1.5 compact:py-2.5 text-[0.75rem] font-medium text-fg hover:border-accent/40 ' +
  'disabled:opacity-50 disabled:cursor-not-allowed cursor-pointer transition-colors ' +
  'focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40';

export const DANGER_BUTTON_CLASS =
  'whitespace-nowrap rounded-[var(--radius-field)] border border-error/40 bg-error/10 ' +
  'px-3 py-1.5 compact:py-2.5 text-[0.75rem] font-medium text-error hover:bg-error/15 ' +
  'disabled:opacity-50 disabled:cursor-not-allowed cursor-pointer transition-colors ' +
  'focus:outline-none focus-visible:ring-2 focus-visible:ring-error/40';

// Explanatory prose under a section title. SettingsHeader renders its
// `description` with it; sections whose explanation needs inline markup
// (a <code> span) render the same voice through the header's `details`
// snippet, so one class defines what "section prose" looks like.
export const SECTION_PROSE_CLASS =
  'max-w-2xl text-[0.71875rem] leading-snug text-fg-muted';

// Model chips. Two sections render them with opposite polarity — Setup as a
// hide-list, System prompt as a selection — so the vocabulary lives
// here rather than being copied between them. It was copied once, and the
// two had already drifted (the empty-state prose) by the time the second
// section shipped.
export const CHIP_BASE_CLASS =
  'rounded-[var(--radius-field)] border px-2 py-0.5 compact:py-1.5 text-[0.6875rem] ' +
  'transition-colors cursor-pointer focus:outline-none focus-visible:ring-2 ' +
  'focus-visible:ring-accent/40';

/** Resting chip: on, visible, unselected — whatever the section's neutral is. */
export const CHIP_RESTING_CLASS =
  'border-border-subtle bg-surface-0 text-fg-muted hover:border-border';

/** Chip the user has picked. */
export const CHIP_SELECTED_CLASS = 'border-accent/50 bg-accent/15 text-fg';

/** Chip switched off — struck through rather than merely dimmed. */
export const CHIP_EXCLUDED_CLASS =
  'border-border-subtle/60 bg-surface-0/50 text-fg-hint line-through';

/** Prose shown in place of the chip row when there is nothing to render. */
export const CHIP_EMPTY_PROSE_CLASS = 'text-[0.75rem] text-fg-muted';

// The ghost shape with no text color: each class below adds its one
// color, since two color utilities on an element are settled by the
// stylesheet's order and not by which is written last.
const GHOST_BUTTON_BASE =
  'rounded-[var(--radius-field)] px-2 py-1 compact:py-2 text-[0.71875rem] ' +
  'hover:bg-surface-2/40 cursor-pointer transition-colors ' +
  'disabled:opacity-50 disabled:cursor-not-allowed disabled:hover:bg-transparent ' +
  'focus:outline-none focus-visible:ring-2 focus-visible:ring-accent/40';

/** A short action, kept on one line. It is body-copy color, a tier above
 * the hints beside it, so it reads as something to press, and dims only
 * when it cannot be. */
export const GHOST_BUTTON_CLASS = `whitespace-nowrap text-fg-muted hover:text-fg ${GHOST_BUTTON_BASE}`;

/**
 * One choice of a list whose text comes from elsewhere (a tracker's
 * project or board name): full width, in the text color, and wrapping
 * however long it is.
 */
export const GHOST_OPTION_CLASS = `${GHOST_BUTTON_BASE} w-full text-left text-fg wrap-anywhere`;

/** The clickable line of a disclosure inside a card (release notes): body
 * hint color, with the compact tap height a finger needs. */
export const DISCLOSURE_SUMMARY_CLASS =
  'cursor-pointer py-0.5 compact:py-2 compact:select-none text-fg-subtle hover:text-fg';
