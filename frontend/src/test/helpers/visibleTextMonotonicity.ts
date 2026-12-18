import { expect } from 'vitest';
import { createLifetime } from '../../lib/utils/lifetime';

function textNodesOf(node: Node): Text[] {
  if (node.nodeType === Node.TEXT_NODE) return [node as Text];
  if (node.nodeType !== Node.ELEMENT_NODE && node.nodeType !== Node.DOCUMENT_FRAGMENT_NODE) {
    return [];
  }
  const out: Text[] = [];
  const walker = document.createTreeWalker(node, NodeFilter.SHOW_TEXT);
  for (let next = walker.nextNode(); next; next = walker.nextNode()) {
    out.push(next as Text);
  }
  return out;
}

/**
 * Replay individual mutations so a deletion immediately followed by a repair
 * cannot pass a check of the final DOM. Also check the live text at each
 * observer delivery. Keep only the current strings and failures.
 */
export function recordVisibleText(root: Element) {
  const nodes: Text[] = textNodesOf(root);
  const data = new Map<Text, string>();
  for (const node of nodes) data.set(node, node.data);
  let steps = 0;
  const failures: { step: number; type: MutationRecordType | 'checkpoint'; previous: string; visible: string }[] = [];
  let lastCheckpoint = root.textContent ?? '';
  let visible = lastCheckpoint;

  function render(): string {
    let out = '';
    for (const node of nodes) out += data.get(node) ?? '';
    return out;
  }

  function indexAfter(reference: Node): number | null {
    const texts = textNodesOf(reference);
    for (let index = texts.length - 1; index >= 0; index--) {
      const at = nodes.indexOf(texts[index]);
      if (at >= 0) return at + 1;
    }
    return null;
  }

  function indexBefore(reference: Node): number | null {
    for (const text of textNodesOf(reference)) {
      const at = nodes.indexOf(text);
      if (at >= 0) return at;
    }
    return null;
  }

  // A sibling with no known text cannot locate the insert in the model.
  function indexByDocumentOrder(target: Node): number {
    for (let index = 0; index < nodes.length; index++) {
      const node = nodes[index];
      if (!node.isConnected) continue;
      const position = target.compareDocumentPosition(node);
      if (
        (position & Node.DOCUMENT_POSITION_FOLLOWING) !== 0 &&
        (position & Node.DOCUMENT_POSITION_CONTAINED_BY) === 0
      ) return index;
    }
    return nodes.length;
  }

  function apply(records: readonly MutationRecord[]): void {
    if (records.length === 0) return;
    // Each text change carries its old value. The next change on that node
    // gives us the new value, including for nodes added earlier in this batch.
    const upcomingOldValues = new Map<Node, string[]>();
    for (const record of records) {
      if (record.type !== 'characterData') continue;
      const queued = upcomingOldValues.get(record.target);
      if (queued) queued.push(record.oldValue ?? '');
      else upcomingOldValues.set(record.target, [record.oldValue ?? '']);
    }
    /** The node's value at the current point of the replay. */
    const valueNow = (node: Text): string => {
      const queued = upcomingOldValues.get(node);
      return queued && queued.length > 0 ? queued[0] : node.data;
    };

    for (const record of records) {
      const previous = visible;
      steps++;
      if (record.type === 'characterData') {
        const target = record.target as Text;
        const queued = upcomingOldValues.get(target);
        if (queued) queued.shift();
        const value = valueNow(target);
        if (data.has(target)) data.set(target, value);
      } else if (record.type === 'childList') {
        for (const removed of record.removedNodes) {
          for (const text of textNodesOf(removed)) {
            const at = nodes.indexOf(text);
            if (at >= 0) nodes.splice(at, 1);
            data.delete(text);
          }
        }
        // The live subtree may include descendants added by later records.
        // Insert each text node only once.
        const added: Text[] = [];
        for (const node of record.addedNodes) {
          for (const text of textNodesOf(node)) {
            if (data.has(text) || added.includes(text)) continue;
            added.push(text);
          }
        }
        if (added.length > 0) {
          let at: number | null = null;
          if (record.previousSibling) at = indexAfter(record.previousSibling);
          if (at === null && record.nextSibling) at = indexBefore(record.nextSibling);
          if (at === null) {
            at = indexAfter(record.target) ?? indexByDocumentOrder(record.target);
          }
          for (const text of added) data.set(text, valueNow(text));
          nodes.splice(at, 0, ...added);
        }
      }
      visible = render();
      // A different completion may replace the text in one atomic swap.
      const replaced = record.type === 'childList' && record.addedNodes.length > 0 && record.removedNodes.length > 0;
      if (!replaced && !visible.startsWith(previous)) {
        failures.push({ step: steps, type: record.type, previous, visible });
      }
    }
    // Even an atomic replacement must not leave the reader at a shorter
    // prefix of the previous text across an observer delivery.
    const live = root.textContent ?? '';
    if (live.length < lastCheckpoint.length && lastCheckpoint.startsWith(live)) {
      failures.push({ step: steps, type: 'checkpoint', previous: lastCheckpoint, visible: live });
    }
    lastCheckpoint = live;
  }

  // Released by stop().
  const life = createLifetime();
  const observer = life.observe(new MutationObserver((records) => apply(records)), root, {
    subtree: true,
    childList: true,
    characterData: true,
    characterDataOldValue: true,
  });

  return {
    check() {
      apply(observer.takeRecords());
      expect(steps).toBeGreaterThan(0);
      expect(visible, 'replay model diverged from the live tree').toBe(root.textContent);
      expect(failures, 'visible text stopped extending').toEqual([]);
      return visible;
    },
    stop: life.dispose,
  };
}
