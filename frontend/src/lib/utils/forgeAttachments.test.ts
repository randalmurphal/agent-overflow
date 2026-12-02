import { describe, expect, it } from 'vitest';
import {
  FORGE_ATTACHMENT_HREF_PREFIX,
  browserUrlForForgeAttachment,
  buildForgeAttachmentHref,
  forgeAttachmentName,
  isForgeAttachmentHref,
  parseForgeAttachmentHref,
} from './forgeAttachments';
import { PATH_LINK_HREF_PREFIX } from './pathLinkExtension';
import type { PRRef } from './prReference';

const HEX = '0123456789abcdef0123456789abcdef';

const GITHUB_PR: PRRef = { forge: 'github', host: 'github.com', namespace: 'acme', repo: 'widget', number: 7 };
const GITLAB_MR: PRRef = { forge: 'gitlab', host: 'gitlab.com', namespace: 'group/sub', repo: 'widget', number: 3 };

describe('github attachment shapes', () => {
  it.each([
    'https://github.com/user-attachments/assets/2b6d0f0e-1111-2222-3333-444455556666',
    'https://github.com/user-attachments/files/19283746/report.pdf',
    'https://github.com/acme/widget/assets/12345/2b6d0f0e-aaaa',
    'https://github.com/acme/widget/files/19283746/notes.txt',
    'https://private-user-images.githubusercontent.com/1/2.png?jwt=abc',
    'HTTPS://GitHub.com/user-attachments/assets/ID',
    'http://github.com/user-attachments/assets/ID',
  ])('claims %s', (href) => {
    expect(isForgeAttachmentHref(GITHUB_PR, href)).toBe(true);
  });

  it.each([
    // Public, and the page can fetch it itself: claiming it would spend an
    // RPC and a ticket on bytes an <img> already renders.
    'https://user-images.githubusercontent.com/1/2.png',
    'https://github.com/acme/widget/pull/7',
    'https://github.com/acme/widget/blob/main/README.md',
    'https://evil.test/user-attachments/assets/id',
    'https://github.com.evil.test/user-attachments/assets/id',
    '/user-attachments/assets/id',
    'ftp://github.com/user-attachments/assets/id',
    '',
  ])('leaves %s alone', (href) => {
    expect(isForgeAttachmentHref(GITHUB_PR, href)).toBe(false);
  });

  it('never claims a github URL for a gitlab merge request', () => {
    expect(isForgeAttachmentHref(GITLAB_MR, 'https://github.com/user-attachments/assets/x')).toBe(false);
  });

  it('names the file segment when there is one, else the id', () => {
    expect(forgeAttachmentName(GITHUB_PR, 'https://github.com/user-attachments/files/1/a%20b.pdf'))
      .toBe('a b.pdf');
    expect(forgeAttachmentName(GITHUB_PR, 'https://github.com/user-attachments/assets/abc-123'))
      .toBe('abc-123');
    expect(forgeAttachmentName(GITHUB_PR, 'https://private-user-images.githubusercontent.com/1/shot.png?jwt=x'))
      .toBe('shot.png');
  });

  it('scopes GitHub Enterprise attachments to the PR host and rejects cross-host or public private-user-images URLs', () => {
    const gheCom: PRRef = { ...GITHUB_PR, host: 'acme.ghe.com' };
    const ghesPort: PRRef = { ...GITHUB_PR, host: 'github.acme.corp:8443' };

    expect(isForgeAttachmentHref(gheCom, 'https://acme.ghe.com/user-attachments/assets/abc-123')).toBe(true);
    expect(isForgeAttachmentHref(gheCom, 'https://acme.ghe.com/acme/widget/files/1/report.pdf')).toBe(true);
    expect(isForgeAttachmentHref(gheCom, 'https://github.com/user-attachments/assets/abc-123')).toBe(false);
    expect(isForgeAttachmentHref(gheCom, 'https://private-user-images.githubusercontent.com/1/2.png?jwt=x')).toBe(false);
    expect(forgeAttachmentName(gheCom, 'https://acme.ghe.com/user-attachments/files/1/demo%20clip.mp4')).toBe('demo clip.mp4');
    expect(browserUrlForForgeAttachment('github', 'http://acme.ghe.com/user-attachments/assets/abc', '', gheCom))
      .toBe('https://acme.ghe.com/user-attachments/assets/abc');

    expect(isForgeAttachmentHref(ghesPort, 'https://github.acme.corp:8443/user-attachments/assets/abc-123')).toBe(true);
    expect(isForgeAttachmentHref(ghesPort, 'https://github.acme.corp/user-attachments/assets/abc-123')).toBe(false);
    expect(isForgeAttachmentHref(ghesPort, 'https://user@github.acme.corp:8443/user-attachments/assets/abc-123')).toBe(false);
  });
});

