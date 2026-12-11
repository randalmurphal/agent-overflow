import { describe, expect, it, beforeEach } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import ChatSettings from './ChatSettings.svelte';
import { loadSettingsFixture as loadSettings } from '../../../test/helpers/settingsFixture';
import { setBindingMock, getBindingMock } from '../../../test/mocks/bindings-app';
import { getSettings } from '../../stores/settings.svelte';
import {
  CUSTOM_MIN_PANE_WIDTH_MIN_PX,
  getMinPaneWidth,
  isCustomMinPaneWidthActive,
} from '../../stores/paneDensity.svelte';
import type { Settings } from '../../types/settings';
import { makeSettings } from '../../../test/helpers/settings';

async function seed(overrides: Partial<Settings> = {}): Promise<Settings> {
  const merged = makeSettings(overrides);
  setBindingMock('GetSettings', async () => merged);
  setBindingMock('SyncDeviceSettings', async () => ({ skipped: [] }));
  setBindingMock('UpdateSettings', async (patch: unknown) => {
    const p = (patch as Record<string, unknown>) ?? {};
    return { ...merged, ...p };
  });
  await loadSettings();
  return merged;
}

describe('<ChatSettings> — Messages', () => {
  beforeEach(async () => {
    await seed();
  });

  it('dispatches collapseDiffPreviews patch when the toggle is clicked', async () => {
    const { getByRole } = render(ChatSettings);
    const toggle = getByRole('switch', { name: 'Toggle Collapse Diff Previews' });
    // On by default, so the first click is the turn-off.
    expect(toggle.getAttribute('aria-checked')).toBe('true');

    await fireEvent.click(toggle);

    expect(getSettings().collapseDiffPreviews).toBe(false);
    const mock = getBindingMock('SetClientPreferences');
    expect(mock).toBeDefined();
    await waitFor(() => expect(mock!.mock.calls.length).toBeGreaterThan(0));
    expect(JSON.parse(String(mock!.mock.calls.at(-1)![0])).collapseDiffPreviews).toBe(false);
    expect(getBindingMock('SyncDeviceSettings')!.mock.calls).toHaveLength(0);
  });

  it('renders the collapse toggle unchecked when the setting is off', async () => {
    await seed({ collapseDiffPreviews: false });
    const { getByRole } = render(ChatSettings);
    const toggle = getByRole('switch', { name: 'Toggle Collapse Diff Previews' });
    expect(toggle.getAttribute('aria-checked')).toBe('false');
  });
});

describe('<ChatSettings> — Pane density', () => {
  beforeEach(async () => {
    await seed();
  });

  it('dispatches paneDensity patch on change', async () => {
    const { getByTestId } = render(ChatSettings);
    const option = getByTestId('pane-density-option-spacious');
    const input = option.querySelector('input[type="radio"]') as HTMLInputElement;
    await fireEvent.click(input);

    expect(getSettings().paneDensity).toBe('spacious');
    const mock = getBindingMock('SetClientPreferences');
    expect(mock).toBeDefined();
    await waitFor(() => expect(mock!.mock.calls.length).toBeGreaterThan(0));
    expect(JSON.parse(String(mock!.mock.calls.at(-1)![0])).paneDensity).toBe('spacious');
    expect(getBindingMock('SyncDeviceSettings')!.mock.calls).toHaveLength(0);
  });

  it('activates custom min-width in frontend storage, clamps invalid input, and exits cleanly back to a preset', async () => {
    const { getByTestId, queryByTestId } = render(ChatSettings);
    expect(queryByTestId('pane-density-custom-width')).toBeNull();

    const customRadio = getByTestId('pane-density-option-custom').querySelector('input[type="radio"]') as HTMLInputElement;
    await fireEvent.click(customRadio);
    expect(isCustomMinPaneWidthActive()).toBe(true);
    expect(getBindingMock('SyncDeviceSettings')!.mock.calls).toHaveLength(0);
    expect(getBindingMock('UpdateSettings')!.mock.calls).toHaveLength(0);

    const widthInput = getByTestId('pane-density-custom-width') as HTMLInputElement;
    widthInput.value = '480';
    await fireEvent.change(widthInput);
    expect(getMinPaneWidth()).toBe(480);

    // Out-of-range values snap both the store and the rendered field.
    widthInput.value = '100';
    await fireEvent.change(widthInput);
    expect(getMinPaneWidth()).toBe(CUSTOM_MIN_PANE_WIDTH_MIN_PX);
    expect(widthInput.value).toBe(String(CUSTOM_MIN_PANE_WIDTH_MIN_PX));

    const compactRadio = getByTestId('pane-density-option-compact').querySelector('input[type="radio"]') as HTMLInputElement;
    await fireEvent.click(compactRadio);
    expect(isCustomMinPaneWidthActive()).toBe(false);
    expect(getMinPaneWidth()).toBe(560);
  });
});

