import type { ContextRow } from '../../../../bindings/agent-overflow/internal/app/models';
import type { Preference, Resolution } from '../../../../bindings/agent-overflow/internal/provider/contextpolicy/models';
import type { ProviderDefinition } from '../../providers/catalog';

export type Choice = { id: string; label: string; note?: string };

export function tokens(n: number): string {
  if (!n) return 'Provider default';
  if (n % 1_000_000 === 0) return n / 1_000_000 + 'M';
  if (n % 100 === 0) return n / 1000 + 'k';
  return n.toLocaleString();
}

export function threshold(r: Resolution, fallback: string): string {
  if (r.tokens) return tokens(r.tokens);
  return r.percent ? r.percent + '%' : fallback;
}

function range(values: number[]): string {
  const known = values.filter(n => n > 0);
  if (!known.length) return '';
  const min = Math.min(...known), max = Math.max(...known);
  return min === max ? tokens(max) : [tokens(min), tokens(max)].join('–');
}

export function choices(def: ProviderDefinition, rows: ContextRow[], scope: ContextRow | undefined, pref: Preference, verified: boolean) {
  const { contextControl: mode, label } = def;
  const {native, inherited} = scope ?? rows[0];
  const inherit = scope ? 'Default' : 'Use ' + label + ' settings';
  const source = (value: string, origin: string, fallback: string) =>
    !verified ? 'Unverified' : origin ? value + ' · ' + origin : fallback;
  const varies = rows.some(row => row.native.window !== native.window || row.native.windowSource !== native.windowSource);
  const window: Choice[] = [{
    id: '', label: inherit, note: scope ? tokens(inherited.window) : varies ? 'By model' :
      source(tokens(native.window), native.windowSource, 'Model defaults'),
  }];
  const models = scope ? [scope] : rows;
  if (mode === 'capacity') {
    const base = range(models.map(r => r.limits.base));
    const extended = range(models.map(r => r.limits.max > r.limits.base ? r.limits.max : 0));
    if (base || pref.window === 'base') window.push({id:'base', label:'Model default', note:base || 'Unavailable'});
    if (extended || pref.window === 'max') window.push({id:'max', label:'Extended', note:extended || 'Unavailable'});
  } else if (mode === 'compactWindow') {
    window.push({id:'200000',label:'200k'});
    if (models.some(r => r.limits.max >= 1_000_000) || pref.size === 1_000_000) {
      window.push({id:'1000000',label:'1M'});
    }
    window.push({id:'custom',label:'Custom size'});
  }
  const compact: Choice[] = [{
    id: '', label: inherit, note: scope ? threshold(inherited,label) :
      source(native.percent ? native.percent + '%' : tokens(native.tokens), native.compactSource,
        mode === 'capacity' ? '90% · ' + label : 'Provider default'),
  }, {id:'percent',label:'Percentage'}];
  if (mode !== 'compactWindow') compact.push({id:'tokens',label:'Token count'});
  return {window,compact};
}
