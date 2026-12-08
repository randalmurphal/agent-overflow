// Bounded per-Document LRU of parsed static-markdown DocumentFragments.
// Virtualized scroll-back and thread switches remount the same settled
// markdown blocks repeatedly; cloning a detached fragment avoids running
// Blink's HTML parser (`template.innerHTML`) from scratch on every remount
// while keeping retained memory strictly capped.

import { createStore } from '../../utils/store.svelte';
import { createWeightedLruCache, type WeightedLruCache } from '../../utils/weightedLruCache';

const MAX_FRAGMENT_ENTRIES = 512;
const MAX_FRAGMENT_CHARS = 512_000;
export const MAX_SINGLE_FRAGMENT_CHARS = 32_768;

export type FragmentCache = WeightedLruCache<string, DocumentFragment>;

const templatesByDocument = new WeakMap<Document, HTMLTemplateElement>();
const store = createStore();
const fragmentCachesByDocument = store.value(() => new WeakMap<Document, FragmentCache>());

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

export function htmlFragmentCacheStats(ownerDocument: Document): { entries: number; chars: number } {
  const cache = fragmentCachesByDocument.current.get(ownerDocument);
  return { entries: cache?.size ?? 0, chars: cache?.weight ?? 0 };
}

function ensureFragmentCache(ownerDocument: Document): FragmentCache {
  let cache = fragmentCachesByDocument.current.get(ownerDocument);
  if (!cache) {
    cache = createWeightedLruCache<string, DocumentFragment>({
      maxEntries: MAX_FRAGMENT_ENTRIES,
      maxWeight: MAX_FRAGMENT_CHARS,
      maxEntryWeight: MAX_SINGLE_FRAGMENT_CHARS,
      weightOf: (html) => html.length,
    });
    fragmentCachesByDocument.current.set(ownerDocument, cache);
  }
  return cache;
}

export function getCachedFragmentClone(
  ownerDocument: Document,
  html: string,
): DocumentFragment | null {
  if (html.length > MAX_SINGLE_FRAGMENT_CHARS) return null;
  const fragment = fragmentCachesByDocument.current.get(ownerDocument)?.get(html);
  if (!fragment) return null;
  return fragment.cloneNode(true) as DocumentFragment;
}

export function storeCachedFragment(
  ownerDocument: Document,
  html: string,
  fragment: DocumentFragment,
): void {
  if (html.length === 0 || html.length > MAX_SINGLE_FRAGMENT_CHARS) return;
  ensureFragmentCache(ownerDocument).set(html, fragment);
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
    storeCachedFragment(
      ownerDocument,
      html,
      template.content.cloneNode(true) as DocumentFragment,
    );
  }
  return template.content;
}
