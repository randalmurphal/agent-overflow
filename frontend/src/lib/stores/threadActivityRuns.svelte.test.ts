import { beforeEach, describe, expect, it, vi } from 'vitest';
import { groupActivityRuns, type ActivityRunResolution } from '../utils/activityRunGrouping';
import type { ActivityRunNode } from '../utils/subagentGrouping';
import { ActivityRunStub } from '../../../bindings/agent-overflow/internal/store/models';
import { revealActivityRunItem } from '../utils/activityRunWindow';
import {
  createThreadActivityRuns,
} from './threadActivityRuns.svelte';
import type { PaneScrollController } from './threadPaneShared';
import { installDiagnosticsCapture } from '../../test/helpers/diagnostics';
import { makeItem } from '../../test/helpers/chat';
import { pass, registry, rows } from '../../test/helpers/activityRuns';

describe('collapse state', () => {
  it('collapses historical runs by default until explicitly expanded', () => {
    const runs = registry();
    const [run] = pass(runs, [['a']]);

    expect(run.collapsed).toBe(true);
  });

  it('an explicit override wins over the default', () => {
    const runs = registry();
    const [run] = pass(runs, [['a']]);
    runs.setCollapsed(run.runId, false);

    expect(pass(runs, [['a']])[0].collapsed).toBe(false);
  });

  it('an explicit override survives toggling openLive in either direction', () => {
    let openLive = true;
    const runs = createThreadActivityRuns({
      openLive: () => openLive,
      windowRows: () => 30,
      windowVerified: () => true,
      scrollController: () => null,
      items: () => [],
      threadId: () => null,
      pageShape: () => ({ inlinePreviews: true, runWindowRows: 5, maxBytes: 1024 }),
      mountRunMembers: () => {},
      windowBounds: () => ({ oldest: null, newest: null }),
      reloadWindow: async () => {},
      reportFetchFailure: () => {},
    });
    const [run] = pass(runs, [['a']]);
    runs.setCollapsed(run.runId, false);

    openLive = false;
    expect(pass(runs, [['a']])[0].collapsed).toBe(false);
    openLive = true;
    expect(pass(runs, [['a']])[0].collapsed).toBe(false);
  });
});

describe('always-collapsed mode (openLive: false)', () => {
  it('keeps live/tail runs closed and records no openedLive hold', () => {
    const runs = registry({ openLive: false });
    const [live] = pass(runs, [['a']], 'thread-1', 0);

    expect(live.collapsed).toBe(true);
    expect(runs.openedLiveRunIds()).toEqual([]);

    // Settled afterwards, still collapsed and still no hold.
    expect(pass(runs, [['a']])[0].collapsed).toBe(true);
    expect(runs.openedLiveRunIds()).toEqual([]);
  });

  it('clears stale openedLive holds and inner position when switching to always-collapsed mid-session', () => {
    let openLive = true;
    const runs = createThreadActivityRuns({
      openLive: () => openLive,
      windowRows: () => 30,
      windowVerified: () => true,
      scrollController: () => null,
      items: () => [],
      threadId: () => null,
      pageShape: () => ({ inlinePreviews: true, runWindowRows: 5, maxBytes: 1024 }),
      mountRunMembers: () => {},
      windowBounds: () => ({ oldest: null, newest: null }),
      reloadWindow: async () => {},
      reportFetchFailure: () => {},
    });

    // Run 1 opens live, then settles (held by openedLive); run 2 is live at tail.
    const [first] = pass(runs, [rows(60)], 'thread-1', 0);
    expect(first.collapsed).toBe(false);
    runs.setWindowAnchor(first.runId, 'i10');
    runs.saveScrollSnapshot(first.runId, { scrollTop: 240, escaped: true });

    const [settledFirst, liveSecond] = pass(runs, [rows(60), ['b']], 'thread-1', 1);
    expect(settledFirst.collapsed).toBe(false);
    expect(liveSecond.collapsed).toBe(false);
    expect(runs.openedLiveRunIds().sort()).toEqual([settledFirst.runId, liveSecond.runId].sort());

    // Switch to always-collapsed: both close on the next pass, holds and inner position clear.
    openLive = false;
    const [closedFirst, closedSecond] = pass(runs, [rows(60), ['b']], 'thread-1', 1);
    expect(closedFirst.collapsed).toBe(true);
    expect(closedSecond.collapsed).toBe(true);
    expect(runs.openedLiveRunIds()).toEqual([]);
    expect(runs.scrollSnapshot(closedFirst.runId)).toBeNull();
    expect(runs.windowAnchor(closedFirst.runId)).toBeNull();

    // Toggling back to expanded must NOT pop the displaced run back open; only the active tail reopens.
    openLive = true;
    const [afterFirst, afterSecond] = pass(runs, [rows(60), ['b']], 'thread-1', 1);
    expect(afterFirst.collapsed).toBe(true);
    expect(afterSecond.collapsed).toBe(false);
    expect(runs.openedLiveRunIds()).toEqual([afterSecond.runId]);
  });

  it('clears pending live admissions when switching to always-collapsed before projection', () => {
    let openLive = true;
    const item = makeItem({ id: 'tool', threadId: 'thread-1', kind: 'tool_call' });
    const runs = createThreadActivityRuns({
      openLive: () => openLive,
      windowRows: () => 30,
      windowVerified: () => true,
      scrollController: () => null,
      items: () => [item],
      threadId: () => 'thread-1',
      pageShape: () => ({ inlinePreviews: true, runWindowRows: 5, maxBytes: 1024 }),
      mountRunMembers: () => {},
      windowBounds: () => ({ oldest: null, newest: null }),
      reloadWindow: async () => {},
      reportFetchFailure: () => {},
    });

    runs.noteLiveAppend([item], undefined);
    openLive = false;
    expect(pass(runs, [['tool']])[0].collapsed).toBe(true);

    // Switching back must not consume the dropped admission.
    openLive = true;
    expect(pass(runs, [['tool']])[0].collapsed).toBe(true);
    expect(runs.openedLiveRunIds()).toEqual([]);
  });
});

