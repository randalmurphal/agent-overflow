// The app's shipped faces, loaded once per page of the browser project:
// a loaded face stays loaded for the page's later files. A failed load is
// not kept, so the next file tries again.
import { SHIPPED_FONT_FACES } from '../fonts';

let loading: Promise<void> | null = null;

/** Resolves once every shipped face has loaded; rejects naming those that
 * did not. */
export function shippedFontsLoaded(): Promise<void> {
  loading ??= load().catch((error: unknown) => {
    loading = null;
    throw error;
  });
  return loading;
}

async function load(): Promise<void> {
  const loaded = await Promise.all(SHIPPED_FONT_FACES.map((face) => document.fonts.load(face)));
  const missing = SHIPPED_FONT_FACES.filter((_, index) => loaded[index]!.length === 0);
  if (missing.length > 0) throw new Error(`Shipped fonts did not load: ${missing.join(', ')}`);
}