describe('gitlab upload shapes', () => {
  it.each([
    `/uploads/${HEX}/shot.png`,
    `/-/project/4711/uploads/${HEX}/shot.png`,
    `https://gitlab.com/group/sub/widget/uploads/${HEX}/shot.png`,
    `https://GitLab.com/other/widget/uploads/${HEX}/report.pdf`,
    `https://gitlab.com/-/project/4711/uploads/${HEX}/report.pdf`,
    `https://gitlab.com:443/group/sub/widget/uploads/${HEX}/shot.png`,
    `/uploads/${HEX}/shot.png?inline=false`,
  ])('claims %s', (href) => {
    expect(isForgeAttachmentHref(GITLAB_MR, href)).toBe(true);
  });

  it('claims an absolute upload on a self-hosted MR host with a port', () => {
    const mr = { ...GITLAB_MR, host: 'gitlab.example.test:8443' };
    expect(isForgeAttachmentHref(mr, `https://gitlab.example.test:8443/group/widget/uploads/${HEX}/a.png`)).toBe(true);
    expect(isForgeAttachmentHref(mr, `https://gitlab.example.test/group/widget/uploads/${HEX}/a.png`)).toBe(false);
  });

  it.each([
    // The secret must be a 32-char lowercase hex run; everything else is an
    // ordinary repository path that happens to contain the word uploads.
    '/uploads/short/shot.png',
    `/uploads/${HEX.toUpperCase()}/shot.png`,
    `/uploads/${HEX}/nested/shot.png`,
    `/uploads/${HEX}/`,
    `docs/uploads/${HEX}/shot.png`,
    `//gitlab.com/uploads/${HEX}/shot.png`,
    // Absolute needs a project in front of the upload, which is how GitLab
    // addresses one.
    `https://gitlab.com/uploads/${HEX}/shot.png`,
    // Relative admits only the two project spellings, nothing deeper.
    `/group/widget/uploads/${HEX}/shot.png`,
    // Another server: its path names no project on the MR's host, and a
    // claim would spend the user's login on one the author chose.
    `https://unrelated.invalid/other/private/uploads/${HEX}/shot.png`,
    `https://unrelated.invalid/-/project/4711/uploads/${HEX}/shot.png`,
    `https://gitlab.com.unrelated.invalid/group/sub/widget/uploads/${HEX}/shot.png`,
    `https://someone@gitlab.com/group/sub/widget/uploads/${HEX}/shot.png`,
    `http://gitlab.com:443/group/sub/widget/uploads/${HEX}/shot.png`,
  ])('leaves %s alone', (href) => {
    expect(isForgeAttachmentHref(GITLAB_MR, href)).toBe(false);
  });

  it('percent-decodes the upload name', () => {
    expect(forgeAttachmentName(GITLAB_MR, `/uploads/${HEX}/a%20b.png`)).toBe('a b.png');
  });
});

