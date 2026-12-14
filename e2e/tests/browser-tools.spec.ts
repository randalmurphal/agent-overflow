import { join } from 'node:path';
import type { Page, WebSocketRoute } from '@playwright/test';
import type { BuildBoxPair } from './build-box-helpers.js';
import { nonLoopbackIPv4 } from './offhost-helpers.js';
import { setScenario, threadToolsScenario } from './thread-tools-helpers.js';
import { test, expect, type SeedResult } from './fixtures.js';
import { sessionConfigs } from './workflows-helpers.js';

const browserServer = 'ao-browser-tools';
const BROWSER_GUIDE_OPENING = 'Browser pages are shared only within this AO thread';

interface BrowserState {
  kind: string;
  threadId: string;
  activePageId?: string;
  visible?: boolean;
  pages?: Array<{ id: string; url: string; title: string }>;
}

test('built-in browser MCP reaches both provider launch boundaries and composer toggle', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'browser-mcp-wiring',
        repo: {},
        threads: [
          {
            title: 'Claude browser',
            provider: 'claude',
            turns: [{ userText: 'Ready?', items: [{ kind: 'assistant_text', summary: 'Ready.' }] }],
          },
          {
            title: 'Codex browser',
            provider: 'codex',
            turns: [{ userText: 'Ready?', items: [{ kind: 'assistant_text', summary: 'Ready.' }] }],
          },
        ],
      },
    ],
  });
  const [claudeThread, codexThread] = seed.projects[0].threadIds;

  await harness.startSession(claudeThread);
  await harness.startSession(codexThread);

  const [claude] = await sessionConfigs(harness, 'claude', 1);
  const [codex] = await sessionConfigs(harness, 'codex', 1);
  expect(claude.mcpServers).toContain(browserServer);
  expect(codex.mcpServers).toContain(browserServer);
  // The app guide names the browser as on for both; Codex, which never
  // reads a server's handshake instructions, also gets the browser guide
  // in its developer instructions.
  expect(claude.appendSystemPrompt).toContain('`' + browserServer + '`');
  expect(codex.developerInstructions).toContain('`' + browserServer + '`');
  expect(codex.developerInstructions).toContain(BROWSER_GUIDE_OPENING);

  const rows = await harness.rpc<Array<{ name: string; disabled: boolean }>>(
    'ListThreadMcpServers',
    claudeThread,
  );
  expect(rows).toContainEqual(expect.objectContaining({ name: browserServer, disabled: false }));

  await harness.open(page);
  await page.getByText('Claude browser').click();
  await page.getByTestId('composer-model-menu-trigger').click();
  await page.getByTestId('composer-options-trigger').click();
  await page.getByTestId('composer-options-mcp-row').click();
  const mcpBody = page.locator('[data-options-body="mcp"]');
  let browserRow = mcpBody
    .getByRole('menuitem')
    .filter({ hasText: browserServer });
  await expect(browserRow).toBeVisible();
  await browserRow.click();
  await expect.poll(async () => {
    const current = await harness.rpc<Array<{ name: string; disabled: boolean }>>(
      'ListThreadMcpServers',
      claudeThread,
    );
    return current.find((row) => row.name === browserServer)?.disabled;
  }).toBe(true);

  browserRow = mcpBody
    .getByRole('menuitem')
    .filter({ hasText: browserServer });
  await expect(browserRow).toContainText('Off');
  await browserRow.click();
  await expect.poll(async () => {
    const current = await harness.rpc<Array<{ name: string; disabled: boolean }>>(
      'ListThreadMcpServers',
      claudeThread,
    );
    return current.find((row) => row.name === browserServer)?.disabled;
  }).toBe(false);
});

