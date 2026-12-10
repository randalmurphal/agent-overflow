import { makeThread as makeBaseThread } from '../../../test/helpers/chat';
import { beforeEach, describe, expect, it } from 'vitest';
import { threadGroupMatchesQuery, threadMatchesQuery } from './threadSearch';
import { applySettingsSnapshot } from '../../stores/settings.svelte';
import { makeSettings } from '../../../test/helpers/settings';
import type { Thread, ThreadGroup } from '../../types/models';
import type { ThreadTicketLink } from '../../../../bindings/agent-overflow/internal/store/models';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    projectId: undefined,
    id: 't1',
    title: 'My Thread',
    workspacePath: '/home/me/project',
    projectPath: '/home/me/project',
    ...overrides,
  });
}

function ticketLink(): ThreadTicketLink {
  return {
    kind: 'jira', site: 'https://example.atlassian.net', issueId: '10001', key: 'WEB-1', title: 'Retry cursor returns no rows',
    statusId: '3', statusName: 'In Progress', statusGroup: 'in_progress', origin: 'manual', linkedAt: 1,
    state: 'current', connectionId: 'c1',
  };
}

describe('threadMatchesQuery', () => {
  beforeEach(() => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: true }));
  });

  it('does not match linked ticket key or title when issue trackers are off, while branch still matches', () => {
    applySettingsSnapshot(makeSettings({ issueTrackersEnabled: false }));
    const thread = makeFixtureThread({ branch: 'feat/web-9-login', ticketLink: ticketLink() });
    expect(threadMatchesQuery(thread, 'web-1')).toBe(false);
    expect(threadMatchesQuery(thread, 'retry cursor')).toBe(false);
    expect(threadMatchesQuery(thread, 'web-9')).toBe(true);
  });
  it.each([
    ['matches everything when the query is empty (no filter)', {}, '', true],
    ['matches on a title substring', { title: 'Deploy Script' }, 'deploy', true],
    ['matches on a workspace-path substring', { workspacePath: '/var/logs/app' }, 'logs', true],
    ['matches on a branch substring', { branch: 'feat/ABC-123-login-timeout' }, 'abc-123', true],
    [
      'returns false when title, path, and branch do not contain the query',
      { title: 'abc', workspacePath: '/x/y', branch: 'main' },
      'zzz',
      false,
    ],
    ['matches on the linked ticket\'s key', { ticketLink: ticketLink() }, 'web-1', true],
    ['matches on the linked ticket\'s title', { ticketLink: ticketLink() }, 'retry cursor', true],
    ['does not match a ticket the thread is not linked to', {}, 'web-1', false],
  ] as const)('%s', (_name, overrides, query, expected) => {
    expect(threadMatchesQuery(makeFixtureThread(overrides), query)).toBe(expected);
  });

  it('expects a pre-lowercased query — it lowercases the haystack, not the query', () => {
    // Callers normalize (ProjectsSection: query.trim().toLowerCase()). A raw
    // uppercase query is the caller's bug, and this pins that contract.
    expect(threadMatchesQuery(makeFixtureThread({ title: 'Deploy' }), 'DEPLOY')).toBe(false);
    expect(threadMatchesQuery(makeFixtureThread({ title: 'Deploy' }), 'deploy')).toBe(true);
  });

  it.each(['workflow', 'workflow-studio', 'workflow-triage'] as const)('never matches %s threads', (mode) => {
    expect(threadMatchesQuery(makeFixtureThread({ mode, title: 'Exact match' }), '')).toBe(false);
    expect(threadMatchesQuery(makeFixtureThread({ mode, title: 'Exact match' }), 'exact')).toBe(false);
  });
});

describe('threadGroupMatchesQuery', () => {
  function makeGroup(overrides: Partial<ThreadGroup> = {}): ThreadGroup {
    return {
      id: 'g1',
      projectId: 'p1',
      name: 'Release Prep',
      createdAt: 0,
      updatedAt: 0,
      ...overrides,
    };
  }

  it('matches everything when the query is empty (no filter)', () => {
    expect(threadGroupMatchesQuery(makeGroup(), '')).toBe(true);
  });

  it('matches on a name substring', () => {
    expect(threadGroupMatchesQuery(makeGroup(), 'release')).toBe(true);
    expect(threadGroupMatchesQuery(makeGroup(), 'prep')).toBe(true);
  });

  it('returns false when the name does not contain the query', () => {
    expect(threadGroupMatchesQuery(makeGroup(), 'zzz')).toBe(false);
  });

  it('expects a pre-lowercased query, like threadMatchesQuery', () => {
    expect(threadGroupMatchesQuery(makeGroup(), 'RELEASE')).toBe(false);
  });
});
