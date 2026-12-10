import { seedSettingsPages } from '../../../test/helpers/settingsPages';
// The search index is checked against the pages it describes: every page is
// mounted with the shipped-default settings, and the anchors it renders are
// compared with the entries `fields.ts` registers for it. Both directions
// fail (an unregistered control is unsearchable, a registered control that
// no page renders is a dead search hit), and a label or hint that differs
// from the index would make the search result read differently from the
// row it lands on.

import { describe, expect, it, beforeEach } from 'vitest';
import { render } from '@testing-library/svelte';
import { SETTINGS_FIELDS, SETTINGS_PROVIDERS, settingsFields } from './fields';
import { SETTINGS_PAGES } from './pages';
import { SETTINGS_SECTIONS, settingsSectionAvailable, type SettingsSection } from '../../stores/settingsSections';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { makeSettings } from '../../../test/helpers/settings';
import { stageNoRemoteBuild } from '../../../test/helpers/buildVariant';


async function settle(): Promise<void> {
  for (let i = 0; i < 5; i += 1) {
    await new Promise((resolve) => setTimeout(resolve, 0));
  }
}

describe('settings field index', () => {
  it('has unique ids, each on a page that exists', () => {
    const ids = SETTINGS_FIELDS.map((f) => f.id);
    expect(new Set(ids).size).toBe(ids.length);
    const pages = new Set<string>(SETTINGS_SECTIONS.map((s) => s.id));
    for (const field of SETTINGS_FIELDS) {
      expect(pages.has(field.section), `${field.id} names page ${field.section}`).toBe(true);
    }
  });

  it('gives every provider in settings order its own page', () => {
    const pages = new Set<string>(SETTINGS_SECTIONS.map((s) => s.id));
    for (const provider of SETTINGS_PROVIDERS) expect(pages.has(provider), provider).toBe(true);
  });
});

/**
 * Mounts one page and compares its anchors with the fields this build's
 * index registers for it.
 */
async function expectPageRendersItsFields(section: SettingsSection): Promise<void> {
  const { container } = render(SETTINGS_PAGES[section]);
  await settle();

  const rendered = new Map<string, { label: string | undefined; hint: string | undefined }>();
  for (const el of container.querySelectorAll<HTMLElement>('[data-settings-field]')) {
    const id = el.dataset.settingsField ?? '';
    expect(rendered.has(id), `${section} renders ${id} twice`).toBe(false);
    rendered.set(id, { label: el.dataset.settingsLabel, hint: el.dataset.settingsHint });
  }

  const expected = settingsFields().filter((f) => f.section === section);
  const expectedIds = new Set(expected.map((f) => f.id));

  for (const id of rendered.keys()) {
    expect(expectedIds.has(id), `${section} renders unregistered field ${id}`).toBe(true);
  }

  for (const field of expected) {
    const got = rendered.get(field.id);
    if (!got) {
      expect(field.conditional ?? false, `${field.id} is registered but not rendered`).toBe(
        true,
      );
      continue;
    }
    expect(got.label, `${field.id} label`).toBe(field.label);
    if (field.hint !== undefined && got.hint !== undefined) {
      expect(got.hint, `${field.id} hint`).toBe(field.hint);
    }
  }
}

describe('every page renders exactly its registered fields', () => {
  beforeEach(async () => {
    await seedSettingsPages();
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
  });

  for (const section of SETTINGS_SECTIONS) {
    it(`${section.id}`, async () => {
      await expectPageRendersItsFields(section.id);
    });
  }
});

describe('experimental settings gating', () => {
  it('omits Issues pages and fields when issueTrackersEnabled is off by default', async () => {
    await seedSettingsPages();
    const offered = new Set(settingsFields().map((f) => f.id));
    expect(offered.has('experimental.assistants')).toBe(true);
    expect(offered.has('experimental.issue-trackers')).toBe(true);
    for (const section of SETTINGS_SECTIONS) {
      if (section.group === 'Issues') {
        expect(settingsSectionAvailable(section.id), section.id).toBe(false);
        expect(settingsFields().some((f) => f.section === section.id), section.id).toBe(false);
      }
    }
  });
});

describe('without remote access, every offered page renders exactly its registered fields', () => {
  beforeEach(async () => {
    stageNoRemoteBuild();
    await seedSettingsPages();
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
  });

  for (const section of SETTINGS_SECTIONS) {
    it(`${section.id}`, async () => {
      if (!settingsSectionAvailable(section.id)) {
        expect(settingsFields().some((f) => f.section === section.id), section.id).toBe(false);
        return;
      }
      await expectPageRendersItsFields(section.id);
    });
  }

  it('excludes remote fields from this build and keeps them in the full index', () => {
    const offered = new Set(settingsFields().map((f) => f.id));
    for (const id of [
      'notifications.phone-push',
      'notifications.phone-push-credential',
      'theme.copy-files',
      'working-indicator.copy-files',
      'remote.tailnet',
      'systems.device-name',
    ]) {
      expect(offered.has(id), id).toBe(false);
      expect(SETTINGS_FIELDS.some((f) => f.id === id), id).toBe(true);
    }
    expect(settingsFields().find((f) => f.id === 'notifications.quiet-when')?.hint).toBe(
      'Held back on this screen only.',
    );
  });
});

describe('with remote access and experimental features enabled, the index is the full list', () => {
  it('offers every registered field', () => {
    applySettingsSnapshot(makeSettings({ assistantsEnabled: true, issueTrackersEnabled: true }));
    expect(settingsFields()).toEqual(SETTINGS_FIELDS);
  });
});
