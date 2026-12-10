// Bounded per-Document LRU of parsed static-markdown DocumentFragments.
// Virtualized scroll-back and thread switches remount the same settled
// markdown blocks repeatedly; cloning a detached fragment avoids running
// Blink's HTML parser (`template.innerHTML`) from scratch on every remount
// while strictly capping both retained DOM nodes and Map key memory.

import { createStore } from '../../utils/store.svelte';

const MAX_FRAGMENT_ENTRIES = 128;
const MAX_FRAGMENT_NODES = 2_400;
export const MAX_SINGLE_FRAGMENT_NODES = 512;
const MAX_FRAGMENT_CHARS = 128_000;
export const MAX_SINGLE_FRAGMENT_CHARS = 16_384;

interface CachedFragmentEntry {
  readonly fragment: DocumentFragment;
  readonly chars: number;
  readonly nodes: number;
}

export interface FragmentCache {
  readonly size: number;
  readonly chars: number;
  readonly nodes: number;
  has(html: string): boolean;
  get(html: string): DocumentFragment | undefined;
  set(html: string, fragment: DocumentFragment, nodeCount?: number): boolean;
  clear(): void;
}

const templatesByDocument = new WeakMap<Document, HTMLTemplateElement>();
const store = createStore();
const fragmentCachesByDocument = store.value(() => new WeakMap<Document, FragmentCache>());

function fmix32(h: number): number {
  h ^= h >>> 16;
  h = Math.imul(h, 0x85ebca6b);
  h ^= h >>> 13;
  h = Math.imul(h, 0xc2b2ae35);
  return (h ^ (h >>> 16)) >>> 0;
}

/**
 * Compact 128-bit collision-resistant hash + length key for an HTML string.
 * Avoids pinning multi-kilobyte raw HTML strings as Map keys while preserving
 * content-addressed lookup without retaining source string slices.
 */
export function fragmentCacheKey(html: string): string {
  const len = html.length;
  let h0 = (0x243f6a88 ^ len) | 0;
  let h1 = (0x85a308d3 ^ Math.imul(len, 0x9e3779b1)) | 0;
  let h2 = (0x13198a2e ^ Math.imul(len, 0x85ebca77)) | 0;
  let h3 = (0x03707344 ^ Math.imul(len, 0xc2b2ae3d)) | 0;
  for (let i = 0; i < len; i += 1) {
    const c = html.charCodeAt(i);
    h0 = Math.imul(h0 ^ c, 0x01000193);
    h1 = Math.imul(((h1 << 5) | (h1 >>> 27)) ^ c, 0x85ebca6b);
    h2 = Math.imul(((h2 << 11) | (h2 >>> 21)) ^ (c + i), 0xc2b2ae35);
    h3 = Math.imul(((h3 << 7) | (h3 >>> 25)) ^ (c ^ (i * 31)), 0x27d4eb2f);
  }
  const w0 = fmix32(((h0 ^ ((h1 << 13) | (h1 >>> 19))) + 0x9e3779b9) | 0);
  const w1 = fmix32(((h1 ^ ((h2 << 17) | (h2 >>> 15))) + 0x85ebca6b) | 0);
  const w2 = fmix32(((h2 ^ ((h3 << 5) | (h3 >>> 27))) + 0xc2b2ae35) | 0);
  const w3 = fmix32(((h3 ^ ((h0 << 11) | (h0 >>> 21))) + 0x27d4eb2f) | 0);
  return `${len}:${w0.toString(36)}:${w1.toString(36)}:${w2.toString(36)}:${w3.toString(36)}`;
}

/** Non-recursive count of all DOM nodes (root + descendants) in a fragment. */
export function countFragmentNodes(root: Node): number {
  let count = 1;
  let node: Node | null = root.firstChild;
  while (node !== null) {
    count += 1;
    if (node.firstChild !== null) {
      node = node.firstChild;
    } else {
      while (node !== null && node !== root && node.nextSibling === null) {
        node = node.parentNode;
      }
      if (node === null || node === root) break;
      node = node.nextSibling;
    }
  }
  return count;
}

