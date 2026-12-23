// Real generated documents run at a separate origin, with relative assets,
// reload, session revocation and service-worker refusal on both layouts.
import { randomUUID } from 'node:crypto';
import { join } from 'node:path';
import { setScenario, threadToolsScenario } from './thread-tools-helpers.js';
import { expect, test } from './base-test.js';
import { launchHarness } from '../src/harness.js';
import type { SeedResult } from './fixtures.js';
import { confirmOnHost, mintInvite, nonLoopbackIPv4, redeemOnScreen, solePairedDevice } from './offhost-helpers.js';
import { COMPACT_SURFACE, DESKTOP_SURFACE, startFakeDevServer } from './preview-gateway-helpers.js';

export function filePreviewFlow(): void {
  // The harness uses a private LAN certificate. Browser trust is separate from pairing.
  test.use({ ignoreHTTPSErrors: true });
  test('generated HTML opens from its computer with assets and isolated browser state', async ({ page, browser }, info) => {
    test.skip(nonLoopbackIPv4() === null, 'requires a LAN interface for a paired browser');
    test.setTimeout(60_000);
    const harness = await launchHarness();
    const context = await browser.newContext({ ignoreHTTPSErrors: true });
    const preview = await context.newPage();
    const surface = info.project.name !== 'desktop' ? COMPACT_SURFACE : DESKTOP_SURFACE;
    try {
      const captureName = `screenshot-${randomUUID()}.jpg`;
      const seed = await harness.rpc<SeedResult>('HarnessSeed', { projects: [{
        name: 'generated-pages',
        repo: { commits: [{ message: 'generated site', files: {
          'pages/report.html': '<!doctype html><html><head><link rel="stylesheet" href="../assets/style.css"></head><body><h1>Report</h1><p id="script">waiting</p><script src="../assets/main.js"></script></body></html>',
          '.evidence/demo.html': '<h1>Agent preview</h1><script src="demo.js"></script>',
          '.evidence/demo.js': 'document.title = "Evidence ready";',
          'assets/style.css': 'h1 { color: rgb(10, 20, 30); }',
          'docs/readme.md': '# Workspace notes\n\n[script](../assets/main.js:1:3)',
          '.evidence/shot.svg': '<svg xmlns="http://www.w3.org/2000/svg" width="50" height="50"><rect width="50" height="50" fill="green"/></svg>',
          'assets/main.js': 'document.querySelector("#script").textContent = "Script ready";',
          'sw.js': 'self.addEventListener("fetch", () => {});',
          '.private.html': 'secret',
        } }] },
        threads: [{ title: 'Generated report', provider: 'claude', turns: [{ userText: 'Make a report', items: [{ kind: 'assistant_text', summary: `[Open report](pages/report.html), [Demo](.evidence/demo.html) [source](docs/readme.md) and [picture](.evidence/shot.svg)\n\n![Screenshot](.ao-screenshots/${captureName})` }] }] }],
      }] });
      const workspace = seed.projects[0].path;

      const threadId = seed.projects[0].threadIds[0];
      // On-host previews need no LAN, tailnet or installed certificate.
      const localURL = await harness.rpc<string>('MintFilePreviewURL', 'pages/report.html', workspace);
      expect(new URL(localURL).hostname).toBe('127.0.0.1');
      await preview.goto(localURL);
      await expect(preview.getByText('Script ready', { exact: true })).toBeVisible();
      await expect(preview.locator('h1')).toHaveCSS('color', 'rgb(10, 20, 30)');
      expect(new URL(preview.url()).search).toBe('');
      const worker = await preview.evaluate(async () => {
        try { await navigator.serviceWorker.register('/sw.js'); return 'registered'; }
        catch { return 'refused'; }
      });
      expect(worker).toBe('refused');
      expect(await preview.evaluate(async () => (await fetch('/.private.html')).status)).toBe(404);
      await preview.reload();
      await expect(preview.getByText('Script ready', { exact: true })).toBeVisible();

      // The harness engine renders no pixels. Store a real JPEG under
      // the same portable name returned by the screenshot tool.
      const capture = await preview.locator('h1').screenshot({ type: 'jpeg' });
      const uploadURL = await harness.rpc<string>('MintAttachmentUploadTicket', threadId, captureName, 'image/jpeg', capture.length);
      const upload = await fetch(new URL(uploadURL, harness.url), { method: 'PUT', body: new Uint8Array(capture) });
      expect(upload.status, await upload.text()).toBe(200);
      await harness.rpc('SetNetworkSettings', { bindAll: true });

      await confirmOnHost(harness, await redeemOnScreen(page, await mintInvite(harness, 'full'), 'HTML preview phone'));
      await expect(page.getByTestId('thread-row')).toHaveCount(1);
      await surface.openThread(page, 'Generated report');
      await page.getByRole('link', { name: 'picture', exact: true }).click();
      await expect(page.getByRole('dialog', { name: 'shot.svg' })).toBeVisible();
      await page.getByRole('button', { name: 'Close Image Preview' }).click();
      await page.getByRole('link', { name: 'source', exact: true }).click();
      const file = page.getByTestId('workspace-file');
      await expect(file.getByRole('heading', { name: 'Workspace notes' })).toBeVisible();
      await page.getByRole('button', { name: 'Source', exact: true }).click();
      await expect(file.locator('pre')).toContainText('# Workspace notes');
      await page.getByRole('button', { name: 'Preview', exact: true }).click();
      await file.getByRole('link', { name: 'script' }).click();
      await expect(file.locator('mark[data-line="1"]')).toContainText('Script ready');
      await page.getByRole('button', { name: 'Add reference to draft' }).click();
      const composer = page.getByLabel('Message Input');
      await expect(composer).toHaveValue('assets/main.js:1 ');
      await composer.fill('');
      if (surface === DESKTOP_SURFACE) await page.getByRole('button', { name: 'Close file' }).click();
      const image = page.locator('img[data-markdown-image-src]');
      await expect(image).toBeVisible();
      await expect.poll(() => image.evaluate((node: HTMLImageElement) => node.naturalWidth)).toBeGreaterThan(0);
      const report = page.getByRole('link', { name: 'Open report', exact: true });
      async function openPage(trigger: typeof report) {
        const [popup] = await Promise.all([page.waitForEvent('popup'), trigger.click()]);
        // The cross-site ticket exchange loads an HTTPS document of its own.
        // Inspect the opener only after the preview replaces it.
        await popup.waitForURL(url => url.protocol === 'https:' && url.search === '');
        expect(await popup.evaluate(() => window.opener === null)).toBe(true);
        return popup;
      }
      const remotePage = await openPage(report);
      const remoteURL = new URL(remotePage.url());
      expect(remoteURL.hostname).not.toBe('127.0.0.1');
      expect(remoteURL.origin).not.toBe(new URL(page.url()).origin);
      await expect(remotePage.getByText('Script ready', { exact: true })).toBeVisible();
      await expect(remotePage.locator('h1')).toHaveCSS('color', 'rgb(10, 20, 30)');
      expect(await remotePage.evaluate(() => Object.keys(localStorage))).toEqual([]);
      await remotePage.close();
      await harness.rpc('SetNetworkSettings', { bindAll: false });
      // A fetch, not a navigation: a refused page load commits Chromium's error
      // page after the promise rejects and would interrupt the next goto.
      await expect(preview.request.get(remoteURL.href)).rejects.toThrow();
      // The same change must leave on-host pages usable.
      await preview.goto(localURL);
      await expect(preview.getByText('Script ready', { exact: true })).toBeVisible();
      await harness.rpc('SetNetworkSettings', { bindAll: true });
      await page.reload();
      await surface.openThread(page, 'Generated report');
      const reopened = await openPage(report);
      await expect(reopened.getByText('Script ready', { exact: true })).toBeVisible();
      await reopened.close();
      const show = { call: { server: 'ao-browser-tools', tool: 'browser_pane', args: { action: 'visibility', visible: true } } };
      await setScenario(harness, workspace, threadToolsScenario({
        name: 'offer-generated-page', provider: 'claude',
        turns: [{ steps: [
          { call: { server: 'ao-browser-tools', tool: 'browser_open', args: { path: join(workspace, '.evidence/demo.html') } } },
          show,
        ], text: 'Preview ready.' }, { steps: [show], text: 'Website ready.' }, { steps: [show], text: 'Website changed.' },
        { steps: [show], text: 'Server ready.' }],
      }));
      await harness.send(threadId, 'show the demo');
      const button = page.getByTestId('open-browser-preview');
      await expect(button).toBeVisible();
      expect(page.context().pages()).toHaveLength(1);
      if (surface === COMPACT_SURFACE) {
        await page.setViewportSize({ width: 320, height: 680 });
        await expect(page.getByRole('button', { name: 'Thread actions' })).toBeInViewport({ ratio: 1 });
        await expect.poll(() => page.getByTestId('chat-header-title').evaluate(el => el.clientWidth)).toBeGreaterThan(20);
      }
      const offered = await openPage(button);
      await expect(offered).toHaveTitle('Evidence ready');
      // The page an agent offers works as in any browser: frames and the network.
      const frame = await offered.evaluate(async () => {
        const child = document.createElement('iframe');
        child.src = '/demo.html';
        const loaded = new Promise<void>((resolve) => child.onload = () => resolve());
        document.body.append(child);
        await loaded;
        return child.contentDocument?.title;
      });
      expect(frame).toBe('Evidence ready');
      // WebKit itself refuses this request to a plain HTTP loopback address, so
      // the check is that no policy of the page's does.
      const denials = await offered.evaluate(async (origin) => {
        const seen: string[] = [];
        document.addEventListener('securitypolicyviolation', (event) => seen.push(event.effectiveDirective));
        await fetch(origin, { mode: 'no-cors' }).catch(() => undefined);
        await new Promise((resolve) => requestAnimationFrame(resolve));
        return seen;
      }, new URL(page.url()).origin);
      expect(denials).toEqual([]);
      await offered.close();
      await page.reload();
      await surface.openThread(page, 'Generated report');
      await expect(button).toBeVisible();
      expect(page.context().pages()).toHaveLength(1);
      const { activePageId } = await harness.rpc<{ activePageId: string }>('BrowserCompanionThreadState', threadId);
      const confirm = page.getByRole('dialog', { name: 'Open in browser' });
      for (const host of ['a-very-long-staging-dashboard-hostname.example.org', 'example.com']) {
        await harness.rpc('BrowserCompanionDo', threadId, { kind: 'navigate', pageId: activePageId, address: 'https://' + host });
        await harness.send(threadId, 'Offer ' + host);
        await expect(button).toHaveAccessibleName('Open ' + host);
        await expect(confirm).toHaveCount(0);
        await button.click();
        const destination = confirm.getByText(host, { exact: true });
        await expect(destination).toBeInViewport({ ratio: 1 });
        expect(await destination.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
      }
      await harness.rpc('BrowserCompanionDo', threadId, { kind: 'hide' });
      await expect(confirm).toHaveCount(0);
      await expect(button).toHaveCount(0);
      expect(page.context().pages()).toHaveLength(1);
      // An offer cannot grant access to a port. Once approved, the same
      // globe must open the real server through the originating machine.
      const dev = await startFakeDevServer();
      try {
        await harness.rpc('BrowserCompanionDo', threadId, { kind: 'navigate', pageId: activePageId, address: `http://localhost:${dev.port}/app/` });
        await harness.send(threadId, 'Show the server');
        await expect(button).toHaveAccessibleName('Open preview');
        await button.click();
        await expect(page.getByText(`Port ${dev.port} is not shared`, { exact: false }).first()).toBeVisible();
        await expect.poll(() => page.context().pages().length).toBe(1);
        expect(dev.hits).toEqual([]);
        await harness.rpc('AllowPreviewPort', dev.port);
        const server = await openPage(button);
        await expect(server.getByRole('heading')).toHaveText('dev');
        expect(dev.hits.some(hit => hit.url === '/app/' && hit.host === `localhost:${dev.port}`)).toBe(true);
        await server.close();
      } finally {
        await dev.close();
      }
      const linked = await openPage(page.getByRole('link', { name: 'Demo', exact: true }));
      await expect(linked).toHaveTitle('Evidence ready');
      const device = await solePairedDevice(harness);
      await harness.rpc('RevokeAccessDevice', device.id);
      const refused = await linked.reload();
      expect(refused?.status()).toBe(401);
      await expect(linked.locator('body')).toContainText('This preview session ended.');
    } finally {
      await page.goto('about:blank');
      await context.close();
      await harness.close();
    }
  });
}
