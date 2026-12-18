import type { Item } from '../types/models';
import type { TimelineNode } from './subagentGrouping';

// A size prior belongs to one row at one geometry and expansion state.
// Each row signs its content separately so a partial history can reuse
// the measurements of its unchanged rows. See SizePriorsBucket.rows.
//
// A leaf resolves the current Item because content can change without
// rebuilding the group. Cache its key across captures. The one in-place
// change to a signed field is appendDirectAssistantLiteral, which always
// increases the length, even when it keeps the same updatedAt.
const leafSignatureByItem = new WeakMap<Item, { length: number; signature: string }>();
const signatureByNode = new WeakMap<TimelineNode, string>();

/**
 * Shape key of every closed activity run. A closed run renders its header
 * alone, and that header is one flex line (`ActivityRunHeader.svelte`
 * truncates its counts), so its height is a property of the geometry
 * bucket, not of the run: every closed run in a bucket measures the same
 * px whatever its membership or position. Sharing one key is what lets a
 * run that was captured OPEN (the tail run at the switch-away after a
 * turn, held open by `openedLive`) resolve exactly on the reopen that
 * renders it closed: the registry's hold dies with the mount, the run
 * comes back collapsed, and the key any earlier closed run in
 * the same bucket measured under answers for it.
 */
export const CLOSED_ACTIVITY_RUN_SIGNATURE = 'A:c';

export function nodeSignature(
  node: TimelineNode,
  currentItem: (itemId: string) => Item | undefined,
): string {
  switch (node.kind) {
    case 'leaf': {
      const item = currentItem(node.item.id) ?? node.item;
      const length = item.summary.length;
      const cached = leafSignatureByItem.get(item);
      if (cached?.length === length) return cached.signature;
      const signature = `L:${item.id}:${item.status}:${length}:${item.updatedAt}`;
      leafSignatureByItem.set(item, { length, signature });
      return signature;
    }
    case 'group':
      return `S:${node.groupKey}:${node.children.length}`;
    case 'wait_group':
      return `W:${node.groupKey}:${node.children.length}`;
    case 'read_group': {
      const cached = signatureByNode.get(node);
      if (cached !== undefined) return cached;
      const signature = `R:${node.groupKey}:${node.members.length}`;
      signatureByNode.set(node, signature);
      return signature;
    }
    // Collapse state changes the row's height dramatically (one header line
    // vs a header over a capped clip), so it belongs here rather than in the
    // entry-level expansionSig — folding it there would drop every row's prior
    // in the thread each time one run was toggled. The mount window is here for
    // the same reason: mounting another chunk grows a run that has not reached
    // its cap, and moving the window swaps which rows it measures, so a
    // signature blind to either replays a height that no longer applies.
    case 'activity_run':
      // TWO shapes, because the header is unconditional: closed is that header
      // alone, open is the header over a clip. `collapsed` is the whole answer —
      // it is resolved once per pass, liveness already folded in
      // (`ActivityRunIdentity.collapsedFor`), so nothing here has to re-decide
      // whether a live run counts as open.
      if (node.collapsed) return CLOSED_ACTIVITY_RUN_SIGNATURE;
      // Identity is the first member id, NOT `runId`: run ids are minted by
      // the pane registry and re-minted on every mount (the registry clears
      // on a thread switch), so a runId-keyed prior could never replay. The
      // member count already signs a changed membership. Whether a
      // boundary row exists on each edge is signed, not how many members it
      // counts: an "N earlier" row is one row tall for any N, and the count
      // moves on stub refreshes that change no geometry.
      const before = node.mountedFrom > 0 || node.unshippedBefore > 0 ? 'b' : '';
      const after = node.mountedFrom + node.mountedRows < node.children.length
        || node.unshippedAfter > 0 ? 'a' : '';
      return `A:${node.memberItemIds[0] ?? ''}:o:${node.children.length}:${node.mountedFrom}:${node.mountedRows}:${before}${after}`;
    default: {
      // Exhaustiveness guard: a new TimelineNode kind must extend the
      // signature, not silently sign as an empty/identical row (which
      // would let a stale prior replay across a structural change).
      const unreachable: never = node;
      throw new Error(
        `nodeSignature: unhandled node kind ${(unreachable as { kind: string }).kind}`,
      );
    }
  }
}