describe('<ChatSettings> — Chat width', () => {
  beforeEach(async () => {
    await seed();
  });

  it('picks a preset as a local preference and reads out its width', async () => {
    const { getByRole, getByTestId, queryByTestId } = render(ChatSettings);
    const group = getByRole('radiogroup', { name: 'Chat width' });
    expect(getByRole('radio', { name: 'Standard' }).getAttribute('aria-checked')).toBe('true');
    expect(getByTestId('chat-width-readout').textContent).toContain('920px');
    expect(queryByTestId('chat-width-custom')).toBeNull();

    await fireEvent.click(getByRole('radio', { name: 'Wide' }));
    expect(getSettings().chatWidth).toBe('wide');
    expect(getByTestId('chat-width-readout').textContent).toContain('1200px');
    await fireEvent.click(getByRole('radio', { name: 'Full' }));
    expect(getByTestId('chat-width-readout').textContent).toBe('Fills the pane');
    expect(group.querySelectorAll('[role="radio"]')).toHaveLength(5);

    const mock = getBindingMock('SetClientPreferences')!;
    await waitFor(() => expect(JSON.parse(String(mock.mock.calls.at(-1)![0])).chatWidth).toBe('full'));
    expect(getBindingMock('UpdateSettings')!.mock.calls).toHaveLength(0);
    expect(getBindingMock('SyncDeviceSettings')!.mock.calls).toHaveLength(0);
  });

  it('shows the px field only for Custom, clamps it, and keeps the value across presets', async () => {
    const { getByRole, getByTestId, queryByTestId } = render(ChatSettings);
    await fireEvent.click(getByRole('radio', { name: 'Custom' }));
    const input = getByTestId('chat-width-custom') as HTMLInputElement;
    expect(input.value).toBe(String(getSettings().chatWidthCustomPx));

    input.value = '1500';
    await fireEvent.change(input);
    expect(getSettings().chatWidthCustomPx).toBe(1500);
    expect(getByTestId('chat-width-readout').textContent).toContain('1500px');

    input.value = '10';
    await fireEvent.change(input);
    expect(getSettings().chatWidthCustomPx).toBe(480);
    expect(input.value).toBe('480');

    await fireEvent.click(getByRole('radio', { name: 'Narrow' }));
    expect(queryByTestId('chat-width-custom')).toBeNull();
    expect(getSettings().chatWidthCustomPx).toBe(480);
  });
});

describe('<ChatSettings> — Activity runs', () => {
  beforeEach(async () => {
    await seed();
  });

  it('renders the activity-run block on the Chat page with Expanded selected by default and dispatches Collapsed', async () => {
    const { getByTestId } = render(ChatSettings);
    expect(getByTestId('settings-activity-runs')).toBeTruthy();
    expect(getByTestId('settings-activity-run-window-rows')).toBeTruthy();

    const expandedInput = getByTestId('activity-run-option-expanded').querySelector('input[type="radio"]') as HTMLInputElement;
    const collapsedInput = getByTestId('activity-run-option-collapsed').querySelector('input[type="radio"]') as HTMLInputElement;
    expect(expandedInput.checked).toBe(true);
    expect(collapsedInput.checked).toBe(false);

    await fireEvent.click(collapsedInput);

    expect(getSettings().activityRunLiveDefault).toBe('collapsed');
    const mock = getBindingMock('SetClientPreferences');
    expect(mock).toBeDefined();
    await waitFor(() => expect(mock!.mock.calls.length).toBeGreaterThan(0));
    expect(JSON.parse(String(mock!.mock.calls.at(-1)![0])).activityRunLiveDefault).toBe('collapsed');
    expect(getBindingMock('SyncDeviceSettings')!.mock.calls).toHaveLength(0);
  });
});