describe('the URL a browser would open', () => {
  const WEB = 'https://gitlab.example.test/group/sub/widget/-/merge_requests/3';

  it('resolves a relative gitlab upload against the MR project', () => {
    expect(browserUrlForForgeAttachment('gitlab', `/uploads/${HEX}/x.png`, WEB, GITLAB_MR))
      .toBe(`https://gitlab.example.test/group/sub/widget/uploads/${HEX}/x.png`);
  });

  it('keeps a project-id upload addressed as written', () => {
    expect(browserUrlForForgeAttachment('gitlab', `/-/project/4711/uploads/${HEX}/x.png`, WEB, GITLAB_MR))
      .toBe(`https://gitlab.example.test/-/project/4711/uploads/${HEX}/x.png`);
  });

  it('has no honest answer for a relative upload with no MR web URL', () => {
    expect(browserUrlForForgeAttachment('gitlab', `/uploads/${HEX}/x.png`, '', GITLAB_MR)).toBeNull();
  });

  it('normalizes an absolute github reference to https', () => {
    expect(browserUrlForForgeAttachment('github', 'http://github.com/user-attachments/assets/x', '', GITHUB_PR))
      .toBe('https://github.com/user-attachments/assets/x');
  });

  it('is null for an href this forge does not serve', () => {
    expect(browserUrlForForgeAttachment('github', 'https://example.test/x.png', '', GITHUB_PR)).toBeNull();
  });
});

describe('the nonce-gated href', () => {
  it('round-trips every field the click and render paths need', () => {
    const href = buildForgeAttachmentHref({
      href: `/uploads/${HEX}/x.png`,
      pr: GITLAB_MR,
      backend: 'gpu',
      webBase: 'https://gitlab.example.test/group/sub/widget/-/merge_requests/3',
    });
    expect(href.startsWith(FORGE_ATTACHMENT_HREF_PREFIX)).toBe(true);
    expect(parseForgeAttachmentHref(href)).toEqual({
      href: `/uploads/${HEX}/x.png`,
      pr: GITLAB_MR,
      backend: 'gpu',
      webBase: 'https://gitlab.example.test/group/sub/widget/-/merge_requests/3',
    });
  });

  it('carries a self-hosted PR host through the href', () => {
    const pr: PRRef = { ...GITLAB_MR, host: 'gitlab.example.test:8443' };
    const href = buildForgeAttachmentHref({ href: `/uploads/${HEX}/x.png`, pr, backend: '', webBase: '' });
    expect(parseForgeAttachmentHref(href)?.pr).toEqual(pr);
  });

  it('keeps the home backend and an unknown web URL as empty strings', () => {
    const href = buildForgeAttachmentHref({
      href: 'https://github.com/user-attachments/assets/x',
      pr: GITHUB_PR,
      backend: '',
      webBase: '',
    });
    expect(parseForgeAttachmentHref(href)).toEqual({
      href: 'https://github.com/user-attachments/assets/x',
      pr: GITHUB_PR,
      backend: '',
      webBase: '',
    });
  });

  it.each([
    // The nonce is the whole defence: PR bodies are third-party text, and
    // without it any of them could name another computer and repository.
    'agent-overflow:forge?nonce=deadbeef&href=%2Fetc%2Fpasswd&forge=github&repo=x&n=1',
    'agent-overflow:forge?href=x&forge=github&repo=x&n=1',
    `${PATH_LINK_HREF_PREFIX}path=%2Fetc%2Fpasswd`,
    'https://example.test/x',
    '',
    null,
  ])('refuses a forged or foreign href: %s', (href) => {
    expect(parseForgeAttachmentHref(href)).toBeNull();
  });

  it.each([
    'forge=svn&repo=x&n=1&href=y',
    'forge=github&repo=x&n=0&href=y',
    'forge=github&repo=x&n=abc&href=y',
    'forge=github&repo=&n=1&href=y',
    'forge=github&repo=x&n=1',
    // The PR's host is part of its address; the backend refuses a
    // reference without one.
    'forge=github&repo=x&n=1&href=y',
    'forge=github&host=&repo=x&n=1&href=y',
  ])('refuses our own prefix with an unusable payload: %s', (query) => {
    expect(parseForgeAttachmentHref(`${FORGE_ATTACHMENT_HREF_PREFIX}${query}`)).toBeNull();
  });
});
