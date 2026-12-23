<script lang="ts">
  // Settings → Updates: every device this page can update, as one list under
  // one summary line. This device leads (the desktop's in-app updater in
  // LocalUpdateCard, or the phone app's APK in PhoneUpdateCard), then the
  // paired computers (MachineUpdates): a card for each one this page can
  // update over the wire and a muted row for each it cannot. Check all runs
  // every card's check at once; each card keeps its own button.
  import LocalUpdateCard from './LocalUpdateCard.svelte';
  import MachineUpdates from './MachineUpdates.svelte';
  import PhoneUpdateCard from './PhoneUpdateCard.svelte';
  import { isNativeShell } from '../../native/platform';
  import { SECONDARY_BUTTON_CLASS } from './styles';
  import { remoteAccessAvailable } from '../../transport/buildVariant';
  import { HOME_BACKEND } from '../../transport/backendKey';
  import { updatableMachines } from '../../stores/serviceUpdate.svelte';
  import { getUpdateState } from '../../stores/updates.svelte';
  import {
    checkFleet,
    fleetCheckCount,
    fleetChecking,
    fleetSummary,
  } from '../../stores/fleetUpdates';
  import { takeRequestedComputerUpdates } from '../../stores/settingsOverlay.svelte';

  const s = getUpdateState();
  // Taken once on mount: a later visit, or a computer picked on another
  // Settings page, rings nothing.
  const highlight = takeRequestedComputerUpdates();
  const remote = remoteAccessAvailable();
  // A browser or the phone app has no updater for the computer it runs on,
  // and the computers it can update are listed below; the unsupported
  // sentence is for a page that can update nothing.
  const cards = $derived(remote ? updatableMachines(s.supported) : []);

  const summary = $derived(fleetSummary());
  // Check all only where it reaches two devices or more: one device's card
  // already has its own Check for updates.
  const checkAll = $derived(fleetCheckCount() >= 2);
  const checking = $derived(fleetChecking());

  // Built here rather than spliced around an {#if} in the template: a
  // conditional block boundary swallows the whitespace that separates the two
  // sentences, which rendered as "…for this build.You’re running version…".
  const unsupportedMessage = $derived(
    s.currentVersion
      ? `In-app updates aren’t available for this build. You’re running version ${s.currentVersion}.`
      : 'In-app updates aren’t available for this build.',
  );
</script>

<div class="flex flex-col gap-3">
  {#if summary || checkAll}
    <!-- The words wrap beside the button rather than pushing it to a row of
         its own, and the button keeps to the top, so Check all stays where it
         was pressed while the line changes length under it. -->
    <div class="flex items-start justify-between gap-4" data-testid="fleet-summary">
      <p class="min-w-0 flex-1 self-center text-[0.8125rem] font-medium text-fg" role="status">{summary}</p>
      {#if checkAll}
        <button class="{SECONDARY_BUTTON_CLASS} shrink-0" disabled={checking} onclick={() => void checkFleet()}>
          {checking ? 'Checking…' : 'Check all'}
        </button>
      {/if}
    </div>
  {/if}

  {#if isNativeShell()}
    <PhoneUpdateCard />
  {/if}
  {#if s.supported}
    <LocalUpdateCard highlighted={highlight === HOME_BACKEND} />
  {:else if cards.length === 0 && !isNativeShell()}
    <p class="text-[0.75rem] text-fg-muted">{unsupportedMessage}</p>
  {/if}

  <!-- Other computers' updates: a build without remote access reaches none. -->
  {#if remote}
    <MachineUpdates {highlight} />
  {/if}
</div>
