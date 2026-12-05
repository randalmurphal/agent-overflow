import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

test('Makefile quotes path-derived tool invocations', () => {
  const makefile = readFileSync(new URL('../Makefile', import.meta.url), 'utf8');
  for (const match of makefile.matchAll(/\$\((?:GOCACHE_TRIM|NETNS)\)/g)) {
    const line = makefile.slice(0, match.index).split('\n').length;
    assert.equal(makefile[match.index - 1], '"', `Makefile:${line}: ${match[0]} needs double quotes`);
    assert.equal(makefile[match.index + match[0].length], '"', `Makefile:${line}: ${match[0]} needs double quotes`);
  }
});

test('linter install passes the complete worktree path as GOBIN', () => {
  const root = fileURLToPath(new URL('..', import.meta.url));
  const makefile = readFileSync(join(root, 'Makefile'), 'utf8');
  const version = makefile.match(/^GOLANGCI_LINT_VERSION := (\S+)$/m)?.[1];
  assert.ok(version, 'Makefile must declare the linter version');
  const temp = mkdtempSync(join(tmpdir(), 'ao-makefile-paths-'));
  try {
    const worktree = join(temp, 'work tree');
    mkdirSync(join(worktree, 'build'), { recursive: true });
    writeFileSync(join(worktree, 'Makefile'), makefile);
    for (const file of ['go-build-tool.mk', 'test-inputs.mk']) {
      copyFileSync(join(root, 'build', file), join(worktree, 'build', file));
    }
    const capture = join(temp, 'gobin');
    writeFileSync(join(temp, 'go'), '#!/bin/sh\nif [ "$1" = install ]; then printf "%s" "$GOBIN" > "$CAPTURE"; fi\n', { mode: 0o755 });
    const target = `bin/golangci-lint-${version}/golangci-lint`;
    execFileSync('make', [target], { cwd: worktree, env: { ...process.env, PATH: `${temp}:${process.env.PATH}`, CAPTURE: capture } });
    assert.equal(readFileSync(capture, 'utf8'), join(realpathSync(worktree), `bin/golangci-lint-${version}`));
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
});
