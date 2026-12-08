// An effect outside any component that writes what it read: legacy mode
// runs it once, runes mode again for its own write until Svelte's guard
// throws. Read by legacyMode.test.ts and legacyMode.browser.test.ts.

export function selfWritingRoot(): { runs(): number; dispose(): void } {
  const signal = $state({ n: 0 });
  let runs = 0;
  const dispose = $effect.root(() => {
    $effect(() => {
      void signal.n;
      runs += 1;
      signal.n += 1;
    });
  });
  return { runs: () => runs, dispose };
}
