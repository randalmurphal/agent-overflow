import { afterEach, describe, expect, it, vi } from 'vitest';
import { wholeRunNodeFields } from '../../../test/helpers/activityRuns';
import { makeItem } from '../../../test/helpers/chat';
import type { ActivityRunNode, TimelineLeaf } from '../../utils/subagentGrouping';
import { ACTIVITY_RUN_CAP_REM_PX } from '../../utils/activityRunClip';
import { timelineRowStructuralSizeFor } from './timelineSizePriors.svelte';

// The estimate for a row the kind table cannot price. Activity runs qualify:
// a run has two typical heights (its header alone, or that header over a
// capped clip) and the engine places unmeasured rows with whichever it is in
// right now. So does an agent's message, a user_text in a tool row's shape.

/** The collapsed-run floor (header plus row spacing). Always present, so it is a term in both shapes. */
const HEADER_PX = 30;

/** happy-dom's viewport is fixed, and the clip's cap is half of it. */
function setViewportHeight(px: number): void {
  vi.stubGlobal('innerHeight', px);
}

afterEach(() => vi.unstubAllGlobals());

function leaf(id: string): TimelineLeaf {
  return { kind: 'leaf', item: makeItem({ id, kind: 'tool_call', toolName: 'Bash' }) };
}

function run(overrides: Partial<ActivityRunNode> = {}): ActivityRunNode {
  const children = overrides.children ?? Array.from({ length: 10 }, (_, i) => leaf(`i${i}`));
  return {
    ...wholeRunNodeFields(),
    kind: 'activity_run',
    runId: 'r1',
    threadId: 'thread-1',
    children,
    collapsed: false,
    live: false,
    atTail: false,
    mountedFrom: 0,
    mountedRows: children.length,
    membershipEpoch: 1,
    memberItemIds: [],
    summaryItemIds: [],
    ...overrides,
  };
}

