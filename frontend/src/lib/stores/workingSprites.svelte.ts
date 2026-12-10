// Custom working-indicator sprites: one frontend-owned list, mirroring the
// themes pipeline. appearanceFiles.ts selects the local editable directory or
// this browser/phone's durable library. The backend lists
// <configDir>/spinners/ `<id>.png` + `<id>.json` pairs as opaque bytes
// (internal/workingsprite); this store parses the manifest, decodes the strip
// to learn its frame geometry, and every consumer (the activity rail's pool,
// Settings -> Working indicator's pool list) derives from the one entry.
//
// A bad file costs only that sprite: manifest and geometry failures land in
// `warnings` beside the usable rest (pure rules live in
// lib/workingIndicator/customs.ts).

import { readWorkingSpriteFiles, usesFrontendAssetLibrary } from './appearanceFiles';
import { onFrontendAssetsChanged } from './frontendAssets';
import { wailsEventOn } from './wailsEvents';
import type { WorkingSpriteSpec } from '../workingIndicator/catalog';
import {
  buildCustomSprite,
  parseCustomManifest,
  pngDimensions,
  MAX_LIBRARY_PIXELS,
} from '../workingIndicator/customs';
import { createEntityStore, type EntityAttachment } from './entityStore.svelte';
import { getSettings } from './settings.svelte';
import { showableSprites } from '../workingIndicator/select';
import { retainSpriteImages } from '../workingIndicator/retain';
import { createLifetime } from '../utils/lifetime';
import { createStore } from '../utils/store.svelte';

const KEY = 'app';

export interface CustomWorkingSprites {
  dir: string;
  sprites: WorkingSpriteSpec[];
  warnings: string[];
}

// Sprite.PNG is a base64 string on the wire by contract
// (internal/workingsprite/AGENTS.md).
interface WireSprite {
  id: string;
  manifest: string;
  png: string;
}

interface WireFiles {
  dir?: string;
  sprites?: WireSprite[] | null;
  warnings?: string[] | null;
}

function pngDataUrl(png: string): string {
  return `data:image/png;base64,${png}`;
}

/** Decode one strip to learn its pixel size. Never rejects: a failed
 * decode answers 0x0, which buildCustomSprite turns into a warning. */
function imageSize(src: string, signal: AbortSignal): Promise<{ width: number; height: number }> {
  return new Promise((resolve) => {
    if (signal.aborted) { resolve({ width: 0, height: 0 }); return; }
    const image = new Image();
    const life = createLifetime();
    const finish = (width = 0, height = 0): void => {
      life.dispose();
      image.onload = null;
      image.onerror = null;
      image.src = '';
      resolve({ width, height });
    };
    const aborted = (): void => finish();
    life.timeout(() => finish(), 5_000);
    signal.addEventListener('abort', aborted, { once: true });
    life.add(() => signal.removeEventListener('abort', aborted));
    image.onload = () => finish(image.naturalWidth, image.naturalHeight);
    image.onerror = () => finish();
    image.src = src;
  });
}

async function fetchCustomWorkingSprites(signal: AbortSignal): Promise<CustomWorkingSprites> {
  const wire = ((await readWorkingSpriteFiles()) ?? {}) as WireFiles;
  const result: CustomWorkingSprites = {
    dir: wire.dir ?? '',
    sprites: [],
    warnings: [...(wire.warnings ?? [])],
  };
  let pixels = 0;
  for (const entry of wire.sprites ?? []) {
    if (signal.aborted) break;
    const manifest = parseCustomManifest(entry.id, entry.manifest);
    if (typeof manifest === 'string') {
      result.warnings.push(manifest);
      continue;
    }
    const dimensions = pngDimensions(entry.png);
    if (!dimensions) {
      result.warnings.push(`${entry.id}.png: invalid PNG or image dimensions exceed the animation memory limit`);
      continue;
    }
    const area = dimensions.width * dimensions.height;
    if (pixels + area > MAX_LIBRARY_PIXELS) {
      result.warnings.push(`${entry.id}.png: the animation library exceeds its memory limit`);
      continue;
    }
    const src = pngDataUrl(entry.png);
    const { width, height } = await imageSize(src, signal);
    if (signal.aborted) break;
    const sprite = buildCustomSprite(entry.id, manifest, src, width, height);
    if (typeof sprite === 'string') {
      result.warnings.push(sprite);
      continue;
    }
    result.sprites.push(sprite);
    pixels += area;
  }
  return result;
}

const library = createEntityStore<CustomWorkingSprites, void>({
  name: 'workingSprites',
  backendForKey: () => usesFrontendAssetLibrary() ? null : '',
  source: async ({ apply, signal }) => {
    apply(await fetchCustomWorkingSprites(signal));
    // Nothing to release: the watcher lives backend-side and pushes
    // `spinner:changed`; the subscription below invalidates.
    return () => {};
  },
});

const store = createStore();
const hold = store.value<EntityAttachment<CustomWorkingSprites> | null>(() => null);
// Drop the entry first, as a fresh module load would, then the hold.
store.onReset(() => {
  library.resetForTest();
  hold.current?.release();
});

/** Load the list once, lazily. Safe to call from every consumer. */
export function ensureCustomWorkingSprites(): void {
  if (hold.current !== null) return;
  // Subscribe with the hold rather than at module load so importing the app
  // graph on the pairing screen never triggers a premature backend connect.
  store.lifetime.add(wailsEventOn('spinner:changed', () => {
    if (!usesFrontendAssetLibrary()) library.invalidate(KEY);
  }));
  hold.current = library.attach(KEY, undefined);
}

const EMPTY: CustomWorkingSprites = { dir: '', sprites: [], warnings: [] };

/** Reactive read; empty until the first load resolves. */
export function peekCustomWorkingSprites(): CustomWorkingSprites {
  return library.peek(KEY) ?? EMPTY;
}

export function customWorkingSpritesError(): string | null { return library.peekError(KEY); }

/**
 * Ready the working-indicator sprites before any turn starts, for as long
 * as animations are on: the custom list loads with the setting rather than
 * on the first working chip, and every showable bundled strip stays loaded
 * between turns (workingIndicator/retain.ts). Turning animations off, or
 * the returned stop, releases the strips.
 */
export function installWorkingSpriteReadiness(): () => void {
  return $effect.root(() => {
    $effect(() => {
      const settings = getSettings();
      if (!settings.spinnerAnimationsEnabled) {
        retainSpriteImages([]);
        return;
      }
      ensureCustomWorkingSprites();
      retainSpriteImages(showableSprites(
        peekCustomWorkingSprites().sprites,
        settings.spinnerDisabledAnimations ?? [],
        settings.spinnerCompactionAnimation,
      ));
    });
    return () => retainSpriteImages([]);
  });
}

const wiring = store.wiring((life) => {
  life.add(onFrontendAssetsChanged((kind) => {
    if (kind === 'spinners' && hold.current !== null && usesFrontendAssetLibrary()) library.invalidate(KEY);
  }));
});

/** Reloads the sprite library when its assets change: wired at boot by stores/wireAppStores.ts. */
export function wireWorkingSprites(): () => void {
  return wiring();
}