describe('collapse state while a run is still working', () => {
  it('renders open while live, and stays open once settled until released', () => {
    // Settled runs default to collapsed, while a live run opens so the reader
    // can watch arriving work. Losing the tail is NOT what closes it: snapping
    // shut on the settle frame would remove a viewport of content in front of
    // whoever watched it stream, so the open-because-live hold outlives
    // liveness until the timeline's gate releases it off-screen
    // (`releaseOpenedLive`).
    const runs = registry();
    const [live] = pass(runs, [['a']], 'thread-1', 0);
    expect(live.collapsed).toBe(false);

    const [settled] = pass(runs, [['a']]);
    expect(settled.collapsed).toBe(false);

    runs.releaseOpenedLive([settled.runId]);
    expect(pass(runs, [['a']])[0].collapsed).toBe(true);
  });

  it('a run that arrives already settled follows the default outright', () => {
    // No pass ever resolved it open-because-live — a history load, or a
    // thread switch back — so there is no hold and nothing owed: nobody was
    // watching this run stream.
    const runs = registry();

    expect(pass(runs, [['a']])[0].collapsed).toBe(true);
    expect(runs.openedLiveRunIds()).toEqual([]);
  });

  it('closes now when the reader collapses it, and stays closed as it settles', () => {
    // The click is about this run, right now. A collapse that waited for the run
    // to finish would leave the reader with nothing to show the click landed —
    // which is the entire visible effect of collapsing.
    const runs = registry();
    const [run] = pass(runs, [['a']], 'thread-1', 0);

    runs.setCollapsed(run.runId, true);

    expect(pass(runs, [['a']], 'thread-1', 0)[0].collapsed).toBe(true);
    expect(pass(runs, [['a']])[0].collapsed).toBe(true);
  });

  it('keeps an explicitly expanded run open once it settles', () => {
    // The other direction of the same rule: an answer about the run outlives
    // the liveness that would otherwise have decided for it.
    const runs = registry();
    const [run] = pass(runs, [['a']], 'thread-1', 0);
    runs.setCollapsed(run.runId, false);

    expect(pass(runs, [['a']])[0].collapsed).toBe(false);
  });
});

describe('the hold and an unverified window', () => {
  // A warm re-entry paints a cached window before the sync says whether it
  // is still the thread's tail. The tail run renders open on that guess,
  // but the hold is a claim the reader watched it stream, and a hold
  // written from the guess would keep a displaced run open after the sync
  // replaced the paint.
  it('renders the tail run open without recording a hold', () => {
    const runs = registry({ windowVerified: () => false });
    const [tail] = pass(runs, [['a']], 'thread-1', 0);

    expect(tail.collapsed).toBe(false);
    expect(runs.openedLiveRunIds()).toEqual([]);
  });

  it('a run the sync displaces takes the defaults', () => {
    let verified = false;
    const runs = registry({ windowVerified: () => verified });
    pass(runs, [['a']], 'thread-1', 0);

    // The replacing page: prose after the run, a newer run at the tail.
    verified = true;
    const [displaced, tail] = pass(runs, [['a'], ['b']], 'thread-1', 1);
    expect(displaced.collapsed).toBe(true);
    expect(tail.collapsed).toBe(false);
    expect(runs.openedLiveRunIds()).toEqual([tail.runId]);
  });

  it('records the hold on the first pass after verification', () => {
    let verified = false;
    const runs = registry({ windowVerified: () => verified });
    const [guess] = pass(runs, [['a']], 'thread-1', 0);
    expect(runs.openedLiveRunIds()).toEqual([]);

    verified = true;
    const [confirmed] = pass(runs, [['a']], 'thread-1', 0);
    expect(confirmed.runId).toBe(guess.runId);
    expect(runs.openedLiveRunIds()).toEqual([confirmed.runId]);

    // Displaced later, it stays open on the recorded hold.
    expect(pass(runs, [['a']])[0].collapsed).toBe(false);
  });
});

describe('the open-because-live hold', () => {
  // The auto-collapse gate's registry half. Sequences, not states: the hold
  // is persistent side-state recorded by `collapsedFor`, so every path that
  // retires it has to be exercised as a transition from a pass that set it.

  it('lists held runs for the gate, including the one still live', () => {
    // The registry cannot know liveness, so it cannot filter the live run
    // out — the gate does, from `node.live`.
    const runs = registry();
    const [run] = pass(runs, [['a']], 'thread-1', 0);

    expect(runs.openedLiveRunIds()).toEqual([run.runId]);

    pass(runs, [['a']]);
    expect(runs.openedLiveRunIds()).toEqual([run.runId]);

    runs.releaseOpenedLive([run.runId]);
    expect(runs.openedLiveRunIds()).toEqual([]);
  });

  it('release applies the default, forgets the inner position, and rebuilds', () => {
    const runs = registry();
    const [run] = pass(runs, [['a', 'b']], 'thread-1', 0);
    pass(runs, [['a', 'b']]);
    // Held open, so the clip is real and its position recordable.
    runs.saveScrollSnapshot(run.runId, { scrollTop: 240, escaped: false });
    expect(runs.scrollSnapshot(run.runId)).toEqual({ scrollTop: 240, escaped: false });
    const before = runs.revision;

    runs.releaseOpenedLive([run.runId]);

    // The run became a chip: same forgetting as a clicked collapse, and a
    // revision bump so the projection actually renders the change.
    expect(runs.revision).toBeGreaterThan(before);
    expect(runs.scrollSnapshot(run.runId)).toBeNull();
    expect(pass(runs, [['a', 'b']])[0].collapsed).toBe(true);
  });

  it('release is idempotent and ignores a run that does not exist', () => {
    const runs = registry();
    const [run] = pass(runs, [['a']], 'thread-1', 0);
    pass(runs, [['a']]);

    runs.releaseOpenedLive([run.runId]);
    const after = runs.revision;
    runs.releaseOpenedLive([run.runId]);
    runs.releaseOpenedLive(['r99']);

    expect(runs.revision).toBe(after);
  });

  it('a reader collapse retires the hold, in both directions of the click', () => {
    const runs = registry();
    const [run] = pass(runs, [['a']], 'thread-1', 0);
    pass(runs, [['a']]);

    runs.setCollapsed(run.runId, true);
    expect(runs.openedLiveRunIds()).toEqual([]);
    expect(pass(runs, [['a']])[0].collapsed).toBe(true);

    // Expanding afterwards is an override, not a revived hold.
    runs.setCollapsed(run.runId, false);
    expect(runs.openedLiveRunIds()).toEqual([]);
    expect(pass(runs, [['a']])[0].collapsed).toBe(false);
  });

  it('re-arms when a released run becomes live again', () => {
    // A completion pairing into a settled run can hand it the tail back. The
    // hold is not a one-shot: opening because live is the same commitment the
    // second time.
    const runs = registry();
    const [run] = pass(runs, [['a']], 'thread-1', 0);
    pass(runs, [['a']]);
    runs.releaseOpenedLive([run.runId]);
    expect(pass(runs, [['a']])[0].collapsed).toBe(true);

    expect(pass(runs, [['a']], 'thread-1', 0)[0].collapsed).toBe(false);
    const [settled] = pass(runs, [['a']]);
    expect(settled.collapsed).toBe(false);
    expect(runs.openedLiveRunIds()).toEqual([settled.runId]);
  });

  it('does not survive a sweep — a revived run follows the default', () => {
    // A run coming back from the archive mounts fresh rows nobody was
    // watching stream; holding it open would preserve a courtesy for a
    // reader who is no longer there.
    const runs = registry();
    const [run] = pass(runs, [['a', 'b']], 'thread-1', 0);
    pass(runs, [['a', 'b']]);
    // Something explicit so the sweep archives the entry at all.
    runs.saveScrollSnapshot(run.runId, { scrollTop: 120, escaped: false });

    pass(runs, [['z']]);
    const [back] = pass(runs, [['a', 'b']]);

    expect(back.collapsed).toBe(true);
    expect(runs.openedLiveRunIds()).toEqual([]);
  });
});