test('a hidden browser page stays headless until explicitly presented as an interactive companion', async ({ harness, page }) => {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'browser-companion',
      repo: {},
      threads: [{
        title: 'Browser companion',
        turns: [{ userText: 'Open the companion', items: [{ kind: 'assistant_text', summary: 'Opening it.' }] }],
      }],
    }],
  });
  const threadId = seed.projects[0].threadIds[0];
  await harness.startSession(threadId);
  await harness.open(page);
  await page.getByText('Browser companion').click();
  const htmlPath = await harness.rpc<string>(
    'WriteWorkspaceFile',
    { projectId: seed.projects[0].projectId, workspacePath: '' },
    'browser-companion.html',
    '<!doctype html><title>Companion fixture</title><h1>Inside Agent Overflow</h1>',
  );
  const opened = await harness.rpc<BrowserState>('BrowserCompanionDo', threadId, { kind: 'new' });
  const pageId = opened.activePageId!;

  // A user's new tab shows the companion; hidden, its page stays headless.
  const pane = page.getByTestId('browser-pane');
  await harness.rpc('BrowserCompanionDo', threadId, { kind: 'hide' });
  await expect(pane).toHaveCount(0);
  await harness.rpc('BrowserCompanionDo', threadId, { kind: 'show', pageId });
  await expect(pane).toBeVisible();
  const address = pane.getByRole('textbox', { name: 'Address' });
  await address.fill(htmlPath);
  await address.press('Enter');

  // The harness boots the fake engine (spec §10): pages navigate and carry a
  // URL, but nothing renders them, so the title is derived from the address
  // rather than read from a document. That pin is default-on and this suite
  // must never lift it — AO_HARNESS_REAL_BROWSER is a MANUAL gate, and an
  // e2e run that set it would assert against a real document instead.
  await expect.poll(async () => {
    const state = await harness.rpc<BrowserState>('BrowserCompanionDo', threadId, {
      kind: 'activate',
      pageId,
    });
    return state.pages?.find((candidate) => candidate.id === pageId)?.url;
  }).toContain('browser-companion.html');
  // The pane reserves a host rect a real engine would present its view over.
  // Pixels are never in the DOM any more, on any engine.
  await expect(pane.getByTestId('browser-pane-host-rect')).toBeVisible();
  await expect(pane.locator('img')).toHaveCount(0);
  // The page follows the pane: it lays out at the host rect and shows at 1:1,
  // so there is no size label. One appears only when the agent pins a
  // viewport or the pane is below the viewport minimum.
  await expect(pane.getByTestId('browser-pane-size')).toHaveCount(0);

  await pane.getByRole('button', { name: 'Close browser' }).click();
  await expect(pane).toHaveCount(0);
  await harness.rpc('BrowserCompanionDo', threadId, { kind: 'reload', pageId });
  await expect(page.getByTestId('browser-pane')).toHaveCount(0);
  await harness.rpc('BrowserCompanionDo', threadId, { kind: 'show', pageId });
  await expect(page.getByTestId('browser-pane')).toBeVisible();

  const second = await harness.rpc<BrowserState>('BrowserCompanionDo', threadId, { kind: 'new' });
  await harness.rpc('BrowserCompanionDo', threadId, { kind: 'show', pageId: second.activePageId });
  await expect(pane.getByRole('button', { name: 'Close tab' })).toHaveCount(2);
  await pane.getByRole('textbox', { name: 'Address' }).focus();
  await pane.getByRole('textbox', { name: 'Address' }).press('ControlOrMeta+w');
  await expect(pane.getByRole('button', { name: 'Close tab' })).toHaveCount(1);
  await pane.getByRole('textbox', { name: 'Address' }).focus();
  await pane.getByRole('textbox', { name: 'Address' }).press('ControlOrMeta+w');
  await expect(pane).toHaveCount(0);
});

test('browser settings toggle and clear through the real SPA and backend', async ({
  harness,
  page,
}) => {
  await harness.open(page);
  await page.getByTestId('sidebar-settings-button').click();
  await page.getByRole('tab', { name: 'Browser' }).click();

  const enabled = page.getByRole('switch', { name: 'Toggle Built-in Browser Tools' });
  await expect(enabled).toHaveAttribute('aria-checked', 'true');
  await expect(page.getByRole('switch', { name: 'Toggle Browser Window' })).toHaveCount(0);

  try {
    await enabled.click();
    await expect(enabled).toHaveAttribute('aria-checked', 'false');
    await expect
      .poll(async () => {
        const settings = await harness.rpc<{ browserEnabled: boolean }>('GetSettings');
        return settings.browserEnabled;
      })
      .toBe(false);
  } finally {
    const settings = await harness.rpc<{ browserEnabled: boolean }>('GetSettings');
    if (!settings.browserEnabled) await harness.rpc('UpdateSettings', { browserEnabled: true });
  }

  await page.getByRole('button', { name: 'Clear site data' }).click();
  await expect(page.getByRole('button', { name: 'Clear now' })).toBeVisible();
  await page.getByRole('button', { name: 'Clear now' }).click();
  await expect(page.getByText('Browser site data cleared')).toBeVisible();
});

