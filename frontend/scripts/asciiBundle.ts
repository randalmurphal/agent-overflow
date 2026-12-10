// Enforces 7-bit ASCII output on every emitted JS bundle in a minified build.
//
// Even a single non-ASCII byte (including a U+FEFF BOM) inside a multi-MB JS
// script forces V8 and JavaScriptCore to widen the entire script source buffer
// from 1-byte Latin-1 to 2-byte UTF-16 (`ExternalStringData` = 2.00x disk size).
// `rolldownOptions.output.charset = 'ascii'` emits `\uXXXX` / `\u{...}` escapes
// for all string, template, regex and identifier code points while producing
// identical runtime strings; this plugin ratchets that invariant so a future
// bundler upgrade, preserved comment or tagged template cannot silently regress it.

import { readdir, readFile } from 'node:fs/promises';
import * as path from 'node:path';

export interface NonAsciiJsAsset {
  /** `outDir`-relative POSIX path. */
  readonly path: string;
  /** Number of bytes > 0x7f in the file. */
  readonly nonAsciiBytes: number;
  /** Byte offset of the first byte > 0x7f. */
  readonly firstOffset: number;
  /** Hex code point of the first non-ASCII character (e.g. `U+FEFF`). */
  readonly firstCodePoint: string;
}

export interface AsciiBundleBuildConfig {
  readonly minify: boolean | string;
}

const JS_EXTENSION = /\.[cm]?js$/;

function formatCodePoint(codePoint: number): string {
  return `U+${codePoint.toString(16).toUpperCase().padStart(4, '0')}`;
}

/**
 * Inspect `buffer` for any byte > 0x7f. Returns null when every byte is 7-bit
 * ASCII, else the count, first byte offset, and decoded first code point.
 */
export function scanBufferForNonAscii(
  buffer: Uint8Array,
): Omit<NonAsciiJsAsset, 'path'> | null {
  let nonAsciiBytes = 0;
  let firstOffset = -1;
  for (let i = 0; i < buffer.length; i++) {
    if (buffer[i]! > 0x7f) {
      if (firstOffset < 0) firstOffset = i;
      nonAsciiBytes++;
    }
  }
  if (firstOffset < 0) return null;
  const tail = Buffer.from(buffer.subarray(firstOffset, Math.min(buffer.length, firstOffset + 4))).toString('utf8');
  const codePoint = tail.codePointAt(0) ?? buffer[firstOffset]!;
  return {
    nonAsciiBytes,
    firstOffset,
    firstCodePoint: formatCodePoint(codePoint),
  };
}

async function listJsFiles(dir: string, root: string): Promise<string[]> {
  const entries = await readdir(dir, { withFileTypes: true });
  const files: string[] = [];
  for (const entry of entries) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      files.push(...(await listJsFiles(full, root)));
    } else if (entry.isFile() && JS_EXTENSION.test(entry.name)) {
      files.push(path.relative(root, full).split(path.sep).join('/'));
    }
  }
  return files;
}

/** Find every emitted JS file under `outDir` that contains a byte > 0x7f. */
export async function findNonAsciiJsAssets(outDir: string): Promise<NonAsciiJsAsset[]> {
  const relPaths = (await listJsFiles(outDir, outDir)).sort();
  if (relPaths.length === 0) {
    throw new Error(`${outDir} contains no emitted JS assets`);
  }
  const findings: NonAsciiJsAsset[] = [];
  for (const rel of relPaths) {
    const buf = await readFile(path.join(outDir, rel));
    const hit = scanBufferForNonAscii(buf);
    if (hit !== null) findings.push({ path: rel, ...hit });
  }
  return findings;
}

/** Format a failure message when any JS asset contains non-ASCII bytes, else null. */
export function judgeAsciiJsAssets(findings: readonly NonAsciiJsAsset[]): string | null {
  if (findings.length === 0) return null;
  const totalBytes = findings.reduce((sum, item) => sum + item.nonAsciiBytes, 0);
  const sample = findings
    .slice(0, 10)
    .map((item) => `  ${item.path}: ${item.nonAsciiBytes} non-ASCII byte(s), first ${item.firstCodePoint} at offset ${item.firstOffset}`)
    .join('\n');
  const more = findings.length > 10 ? `\n  ... and ${findings.length - 10} more file(s)` : '';
  return `Emitted JS bundle contains ${totalBytes} non-ASCII byte(s) across ${findings.length} file(s). `
    + 'Keep build.rolldownOptions.output.charset = "ascii" and avoid unescaped non-ASCII in emitted JS '
    + `(prevents 2x UTF-16 script source widening in V8 and JSC):\n${sample}${more}`;
}

/** Null when the build should enforce ASCII-only JS output, else why not. */
export function shouldEnforceAsciiBundle(config: AsciiBundleBuildConfig): string | null {
  // Unminified builds (`build:dev`) keep source comments verbatim, which may
  // contain Unicode punctuation or generated Welsh headers.
  if (config.minify === false) return 'unminified';
  return null;
}

export function asciiBundlePlugin(): {
  name: string;
  apply: 'build';
  configResolved: (config: { root: string; build: { outDir: string; minify: boolean | string } }) => void;
  closeBundle: (error?: Error) => Promise<void>;
} {
  let outDir = '';
  let skip: string | null = null;
  return {
    name: 'agent-overflow:ascii-bundle',
    apply: 'build',
    configResolved(config) {
      outDir = path.resolve(config.root, config.build.outDir);
      skip = shouldEnforceAsciiBundle({ minify: config.build.minify });
    },
    async closeBundle(error) {
      if (error) return;
      if (skip !== null) return;
      const failure = judgeAsciiJsAssets(await findNonAsciiJsAssets(outDir));
      if (failure !== null) throw new Error(failure);
    },
  };
}