describe('scroll snapshots', () => {
  it('round-trips through a simulated remount', () => {
    const runs = registry();
    const [run] = pass(runs, [['a', 'b']]);
    runs.setCollapsed(run.runId, false);

    runs.saveScrollSnapshot(run.runId, { scrollTop: 240, escaped: true });

    expect(runs.scrollSnapshot(run.runId)).toEqual({ scrollTop: 240, escaped: true });
  });

  it('reports null for a run that has never scrolled', () => {
    const runs = registry();
    const [run] = pass(runs, [['a']]);

    expect(runs.scrollSnapshot(run.runId)).toBeNull();
  });

  it('is dropped when the run collapses, so it reopens at its newest row', () => {
    const runs = registry();
    const [run] = pass(runs, [rows(60)]);
    runs.setCollapsed(run.runId, false);
    runs.setWindowAnchor(run.runId, 'i10');
    runs.saveScrollSnapshot(run.runId, { scrollTop: 240, escaped: true });

    runs.setCollapsed(run.runId, true);

    // Both halves of "where the reader was", because the chip replaced the
    // inside of the run: an offset would reopen it mid-list, and the window
    // pin would hold the mounted rows away from the tail it now lands on.
    expect(runs.scrollSnapshot(run.runId)).toBeNull();
    expect(runs.windowAnchor(run.runId)).toBeNull();
    expect(pass(runs, [rows(60)])[0].mountedFrom).toBe(30);
  });

  it('refuses a save from the clip a collapse is tearing down', () => {
    // The row that becomes a chip unmounts its clip THROUGH saveScrollSnapshot,
    // and a detached element reports scrollTop 0 — so without the refusal every
    // collapse-then-expand would reopen the run at its first row.
    const runs = registry();
    const [run] = pass(runs, [['a', 'b']]);
    runs.setCollapsed(run.runId, false);
    runs.setCollapsed(run.runId, true);

    runs.saveScrollSnapshot(run.runId, { scrollTop: 0, escaped: false });

    expect(runs.scrollSnapshot(run.runId)).toBeNull();
  });

  it('refuses a save for a run that renders without a clip', () => {
    // Presence is recorded by `collapsedFor` itself — the resolution IS what
    // the row renders — so a run sitting collapsed under the defaults has no
    // clip to have produced this save, whoever claims otherwise.
    const runs = registry();
    const [run] = pass(runs, [['a', 'b']]);

    runs.saveScrollSnapshot(run.runId, { scrollTop: 120, escaped: false });

    expect(runs.scrollSnapshot(run.runId)).toBeNull();
  });

  it('keeps the rows the reader paged in across a collapse', () => {
    // The row-count override is what they ASKED for, which the chip does not
    // contradict — unlike the position, which the chip replaced.
    const runs = registry({ windowRows: 30 });
    const [run] = pass(runs, [rows(100)]);
    runs.setMountWindow(run.runId, { rows: 55, startItemId: null });

    runs.setCollapsed(run.runId, true);

    expect(pass(runs, [rows(100)])[0].mountedRows).toBe(55);
  });

  it('survives the window edges that re-key a run', () => {
    const runs = registry();
    const [before] = pass(runs, [['b', 'c']]);
    runs.setCollapsed(before.runId, false);
    runs.saveScrollSnapshot(before.runId, { scrollTop: 120, escaped: false });

    // Lazy paging prepends 'a'; the run keeps its id, so its scroll position
    // is still addressable and the row does not remount under the user.
    const [after] = pass(runs, [['a', 'b', 'c']]);

    expect(after.runId).toBe(before.runId);
    expect(runs.scrollSnapshot(after.runId)).toEqual({ scrollTop: 120, escaped: false });
  });
});

