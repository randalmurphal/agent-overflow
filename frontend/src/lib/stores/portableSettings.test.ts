import { describe, expect, it } from 'vitest';
import portableKeys from '../../../../internal/settings/testdata/portable_keys.json';
import { PORTABLE_SETTINGS, isPortableSetting, portableSettingLabel, portableSettingText } from './portableSettings';

describe('the portable preferences this window copies', () => {
  it('are exactly the Go allowlist, each with a label', () => {
    expect(Object.keys(PORTABLE_SETTINGS)).toEqual(portableKeys);
    for (const key of portableKeys) expect(portableSettingLabel(key), key).not.toBe(key);
  });

  it('refuses a key outside the allowlist', () => {
    for (const key of ['accountAutoContinue', 'editor', 'claudeMaxCommandTimeoutHours', 'agentNotes']) {
      expect(isPortableSetting(key), key).toBe(false);
    }
  });

  it('words values the way their settings pages do, never as raw JSON', () => {
    expect(portableSettingLabel('claudeOwnMemoryOff')).toBe('Turn off Claude’s own memory');
    expect(portableSettingText('claudeOwnMemoryOff', 'always')).toBe('In every conversation');
    expect(portableSettingText('claudeOwnMemoryOff', 'never')).toBe('Never');
    expect(portableSettingText('claudeThinking', { mode: 'budget', budgetTokens: 8000 })).toBe('Fixed budget, 8,000 tokens');
    expect(portableSettingText('claudeThinking', { mode: '', display: 'omitted' })).toBe('Claude’s default, hidden thinking');
    expect(portableSettingText('claudeThinking', {})).toBe('Claude’s default');
    expect(portableSettingText('claudeTodoRemindersDisabled', true)).toBe('Off');
    expect(portableSettingText('accountAutoSwitchStrategy', 'account-order')).toBe('Card order');
    expect(portableSettingText('textGenerationProvider', 'codex')).toBe('Codex');
    expect(portableSettingText('claudeAutoCompactStandardPercent', 80)).toBe('80%');
    for (const key of portableKeys) expect(portableSettingText(key, undefined), key).not.toMatch(/[{}]/);
  });
});
