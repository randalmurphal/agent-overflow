interface SelectionEndpoint {
  node: Node;
  offset: number;
  /** Offset in the message's text, or null for an endpoint outside it. */
  textOffset: number | null;
}

interface StreamingAssistantSelectionSnapshot {
  root: HTMLElement;
  anchor: SelectionEndpoint;
  focus: SelectionEndpoint;
  textContent: string;
}

/** A link can be rebuilt when its block changes shape or commits.
 * Keep keyboard focus only if the same link still occupies the same slot. */
function captureStreamingLinkFocus(root: HTMLElement): (() => void) | null {
  const doc = root.ownerDocument;
  const active = doc.activeElement;
  if (!(active instanceof HTMLAnchorElement) || !root.contains(active)) {
    return null;
  }
  const index = Array.from(root.querySelectorAll('a')).indexOf(active);
  const { href, textContent } = active;
  return () => {
    if (active.isConnected || doc.activeElement !== doc.body) return;
    const replacement = root.querySelectorAll('a')[index];
    if (replacement?.href === href && replacement.textContent === textContent) {
      replacement.focus({ preventScroll: true });
    }
  };
}

const TABLE = '[data-streamdown-table]';

/** A single live list or quote can contain several panned tables. Only
 * resolve their positions in the full message if a reader moved one. */
function captureStreamingTablePan(root: HTMLElement): (() => void) | null {
  let tables: HTMLElement[] | undefined;
  let panned: { table: HTMLElement; index: number; left: number }[] | undefined;
  for (let part = root.firstElementChild; part; part = part.nextElementSibling) {
    const live = part.classList.contains('md-committed') ? part.lastElementChild : part;
    if (!live?.classList.contains('md-volatile')) continue;
    for (const table of live.querySelectorAll<HTMLElement>(TABLE)) {
      const left = table.scrollLeft;
      if (!left) continue;
      tables ??= Array.from(root.querySelectorAll<HTMLElement>(TABLE));
      panned ??= [];
      panned.push({ table, index: tables.indexOf(table), left });
    }
  }
  if (!panned) return null;
  return () => {
    let replacements: NodeListOf<HTMLElement> | undefined;
    for (const { table, index, left } of panned) {
      if (table.isConnected) continue;
      replacements ??= root.querySelectorAll<HTMLElement>(TABLE);
      const replacement = replacements[index];
      if (replacement) replacement.scrollLeft = left;
    }
  };
}

export function captureStreamingFrame(root: HTMLElement): (() => void) | null {
  const focus = captureStreamingLinkFocus(root);
  const pan = captureStreamingTablePan(root);
  if (!focus) return pan;
  if (!pan) return focus;
  return () => {
    focus();
    pan();
  };
}

function textOffsetAt(root: HTMLElement, node: Node, offset: number): number {
  const prefix = root.ownerDocument.createRange();
  prefix.selectNodeContents(root);
  prefix.setEnd(node, offset);
  return prefix.toString().length;
}

function inVolatileTail(root: HTMLElement, node: Node): boolean {
  // Open lists and tables inside the committed prefix protect their
  // own changing rows. Only the separate tail can remount on every tick.
  const element = node instanceof Element ? node : node.parentElement;
  return element?.closest('.md-volatile')?.parentElement === root;
}

function captureEndpoint(root: HTMLElement, node: Node, offset: number): SelectionEndpoint {
  return { node, offset, textOffset: root.contains(node) ? textOffsetAt(root, node, offset) : null };
}

export function captureStreamingAssistantSelection(
  root: HTMLElement,
  change: 'tail' | 'frame' = 'frame',
): (() => void) | null {
  const selection = root.ownerDocument.getSelection();
  const anchor = selection?.anchorNode;
  const focus = selection?.focusNode;
  if (!selection || !anchor || !focus) return null;
  if (change === 'tail'
    ? !inVolatileTail(root, anchor) && !inVolatileTail(root, focus)
    : !root.contains(anchor) && !root.contains(focus)
  ) return null;
  const snapshot = {
    root,
    anchor: captureEndpoint(root, anchor, selection.anchorOffset),
    focus: captureEndpoint(root, focus, selection.focusOffset),
    textContent: root.textContent ?? '',
  };
  return () => restoreStreamingAssistantSelection(snapshot);
}

function commonPrefixLength(left: string, right: string): number {
  const limit = Math.min(left.length, right.length);
  let length = 0;
  while (length < limit && left.charCodeAt(length) === right.charCodeAt(length)) {
    length++;
  }
  return length;
}

function commonSuffixLength(left: string, right: string): number {
  const limit = Math.min(left.length, right.length);
  let length = 0;
  while (
    length < limit &&
    left.charCodeAt(left.length - length - 1) ===
      right.charCodeAt(right.length - length - 1)
  ) length++;
  return length;
}