describe('mount window', () => {
  it('rests on the run tail, sized by the setting and capped by the length', () => {
    const runs = registry({ windowRows: 30 });

    expect(pass(runs, [rows(100)])[0]).toMatchObject({ mountedFrom: 70, mountedRows: 30 });
    expect(pass(runs, [rows(7)])[0]).toMatchObject({ mountedFrom: 0, mountedRows: 7 });
  });

  it('an explicit size survives the next pass', () => {
    const runs = registry({ windowRows: 30 });
    const [run] = pass(runs, [rows(100)]);

    runs.setMountWindow(run.runId, { rows: 55, startItemId: null });

    expect(pass(runs, [rows(100)])[0]).toMatchObject({ mountedFrom: 45, mountedRows: 55 });
  });

  it('an explicit size is still capped by the run length', () => {
    const runs = registry({ windowRows: 30 });
    const [run] = pass(runs, [rows(100)]);
    runs.setMountWindow(run.runId, { rows: 55, startItemId: null });

    expect(pass(runs, [rows(20)])[0]).toMatchObject({ mountedFrom: 0, mountedRows: 20 });
  });

  it('tracks the setting until the user pulls in another chunk', () => {
    let windowRows = 30;
    const runs = createThreadActivityRuns({
      openLive: () => true,
      windowRows: () => windowRows,
      windowVerified: () => true,
      scrollController: () => null,
      items: () => [],
      threadId: () => null,
      pageShape: () => ({ inlinePreviews: true, runWindowRows: 5, maxBytes: 1024 }),
      mountRunMembers: () => {},
      windowBounds: () => ({ oldest: null, newest: null }),
    reloadWindow: async () => {},
      reportFetchFailure: () => {},
    });
    pass(runs, [rows(100)]);

    windowRows = 50;

    expect(pass(runs, [rows(100)])[0].mountedRows).toBe(50);
  });

  it('never mounts zero rows', () => {
    const runs = registry({ windowRows: 0 });

    expect(pass(runs, [rows(10)])[0].mountedRows).toBe(1);
  });

  it('starts at the anchored row when one is set', () => {
    const runs = registry({ windowRows: 10 });
    const [run] = pass(runs, [rows(100)]);

    runs.setMountWindow(run.runId, { rows: 10, startItemId: 'i20' });

    expect(pass(runs, [rows(100)])[0]).toMatchObject({ mountedFrom: 20, mountedRows: 10 });
  });

  it('holds its anchored rows as the run grows underneath it', () => {
    const runs = registry({ windowRows: 10 });
    const [run] = pass(runs, [rows(60)]);
    runs.setMountWindow(run.runId, { rows: 10, startItemId: 'i20' });
    pass(runs, [rows(60)]);

    // 40 more rows stream in below. The reader is not at the tail, so the
    // window must not slide off what they are reading.
    expect(pass(runs, [rows(100)])[0].mountedFrom).toBe(20);
  });

  it('holds them across a head prune that shifts every row index', () => {
    const runs = registry({ windowRows: 10 });
    const [run] = pass(runs, [rows(100)]);
    runs.setMountWindow(run.runId, { rows: 10, startItemId: 'i20' });
    pass(runs, [rows(100)]);

    // The live-window prune drops i0..i9, so the anchored row moves from
    // index 20 to index 10 — which an index-keyed window would not survive.
    const pruned = rows(100).slice(10);

    expect(pass(runs, [pruned])[0].mountedFrom).toBe(10);
  });

  it('clamps an anchor too late to fit a window, and keeps holding it', () => {
    const runs = registry({ windowRows: 10 });
    const [run] = pass(runs, [rows(100)]);
    // Only five rows left below the anchor, so the window starts earlier than
    // asked rather than mounting five rows and blank space.
    runs.setMountWindow(run.runId, { rows: 10, startItemId: 'i95' });
    expect(pass(runs, [rows(100)])[0].mountedFrom).toBe(90);

    // Growth does NOT hand the window back to the tail. An anchor means the
    // reader is up there, and a window that resumed following on its own
    // would slide the rows they are reading out from under them.
    expect(pass(runs, [rows(110)])[0].mountedFrom).toBe(95);
  });

  it('follows the tail again when the anchor is released, in either direction', () => {
    const runs = registry({ windowRows: 10 });
    const [run] = pass(runs, [rows(100)]);

    runs.setWindowAnchor(run.runId, 'i40');
    expect(pass(runs, [rows(100)])[0].mountedFrom).toBe(40);

    // The reader returned to the clip's bottom. Releasing has to hand the
    // window back to the tail, or a live run stays stranded behind its "N
    // later" boundary while it keeps streaming.
    runs.setWindowAnchor(run.runId, null);
    expect(pass(runs, [rows(100)])[0].mountedFrom).toBe(90);

    // And re-pinning after a release still works: the flag is state, not a
    // one-shot.
    runs.setWindowAnchor(run.runId, 'i40');
    expect(pass(runs, [rows(100)])[0].mountedFrom).toBe(40);
  });

  it('an anchored window keeps tracking the size setting', () => {
    let windowRows = 30;
    const runs = createThreadActivityRuns({
      openLive: () => true,
      windowRows: () => windowRows,
      windowVerified: () => true,
      scrollController: () => null,
      items: () => [],
      threadId: () => null,
      pageShape: () => ({ inlinePreviews: true, runWindowRows: 5, maxBytes: 1024 }),
      mountRunMembers: () => {},
      windowBounds: () => ({ oldest: null, newest: null }),
    reloadWindow: async () => {},
      reportFetchFailure: () => {},
    });
    const [run] = pass(runs, [rows(100)]);

    // A jump anchors without stating a size, so this run still inherits.
    // Writing the size it already had would pin it, and every jump would pin
    // one more run against a later change to the setting.
    runs.setWindowAnchor(run.runId, 'i40');
    expect(pass(runs, [rows(100)])[0].mountedRows).toBe(30);

    windowRows = 50;
    const [wider] = pass(runs, [rows(100)]);
    expect(wider.mountedRows).toBe(50);
    expect(wider.mountedFrom).toBe(40);
  });

  it('anchoring leaves the window size alone', () => {
    const runs = registry({ windowRows: 10 });
    const [run] = pass(runs, [rows(100)]);
    // Mounting an older chunk is a size change; pinning is not. Folding the
    // two together would freeze this run's size against a later change to the
    // `activityRunWindowRows` setting.
    runs.setWindowAnchor(run.runId, 'i40');

    // Both halves: the window moved (or the size claim would hold for a call
    // that did nothing at all), and it moved without resizing.
    expect(pass(runs, [rows(100)])[0])
      .toMatchObject({ mountedFrom: 40, mountedRows: 10 });
  });

  it('reports the pin the row has to carry across a remount', () => {
    const runs = registry({ windowRows: 10 });
    const [run] = pass(runs, [rows(100)]);

    expect(runs.windowAnchor(run.runId)).toBeNull();

    // The row's controller reads this to know the reader is parked up here:
    // a run pinned while it had no controller has no escape flag to restore.
    runs.setWindowAnchor(run.runId, 'i40');
    expect(runs.windowAnchor(run.runId)).toBe('i40');

    runs.setWindowAnchor(run.runId, null);
    expect(runs.windowAnchor(run.runId)).toBeNull();
    expect(runs.windowAnchor('r99')).toBeNull();
  });

  it('returns to the tail when its anchored row leaves the run', () => {
    const runs = registry({ windowRows: 10 });
    const [run] = pass(runs, [rows(100)]);
    runs.setMountWindow(run.runId, { rows: 10, startItemId: 'i20' });
    pass(runs, [rows(100)]);

    const withoutAnchor = rows(100).filter((id) => id !== 'i20');

    expect(pass(runs, [withoutAnchor])[0].mountedFrom).toBe(89);
  });

  it('counts a group row once, not once per member', () => {
    const runs = registry({ windowRows: 2 });

    // Three rows, five items: the window is in row space.
    expect(pass(runs, [['a', ['b', 'c', 'd'], 'e']])[0])
      .toMatchObject({ mountedFrom: 1, mountedRows: 2 });
  });

  it('anchors on any item a group row carries', () => {
    const runs = registry({ windowRows: 1 });
    const [run] = pass(runs, [['a', ['b', 'c'], 'd', 'e']]);

    // A jump into a subagent card resolves to the card's launch item, which
    // is not the first id its row carries.
    runs.setMountWindow(run.runId, { rows: 1, startItemId: 'c' });

    expect(pass(runs, [['a', ['b', 'c'], 'd', 'e']])[0].mountedFrom).toBe(1);
  });
});

describe('focus requests', () => {
  it('hands the request to the first reader and no one else', () => {
    const runs = registry();
    const [run] = pass(runs, [rows(40)]);

    expect(runs.requestFocus(run.runId, { itemId: 'i5', relocated: true })).toBe(true);

    expect(runs.takeFocus(run.runId)).toEqual({ itemId: 'i5', relocated: true });
    expect(runs.takeFocus(run.runId)).toBeNull();
  });

  it('reports nothing for a run that was never jumped into', () => {
    const runs = registry();
    const [run] = pass(runs, [rows(40)]);

    expect(runs.takeFocus(run.runId)).toBeNull();
  });

  it('bumps the revision so a row can notice a request it changes nothing else about', () => {
    const runs = registry();
    const [run] = pass(runs, [rows(40)]);
    const before = runs.revision;

    runs.requestFocus(run.runId, { itemId: 'i39', relocated: false });

    expect(runs.revision).toBeGreaterThan(before);
  });

  it('survives until the run is mounted, across passes', () => {
    const runs = registry();
    const [run] = pass(runs, [rows(40)]);
    runs.requestFocus(run.runId, { itemId: 'i5', relocated: true });

    pass(runs, [rows(40)]);

    expect(runs.takeFocus(run.runId)?.itemId).toBe('i5');
  });
});

