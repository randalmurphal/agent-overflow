import { providerLabel } from '../providers/catalog';
import type { Item } from '../types/models';
import { displayModelLabel } from './modelLabels';
import { parseJsonObject } from './parseJsonObject';

interface SessionSide {
  provider: string;
  model: string;
}

function sessionSide(value: unknown): SessionSide | null {
  if (typeof value !== 'object' || value === null) return null;
  const { provider, model } = value as Record<string, unknown>;
  if (typeof provider !== 'string' || provider === '') return null;
  return { provider, model: typeof model === 'string' ? model : '' };
}

function sideLabel(side: SessionSide, withProvider: boolean): string {
  const model = side.model ? displayModelLabel(side.provider, side.model) : '';
  return [withProvider ? providerLabel(side.provider) : '', model].filter(Boolean).join(' ');
}

/**
 * The label of a session row's divider: the session ended and the one
 * started, from the row's meta (store.SessionBoundaryMeta). Another
 * provider shows both providers with their models; another model of the
 * same provider shows both models. A change the meta does not name whole
 * (a side missing, or a model missing on one provider) and the same model
 * show no sides.
 */
export function sessionDividerLabel(item: Pick<Item, 'meta'>): string {
  const meta = parseJsonObject(item.meta);
  const from = sessionSide(meta?.from);
  const to = sessionSide(meta?.to);
  if (!from || !to) return 'New session';
  if (from.provider !== to.provider) {
    return `New session · ${sideLabel(from, true)} → ${sideLabel(to, true)}`;
  }
  if (!from.model || !to.model || from.model === to.model) return 'New session';
  return `New session · ${sideLabel(from, false)} → ${sideLabel(to, false)}`;
}
