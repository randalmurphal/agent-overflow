import { expect, it, vi } from 'vitest';
import { StreamingBoundarySplitter } from './boundary';
import { blockAlignment, createParseBlocksCache, createProvenAppend, markdownText, markdownAppend, parseBlocks } from './index';

it('streams committed blocks without inspecting or slicing the growing document', () => {
  const splitter = new StreamingBoundarySplitter();
  const cache = createParseBlocksCache();
  const slice = String.prototype.slice;
  const startsWith = String.prototype.startsWith;
  let inspectedLargeSource = 0;
  const sliceSpy = vi.spyOn(String.prototype, 'slice').mockImplementation(function (this: string, start, end) {
    if (this.length > 4096) inspectedLargeSource += this.length;
    return slice.call(this, start, end);
  });
  const prefixSpy = vi.spyOn(String.prototype, 'startsWith').mockImplementation(function (this: string, prefix, position) {
    if (this.length > 4096) inspectedLargeSource += this.length;
    return startsWith.call(this, prefix, position);
  });
  let source = '';
  let committed = '';
  try {
    for (let i = 0; i < 800; i++) {
      const append = createProvenAppend(source, `Paragraph ${i} with **bold** and enough text to allocate a backing string.\n\n`);
      source = append.next;
      const { prefix } = splitter.split(append);
      const text = markdownText(prefix);
      if (text !== committed) {
        parseBlocks(text, [], cache, markdownAppend(prefix));
        committed = text;
      }
    }
  } finally {
    sliceSpy.mockRestore();
    prefixSpy.mockRestore();
  }
  expect(source.length).toBeGreaterThan(50_000);
  expect(cache.blocks).toEqual(parseBlocks(committed));
  expect(inspectedLargeSource).toBe(0);
});

it.each([
  ['fence', '```ts', 'const value = 1;'],
  ['list', '- title', '- one list item'],
  ['table', '| Name | Status |\n| --- | --- |', '| one | ready |'],
])('keeps the source window local to the open %s tail', (_, start, row) => {
  const cache = createParseBlocksCache();
  let source = start + ('\n' + row).repeat(600);
  parseBlocks(source, [], cache);
  const { slice, charCodeAt } = String.prototype;
  let largeReads = 0;
  const sliceSpy = vi.spyOn(String.prototype, 'slice').mockImplementation(function (this: string, start, end) {
    if (this.length > 4096) largeReads++;
    return slice.call(this, start, end);
  });
  // Even a first-character probe can flatten the growing string in V8.
  const charSpy = vi.spyOn(String.prototype, 'charCodeAt').mockImplementation(function (this: string, index) {
    if (this.length > 4096) largeReads++;
    return charCodeAt.call(this, index);
  });
  try {
    for (let i = 0; i < 100; i++) {
      // Growing an item can normalize its trailing space and restore
      // it on the next word. Neither transition needs the old rows.
      const append = createProvenAppend(source, i % 2 ? row : '\n' + row + ' ');
      source = append.next;
      parseBlocks(source, [], cache, append);
      blockAlignment(cache, 0);
    }
  } finally {
    charSpy.mockRestore();
    sliceSpy.mockRestore();
  }
  expect(cache.blocks).toEqual(parseBlocks(source));
  expect(largeReads).toBe(0);
});