describe('entry lifecycle', () => {
  it('does not let two runs claim the same entry in one pass', () => {
    const runs = registry();
    const [first] = pass(runs, [['a', 'b']]);

    const [left, right] = pass(runs, [['a'], ['b']]);

    expect(left.runId).toBe(first.runId);
    expect(right.runId).not.toBe(first.runId);
  });

  it('mints distinct ids for concurrent runs', () => {
    const runs = registry();

    const [a, b] = pass(runs, [['a'], ['b']]);

    expect(a.runId).not.toBe(b.runId);
  });

  it('ignores mutations naming a run that does not exist', () => {
    const runs = registry({ windowRows: 10 });

    // `resolve` is the only thing that creates an entry. A stale call — a
    // click landing after the pass that swept its run, or a typo — must not
    // seed state for whichever run later mints that id.
    runs.setCollapsed('r1', false);
    runs.saveScrollSnapshot('r1', { scrollTop: 400, escaped: true });
    runs.setWindowAnchor('r1', 'i40');
    // The one mutator that reports: a jump has a gesture to abandon, while a
    // teardown save has nothing left to do either way.
    expect(runs.requestFocus('r1', { itemId: 'i40', relocated: true })).toBe(false);

    // A hundred rows and an interior anchor, so a stored ghost would move the
    // window somewhere the tail default cannot reach on its own.
    const [run] = pass(runs, [rows(100)]);

    expect(run.runId).toBe('r1');
    expect(run.collapsed).toBe(true);
    expect(run.mountedFrom).toBe(90);
    expect(runs.windowAnchor('r1')).toBeNull();
    expect(runs.scrollSnapshot('r1')).toBeNull();
    expect(runs.takeFocus('r1')).toBeNull();
  });

  it('drops a snapshot saved after the registry was cleared', () => {
    const runs = registry();
    const [run] = pass(runs, [['a']]);
    runs.setCollapsed(run.runId, false);
    runs.saveScrollSnapshot(run.runId, { scrollTop: 120, escaped: true });

    // The row tears down AFTER the thread switch cleared the registry. Its
    // last position is already archived; re-creating the entry here would
    // leave a memberless ghost that outlives the thread it came from.
    runs.clear();
    runs.saveScrollSnapshot(run.runId, { scrollTop: 999, escaped: false });
    expect(runs.scrollSnapshot(run.runId)).toBeNull();

    const [back] = pass(runs, [['a']]);
    expect(runs.scrollSnapshot(back.runId)).toEqual({ scrollTop: 120, escaped: true });
  });

  it('drops a swept entry that was never touched', () => {
    const runs = registry();
    pass(runs, [['a']]);

    // Nothing explicit on it, so there is nothing to bring back — and the
    // archive slot stays free for a run the user actually acted on.
    pass(runs, [['z']]);

    expect(pass(runs, [['a']])[0].collapsed).toBe(true);
  });

  // Pins the unchanged-membership fast path in `indexMembers`: identical
  // re-resolves must keep the epoch AND leave the reverse indexes warm, so
  // a later split still migrates identity by member. A fast path that
  // skipped a rebuild the indexes actually needed would fail the split leg
  // (the sub-run holding 'a' would mint a fresh id instead of inheriting).
  it('identical passes keep the epoch and later migration still works', () => {
    const runs = registry();
    const [first] = pass(runs, [['a', 'b', 'c']]);

    const epochs = [
      pass(runs, [['a', 'b', 'c']])[0],
      pass(runs, [['a', 'b', 'c']])[0],
    ];
    expect(epochs.map((r) => r.runId)).toEqual([first.runId, first.runId]);
    expect(epochs.map((r) => r.membershipEpoch)).toEqual([
      first.membershipEpoch,
      first.membershipEpoch,
    ]);

    // Membership change after the quiet stretch: the run splits, the entry
    // follows its previous first member, and the epoch moves.
    const [left, right] = pass(runs, [['a'], ['b', 'c']]);
    expect(left.runId).toBe(first.runId);
    expect(left.membershipEpoch).toBeGreaterThan(first.membershipEpoch);
    expect(right.runId).not.toBe(first.runId);
  });
});

describe('state across a sweep', () => {
  it('brings an expanded run back expanded', () => {
    const runs = registry();
    const [run] = pass(runs, [['a', 'b', 'c']]);
    runs.setCollapsed(run.runId, false);

    // The live-window prune takes every item this run had.
    pass(runs, [['z']]);
    // Load-older brings them back.
    const [back] = pass(runs, [['a', 'b', 'c']]);

    expect(back.collapsed).toBe(false);
  });

  it('brings an expanded run back where the reader left it', () => {
    const runs = registry();
    const [run] = pass(runs, [['a', 'b', 'c']]);
    runs.setCollapsed(run.runId, false);
    runs.saveScrollSnapshot(run.runId, { scrollTop: 240, escaped: true });

    pass(runs, [['z']]);
    const [back] = pass(runs, [['a', 'b', 'c']]);

    expect(runs.scrollSnapshot(back.runId)).toEqual({ scrollTop: 240, escaped: true });
  });

  it('keeps a reader pin discoverable while a switched run is archived', () => {
    const runs = registry({ threadId: () => 'thread-1' });
    const [run] = pass(runs, [['a', 'b', 'c']]);
    expect(runs.readerPinnedSpan('a', 'c')).toBe(false);
    runs.setWindowAnchor(run.runId, 'a');
    expect(runs.readerPinnedSpan('a', 'c')).toBe(true);
    runs.clear();
    expect(runs.readerPinnedSpan('a', 'c')).toBe(true);
  });

  it.each([
    ['is found again by the run tail when the prune cut its head', ['c', 'd', 'e']],
    ['is found again by the run head when the prune cut its tail', ['a', 'b']],
  ])('%s', (_name, back) => {
    const runs = registry();
    const [run] = pass(runs, [['a', 'b', 'c', 'd']]);
    runs.setCollapsed(run.runId, false);

    pass(runs, [['z']]);

    expect(pass(runs, [back])[0].collapsed).toBe(false);
  });

  it('survives a thread switch and back', () => {
    const runs = registry({ windowRows: 30 });
    const [run] = pass(runs, [rows(50)]);
    runs.setCollapsed(run.runId, false);
    runs.setMountWindow(run.runId, { rows: 12, startItemId: null });
    runs.saveScrollSnapshot(run.runId, { scrollTop: 90, escaped: true });

    runs.clear();
    pass(runs, [['x', 'y']], 'thread-2');
    runs.clear();

    const [back] = pass(runs, [rows(50)]);
    expect(back.mountedRows).toBe(12);
    expect(runs.scrollSnapshot(back.runId)).toEqual({ scrollTop: 90, escaped: true });
  });

  it('does not hand one thread the state another thread archived', () => {
    const runs = registry();
    const [run] = pass(runs, [['think:0:0', 'think:0:1']]);
    runs.setCollapsed(run.runId, false);

    // Item ids are unique only WITHIN a thread — the store's key is
    // (thread_id, item_id), and synthesized ids are deterministic per turn —
    // so the incoming thread's first run really can present the exact ids the
    // outgoing one just archived.
    runs.clear();
    const [other] = pass(runs, [['think:0:0', 'think:0:1']], 'thread-2');
    expect(other.collapsed).toBe(true);

    // And the thread it belongs to still finds it.
    runs.clear();
    expect(pass(runs, [['think:0:0', 'think:0:1']])[0].collapsed).toBe(false);
  });

  it('gives a revived run a live id, not the swept one', () => {
    const runs = registry();
    const [run] = pass(runs, [['a']]);
    runs.setCollapsed(run.runId, false);
    pass(runs, [['z']]);

    const [back] = pass(runs, [['a']]);

    expect(back.runId).not.toBe(run.runId);
    expect(back.collapsed).toBe(false);
  });

  it('is claimed once — a split cannot revive the same state twice', () => {
    const runs = registry();
    const [run] = pass(runs, [['a', 'b']]);
    runs.setCollapsed(run.runId, false);
    pass(runs, [['z']]);

    // A `proposed_plan` arriving mid-run splits it in two. Only the half
    // holding an archived key inherits; the other starts from the default.
    const [left, right] = pass(runs, [['a'], ['b']]);

    expect(left.collapsed).toBe(false);
    expect(right.collapsed).toBe(true);
  });

  it('a live entry beats an archived one for the same member', () => {
    const runs = registry({ windowRows: 30 });
    const [archived] = pass(runs, [['b']]);
    runs.setMountWindow(archived.runId, { rows: 4, startItemId: null });
    // 'b' leaves the window and is archived; a separate run keeps 'a' live.
    const [live] = pass(runs, [['a']]);
    runs.setMountWindow(live.runId, { rows: 7, startItemId: null });

    // The merged run shares a member with both. The live entry is the same
    // run still going, so it wins.
    expect(pass(runs, [['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h']])[0].mountedRows)
      .toBe(7);
  });
});

