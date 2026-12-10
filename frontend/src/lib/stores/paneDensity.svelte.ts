import { getSettings, updateSetting } from './settings.svelte';
import { onFrontendValueChanged, readFrontendValue, writeFrontendValue } from './frontendStorage';
import {
  CUSTOM_MIN_PANE_WIDTH_MAX_PX,
  CUSTOM_MIN_PANE_WIDTH_MIN_PX,
  DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX,
  PANE_DENSITY_MIN_WIDTHS,
  clampCustomMinPaneWidth,
} from '../utils/paneWidths';
import { createStore } from '../utils/store.svelte';
import type { PaneDensityMode } from '../types/settings';

export type { PaneDensityMode };
export {
  CUSTOM_MIN_PANE_WIDTH_MAX_PX,
  CUSTOM_MIN_PANE_WIDTH_MIN_PX,
  DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX,
  PANE_DENSITY_MIN_WIDTHS,
};

const DEFAULT_PANE_DENSITY: PaneDensityMode = 'compact';
const CUSTOM_STORAGE_KEY = 'pane-density-custom';
const PREFERENCES_STORAGE_KEY = 'preferences';

interface CustomPaneWidthPreference {
  readonly active: boolean;
  readonly widthPx: number;
}

const DEFAULT_CUSTOM: CustomPaneWidthPreference = {
  active: false,
  widthPx: DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX,
};

function readCustomPreference(): CustomPaneWidthPreference {
  const raw = readFrontendValue(CUSTOM_STORAGE_KEY);
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return DEFAULT_CUSTOM;
  const record = raw as Record<string, unknown>;
  const active = record.active === true;
  const widthPx = typeof record.widthPx === 'number'
    ? clampCustomMinPaneWidth(record.widthPx)
    : DEFAULT_CUSTOM_MIN_PANE_WIDTH_PX;
  return { active, widthPx };
}

type MinPaneWidthListener = (prev: number, next: number) => void;

const store = createStore();
const custom = store.raw<CustomPaneWidthPreference>(readCustomPreference);
const lastMin = store.value(() => getMinPaneWidth());
const listeners = store.registry(new Set<MinPaneWidthListener>());

function syncMinPaneWidth(prev = lastMin.current): void {
  const next = getMinPaneWidth();
  lastMin.current = next;
  if (prev === next) return;
  for (const listener of listeners) listener(prev, next);
}

function saveCustom(next: CustomPaneWidthPreference): void {
  custom.current = next;
  writeFrontendValue(CUSTOM_STORAGE_KEY, next);
}

const wiring = store.wiring((life) => {
  lastMin.current = getMinPaneWidth();
  if (typeof window === 'undefined') return;
  life.add(onFrontendValueChanged(CUSTOM_STORAGE_KEY, () => {
    const prev = getMinPaneWidth();
    custom.current = readCustomPreference();
    syncMinPaneWidth(prev);
  }));
  life.add(onFrontendValueChanged(PREFERENCES_STORAGE_KEY, () => {
    syncMinPaneWidth();
  }));
});

export function wirePaneDensity(): () => void {
  return wiring();
}

export function onMinPaneWidthChange(listener: MinPaneWidthListener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

export function getPaneDensityMode(): PaneDensityMode {
  // Validate against the known modes, not just null/undefined: a corrupt
  // persisted value would otherwise flow through as an undefined min width
  // ("min-width:undefinedpx", silently dropped) instead of falling back.
  const mode = getSettings().paneDensity;
  return mode != null && mode in PANE_DENSITY_MIN_WIDTHS ? mode : DEFAULT_PANE_DENSITY;
}

export function isCustomMinPaneWidthActive(): boolean {
  return custom.current.active;
}

export function getCustomMinPaneWidth(): number {
  return custom.current.widthPx;
}

export function getMinPaneWidth(): number {
  return custom.current.active
    ? custom.current.widthPx
    : PANE_DENSITY_MIN_WIDTHS[getPaneDensityMode()];
}

export async function setPaneDensityMode(mode: PaneDensityMode): Promise<void> {
  const prev = getMinPaneWidth();
  if (custom.current.active) {
    saveCustom({ active: false, widthPx: custom.current.widthPx });
  }
  if (mode !== getPaneDensityMode()) {
    await updateSetting('paneDensity', mode);
  }
  syncMinPaneWidth(prev);
}

export function setCustomMinPaneWidthActive(active: boolean): void {
  if (custom.current.active === active) return;
  const prev = getMinPaneWidth();
  saveCustom({ active, widthPx: custom.current.widthPx });
  syncMinPaneWidth(prev);
}

export function setCustomMinPaneWidth(widthPx: number): void {
  const clamped = clampCustomMinPaneWidth(widthPx);
  if (custom.current.active && custom.current.widthPx === clamped) return;
  const prev = getMinPaneWidth();
  saveCustom({ active: true, widthPx: clamped });
  syncMinPaneWidth(prev);
}
