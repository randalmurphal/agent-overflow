import { createLifetime } from '../../../utils/lifetime';

// A collapsed column can still reserve the diagram's CSS minimum.
// Wait for a usable box, then disconnect until the next result.
export function rememberRenderedHeight(
  result: HTMLElement,
  source: string,
  write: (source: string, height: number) => void,
): () => void {
  const life = createLifetime();
  life.observe(new ResizeObserver(([entry]) => {
    const { width, height } = entry.contentRect;
    if (width <= 0 || height <= 0) return;
    life.dispose();
    write(source, height);
  }), result);
  return life.dispose;
}