describe('timelineRowStructuralSizeFor', () => {
  it('prices an agent message as a tool row and leaves the person\'s to the kind table', () => {
    const agent = makeItem({ id: 'a', kind: 'user_text', meta: JSON.stringify({ origin: 'agent-thread', originThread: { threadId: 't' } }) });
    expect(timelineRowStructuralSizeFor({ kind: 'leaf', item: agent })).toBe(20);
    expect(timelineRowStructuralSizeFor({ kind: 'leaf', item: makeItem({ id: 'u', kind: 'user_text' }) })).toBeUndefined();
  });

  it('prices the two shapes apart, and prices liveness as neither', () => {
    // The whole 2x2, because the estimate must read ONE of the two facts. A
    // closed run is its header; an open one is that header over a capped clip,
    // and pricing it short would estimate the tallest row on the screen at a
    // twelfth of its height — a fast scroll past it lands nowhere near where it
    // aimed.
    //
    // Liveness is not the estimate's business: `collapsed` arrives with it
    // already folded in (`ActivityRunIdentity.collapsedFor`), so a run that
    // renders open while it works is simply an open run, and pricing on `live`
    // would move an estimate at the moment the height did not change.
    const children = Array.from({ length: 10 }, (_, i) => leaf(`i${i}`));
    const priceOf = (collapsed: boolean, live: boolean) =>
      timelineRowStructuralSizeFor(run({ children, collapsed, live }));

    expect(priceOf(true, false)).toBe(HEADER_PX);
    expect(priceOf(true, true)).toBe(HEADER_PX);
    expect(priceOf(false, true)).toBe(HEADER_PX + 200);
    expect(priceOf(false, false)).toBe(HEADER_PX + 200);
  });

  it('scales with the mounted window, not the run length', () => {
    // A 500-row run mounts a window of them. Estimating from the full child
    // list would place a row an order of magnitude taller than what renders —
    // and the cap below would hide the error, so this window is deliberately
    // small enough to stay under it.
    const long = run({
      children: Array.from({ length: 500 }, (_, i) => leaf(`i${i}`)),
      mountedRows: 12,
    });

    expect(timelineRowStructuralSizeFor(long)).toBe(HEADER_PX + 12 * 20);
  });

  it('never estimates the clip past its cap', () => {
    // 40 rows of floor height would be 800px; the clip cannot exceed its own
    // ceiling, and an overshooting estimate shrinks totalSize when the real
    // measurement lands — the failure mode this whole table is floored against.
    // The cap bounds the CLIP; the header sits above it and is not part of it.
    const wide = run({
      children: Array.from({ length: 40 }, (_, i) => leaf(`i${i}`)),
      mountedRows: 40,
    });

    // The cap is a `min()` of a viewport half and a rem height, so which half
    // wins depends on the window. Taking the rem half unconditionally would
    // overshoot the real ceiling on a short one.
    setViewportHeight(1400);
    expect(timelineRowStructuralSizeFor(wide)).toBe(HEADER_PX + ACTIVITY_RUN_CAP_REM_PX);

    setViewportHeight(400);
    expect(timelineRowStructuralSizeFor(wide)).toBe(HEADER_PX + 200);
  });

  it('declines every other node, so the kind table still decides', () => {
    expect(timelineRowStructuralSizeFor(leaf('i0'))).toBeUndefined();
    expect(timelineRowStructuralSizeFor(undefined)).toBeUndefined();
  });

  it('prices long code-block assistant messages with a strict content floor and leaves short replies to the kind table', () => {
    const shortReply = { kind: 'leaf' as const, item: makeItem({ id: 'short', kind: 'assistant_text', summary: 'All done.' }) };
    expect(timelineRowStructuralSizeFor(shortReply)).toBeUndefined();

    const codeLines = Array.from({ length: 40 }, (_, i) => `const x${i} = ${i};`).join('\n');
    const longReply = {
      kind: 'leaf' as const,
      item: makeItem({
        id: 'long',
        kind: 'assistant_text',
        summary: `Intro paragraph.\n\n\`\`\`ts\n${codeLines}\n\`\`\`\n\nClosing paragraph.`,
      }),
    };
    // 40 code lines * 11 + 1 block * 24 + 2 prose blocks * 12 = 488px (strictly below rendered height).
    expect(timelineRowStructuralSizeFor(longReply)).toBe(488);
  });

  it('excludes non-rendering markdown link definitions, Mermaid fences, math blocks, and details from the floor', () => {
    const linkDefs = Array.from({ length: 30 }, (_, i) => `[ref${i}]: https://example.com/${i}`).join('\n\n');
    const defsReply = {
      kind: 'leaf' as const,
      item: makeItem({ id: 'defs', kind: 'assistant_text', summary: `One line answer.\n\n${linkDefs}` }),
    };
    expect(timelineRowStructuralSizeFor(defsReply)).toBeUndefined();

    const mermaidLines = Array.from({ length: 30 }, (_, i) => `  A${i} --> B${i}`).join('\n');
    const mermaidReply = {
      kind: 'leaf' as const,
      item: makeItem({ id: 'mmd', kind: 'assistant_text', summary: `\`\`\`mermaid\ngraph TD\n${mermaidLines}\n\`\`\`` }),
    };
    expect(timelineRowStructuralSizeFor(mermaidReply)).toBeUndefined();

    const mathLines = Array.from({ length: 20 }, (_, i) => `x_${i} = ${i}`).join('\n');
    const mathReply = {
      kind: 'leaf' as const,
      item: makeItem({ id: 'math', kind: 'assistant_text', summary: `$$\n${mathLines}\n$$` }),
    };
    expect(timelineRowStructuralSizeFor(mathReply)).toBeUndefined();

    const codeLines = Array.from({ length: 30 }, (_, i) => `const y${i} = ${i};`).join('\n');
    const detailsReply = {
      kind: 'leaf' as const,
      item: makeItem({
        id: 'det',
        kind: 'assistant_text',
        summary: `<details><summary>Code</summary>\n\n\`\`\`ts\n${codeLines}\n\`\`\`\n</details>`,
      }),
    };
    expect(timelineRowStructuralSizeFor(detailsReply)).toBeUndefined();
  });
});
