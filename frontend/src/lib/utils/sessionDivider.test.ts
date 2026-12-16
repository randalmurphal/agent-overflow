import { describe, expect, it } from 'vitest';
import { sessionDividerLabel } from './sessionDivider';

function meta(from: { provider: string; model: string }, to: { provider: string; model: string }) {
  return { meta: JSON.stringify({ from, to }) };
}

describe('sessionDividerLabel', () => {
  it('shows no sides when the model stays the same', () => {
    expect(sessionDividerLabel(meta({ provider: 'claude', model: 'claude-opus-4-7' }, { provider: 'claude', model: 'claude-opus-4-7' }))).toBe('New session');
  });

  it('shows the models when the provider stays the same', () => {
    expect(sessionDividerLabel(meta({ provider: 'claude', model: 'claude-opus-4-7' }, { provider: 'claude', model: 'claude-sonnet-4-6' }))).toBe('New session · Opus 4.7 → Sonnet 4.6');
  });

  it('shows the providers with their models when the provider changes', () => {
    expect(sessionDividerLabel(meta({ provider: 'claude', model: 'claude-opus-4-7' }, { provider: 'codex', model: 'gpt-5.4' }))).toBe('New session · Claude Opus 4.7 → Codex GPT 5.4');
  });

  it('shows the provider alone for a side that names no model', () => {
    expect(sessionDividerLabel(meta({ provider: 'agy', model: '' }, { provider: 'claude', model: 'claude-opus-4-7' }))).toBe('New session · Antigravity → Claude Opus 4.7');
  });

  it('shows no sides for a change of model on one provider that names one model only', () => {
    expect(sessionDividerLabel(meta({ provider: 'claude', model: '' }, { provider: 'claude', model: 'claude-opus-4-7' }))).toBe('New session');
    expect(sessionDividerLabel(meta({ provider: 'claude', model: 'claude-opus-4-7' }, { provider: 'claude', model: '' }))).toBe('New session');
  });

  it('shows no sides for a row whose meta names none', () => {
    expect(sessionDividerLabel({ meta: '' })).toBe('New session');
    expect(sessionDividerLabel({ meta: JSON.stringify({ from: { model: 'x' } }) })).toBe('New session');
  });
});
