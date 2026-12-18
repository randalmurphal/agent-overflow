import { describe, expect, it } from 'vitest';
import { classifyKeyedSequenceMutation } from './keys';

describe('classifyKeyedSequenceMutation', () => {
  it.each([
    [['a', 'b'], ['a', 'b'], 'unchanged', 0],
    [['a', 'b'], ['a', 'b', 'c'], 'tail', 0],
    [['a', 'b', 'c'], ['a', 'b'], 'tail', 0],
    [['c', 'd'], ['a', 'b', 'c', 'd'], 'head', 2],
    [['a', 'b', 'c', 'd'], ['c', 'd'], 'head', -2],
    [['a', 'c'], ['a', 'b', 'c'], 'keyed', 0],
    [['a', 'b'], ['b', 'a'], 'keyed', 0],
  ] as const)('classifies %j -> %j', (prev, next, kind, headSplice) => {
    expect(classifyKeyedSequenceMutation(prev, next)).toEqual({ kind, headSplice });
  });
});