// ── Window-anchor contract guard ──────────────────────────────────────────
//
// Every anchor writer names `timelineNodeItemId(run.children[from])`, and that
// id is only resolvable back to a row because `buildRun` yields it into
// `rowMemberIds[from]`. That is a contract across two files and every
// `TimelineNode` kind; the contract itself is pinned in
// `utils/activityRunAnchorContract.test.ts`. What is pinned HERE is the
// registry's structural defence when it breaks: an unresolvable anchor is
// coerced to tail-follow at the write, so a second write of the same id
// matches the stored `null` and does NOT bump `revision` — which is what stops
// resolve()-nulls-it / effect-rewrites-it becoming an infinite rebuild.
//
// Asserted against the REAL capture pipeline rather than a spy: the claim is
// that a broken invariant lands in `ui-trace/frontend-errors.jsonl`.

/** A projected node for a run, as a jump site would be holding it. */
function nodeFor(resolved: ActivityRunResolution, ids: readonly string[]): ActivityRunNode {
  return {
    kind: 'activity_run',
    runId: resolved.runId,
    threadId: 'thread-1',
    children: ids.map((id) => ({ kind: 'leaf' as const, item: makeItem({ id }) })),
    collapsed: false,
    live: false,
    atTail: false,
    mountedFrom: resolved.mountedFrom,
    mountedRows: resolved.mountedRows,
    membershipEpoch: resolved.membershipEpoch,
    memberItemIds: [...ids],
    summaryItemIds: [...ids],
    memberCount: resolved.memberCount,
    unshippedBefore: resolved.unshippedBefore,
    unshippedAfter: resolved.unshippedAfter,
    loadedFirstItemId: resolved.loadedFirstItemId,
    loadedLastItemId: resolved.loadedLastItemId,
  };
}

describe('window-anchor guard', () => {
  const diagnostics = installDiagnosticsCapture();

  beforeEach(() => {
    // The once-per-run report ledger is module state.
  });

  function fixture() {
    const runs = registry({ windowRows: 2 });
    const [run] = pass(runs, [['a', 'b', 'c']]);
    return { runs, run };
  }

  it('reaches a fixpoint in two iterations for a contract-resolvable anchor', async () => {
    const { runs, run } = fixture();

    const before = runs.revision;
    runs.setWindowAnchor(run.runId, 'a');
    const afterFirst = runs.revision;
    // Second write of the same anchor: the registry already holds it, so the
    // projection is not invalidated again. That is the fixpoint — without it
    // every ActivityRun effect pass would rebuild the run node.
    runs.setWindowAnchor(run.runId, 'a');

    expect(afterFirst).toBe(before + 1);
    expect(runs.revision).toBe(afterFirst);
    expect(runs.windowAnchor(run.runId)).toBe('a');
    expect(await diagnostics.messages()).toEqual([]);
  });

  it('refuses an anchor the run does not contain, reports once, and does not spin', async () => {
    // The shape a broken node kind produces: the writer names an id that is
    // not in the run's membership. Accepting it would null on the next
    // resolve(), the effect would rewrite it, and revision would bump every
    // lap forever.
    const { runs, run } = fixture();

    const before = runs.revision;
    runs.setWindowAnchor(run.runId, 'not-a-member');
    runs.setWindowAnchor(run.runId, 'not-a-member');
    runs.setWindowAnchor(run.runId, 'not-a-member');

    // Coerced to tail-follow, which the entry already was — so no rebuild at
    // all, however many times the effect re-asserts it.
    expect(runs.revision).toBe(before);
    expect(runs.windowAnchor(run.runId)).toBeNull();

    // ONE report for three writes. The re-assertion is an `$effect` that runs
    // per reveal tick, so reporting per write buries the finding under its own
    // repetition and burns the ui-trace rotation budget.
    const records = await diagnostics.all();
    expect(records).toHaveLength(1);
    expect(records[0].message).toContain('threadActivityRuns');
    // Constant message, variables in the detail — an id in the message would
    // mint a signature per run and walk past the per-signature cap.
    expect(records[0].message).not.toContain('not-a-member');
    expect(records[0].detail).toContain('not-a-member');
    // Console fallback: a remote session cannot persist at all.
    expect(diagnostics.warnings().join('\n')).toContain('not-a-member');
  });

  it('setMountWindow stores a resolvable anchor together with its row count', async () => {
    const { runs, run } = fixture();

    runs.setMountWindow(run.runId, { rows: 3, startItemId: 'a' });

    expect(runs.windowAnchor(run.runId)).toBe('a');
    expect(pass(runs, [['a', 'b', 'c']])[0]).toMatchObject({ mountedFrom: 0, mountedRows: 3 });
    expect(await diagnostics.messages()).toEqual([]);
  });

  it('setMountWindow applies the same guard while still honouring the row count', async () => {
    const { runs, run } = fixture();

    runs.setMountWindow(run.runId, { rows: 3, startItemId: 'not-a-member' });

    expect(runs.windowAnchor(run.runId)).toBeNull();
    expect((await diagnostics.messages()).length).toBe(1);
    // The size is a separate, valid instruction — dropping it would silently
    // revert a chunk the reader explicitly paged in.
    expect(pass(runs, [['a', 'b', 'c']])[0].mountedRows).toBe(3);
  });

  it('an invalid write after a valid one releases the pin rather than keeping it', async () => {
    // Transition coverage: the guard is not only about the first write. A run
    // that legitimately pinned a row and is then handed a broken id must end
    // up following its tail — keeping the old pin would leave the reader
    // parked while the effect kept trying to move them.
    const { runs, run } = fixture();
    runs.setWindowAnchor(run.runId, 'a');
    const pinned = runs.revision;

    runs.setWindowAnchor(run.runId, 'not-a-member');

    expect(runs.windowAnchor(run.runId)).toBeNull();
    expect(runs.revision).toBe(pinned + 1);
    expect((await diagnostics.messages()).length).toBe(1);
  });

  it('releasing the anchor (null) is never reported', async () => {
    const { runs, run } = fixture();
    runs.setWindowAnchor(run.runId, 'a');
    runs.setWindowAnchor(run.runId, null);

    expect(runs.windowAnchor(run.runId)).toBeNull();
    expect(await diagnostics.messages()).toEqual([]);
  });

  it('a jump from a stale run node degrades to tail-follow without reporting', async () => {
    // `revealActivityRunItem` is the one anchor writer that can legitimately
    // hold a node older than the registry: a jump is resolved when the reader
    // clicks, and an older-side prune can have run since the node was built.
    // Reporting that as a broken node kind would be a false positive on the
    // only path that produces it — so the jump asks about membership first.
    const runs = registry({ windowRows: 10 });
    const ids = rows(100) as string[];
    const [resolved] = pass(runs, [ids]);
    const stale = nodeFor(resolved, ids);

    // The older half is pruned; the node the jump site holds still names it.
    pass(runs, [ids.slice(50)]);

    // Target row 10 => anchor row 5 => 'i5', gone with the prune.
    expect(revealActivityRunItem(runs, stale, 'i10')).toBe(true);
    expect(runs.windowAnchor(resolved.runId)).toBeNull();
    expect(await diagnostics.messages()).toEqual([]);
  });

  it('still reports a write of that same unresolvable anchor from anywhere else', async () => {
    // The contrast that makes the previous case a narrowing rather than a
    // hole: the id really is unresolvable, and a writer reading from a LIVE
    // node naming it is a broken contract, not a stale node.
    const runs = registry({ windowRows: 10 });
    const ids = rows(100) as string[];
    const [resolved] = pass(runs, [ids]);
    pass(runs, [ids.slice(50)]);

    runs.setWindowAnchor(resolved.runId, 'i5');

    expect(runs.windowAnchor(resolved.runId)).toBeNull();
    expect((await diagnostics.messages()).length).toBe(1);
  });
});

