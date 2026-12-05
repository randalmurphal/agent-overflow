import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

test('Makefile quotes path-derived tool invocations', () => {
  const makefile = readFileSync(new URL('../Makefile', import.meta.url), 'utf8');
  for (const match of makefile.matchAll(/\$\((?:GOCACHE_TRIM|NETNS)\)/g)) {
    const line = makefile.slice(0, match.index).split('\n').length;
    assert.equal(makefile[match.index - 1], '"', `Makefile:${line}: ${match[0]} needs double quotes`);
    assert.equal(makefile[match.index + match[0].length], '"', `Makefile:${line}: ${match[0]} needs double quotes`);
  }
});
