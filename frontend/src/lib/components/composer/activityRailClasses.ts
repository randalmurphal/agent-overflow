// The activity row and its spacer need identical metrics. Desktop keeps
// the spacer when idle. Compact uses it only as the final rows arrive.
//
// The row is single-line by contract: no flex-wrap, ever — a second row
// would break the spacer's height twin. Every segment in the row is
// shrink-0 except the todos button, whose preview text ellipsizes
// (`truncate`) to absorb narrow pane widths.
//
// The compact working-sprite cap rides here too: it is a row-level
// variable the sprite reads (`.working-sprite` in app.css), it sets no
// box metric, and keeping it in the shared string keeps the spacer and
// the live row identical by construction.
export const activityRailRowClasses =
  'flex items-center gap-1 [--rail-inset:0.375rem] compact:[--rail-inset:0.25rem] py-[var(--rail-inset)] text-[0.6875rem] leading-tight compact:[--working-sprite-max-width:2rem]';

// Common chip box (padding + line box). Height-determining: every rail
// segment and the spacer's placeholder chip share these metrics.
// Reserve both the 13px icon and a full text line, even for icons alone.
export const activityRailChipClasses =
  'inline-flex box-content min-h-[max(13px,1lh)] items-center gap-1.5 rounded px-1.5 py-0.5 compact:gap-1 compact:px-1 compact:py-1.5 compact:select-none';

// A tray row's icon action (Open in Agent Pane, Show in Sidebar, Retry):
// Background's Open in Agent Pane with the compact hit target.
export const activityRailIconActionClasses =
  'inline-flex shrink-0 rounded p-0.5 text-text-secondary hover:text-text-primary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40 disabled:cursor-not-allowed disabled:opacity-50 compact:min-h-9 compact:min-w-9 compact:items-center compact:justify-center';

// A body's "Show N more…" and "Show less" text button: the Todos body's
// list and the Agents body's Past list, with the compact hit target.
export const activityRailRevealClasses =
  'mt-0.5 inline-flex items-center rounded px-1 py-0.5 text-[0.6875rem] text-fg-hint/65 transition-colors hover:bg-surface-2/40 hover:text-fg-muted focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/35 compact:min-h-9 compact:px-2 compact:select-none';