function createFragmentCache(): FragmentCache {
  const entries = new Map<string, CachedFragmentEntry>();
  let totalChars = 0;
  let totalNodes = 0;

  function evict(): void {
    for (const [key, entry] of entries) {
      if (
        entries.size <= MAX_FRAGMENT_ENTRIES
        && totalNodes <= MAX_FRAGMENT_NODES
        && totalChars <= MAX_FRAGMENT_CHARS
      ) {
        break;
      }
      entries.delete(key);
      totalChars -= entry.chars;
      totalNodes -= entry.nodes;
    }
  }

  return {
    get size() {
      return entries.size;
    },
    get chars() {
      return totalChars;
    },
    get nodes() {
      return totalNodes;
    },
    has(html: string): boolean {
      if (html.length === 0 || html.length > MAX_SINGLE_FRAGMENT_CHARS) return false;
      return entries.has(fragmentCacheKey(html));
    },
    get(html: string): DocumentFragment | undefined {
      if (html.length === 0 || html.length > MAX_SINGLE_FRAGMENT_CHARS) return undefined;
      const key = fragmentCacheKey(html);
      const entry = entries.get(key);
      if (entry === undefined) return undefined;
      entries.delete(key);
      entries.set(key, entry);
      return entry.fragment;
    },
    set(html: string, fragment: DocumentFragment, nodeCount?: number): boolean {
      const chars = html.length;
      if (chars === 0 || chars > MAX_SINGLE_FRAGMENT_CHARS) return false;
      const nodes = nodeCount ?? countFragmentNodes(fragment);
      const key = fragmentCacheKey(html);
      const existing = entries.get(key);
      if (existing !== undefined) {
        entries.delete(key);
        totalChars -= existing.chars;
        totalNodes -= existing.nodes;
      }
      if (nodes > MAX_SINGLE_FRAGMENT_NODES) return false;
      entries.set(key, { fragment, chars, nodes });
      totalChars += chars;
      totalNodes += nodes;
      evict();
      return true;
    },
    clear(): void {
      entries.clear();
      totalChars = 0;
      totalNodes = 0;
    },
  };
}

export function reusableTemplate(ownerDocument: Document): HTMLTemplateElement {
  let template = templatesByDocument.get(ownerDocument);
  if (!template) {
    template = ownerDocument.createElement('template');
    templatesByDocument.set(ownerDocument, template);
  }
  return template;
}

export function getFragmentCache(ownerDocument: Document): FragmentCache | undefined {
  return fragmentCachesByDocument.current.get(ownerDocument);
}

/** Drop all detached DocumentFragments cached for `ownerDocument` so Blink's
 *  next memory-reducing GC can decommit their pooled Oilpan arena pages. */
export function clearHtmlFragmentCache(ownerDocument: Document): void {
  fragmentCachesByDocument.current.get(ownerDocument)?.clear();
  const template = templatesByDocument.get(ownerDocument);
  if (template) template.innerHTML = '';
}

export function htmlFragmentCacheStats(
  ownerDocument: Document,
): { entries: number; chars: number; nodes: number } {
  const cache = fragmentCachesByDocument.current.get(ownerDocument);
  return {
    entries: cache?.size ?? 0,
    chars: cache?.chars ?? 0,
    nodes: cache?.nodes ?? 0,
  };
}

function ensureFragmentCache(ownerDocument: Document): FragmentCache {
  let cache = fragmentCachesByDocument.current.get(ownerDocument);
  if (!cache) {
    cache = createFragmentCache();
    fragmentCachesByDocument.current.set(ownerDocument, cache);
  }
  return cache;
}

export function getCachedFragmentClone(
  ownerDocument: Document,
  html: string,
): DocumentFragment | null {
  if (html.length === 0 || html.length > MAX_SINGLE_FRAGMENT_CHARS) return null;
  const fragment = fragmentCachesByDocument.current.get(ownerDocument)?.get(html);
  if (!fragment) return null;
  return fragment.cloneNode(true) as DocumentFragment;
}

export function storeCachedFragment(
  ownerDocument: Document,
  html: string,
  fragment: DocumentFragment,
  nodeCount?: number,
): void {
  if (html.length === 0 || html.length > MAX_SINGLE_FRAGMENT_CHARS) return;
  ensureFragmentCache(ownerDocument).set(html, fragment, nodeCount);
}

export function acquireCachedHtmlFragment(
  ownerDocument: Document,
  html: string,
): DocumentFragment {
  const cached = getCachedFragmentClone(ownerDocument, html);
  if (cached) return cached;
  const template = reusableTemplate(ownerDocument);
  template.innerHTML = html;
  if (html.length > 0 && html.length <= MAX_SINGLE_FRAGMENT_CHARS) {
    const nodes = countFragmentNodes(template.content);
    if (nodes <= MAX_SINGLE_FRAGMENT_NODES) {
      storeCachedFragment(
        ownerDocument,
        html,
        template.content.cloneNode(true) as DocumentFragment,
        nodes,
      );
    }
  }
  return template.content;
}