function mapCollapsedOffset(
  previousText: string,
  nextText: string,
  offset: number,
): number {
  const prefixLength = commonPrefixLength(previousText, nextText);
  if (offset <= prefixLength) return offset;
  const suffixLength = commonSuffixLength(
    previousText.slice(prefixLength),
    nextText.slice(prefixLength),
  );
  if (offset >= previousText.length - suffixLength) {
    return nextText.length - (previousText.length - offset);
  }
  return Math.min(offset, nextText.length);
}

function locateSelectedText(
  previousText: string,
  currentText: string,
  selectionStart: number,
  selectionEnd: number,
): number | null {
  // Selection.toString() can insert tabs between cells and line breaks
  // between rows. Locate the selection in the same DOM text as the offsets.
  const selectedText = previousText.slice(selectionStart, selectionEnd);
  if (selectedText === '') {
    return mapCollapsedOffset(previousText, currentText, selectionStart);
  }

  const contextBefore = previousText.slice(
    Math.max(0, selectionStart - 64),
    selectionStart,
  );
  const contextAfter = previousText.slice(selectionEnd, selectionEnd + 64);
  let bestOffset = -1;
  let bestContext = -1;
  let bestDistance = Number.POSITIVE_INFINITY;
  for (
    let offset = currentText.indexOf(selectedText);
    offset !== -1;
    offset = currentText.indexOf(selectedText, offset + 1)
  ) {
    const before = currentText.slice(Math.max(0, offset - 64), offset);
    const after = currentText.slice(
      offset + selectedText.length,
      offset + selectedText.length + 64,
    );
    const context = commonSuffixLength(contextBefore, before) +
      commonPrefixLength(contextAfter, after);
    const distance = Math.abs(offset - selectionStart);
    if (
      context > bestContext ||
      (context === bestContext && distance < bestDistance)
    ) {
      bestOffset = offset;
      bestContext = context;
      bestDistance = distance;
    }
  }
  return bestOffset === -1 ? null : bestOffset;
}

function boundaryAtTextOffset(
  root: HTMLElement,
  requestedOffset: number,
  atStart: boolean,
): { node: Node; offset: number } {
  let remaining = Math.max(0, requestedOffset);
  const walker = root.ownerDocument.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  let lastText: Text | null = null;
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    if (!(node instanceof Text)) continue;
    lastText = node;
    // A cell's first character shares an offset with the preceding cell's
    // end. Crossing that boundary would add a separator to the selection.
    if (remaining < node.length || (remaining === node.length && !atStart)) {
      return { node, offset: remaining };
    }
    remaining -= node.length;
  }
  if (lastText) return { node: lastText, offset: lastText.length };
  return { node: root, offset: 0 };
}

function restoreStreamingAssistantSelection(
  snapshot: StreamingAssistantSelectionSnapshot,
): void {
  const selection = snapshot.root.ownerDocument.getSelection();
  // Keep the native range when its endpoints survived. Reading selected
  // text here would force layout even for an unchanged range.
  if (!selection || (
    selection.anchorNode === snapshot.anchor.node && selection.anchorOffset === snapshot.anchor.offset &&
    selection.focusNode === snapshot.focus.node && selection.focusOffset === snapshot.focus.offset
  )) return;
  const currentText = snapshot.root.textContent ?? '';
  let shift: number | undefined;
  if (snapshot.anchor.textOffset !== null && snapshot.focus.textOffset !== null) {
    const start = Math.min(snapshot.anchor.textOffset, snapshot.focus.textOffset);
    const end = Math.max(snapshot.anchor.textOffset, snapshot.focus.textOffset);
    const mapped = locateSelectedText(snapshot.textContent, currentText, start, end);
    if (mapped === null) return;
    shift = mapped - start;
  }
  const restoreEndpoint = (
    endpoint: SelectionEndpoint,
  ): { node: Node; offset: number } | null => {
    if (endpoint.textOffset === null) {
      if (!endpoint.node.isConnected) return null;
      const maxOffset = endpoint.node instanceof CharacterData
        ? endpoint.node.length
        : endpoint.node.childNodes.length;
      return endpoint.offset <= maxOffset ? endpoint : null;
    }
    const offset = shift === undefined
      ? mapCollapsedOffset(snapshot.textContent, currentText, endpoint.textOffset)
      : endpoint.textOffset + shift;
    return boundaryAtTextOffset(snapshot.root, offset, endpoint.offset === 0);
  };
  const anchor = restoreEndpoint(snapshot.anchor);
  const focus = restoreEndpoint(snapshot.focus);
  if (!anchor || !focus) return;
  selection.setBaseAndExtent(
    anchor.node,
    anchor.offset,
    focus.node,
    focus.offset,
  );
}
