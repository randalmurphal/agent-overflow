// A renderer can retain finished rows inside an otherwise unstable block.
// Keep just the boundary per block and an identity for sampled rows.
// A rewrite can keep the same row and cell elements for different text.
export interface ReadingIdentity { readonly frame: Element }

const boundaries = new WeakMap<Element, Element>();
const identities = new WeakMap<Element, ReadingIdentity>();

export function setReadingPrefix(frame: Element, last: Element | undefined): void {
  if (last) boundaries.set(frame, last);
  else boundaries.delete(frame);
}

export function invalidateReadingRow(row: Element): void {
  identities.delete(row);
}

export function readingIdentity(frame: Element, hit: Element): ReadingIdentity | undefined {
  const last = boundaries.get(frame);
  const parent = last?.parentElement;
  if (!last || !parent || !parent.contains(hit) || parent === hit) return;
  let row = hit;
  while (row.parentElement !== parent) row = row.parentElement!;
  if (row !== last && !(row.compareDocumentPosition(last) & Node.DOCUMENT_POSITION_FOLLOWING)) return;
  const saved = identities.get(row);
  if (saved) return saved;
  const identity = { frame };
  identities.set(row, identity);
  return identity;
}
