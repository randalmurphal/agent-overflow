<script lang="ts">
  // Advanced network → Custom coordination server: the control URL a
  // self-hosted tailnet (headscale) uses. Blank is Tailscale's own. A draft
  // with its own Save, re-seeded only when the stored value moves, so the
  // status poll never wipes a half-typed URL.
  import type { NetworkSettings } from '../../stores/bindings';
  import SettingsField from './SettingsField.svelte';
  import SettingsHeader from './SettingsHeader.svelte';
  import { INPUT_CLASS, PRIMARY_BUTTON_CLASS, SECONDARY_BUTTON_CLASS } from './styles';

  let { settings, busy, onsave }: {
    settings: NetworkSettings;
    busy: boolean;
    onsave: (controlURL: string) => Promise<void>;
  } = $props();

  let stored = $derived(settings.tailnetControlUrl ?? '');
  // Resets to the stored value whenever it moves; typing edits it locally.
  let draft = $derived.by(() => stored);
  let dirty = $derived(draft !== stored);
</script>

<section data-testid="network-tailnet-control">
  <SettingsHeader title="Custom coordination server" description="Only for a self-hosted tailnet. Leave it blank to use Tailscale." />
  <SettingsField
    id="remote.tailnet-control-url"
    label="Coordination server"
    hint="Leave blank for Tailscale. Set it only if you run your own coordination server."
    htmlFor="network-tailnet-control-url"
    stacked
  >
    <input
      id="network-tailnet-control-url"
      data-testid="network-tailnet-control-url"
      type="text"
      value={draft}
      placeholder="https://headscale.example.com"
      autocomplete="off"
      spellcheck="false"
      disabled={busy}
      oninput={(e) => (draft = (e.target as HTMLInputElement).value)}
      class="{INPUT_CLASS} max-w-[26rem] font-mono"
    />
  </SettingsField>
  {#if dirty}
    <div class="mt-3 flex flex-wrap items-center gap-2">
      <button
        type="button"
        data-testid="network-tailnet-save"
        class={PRIMARY_BUTTON_CLASS}
        disabled={busy}
        onclick={() => void onsave(draft.trim())}
      >
        {busy ? 'Saving…' : 'Save'}
      </button>
      <button
        type="button"
        data-testid="network-tailnet-revert"
        class={SECONDARY_BUTTON_CLASS}
        disabled={busy}
        onclick={() => (draft = stored)}
      >
        Revert
      </button>
    </div>
  {/if}
</section>