async function offerCarriedPage({ home, remote }: BuildBoxPair, page: Page): Promise<string> {
  const { projects: [project] } = await remote.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: 'carried-pages',
      repo: { commits: [{ message: 'report', files: { '.evidence/app.html': '<h1>Ready</h1>', '.evidence/second.html': '<h1>Updated</h1>' } }] },
      threads: [{ title: 'Carried browser', provider: 'claude', turns: [
        { userText: 'Where?', items: [{ kind: 'assistant_text', summary: '[Generated app](.evidence/app.html)' }] },
      ] }, { title: 'Other conversation', provider: 'claude', turns: [
        { userText: 'Other', items: [{ kind: 'assistant_text', summary: 'Still here.' }] },
      ] }],
    }],
  });
  const threadId = project.threadIds[0];
  const show = { call: { server: browserServer, tool: 'browser_pane', args: { action: 'visibility', visible: true } } };
  await setScenario(remote, project.path, threadToolsScenario({
    name: 'show-remote-page', provider: 'claude',
    turns: [{ steps: [
      { call: { server: browserServer, tool: 'browser_open', args: { path: join(project.path, '.evidence/app.html') } } },
      show,
    ], text: 'Preview offered.' },
    { steps: [show], text: 'Shown again.' },
    { steps: [show], text: 'Website offered.' },
    { steps: [show], text: 'Background offer.' }],
  }));
  await home.open(page);
  await page.getByTestId('thread-row-title').filter({ hasText: 'Carried browser' }).click();
  await expect(page.getByTestId('browser-companion-toggle')).toBeVisible();
  await page.bringToFront();
  await remote.send(threadId, 'show the app');
  return threadId;
}

test('an unavailable preview address leaves the offer accessible without opening an empty pane', async ({ pairedHarness, page }) => {
  const { remote } = pairedHarness;
  await remote.rpc('SetNetworkSettings', { bindAll: false });
  const threadId = await offerCarriedPage(pairedHarness, page);
  await expect(page.getByTestId('toast-message').filter({ hasText: /no preview address is available/i })).toBeVisible();
  const button = page.getByTestId('open-browser-preview');
  await expect(button).toHaveAccessibleName('Open preview');
  await expect(page.getByTestId('browser-pane')).toHaveCount(0);
  await remote.rpc('BrowserCompanionDo', threadId, { kind: 'hide' });
  await expect(button).toHaveCount(0);
});

