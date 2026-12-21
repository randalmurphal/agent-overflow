import { describe, expect, it } from 'vitest';
import { measureComposerJumpHeight } from './composerJumpClearance';

function rect(left: number, top: number, width: number, height: number): DOMRect {
  return {
    left,
    top,
    right: left + width,
    bottom: top + height,
    width,
    height,
    x: left,
    y: top,
    toJSON: () => ({}),
  } as DOMRect;
}

function stubRect(el: HTMLElement, box: DOMRect): void {
  el.getBoundingClientRect = () => box;
}

function makeOverlay(box: DOMRect): HTMLDivElement {
  const overlay = document.createElement('div');
  stubRect(overlay, box);
  return overlay;
}

function buildRailHost(overlay: HTMLDivElement, railBox: DOMRect, gridBox: DOMRect): {
  root: HTMLDivElement;
  railWrapper: HTMLDivElement;
  railRow: HTMLDivElement;
  grid: HTMLDivElement;
} {
  const root = document.createElement('div');
  root.dataset.testid = 'composer-root';
  const railWrapper = document.createElement('div');
  railWrapper.dataset.testid = 'activity-rail';
  const railRow = document.createElement('div');
  railRow.setAttribute('data-activity-rail-row', '');
  stubRect(railRow, railBox);
  railWrapper.appendChild(railRow);
  const grid = document.createElement('div');
  grid.className = 'composer-grid';
  stubRect(grid, gridBox);
  root.append(railWrapper, grid);
  overlay.appendChild(root);
  return { root, railWrapper, railRow, grid };
}

