import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { build } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';

const entry = fileURLToPath(new URL('../src/test/nativeScroll.ts', import.meta.url));
const [bundle] = await build({
  configFile: false,
  plugins: [svelte({ configFile: false })],
  build: { write: false, lib: { entry, formats: ['iife'], name: 'nativeScroll' } },
});
execFileSync('/usr/bin/swift', ['../cmd/ao-darwin-harness/testdata/scroll.swift'], {
  input: bundle.output[0].code,
  stdio: ['pipe', 'inherit', 'inherit'],
});
