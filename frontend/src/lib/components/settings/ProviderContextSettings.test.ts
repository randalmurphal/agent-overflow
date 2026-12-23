import { describe, expect, it, beforeEach } from 'vitest';
import { render, fireEvent, waitFor } from '@testing-library/svelte';
import ProviderContextSettings from './ProviderContextSettings.svelte';
import { loadSettingsFixture } from '../../../test/helpers/settingsFixture';
import { setBindingMock, getBindingMock } from '../../../test/mocks/bindings-app';
import { makeSettings } from '../../../test/helpers/settings';

const row = {
  model: 'gpt-6.3-astra', name: 'GPT-6.3 Astra',
  limits: {base:272000, max:872000, usablePercent:95},
  preference:{}, native:{window:600000,windowSource:'config.toml'},
  inherited:{window:600000,tokens:540000,windowSource:'config.toml'},
  effective:{window:600000,tokens:540000,windowSource:'config.toml'},
};

describe('provider context controls', () => {
  beforeEach(async () => {
    const settings = makeSettings({contextPreferences:{'claude':{compact:'percent',value:45}}});
    setBindingMock('GetSettings', async () => settings);
    setBindingMock('UpdateSettings', async (patch) => ({ ...settings, ...patch as object }));
    setBindingMock('GetProviderContext', async () => ({rows:[row], preference:{}}));
    await loadSettingsFixture();
  });

  it('distinguishes native settings from model defaults and stores the extended intent', async () => {
    const ui = render(ProviderContextSettings,{props:{provider:'codex'}});
    const select = await ui.findByLabelText('Context window');
    expect(ui.getByRole('option',{name:'Use Codex settings · 600k · config.toml'})).toBeTruthy();
    expect(ui.getByRole('option',{name:'Model default · 272k'})).toBeTruthy();
    expect(ui.getByRole('option',{name:'Extended · 872k'})).toBeTruthy();
    await fireEvent.change(select,{target:{value:'max'}});
    await waitFor(() => expect(getBindingMock('UpdateSettings')).toHaveBeenCalledWith({
      contextPreferences:{claude:{compact:'percent',value:45},codex:{window:'max'}},
    }));
  });

  it('edits one model without changing the provider', async () => {
    const ui = render(ProviderContextSettings,{props:{provider:'codex'}});
    await fireEvent.click(await ui.findByRole('button',{name:/astra/i}));
    expect(ui.getByText('570k usable · 95% of the window')).toBeTruthy();
    await fireEvent.change(ui.getAllByLabelText('Context window')[1],{target:{value:'max'}});
    await waitFor(() => expect(getBindingMock('UpdateSettings')?.mock.calls[0][0]).toMatchObject({
      contextPreferences:{'codex/gpt-6.3-astra':{window:'max'}},
    }));
  });

  it('offers percentage only for Claude and keeps numeric entries in range', async () => {
    setBindingMock('GetProviderContext',async()=>({rows:[{...row, native:{percent:35,compactSource:'settings.json'},limits:{base:200000,max:1000000}}],preference:{compact:'percent',value:45}}));
    const ui = render(ProviderContextSettings,{props:{provider:'claude'}});
    const input = await ui.findByLabelText('Auto-compact percentage');
    expect(ui.getByRole('option',{name:'Use Claude settings · 35% · settings.json'})).toBeTruthy();
    expect(ui.queryByRole('option',{name:'Token count'})).toBeNull();
    await fireEvent.change(input,{target:{value:'101'}});
    expect(ui.getByRole('alert')).toBeTruthy();
    expect(getBindingMock('UpdateSettings')).not.toHaveBeenCalled();
    await fireEvent.change(input,{target:{value:'55'}});
    await waitFor(() => expect(getBindingMock('UpdateSettings')?.mock.calls[0][0]).toMatchObject({
      contextPreferences:{claude:{compact:'percent',value:55}},
    }));
  });

  it('resets an Antigravity threshold without clearing a model override', async () => {
    const preference = {compact:'tokens',value:25000};
    const model = {'agy/gemini-4-hydrogen':{compact:'percent',value:40}};
    const settings = makeSettings({contextPreferences:{agy:preference,...model}});
    setBindingMock('GetSettings', async () => settings);
    setBindingMock('UpdateSettings', async patch => ({...settings,...patch as object}));
    setBindingMock('GetProviderContext', async () => ({rows:[row], preference}));
    await loadSettingsFixture();
    const ui = render(ProviderContextSettings,{props:{provider:'agy'}});
    await fireEvent.click(await ui.findByRole('button',{name:'Reset to defaults'}));
    await waitFor(() => expect(getBindingMock('UpdateSettings')).toHaveBeenCalledWith({
      contextPreferences:model,
    }));
  });

  it('keeps fixed windows read-only and hides unsupported overrides', async () => {
    setBindingMock('GetProviderContext', async () => ({rows:[row], preference:{}, disabled:'Requires Antigravity CLI 1.5.32 or later'}));
    const ui=render(ProviderContextSettings,{props:{provider:'agy'}});
    expect(await ui.findByText('Set by the model')).toBeTruthy();
    expect(ui.queryByRole('combobox')).toBeNull();
  });
});
