// Computes the bottom clearance (in px) for ScrollToBottomButton above
// ChatView's floating composer overlay.
//
// `--composer-height` measures the full overlay (including desktop's empty
// `composer-activity-reserve` and transparent `ActivityRail` strip) so the
// timeline's bottom padding clears everything. The jump chip, however, can sit
// snugly above the opaque composer card whenever the horizontal zone it
// occupies in the rail strip is empty, and only lifts above the rail row (or
// any other visible sibling stacked above the card) when something occupies it.

// Measured in rem so the clearance zone scales with Interface scale (root font-size):
// - Desktop: centered pill (~8.25rem) + 0.75rem margin per side -> 4.875rem half-width
// - Compact: 2.25rem (size-9) circle + 0.75rem (right-3) inset + 0.625rem margin -> 3.625rem
const DESKTOP_CENTER_HALF_REM = 4.875;
const COMPACT_RIGHT_CLEARANCE_REM = 3.625;

function rootFontSizePx(): number {
  return parseFloat(getComputedStyle(document.documentElement).fontSize) || 16;
}

export function measureComposerJumpHeight(
  overlay: HTMLElement,
  compact: boolean,
  fallbackHeight: number,
): number {
  const overlayRect = overlay.getBoundingClientRect();
  if (overlayRect.height <= 0 || overlayRect.width <= 0) return fallbackHeight;

  const composerRoot = overlay.querySelector<HTMLElement>('[data-testid="composer-root"]');
  const composerCard = composerRoot?.querySelector<HTMLElement>('.composer-grid');
  if (!composerRoot || !composerCard) {
    return Math.max(0, Math.round(overlayRect.height));
  }
  const cardRect = composerCard.getBoundingClientRect();
  if (cardRect.height <= 0 || cardRect.width <= 0) {
    return Math.max(0, Math.round(overlayRect.height));
  }

  let top = cardRect.top;
  let railRow: HTMLElement | null = null;

  // Walk upward from the composer card to the overlay and fail safe: every
  // visible previous sibling at every ancestor level lifts the chip above it,
  // except the empty desktop reserve and the transparent activity rail row
  // (whose panel is treated as an obstacle and whose row is zone-checked).
  let cursor: HTMLElement | null = composerCard;
  while (cursor && cursor !== overlay) {
    let sib = cursor.previousElementSibling;
    while (sib) {
      if (sib instanceof HTMLElement) {
        const testId = sib.getAttribute('data-testid');
        if (testId === 'composer-activity-reserve') {
          // Empty desktop spacer; never blocks the jump chip.
        } else if (testId === 'activity-rail') {
          const panel = sib.querySelector<HTMLElement>('[data-activity-rail-panel]');
          if (panel) {
            const panelRect = panel.getBoundingClientRect();
            if (panelRect.height > 0 && panelRect.width > 0) {
              top = Math.min(top, panelRect.top);
            }
          }
          railRow = sib.querySelector<HTMLElement>('[data-activity-rail-row]');
        } else {
          const rect = sib.getBoundingClientRect();
          if (rect.height > 0 && rect.width > 0) {
            top = Math.min(top, rect.top);
          }
        }
      }
      sib = sib.previousElementSibling;
    }
    cursor = cursor.parentElement;
  }

  if (railRow) {
    const railRect = railRow.getBoundingClientRect();
    if (railRect.height > 0 && railRect.top < top) {
      const remPx = rootFontSizePx();
      const zoneLeft = compact
        ? overlayRect.right - COMPACT_RIGHT_CLEARANCE_REM * remPx
        : (overlayRect.left + overlayRect.right) / 2 - DESKTOP_CENTER_HALF_REM * remPx;
      const zoneRight = compact
        ? overlayRect.right
        : (overlayRect.left + overlayRect.right) / 2 + DESKTOP_CENTER_HALF_REM * remPx;

      for (const child of railRow.children) {
        if (!(child instanceof HTMLElement)) continue;
        if (child.getAttribute('aria-hidden') === 'true') continue;
        const rect = child.getBoundingClientRect();
        if (rect.width <= 0 || rect.height <= 0) continue;
        if (rect.right > zoneLeft && rect.left < zoneRight) {
          top = Math.min(top, railRect.top);
          break;
        }
      }
    }
  }

  return Math.max(0, Math.round(overlayRect.bottom - top));
}
