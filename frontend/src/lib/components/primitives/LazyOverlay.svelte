<script lang="ts" module>
  /** Delay after `active` turns false before unmounting the loaded overlay,
   * giving Modal (160ms) and OverlayShell (120ms) exit transitions time to finish. */
  export const OVERLAY_UNMOUNT_DELAY_MS = 250;
</script>

<script lang="ts" generics="TProps extends Record<string, unknown>">
  /*
   * Lazy mount gate for overlay components (modals/drawers) whose chunk
   * should stay out of the eager startup graph. Overlays can't simply be
   * wrapped in `{#if open}` at the call site: they gate visibility
   * internally so Modal/OverlayShell exit transitions can play on close, and
   * an immediate external unmount would cut those off. Instead the first
   * `active` latches the module load; once `active` turns false and the exit
   * transition window finishes, the overlay instance unmounts cleanly so
   * closed surfaces do not hold reactive subscriptions or DOM forever (while
   * the loaded component stays cached so every later open is synchronous).
   * Dialogs that preserve component-local draft state across close/reopen pass
   * `keepMounted`.
   */
  import type { Component } from 'svelte';
  import { errString } from '../../utils/errors';
  import { createLifetime } from '../../utils/lifetime';

  interface Props {
    /** Module loader; called once, on the first `active`. */
    load: () => Promise<{ default: Component<TProps> }>;
    /** True whenever the overlay wants to be visible (its `open` state). */
    active: boolean;
    /** Props forwarded to the loaded component (keep `open` in here too). */
    props: TProps;
    /** Keep the overlay mounted while closed (for dialogs with local drafts). */
    keepMounted?: boolean;
  }

  let { load, active, props, keepMounted = false }: Props = $props();

  // Latch, not a derived: once loading starts it must never restart,
  // regardless of later `active`/`load` changes.
  let loading = false;
  let Overlay = $state.raw<Component<TProps> | null>(null);
  let loadError = $state.raw<{ err: unknown } | null>(null);
  let mounted = $state(false);
  $effect(() => {
    if (active) {
      mounted = true;
      if (!loading) {
        loading = true;
        load().then(
          (mod) => { Overlay = mod.default; },
          (err: unknown) => { loadError = { err }; },
        );
      }
      return;
    }
    if (keepMounted || !mounted) return;
    const life = createLifetime();
    life.timeout(() => {
      mounted = false;
    }, OVERLAY_UNMOUNT_DELAY_MS);
    return life.dispose;
  });
</script>

{#if Overlay && mounted}
  <Overlay {...props} />
{:else if loadError}
  <!-- The overlay never loaded, so nothing renders its frame. This branch
       mounts wherever the LazyOverlay sits (beside PaneHost, as a flex
       sibling of the pane strip), so it has to place itself: a fixed,
       centred panel rather than an inline div that would squeeze the
       panes sideways. -->
  <div class="pointer-events-none fixed inset-0 z-50 flex items-center justify-center p-6">
    <div
      class="pointer-events-auto max-w-md rounded-[var(--radius-card)] border border-error/40 bg-surface-1 px-4 py-3 text-xs text-error shadow-menu"
      role="alert"
      data-testid="lazy-overlay-load-error"
    >
      Failed to load: {errString(loadError.err)}
    </div>
  </div>
{/if}