test('a focused carried thread opens a generated page in a private local viewer', async ({ pairedHarness, page }) => {
  test.skip(nonLoopbackIPv4() === null, 'requires an isolated LAN to serve the preview');
  const { home, remote } = pairedHarness;
  const connections: WebSocketRoute[] = [];
  await page.routeWebSocket(/\/ws\/backend\//, socket => {
    connections.push(socket);
    socket.connectToServer();
  });
  await remote.rpc('SetNetworkSettings', { bindAll: true });
  try {
    const threadId = await offerCarriedPage(pairedHarness, page);
    const pane = page.getByTestId('browser-pane');
    await expect(pane).toBeVisible({ timeout: 15_000 });
    await expect(pane.getByTestId('browser-tab')).toHaveAttribute('data-tab-state', 'ready');
    await expect(pane.getByTestId('browser-open-file')).toHaveCount(0);
    const host = (await home.rpc<Array<{backendId: string}>>('ListBackends'))[0];
    const viewerId = `viewer:${host.backendId}:${threadId}`;
    const viewer = () => home.rpc<BrowserState & { jar: string }>('BrowserCompanionThreadState', viewerId);
    await expect.poll(async () => (await viewer()).pages?.[0].url).toMatch(/^http:\/\/127\.0\.0\.1:\d+\/app\.html$/);
    const first = await viewer();
    expect(first.jar).toBe('private');
    const button = page.getByTestId('open-browser-preview');
    await expect(page.getByText('Preview offered.', { exact: true })).toBeVisible();
    const toggle = page.getByTestId('browser-companion-toggle');
    await connections[0].close({ code: 1012 });
    await expect.poll(() => connections.length).toBeGreaterThan(1);
    await remote.rpc('RenameThread', threadId, 'Connected again');
    await expect(page.getByTestId('chat-header-title')).toHaveText('Connected again');
    await expect(toggle).toHaveAttribute('aria-pressed', 'true');
    const original = await remote.rpc<BrowserState>('BrowserCompanionThreadState', threadId);
    await remote.rpc('BrowserCompanionDo', threadId, {
      kind: 'navigate', pageId: original.activePageId, address: original.pages![0].url.replace('app.html', 'second.html'),
    });
    await remote.send(threadId, 'show it again');
    await expect(page.getByText('Shown again.', { exact: true })).toBeVisible();
    await expect.poll(async () => (await viewer()).pages?.map(tab => tab.url)).toEqual([expect.stringMatching(/\/second\.html$/)]);
    await expect(toggle).toHaveAttribute('aria-pressed', 'true');
    await expect(button).toHaveCount(0);
    await expect(pane.getByTestId('browser-tab')).toHaveCount(1);
    expect((await viewer()).activePageId).toBe(first.activePageId);
    await page.getByTestId('chat-header').getByTestId('pane-promote').click();
    await expect(toggle).toHaveAttribute('aria-pressed', 'false');
    await toggle.click();
    await expect(toggle).toHaveAttribute('aria-pressed', 'true');
    expect((await viewer()).activePageId).toBe(first.activePageId);
    await toggle.click();
    await expect(pane).toHaveCount(0);
    await expect(button).toHaveAccessibleName('Open preview');
    await expect.poll(async () => (await viewer()).pages ?? []).toHaveLength(0);
    expect(original.pages?.[0].url).toMatch(/^file:.*\.evidence\/app\.html$/);
    await remote.rpc('BrowserCompanionDo', threadId, { kind: 'navigate', pageId: original.activePageId, address: 'https://example.org/docs' });
    await remote.send(threadId, 'offer the website');
    await expect(button).toHaveAccessibleName('Open example.org');
    await expect(page.getByText('Website offered.', { exact: true })).toBeVisible();
    expect((await viewer()).pages ?? []).toHaveLength(0);
    await button.click();
    const confirm = page.getByRole('dialog', { name: 'Open in browser' });
    await expect(confirm.getByText('example.org', { exact: true })).toBeVisible();
    await confirm.getByRole('button', { name: 'Cancel' }).click();
    await expect(confirm).toHaveCount(0);
    expect((await viewer()).pages ?? []).toHaveLength(0);
    await button.click();
    await confirm.getByRole('button', { name: 'Open' }).click();
    await expect.poll(async () => (await viewer()).pages?.[0].url).toBe('https://example.org/docs');
    await expect(button).toHaveCount(0);
    await expect(toggle).toHaveAttribute('aria-pressed', 'true');
    await remote.rpc('BrowserCompanionDo', threadId, { kind: 'hide' });
    await expect(button).toHaveCount(0);
    await expect(pane).toBeVisible();
    await page.getByRole('link', { name: 'Generated app' }).click();
    await expect(pane.getByTestId('browser-tab')).toHaveCount(2);
    await expect.poll(async () => (await viewer()).pages?.[1].url).toMatch(/^http:\/\/127\.0\.0\.1:\d+\/app\.html$/);

    // Both threads remain on screen. Only the other pane is focused.
    await page.getByTestId('browser-companion-toggle').click();
    await expect(pane).toHaveCount(0);
    await remote.rpc('BrowserCompanionDo', threadId, { kind: 'navigate', pageId: original.activePageId, address: original.pages![0].url });
    await page.setViewportSize({ width: 2000, height: 1080 });
    await page.getByTestId('thread-row').filter({ hasText: 'Other conversation' }).click({ modifiers: ['ControlOrMeta'] });
    await expect(page.getByTestId('chat-header')).toHaveCount(2);
    await page.getByText('Still here.', { exact: true }).click();
    await remote.send(threadId, 'show it in the background');
    await expect(button).toHaveAccessibleName('Open preview');
    await expect(page.getByText('Background offer.', { exact: true })).toBeVisible();
    await expect(pane).toHaveCount(0);
    await button.click();
    await expect(pane).toBeVisible();
  } finally {
    await remote.rpc('SetNetworkSettings', { bindAll: false });
  }
});
