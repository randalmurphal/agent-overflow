// Regression test for the "batch-throw-cleanup" hunk of
// frontend/patches/svelte@5.60.2.patch.
//
// In unpatched Svelte 5.60.2, Batch.#process_step() calls this.#unlink()
// only after flush_queued_effects() returns normally, and
// flush_queued_effects() resets eager_block_effects = null only after its
// loop completes. When a user $effect throws:
//  1. The already-committed Batch stays linked as first_batch forever. Every
//     subsequent $derived re-evaluation saves a record into first_batch.records
//     via keep_global_run(), pinning closed component DOM subtrees across GC.
//  2. eager_block_effects stays a non-null Set until a later flush with user
//     effects finishes, causing Batch.mark() to retain dirtied block effects.
//  3. Any follow-up batch created by an effect write before the throw never
//     gets a microtask scheduled to flush it, stranding both the write and
//     the batch.
//
// The file turns on --expose-gc itself, so it runs in the unit project.
import { setFlagsFromString } from 'node:v8';
import { runInNewContext } from 'node:vm';
import { describe, expect, it } from 'vitest';
import { flushSync, mount, tick, unmount } from 'svelte';
import BatchThrowTarget from './svelte-patch-fixtures/BatchThrowTarget.svelte';
import {
  hasLinkedBatch,
  hasPendingEagerBlockEffects,
} from './svelte-patch-fixtures/svelteBatchRuntime.js';

setFlagsFromString('--expose-gc');
const gc = runInNewContext('gc') as () => void;

// One macrotask turn: Svelte's queued clears run, and the WeakRef targets
// the previous task touched are released.
const settle = () => new Promise((r) => setTimeout(r));

async function collectHard(): Promise<void> {
  for (let i = 0; i < 5; i += 1) {
    gc();
    await settle();
  }
}

describe('svelte patch: throwing effect cleans up committed batch state', () => {
  it('unlinks a throwing batch so subsequent closed component DOM is collectable', async () => {
    const propsA = $state({ trigger: 0, shouldThrow: false });
    const targetA = document.body.appendChild(document.createElement('div'));
    const appA = mount(BatchThrowTarget, { target: targetA, props: propsA });
    flushSync();

    try {
      expect(() => {
        flushSync(() => {
          propsA.trigger = 1;
          propsA.shouldThrow = true;
        });
      }).toThrow('batch-throw-cleanup probe failure');
    } finally {
      unmount(appA);
      flushSync();
      targetA.remove();
    }

    expect(hasLinkedBatch(), 'throwing batch stayed linked on first_batch').toBe(false);

    function mountUpdateAndClose(): WeakRef<Element>[] {
      const propsB = $state({ trigger: 0, shouldThrow: false, label: 'after-throw', showBlock: true });
      const targetB = document.body.appendChild(document.createElement('div'));
      const appB = mount(BatchThrowTarget, { target: targetB, props: propsB });
      flushSync();

      flushSync(() => {
        propsB.trigger = 1;
      });

      const root = targetB.querySelector('[data-testid="batch-throw-root"]')!;
      const leaf = targetB.querySelector('[data-testid="batch-throw-leaf"]')!;
      expect(leaf.textContent).toBe('after-throw:1');
      const refs = [new WeakRef(root), new WeakRef(leaf)];

      unmount(appB);
      flushSync();
      targetB.remove();
      return refs;
    }

    const refs = mountUpdateAndClose();
    await collectHard();
    const survivors = refs.filter((r) => r.deref() !== undefined).length;
    expect(survivors, 'closed component DOM retained by leaked batch after prior effect throw').toBe(0);
  });

  it('clears eager_block_effects when a queued effect throws', () => {
    const propsA = $state({ trigger: 0, shouldThrow: false });
    const targetA = document.body.appendChild(document.createElement('div'));
    const appA = mount(BatchThrowTarget, { target: targetA, props: propsA });
    flushSync();

    try {
      expect(() => {
        flushSync(() => {
          propsA.trigger = 1;
          propsA.shouldThrow = true;
        });
      }).toThrow('batch-throw-cleanup probe failure');
      expect(
        hasPendingEagerBlockEffects(),
        'eager_block_effects stayed non-null after effect throw',
      ).toBe(false);
    } finally {
      unmount(appA);
      flushSync();
      targetA.remove();
    }
  });

  it('flushes and unlinks a follow-up batch written before a throwing effect', async () => {
    const siblingProps = $state({ trigger: 0, shouldThrow: false, label: 'sibling' });
    const targetSibling = document.body.appendChild(document.createElement('div'));
    const appSibling = mount(BatchThrowTarget, { target: targetSibling, props: siblingProps });

    const throwProps = $state({
      trigger: 0,
      shouldThrow: false,
      onFirstEffect: () => {
        // Writes state while flushing effects, creating a follow-up batch
        // before the same effect throws.
        siblingProps.trigger = 42;
      },
    });
    const targetThrow = document.body.appendChild(document.createElement('div'));
    const appThrow = mount(BatchThrowTarget, { target: targetThrow, props: throwProps });
    flushSync();

    try {
      expect(() => {
        flushSync(() => {
          throwProps.trigger = 1;
          throwProps.shouldThrow = true;
        });
      }).toThrow('batch-throw-cleanup probe failure');

      await tick();
      expect(targetSibling.querySelector('[data-testid="batch-throw-leaf"]')?.textContent).toBe('sibling:42');
    } finally {
      unmount(appThrow);
      unmount(appSibling);
      flushSync();
      targetThrow.remove();
      targetSibling.remove();
    }

    expect(hasLinkedBatch(), 'follow-up batch stayed linked after effect write + throw').toBe(false);

    function mountAndCloseAfter(): WeakRef<Element> {
      const propsC = $state({ trigger: 0, shouldThrow: false, label: 'clean' });
      const targetC = document.body.appendChild(document.createElement('div'));
      const appC = mount(BatchThrowTarget, { target: targetC, props: propsC });
      flushSync();
      flushSync(() => {
        propsC.trigger = 1;
      });
      const root = targetC.querySelector('[data-testid="batch-throw-root"]')!;
      const ref = new WeakRef(root);
      unmount(appC);
      flushSync();
      targetC.remove();
      return ref;
    }

    const ref = mountAndCloseAfter();
    await collectHard();
    expect(ref.deref(), 'closed component DOM retained after effect write + throw').toBeUndefined();
  });
});
