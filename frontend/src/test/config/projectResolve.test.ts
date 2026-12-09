// Each Vitest project in vitest.config.ts owns its `resolve` config. The
// svelte plugin appends to `resolve.conditions` in place, so a shared object
// or array would carry one project's append into another in an order that
// varies by run, and change every module's key in Vitest's module cache.
import { describe, expect, it } from 'vitest';
import config from '../../../vitest.config';

type Project = { test?: { name?: string }; resolve?: { conditions?: string[] } };

describe('vitest.config.ts projects', () => {
  const projects = (config.test?.projects ?? []) as Project[];

  it('each have a resolve config with conditions', () => {
    expect(projects.map((project) => project.test?.name)).toEqual(['unit', 'unit-isolated', 'browser', 'browser-isolated', 'manual']);
    for (const project of projects) {
      expect(project.resolve?.conditions, project.test?.name).toEqual(['browser']);
    }
  });

  it('share no resolve object or conditions array', () => {
    const resolves = new Set(projects.map((project) => project.resolve));
    const conditions = new Set(projects.map((project) => project.resolve?.conditions));
    expect(resolves.size).toBe(projects.length);
    expect(conditions.size).toBe(projects.length);
  });
});