describe('measureComposerJumpHeight', () => {
  it('returns fallbackHeight when overlay has no layout box yet', () => {
    const overlay = makeOverlay(rect(0, 0, 0, 0));
    expect(measureComposerJumpHeight(overlay, false, 120)).toBe(120);
  });

  it('clears the full overlay when composer-root is absent', () => {
    const overlay = makeOverlay(rect(0, 620, 390, 160));
    expect(measureComposerJumpHeight(overlay, true, 120)).toBe(160);
  });

  it('clears the full overlay when composer-grid is hidden (edit sheet / assistants off)', () => {
    const overlay = makeOverlay(rect(0, 620, 390, 160));
    const root = document.createElement('div');
    root.dataset.testid = 'composer-root';
    const grid = document.createElement('div');
    grid.className = 'composer-grid';
    stubRect(grid, rect(0, 0, 0, 0));
    root.appendChild(grid);
    overlay.appendChild(root);

    expect(measureComposerJumpHeight(overlay, true, 120)).toBe(160);
  });

  it('ignores empty desktop activity reserve and clears only the composer card', () => {
    // Overlay: bottom 800, height 130 (includes 30px empty reserve above 100px card+toolbar).
    const overlay = makeOverlay(rect(0, 670, 800, 130));
    const frame = document.createElement('div');
    const reserve = document.createElement('div');
    reserve.dataset.testid = 'composer-activity-reserve';
    stubRect(reserve, rect(24, 670, 752, 30));
    const column = document.createElement('div');
    const root = document.createElement('div');
    root.dataset.testid = 'composer-root';
    const grid = document.createElement('div');
    grid.className = 'composer-grid';
    stubRect(grid, rect(24, 700, 752, 92));
    root.appendChild(grid);
    column.appendChild(root);
    frame.append(reserve, column);
    overlay.appendChild(frame);

    expect(measureComposerJumpHeight(overlay, false, 130)).toBe(100);
  });

  it('shares the desktop rail band when left and right chips leave the center clear', () => {
    const overlay = makeOverlay(rect(0, 670, 800, 130));
    const { railRow } = buildRailHost(overlay, rect(24, 670, 752, 30), rect(24, 700, 752, 92));

    const working = document.createElement('span');
    stubRect(working, rect(28, 674, 110, 22)); // right=138, center zone is [322, 478]
    const spacer = document.createElement('span');
    spacer.setAttribute('aria-hidden', 'true');
    stubRect(spacer, rect(138, 674, 500, 22)); // spans center, ignored via aria-hidden
    const todos = document.createElement('button');
    stubRect(todos, rect(640, 674, 130, 22)); // left=640 > 478
    railRow.append(working, spacer, todos);

    expect(measureComposerJumpHeight(overlay, false, 130)).toBe(100);
  });

  it('respects exact zone boundaries (touching edge does not collide; 1px inside does)', () => {
    const overlay = makeOverlay(rect(0, 670, 800, 130));
    const { railRow } = buildRailHost(overlay, rect(24, 670, 752, 30), rect(24, 700, 752, 92));

    // At default 16px root font-size: center = 400, zoneLeft = 400 - 78 = 322.
    const chip = document.createElement('span');
    stubRect(chip, rect(200, 674, 122, 22)); // right = 322 (exact edge, no overlap)
    railRow.appendChild(chip);
    expect(measureComposerJumpHeight(overlay, false, 130)).toBe(100);

    stubRect(chip, rect(200, 674, 123, 22)); // right = 323 (1px inside zone -> lifts)
    expect(measureComposerJumpHeight(overlay, false, 130)).toBe(130);
  });

  it('scales clearance zones with root font size (Interface scale)', () => {
    const prevFontSize = document.documentElement.style.fontSize;
    document.documentElement.style.fontSize = '24px'; // 150% scale -> desktop half = 117px, zoneLeft = 283
    try {
      const overlay = makeOverlay(rect(0, 670, 800, 130));
      const { railRow } = buildRailHost(overlay, rect(24, 670, 752, 30), rect(24, 700, 752, 92));

      const chip = document.createElement('span');
      stubRect(chip, rect(190, 674, 100, 22)); // right = 290: clear at 100% (322), collides at 150% (283)
      railRow.appendChild(chip);

      expect(measureComposerJumpHeight(overlay, false, 130)).toBe(130);
    } finally {
      document.documentElement.style.fontSize = prevFontSize;
    }
  });

  it('keeps compact circle snug above card when only left-side Working chip is shown', () => {
    const overlay = makeOverlay(rect(0, 650, 390, 130));
    const { railRow } = buildRailHost(overlay, rect(8, 650, 374, 34), rect(8, 684, 374, 90));

    const working = document.createElement('span');
    stubRect(working, rect(12, 654, 110, 26)); // right=122 < compactZoneLeft (390 - 58 = 332)
    railRow.appendChild(working);

    expect(measureComposerJumpHeight(overlay, true, 130)).toBe(96);
  });

  it('lifts compact circle above the rail row when right-side rail chips occupy the right zone', () => {
    const overlay = makeOverlay(rect(0, 650, 390, 130));
    const { railRow } = buildRailHost(overlay, rect(8, 650, 374, 34), rect(8, 684, 374, 90));

    const working = document.createElement('span');
    stubRect(working, rect(12, 654, 110, 26));
    const menu = document.createElement('button');
    stubRect(menu, rect(350, 654, 28, 26)); // overlaps [332, 390]
    railRow.append(working, menu);

    expect(measureComposerJumpHeight(overlay, true, 130)).toBe(130);
  });

  it('fails safe for any visible sibling above the composer card, including unlisted banners and StoppingTurn above the rail', () => {
    const overlay = makeOverlay(rect(0, 560, 800, 240));
    const unlistedError = document.createElement('div');
    stubRect(unlistedError, rect(24, 560, 752, 24));
    const { root, railWrapper, railRow } = buildRailHost(overlay, rect(24, 670, 752, 30), rect(24, 700, 752, 92));
    const stopping = document.createElement('div');
    stopping.setAttribute('data-stopping-turn', '');
    stubRect(stopping, rect(24, 636, 752, 34));
    root.insertBefore(stopping, railWrapper);

    // Rail chip is clear of center, but StoppingTurn and the unlisted banner above it still lift the chip.
    const working = document.createElement('span');
    stubRect(working, rect(28, 674, 110, 22));
    railRow.appendChild(working);

    overlay.insertBefore(unlistedError, root);
    expect(measureComposerJumpHeight(overlay, false, 240)).toBe(240);

    // Removing the unlisted banner leaves StoppingTurn as the highest obstacle (800 - 636 = 164).
    unlistedError.remove();
    expect(measureComposerJumpHeight(overlay, false, 240)).toBe(164);
  });

  it('lifts above an expanded activity rail panel even when the rail row above it is uncrowded', () => {
    const overlay = makeOverlay(rect(0, 590, 800, 210));
    const { railWrapper, railRow } = buildRailHost(overlay, rect(24, 590, 752, 30), rect(24, 700, 752, 92));
    const panel = document.createElement('div');
    panel.setAttribute('data-activity-rail-panel', '');
    stubRect(panel, rect(24, 620, 752, 80));
    railWrapper.appendChild(panel);

    const working = document.createElement('span');
    stubRect(working, rect(28, 594, 110, 22)); // center is clear
    railRow.appendChild(working);

    // Clears panel top (800 - 620 = 180) while sitting inside the clear rail row band above the panel.
    expect(measureComposerJumpHeight(overlay, false, 210)).toBe(180);
  });
});
