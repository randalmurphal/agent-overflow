<script lang="ts">
  import type { BrowserPageInfo } from '../../stores/bindings';
  import { browserAction, pageIdOf, type BrowserAction, type PageId } from '../../stores/browserActionWire';
  import { tabTakesAddress } from '../../stores/browserActions';
  import { chordHintForCommand } from '../../stores/keybindings.svelte';
  import { addToast } from '../../stores/toast.svelte';
  import { copyToClipboard } from '../../utils/clipboard';
  import { handleExternalURL, openableExternalURL } from '../../stores/externalLinks';
  import ContextMenu from '../primitives/ContextMenu.svelte';
  import MenuDivider from '../primitives/MenuDivider.svelte';
  import MenuItem from '../primitives/MenuItem.svelte';

  // A tab's right-click menu. The shared ContextMenu registers as an
  // airspace surface, so the native page yields while it is open. Every
  // action on tabs is the backend's (internal/browser/companion_tabs.go);
  // copying the address and opening it in the system browser are this
  // client's.

  let {
    x,
    y,
    page,
    index,
    tabCount,
    closedTabs,
    onAct,
    onDismiss,
  }: {
    x: number;
    y: number;
    page: BrowserPageInfo;
    /** The tab's position in the strip. */
    index: number;
    tabCount: number;
    /** How many closed tabs the thread can reopen. */
    closedTabs: number;
    onAct: (action: BrowserAction) => Promise<void>;
    onDismiss: () => void;
  } = $props();

  // A tab with no page yet has nothing to reload or copy (tabTakesAddress).
  let hasPage = $derived(tabTakesAddress(page));
  let address = $derived(hasPage && page.url && page.url !== 'about:blank' ? page.url : '');
  let external = $derived(address && !page.privatePreview ? openableExternalURL(address) : null);
  let externalTitle = $derived(
    page.privatePreview
      ? 'This preview opens only in Agent Overflow'
      : address.toLowerCase().startsWith('file:')
        ? 'A file opens from the address row with Show in folder'
        : undefined,
  );

  // An action on this tab; a blank id names none, and nothing is sent.
  function onThisTab(build: (pageId: PageId) => BrowserAction): void {
    const pageId = pageIdOf(page.id);
    if (pageId) void onAct(build(pageId));
  }

  // The action starts, reading this tab's props, before the dismissal
  // unmounts the menu.
  function run(action: () => void): void {
    action();
    onDismiss();
  }

  async function copyAddress(): Promise<void> {
    const ok = await copyToClipboard(address);
    addToast(ok ? 'info' : 'error', ok ? 'Copied the address.' : 'Copy failed.');
  }
</script>

<ContextMenu {x} {y} ariaLabel="Tab actions" {onDismiss} minWidthClass="min-w-[184px]">
  <MenuItem label="Reload" disabled={!hasPage} testId="browser-tab-menu-reload" onSelect={() => run(() => onThisTab((id) => browserAction.onTab('reload', id)))} />
  <MenuItem label="Duplicate" disabled={!hasPage} testId="browser-tab-menu-duplicate" onSelect={() => run(() => onThisTab(browserAction.duplicate))} />
  <MenuItem label="Copy address" disabled={!address} testId="browser-tab-menu-copy" onSelect={() => run(() => void copyAddress())} />
  <MenuItem
    label="Open in system browser"
    disabled={!external}
    title={externalTitle}
    testId="browser-tab-menu-external"
    onSelect={() => run(() => void (external && handleExternalURL(external)))}
  />
  <MenuDivider />
  <MenuItem label="Close" kbd={chordHintForCommand('pane.close') ?? undefined} testId="browser-tab-menu-close" onSelect={() => run(() => onThisTab((id) => browserAction.onTab('close', id)))} />
  <MenuItem label="Close other tabs" disabled={tabCount <= 1} testId="browser-tab-menu-close-others" onSelect={() => run(() => onThisTab((id) => browserAction.onTab('close-others', id)))} />
  <MenuItem label="Close tabs to the right" disabled={index >= tabCount - 1} testId="browser-tab-menu-close-right" onSelect={() => run(() => onThisTab((id) => browserAction.onTab('close-right', id)))} />
  <MenuDivider />
  <MenuItem
    label="Reopen closed tab"
    kbd={chordHintForCommand('browser.reopenTab') ?? undefined}
    disabled={closedTabs === 0}
    testId="browser-tab-menu-reopen"
    onSelect={() => run(() => void onAct(browserAction.reopen()))}
  />
</ContextMenu>
