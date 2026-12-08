import { describe, expect, it } from 'vitest';
import { cloneResultText, refreshedToolsText } from './setupText';
import type { InstalledToolsRefresh } from '../../stores/bindings';

const row = (status: string, reason?: string, extra: object = {}) => ({
  repositoryID: 'gitlab:gitlab.example.com:7', name: 'api', status, reason, message: 'on this computer', ...extra,
});

describe('a clone result', () => {
  it('names the destination from this window, never the destination-written message', () => {
    expect(cloneResultText(row('failed', 'forge_not_signed_in'), 'GPU box'))
      .toBe('GPU box is not signed in to gitlab.example.com with glab, or Git there has no credential helper for it. Run glab auth login there, then use Refresh installed tools.');
    expect(cloneResultText(row('failed', 'not_found'), 'GPU box')).toContain('The glab sign-in on GPU box');
    expect(cloneResultText({ ...row('failed', 'forge_not_signed_in'), repositoryID: 'github:github.com:1' }, 'GPU box'))
      .toContain('Run gh auth login and gh auth setup-git there');
    expect(cloneResultText(row('failed', 'unsupported_forge'), 'GPU box'))
      .toBe('GPU box does not know gitlab.example.com as a GitHub or GitLab host. Sign in to it there with glab (glab auth login --hostname gitlab.example.com), then use Refresh installed tools.');
    expect(cloneResultText({ ...row('failed', 'clone_failed'), message: 'fatal: early EOF' }, 'GPU box'))
      .toContain('Detail from GPU box: fatal: early EOF');
    expect(cloneResultText(row('skipped', 'exists_unrelated', { path: '/srv/repos/api' }), 'GPU box'))
      .toBe('/srv/repos/api on GPU box already holds something else. Choose another folder.');
    for (const reason of ['no_identity', 'unsupported_forge', 'forge_unavailable', 'identity_mismatch', 'identity_unverified', 'address_rewritten', 'parent_changed', 'exists_ambiguous', 'archived_project', 'invalid_directory', 'register_failed', 'stopped']) {
      expect(cloneResultText(row('failed', reason), 'GPU box'), reason).not.toContain('this computer');
    }
  });

  it('shows where a clone landed', () => {
    expect(cloneResultText(row('cloned', undefined, { path: '/srv/repos/api' }), 'GPU box')).toBe('Cloned at /srv/repos/api.');
    expect(cloneResultText(row('already_registered'), 'GPU box')).toBe('Already a project on GPU box.');
  });

  it('falls back to the message only for a code this window does not know', () => {
    expect(cloneResultText(row('failed', 'something_new'), 'GPU box')).toBe('on this computer');
  });
});

describe('a tools refresh', () => {
  const base: InstalledToolsRefresh = {
    pathRefreshed: true, pathChanged: false, addedPathEntries: 0, providers: [], browserAvailable: false, browserRetried: false,
  } as unknown as InstalledToolsRefresh;

  it('says a reordered or shortened PATH changed, not that it is unchanged', () => {
    expect(refreshedToolsText({ ...base, pathChanged: true }, 'GPU box')).toContain('The shell PATH changed.');
    expect(refreshedToolsText(base, 'GPU box')).toContain('The shell PATH is unchanged.');
    expect(refreshedToolsText({ ...base, pathChanged: true, addedPathEntries: 2 }, 'GPU box')).toContain('Found 2 new folders on the shell PATH.');
  });

  it('says a failed probe once, naming the computer', () => {
    const text = refreshedToolsText({ ...base, pathRefreshed: false, pathProblem: 'probe_failed', pathError: "Could not read the login shell's PATH (exit status 1). The previous PATH is kept." }, 'GPU box');
    expect(text).toBe('Could not read the login shell on GPU box, so it keeps its previous PATH. No provider tools found.');
    expect(refreshedToolsText({ ...base, pathRefreshed: false, pathProblem: 'not_synced' }, 'GPU box')).toContain('GPU box did not read its login shell at startup');
  });

  it('reports the browser only when it looked again', () => {
    expect(refreshedToolsText({ ...base, browserRetried: true, browserAvailable: true }, 'GPU box')).toContain('Browser tools are now available.');
    expect(refreshedToolsText({ ...base, browserRetried: true, browserError: 'no Chromium on PATH.' }, 'GPU box')).toContain('still unavailable (no Chromium on PATH).');
    expect(refreshedToolsText({ ...base, browserAvailable: true }, 'GPU box')).not.toContain('Browser');
  });
});