describe('viewport hold ownership', () => {
  // The hold moved INTO the mutators (incident 2026-08-17, chat/AGENTS.md
  // "Every collapse/expand"): a call site cannot forget it, and the one
  // hold-free verb cannot collapse. These pin which writes ride the
  // transaction and with which takeover, against a controller stub that
  // records the calls.
  function heldRegistry(overrides: { openLive?: boolean } = {}) {
    const holds: { ranInside: boolean }[] = [];
    const controller: PaneScrollController = {
      pauseAutoScroll: () => () => {},
      autoScrollInFlight: () => false,
      observe: () => {},
      markStructuralContentPending: () => {},
      armWarmup: () => {},
      preserveScrollAnchor: async (_anchor, action) => {
        await action();
      },
      preserveViewportBottom: (change, layout) => {
        const record = { ...layout, ranInside: false };
        holds.push(record);
        change();
        record.ranInside = true;
      },
    };
    const runs = createThreadActivityRuns({
      openLive: () => overrides.openLive ?? true,
      windowRows: () => 30,
      windowVerified: () => true,
      scrollController: () => controller,
      items: () => [],
      threadId: () => null,
      pageShape: () => ({ inlinePreviews: true, runWindowRows: 5, maxBytes: 1024 }),
      mountRunMembers: () => {},
      windowBounds: () => ({ oldest: null, newest: null }),
      reloadWindow: async () => {},
      reportFetchFailure: () => {},
    });
    return { runs, holds };
  }

  it('setCollapsed writes inside a reader layout change', () => {
    const { runs, holds } = heldRegistry();
    const [run] = pass(runs, [['a']]);
    const revisionBefore = runs.revision;

    runs.setCollapsed(run.runId, true);

    expect(holds).toEqual([{ source: 'reader', runId: run.runId, ranInside: true }]);
    expect(runs.revision, 'the write must land inside the hold').toBe(revisionBefore + 1);
  });

  it('releaseOpenedLive runs the whole batch inside one automatic layout change', () => {
    const { runs, holds } = heldRegistry();
    // Both runs held open: each streamed as the tail once, so each recorded
    // an open-because-live hold that outlives its liveness.
    pass(runs, [['a']], 'thread-1', 0);
    pass(runs, [['a'], ['b']], 'thread-1', 1);
    const [first, second] = pass(runs, [['a'], ['b']]);
    expect(runs.openedLiveRunIds().sort()).toEqual(
      [first.runId, second.runId].sort(),
    );

    runs.releaseOpenedLive([first.runId, second.runId]);

    expect(holds).toEqual([{ source: 'automatic', runIds: [first.runId, second.runId], ranInside: true }]);
    expect(runs.openedLiveRunIds()).toEqual([]);
  });

  it('releaseOpenedLive with nothing releasable opens no transaction', () => {
    // The transaction pauses the spring and ends any older hold's restore,
    // so a batch that changes nothing must not run one. The gate pre-filters
    // too, but the property belongs to the API: entries can be swept between
    // capture and release.
    const { runs, holds } = heldRegistry();
    const [run] = pass(runs, [['a']]);
    expect(runs.openedLiveRunIds()).toEqual([]);

    runs.releaseOpenedLive([]);
    runs.releaseOpenedLive([run.runId, 'r99']);

    expect(holds).toEqual([]);
  });

  it('expandForReveal writes with NO hold — the jump owns the viewport', () => {
    const { runs, holds } = heldRegistry();
    const [run] = pass(runs, [['a']]);
    expect(run.collapsed).toBe(true);

    runs.expandForReveal(run.runId);

    expect(holds).toEqual([]);
    expect(pass(runs, [['a']])[0].collapsed).toBe(false);
  });
});

