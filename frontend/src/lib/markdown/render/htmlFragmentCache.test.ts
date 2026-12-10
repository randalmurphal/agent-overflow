import { afterEach, describe, expect, it } from 'vitest';
import {
  MAX_SINGLE_FRAGMENT_CHARS,
  MAX_SINGLE_FRAGMENT_NODES,
  acquireCachedHtmlFragment,
  clearHtmlFragmentCache,
  countFragmentNodes,
  fragmentCacheKey,
  getCachedFragmentClone,
  getFragmentCache,
  htmlFragmentCacheStats,
  storeCachedFragment,
} from './htmlFragmentCache';

describe('htmlFragmentCache', () => {
  afterEach(() => {
    clearHtmlFragmentCache(document);
  });

  it('produces compact collision-resistant keys without retaining raw HTML', () => {
    const base = `<p>${'a'.repeat(12_000)}</p>`;
    const keyBase = fragmentCacheKey(base);
    expect(keyBase.length).toBeLessThan(64);
    expect(keyBase).not.toContain('aaaa');

    // Single-character mutations at start, middle, and end must produce distinct keys.
    const startDiff = `<p>b${'a'.repeat(11_999)}</p>`;
    const midDiff = `<p>${'a'.repeat(6_000)}b${'a'.repeat(5_999)}</p>`;
    const endDiff = `<p>${'a'.repeat(11_999)}b</p>`;
    const keys = new Set([
      keyBase,
      fragmentCacheKey(startDiff),
      fragmentCacheKey(midDiff),
      fragmentCacheKey(endDiff),
    ]);
    expect(keys.size).toBe(4);
  });

  it('caches parsed fragments by hash and returns isolated clones', () => {
    const html = '<div class="md-blk"><p>Hello <strong>world</strong></p></div>';
    const first = acquireCachedHtmlFragment(document, html);
    expect(first.textContent).toBe('Hello world');
    expect(htmlFragmentCacheStats(document).entries).toBe(1);
    expect(htmlFragmentCacheStats(document).chars).toBe(html.length);
    // DocumentFragment + div + p + "Hello " + strong + "world" = 6 nodes.
    expect(htmlFragmentCacheStats(document).nodes).toBe(6);

    // Mutate the returned clone and verify the cached copy stays untouched.
    const second = getCachedFragmentClone(document, html)!;
    expect(second).not.toBeNull();
    second.querySelector('strong')!.textContent = 'mutated';

    const third = getCachedFragmentClone(document, html)!;
    expect(third.textContent).toBe('Hello world');
  });

  it('rejects single fragments exceeding the DOM node cap without cloning into cache', () => {
    // 300 <span> + text = 602 DOM nodes > MAX_SINGLE_FRAGMENT_NODES (512), while char length < MAX_SINGLE_FRAGMENT_CHARS.
    const denseHtml = `<div>${'<span>x</span>'.repeat(300)}</div>`;
    expect(denseHtml.length).toBeLessThan(MAX_SINGLE_FRAGMENT_CHARS);

    const frag = acquireCachedHtmlFragment(document, denseHtml);
    expect(countFragmentNodes(frag)).toBeGreaterThan(MAX_SINGLE_FRAGMENT_NODES);
    expect(htmlFragmentCacheStats(document)).toEqual({ entries: 0, chars: 0, nodes: 0 });
    expect(getCachedFragmentClone(document, denseHtml)).toBeNull();

    // Direct storeCachedFragment (CompactBlocks path) must also reject oversized DOM fragments.
    storeCachedFragment(document, denseHtml, frag);
    expect(htmlFragmentCacheStats(document)).toEqual({ entries: 0, chars: 0, nodes: 0 });
  });

  it('caches realistic whole static markdown messages with tables under the single-fragment node cap', () => {
    const rows = Array.from({ length: 12 }, (_, i) => `<tr><td>k${i}</td><td>v${i}</td><td>p${i}</td></tr>`).join('');
    const messageHtml = `<h2>Summary</h2><p>Analysis of <code>pkg</code>.</p><table><tbody>${rows}</tbody></table>`;
    const first = acquireCachedHtmlFragment(document, messageHtml);
    const nodeCount = countFragmentNodes(first);
    expect(nodeCount).toBeGreaterThan(50);
    expect(nodeCount).toBeLessThanOrEqual(MAX_SINGLE_FRAGMENT_NODES);
    expect(htmlFragmentCacheStats(document).entries).toBe(1);
    expect(getCachedFragmentClone(document, messageHtml)).not.toBeNull();
  });

  it('enforces the total DOM node budget via LRU eviction', () => {
    // Each fragment has ~100 DOM nodes (DocumentFragment + ul + 49*(li + text) = 100 nodes).
    for (let i = 0; i < 40; i += 1) {
      const items = Array.from({ length: 49 }, (_, j) => `<li>r${i}-${j}</li>`).join('');
      acquireCachedHtmlFragment(document, `<ul>${items}</ul>`);
    }
    const stats = htmlFragmentCacheStats(document);
    expect(stats.nodes).toBeLessThanOrEqual(2_400);
    expect(stats.entries).toBeLessThanOrEqual(24);
    expect(stats.entries).toBeGreaterThan(0);

    // Oldest entry was evicted; newest remains cached.
    const oldest = `<ul>${Array.from({ length: 49 }, (_, j) => `<li>r0-${j}</li>`).join('')}</ul>`;
    const newest = `<ul>${Array.from({ length: 49 }, (_, j) => `<li>r39-${j}</li>`).join('')}</ul>`;
    expect(getFragmentCache(document)?.has(oldest)).toBe(false);
    expect(getFragmentCache(document)?.has(newest)).toBe(true);
  });

  it('enforces the entry cap and char cap and clears completely', () => {
    for (let i = 0; i < 200; i += 1) {
      acquireCachedHtmlFragment(document, `<p>item-${i}</p>`);
    }
    const stats = htmlFragmentCacheStats(document);
    expect(stats.entries).toBeLessThanOrEqual(128);
    expect(stats.chars).toBeLessThanOrEqual(128_000);
    expect(stats.nodes).toBeLessThanOrEqual(2_400);

    clearHtmlFragmentCache(document);
    expect(htmlFragmentCacheStats(document)).toEqual({ entries: 0, chars: 0, nodes: 0 });
  });

  it('refuses fragments exceeding MAX_SINGLE_FRAGMENT_CHARS', () => {
    const huge = `<p>${'z'.repeat(MAX_SINGLE_FRAGMENT_CHARS)}</p>`;
    const frag = document.createDocumentFragment();
    frag.appendChild(document.createTextNode('huge'));
    storeCachedFragment(document, huge, frag);
    expect(htmlFragmentCacheStats(document).entries).toBe(0);
    expect(getFragmentCache(document)?.has(huge) ?? false).toBe(false);
  });
});
