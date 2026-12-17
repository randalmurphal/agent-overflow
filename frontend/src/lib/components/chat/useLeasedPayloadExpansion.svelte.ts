import { untrack } from 'svelte';
import type { RowUiRegistry } from '../../stores/threadPaneRoles';
import {
  expansionKey,
  type PayloadExpansionLease,
  type PayloadExpansionStateOptions,
  type RowExpansionStateOptions,
} from '../../stores/threadRowUiState.svelte';
import type { Item } from '../../types/models';
import type { PayloadExpansionHandle } from '../../stores/payloadExpansion.svelte';

interface LeasedExpansionRef {
  readonly current: PayloadExpansionHandle | null;
}

interface ExpansionSource {
  getPane(): RowUiRegistry | undefined;
  getFallback(): PayloadExpansionHandle | null;
  enabled?(): boolean;
}

interface ItemSource extends ExpansionSource {
  getItem(): Item;
  getOptions?(): RowExpansionStateOptions;
}

interface PayloadSource extends ExpansionSource {
  getPayloadId(): string | undefined;
  getThreadId(): string;
  getOptions?(): PayloadExpansionStateOptions;
}

export function useLeasedItemExpansion(source: ItemSource): LeasedExpansionRef {
  return useExpansion(source);
}

export function useLeasedPayloadExpansion(source: PayloadSource): LeasedExpansionRef {
  return useExpansion(source);
}

function useExpansion(source: ItemSource | PayloadSource): LeasedExpansionRef {
  let current = $state.raw<PayloadExpansionHandle | null>(null);
  let active: { owner: RowUiRegistry; key: string; lease: PayloadExpansionLease } | undefined;

  function release(): void {
    active?.lease.release();
    active = undefined;
  }

  function sync(): void {
    const enabled = source.enabled?.() ?? true;
    const owner = enabled ? source.getPane() : undefined;
    const prior = active;
    if (owner && 'getItem' in source) {
      const item = source.getItem();
      const options = source.getOptions?.() ?? {};
      const key = expansionKey('item', item.threadId, item.id, options);
      if (prior?.owner === owner && prior.key === key) return;
      release();
      const lease = untrack(() => owner.retainExpansionStateFor(item, options));
      active = { owner, key, lease };
      current = lease.handle;
      return;
    }
    if (owner && 'getPayloadId' in source) {
      const id = source.getPayloadId();
      if (id) {
        const thread = source.getThreadId();
        const options = source.getOptions?.() ?? {};
        const version = options.payloadVersion;
        const key = expansionKey('payload', thread, id, options);
        if (prior?.owner === owner && prior.key === key) {
          // A pruned row stays readable only while its lease is held.
          untrack(() => prior.lease.handle.setPayloadVersion(version));
          return;
        }
        release();
        const lease = untrack(() => owner.retainExpansionStateForPayload(id, thread, options));
        active = { owner, key, lease };
        current = lease.handle;
        return;
      }
    }
    release();
    current = enabled ? source.getFallback() : null;
  }

  // The row can leave the window before mount. Register disposal before
  // acquiring its first lease and keep it across same-key updates.
  $effect.pre(() => release);
  $effect.pre(sync);
  return { get current() { return current; } };
}