describe('1-shipped collapsed activity runs', () => {
  function collapsedStub(first: number, last: number): ActivityRunStub {
    return new ActivityRunStub({
      firstItemId: `m${first}`,
      lastItemId: `m${last}`,
      firstTurnIndex: 0,
      firstItemIndex: first,
      lastTurnIndex: 0,
      lastItemIndex: last,
      memberCount: last - first + 1,
      loadedFirstItemId: `m${last}`,
      loadedLastItemId: `m${last}`,
      unshippedBefore: last - first,
      unshippedAfter: 0,
      unshippedDigest: '0000000000000001',
      unshippedGroups: [{ kind: 'tool_call', toolName: 'Bash', mcp: '', rows: last - first }],
      unshippedPairedLaunchIds: [],
      shippedSupersededLaunchIds: [],
      unshippedFailed: false,
      runningBefore: null,
      runningAfter: null,
    });
  }

  it('clears reverted runs, reloads split runs emptied of shipped members, replaces omitted runs on authoritative sync, and tracks covered tasks', () => {
    const t0p = makeItem({ id: 't0p', threadId: 't1', turnIndex: 0, itemIndex: 0, kind: 'assistant_text', rev: 1 });
    const r0Last = makeItem({ id: 'r0_last', threadId: 't1', turnIndex: 0, itemIndex: 5, kind: 'tool_call', toolName: 'Bash', rev: 2 });
    const t1p = makeItem({ id: 't1p', threadId: 't1', turnIndex: 1, itemIndex: 0, kind: 'assistant_text', rev: 3 });
    const r1Last = makeItem({ id: 'r1_last', threadId: 't1', turnIndex: 1, itemIndex: 5, kind: 'tool_call', toolName: 'Bash', rev: 4 });
    let items = [t0p, r0Last, t1p, r1Last];
    const reloadWindow = vi.fn(async () => {});
    const runs = createThreadActivityRuns({
      openLive: () => true,
      windowRows: () => 10,
      windowVerified: () => true,
      scrollController: () => null,
      items: () => items,
      threadId: () => 't1',
      pageShape: () => ({ inlinePreviews: false, runWindowRows: 10, maxBytes: 160 << 10, collapsedRuns: true, openTailRun: true }),
      mountRunMembers: () => {},
      windowBounds: () => ({
        oldest: { turnIndex: 0, itemIndex: 0, itemId: 't0p' },
        newest: { turnIndex: 1, itemIndex: 5, itemId: 'r1_last' },
      }),
      reloadWindow,
      reportFetchFailure: () => {},
    });

    const stubT0 = new ActivityRunStub({
      ...collapsedStub(1, 5),
      firstItemId: 'r0_first',
      lastItemId: 'r0_last',
      loadedFirstItemId: 'r0_last',
      loadedLastItemId: 'r0_last',
      firstTurnIndex: 0,
      lastTurnIndex: 0,
      unshippedCoveredTasks: { 'bg-task-1': 'b0' },
    });
    const stubT1 = new ActivityRunStub({
      ...collapsedStub(1, 5),
      firstItemId: 'r1_first',
      lastItemId: 'r1_last',
      loadedFirstItemId: 'r1_last',
      loadedLastItemId: 'r1_last',
      firstTurnIndex: 1,
      lastTurnIndex: 1,
    });

    runs.syncRunSpans(items, [stubT0, stubT1], undefined, { authoritative: true });
    expect(runs.coveredTaskIds(items).has('bg-task-1')).toBe(true);
    expect(runs.coveredTaskItemId('bg-task-1')).toBe('b0');
    expect(runs.snapshotStubs()?.map((s) => s.firstItemId)).toEqual(['r0_first', 'r1_first']);

    // Reverting turn 1 removes stubT1 while keeping stubT0.
    items = [t0p, r0Last];
    expect(runs.applyConversationCut(items, { turnIndex: 1, keptAnchorTurnItemIds: new Set() })).toBe(false);
    expect(runs.snapshotStubs()?.map((s) => s.firstItemId)).toEqual(['r0_first']);
    expect(reloadWindow).not.toHaveBeenCalled();

    // Reverting turn 0 with keptAnchorTurnItemIds keeping an unshipped older member splits the run
    // and removes its only shipped member (r0_last) -> reports splitEmptied so the window owner recovers.
    items = [t0p];
    expect(runs.applyConversationCut(items, { turnIndex: 0, keptAnchorTurnItemIds: new Set(['t0p', 'r0_first']) })).toBe(true);
    expect(reloadWindow).not.toHaveBeenCalled();

    // Authoritative replacement page omitting a prior run drops it cleanly.
    items = [t0p, r0Last, t1p, r1Last];
    runs.syncRunSpans(items, [stubT0, stubT1], undefined, { authoritative: true });
    expect(runs.snapshotStubs()?.map((s) => s.firstItemId)).toEqual(['r0_first', 'r1_first']);
    items = [t0p, r0Last, t1p];
    runs.syncRunSpans(items, [stubT0], undefined, { authoritative: true });
    expect(runs.snapshotStubs()?.map((s) => s.firstItemId)).toEqual(['r0_first']);

    // Clear (gone path) empties all records.
    runs.clear();
    expect(runs.snapshotStubs()).toEqual([]);
  });

  it('opens a collapsed posts run when a pending prompt names an unshipped edge member', () => {
    const t0p = makeItem({ id: 't0p', threadId: 't-prompted', turnIndex: 0, itemIndex: 0, kind: 'assistant_text', rev: 1 });
    const shipped = makeItem({
      id: 'r0_last',
      threadId: 't-prompted',
      turnIndex: 0,
      itemIndex: 3,
      kind: 'thinking',
      posts: 1,
      rev: 2,
    });
    const post = makeItem({
      id: 't0_post',
      threadId: 't-prompted',
      turnIndex: 0,
      itemIndex: 4,
      kind: 'assistant_text',
      posts: 2,
      rev: 3,
    });
    const items = [t0p, shipped, post];
    const stub = new ActivityRunStub({
      ...collapsedStub(1, 3),
      firstItemId: 'r0_first',
      lastItemId: 'r0_last',
      loadedFirstItemId: 'r0_last',
      loadedLastItemId: 'r0_last',
      firstTurnIndex: 0,
      lastTurnIndex: 0,
    });
    const runs = createThreadActivityRuns({
      openLive: () => true,
      windowRows: () => 30,
      windowVerified: () => true,
      scrollController: () => null,
      items: () => items,
      threadId: () => 't-prompted',
      pageShape: () => ({ inlinePreviews: false, runWindowRows: 30, maxBytes: 160 << 10, collapsedRuns: true, openTailRun: true }),
      mountRunMembers: () => {},
      windowBounds: () => ({
        oldest: { turnIndex: 0, itemIndex: 0, itemId: 't0p' },
        newest: { turnIndex: 0, itemIndex: 4, itemId: 't0_post' },
      }),
      reloadWindow: async () => {},
      reportFetchFailure: () => {},
    });

    runs.syncRunSpans(items, [stub], undefined, { authoritative: true });
    const byId = new Map(items.map((item) => [item.id, item]));
    const runNode = (promptedItemIds: ReadonlySet<string> = new Set()): ActivityRunNode => {
      const grouped = groupActivityRuns(
        items.map((item) => ({ kind: 'leaf' as const, item })),
        {
          identity: runs,
          getItem: (id) => byId.get(id),
          withheld: [],
          windowReachesTail: true,
          promptedItemIds,
        },
      );
      const node = grouped.find((n): n is ActivityRunNode => n.kind === 'activity_run');
      expect(node).toBeDefined();
      return node!;
    };

    // Unprompted posts run starts collapsed.
    expect(runNode().collapsed).toBe(true);
    // Prompt naming the unshipped firstItemId opens the posts run.
    expect(runNode(new Set(['r0_first'])).collapsed).toBe(false);
    // Clearing the prompt returns the posts run to collapsed.
    expect(runNode(new Set()).collapsed).toBe(true);
  });
});
