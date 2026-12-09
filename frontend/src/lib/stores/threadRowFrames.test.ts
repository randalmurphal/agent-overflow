import { describe, expect, it } from 'vitest';
import type { Thread } from '../types/models';
import { resetRegistry } from '../../test/resetRegistry';
import {
  forgetThreadRowFrames,
  noteThreadPatchFrame,
  noteThreadRowFrame,
  threadFramedSince,
  threadReplyRow,
  threadRowFrameMark,
  threadRowFramedSince,
} from './threadRowFrames';

// The sequence is process-wide and only grows, so a mark taken in one test
// is never passed by a frame another test recorded earlier.
function row(id: string, fields: Partial<Thread> = {}): Thread {
  return { id, title: 'reply title', model: 'reply-model', branch: 'reply-branch', ...fields } as Thread;
}

describe('threadReplyRow', () => {
  it('applies the reply when no frame for the thread arrived after the call started', () => {
    noteThreadRowFrame('t-before');
    const mark = threadRowFrameMark();
    noteThreadRowFrame('t-other');
    const reply = row('t-before');
    expect(threadReplyRow(reply, mark, row('t-before', { title: 'held' }))).toBe(reply);
    expect(threadReplyRow(row('t-never'), mark, undefined)).toEqual(row('t-never'));
  });

  it('applies an answer that says a fork is ready over the preparing row a frame set', () => {
    const mark = threadRowFrameMark();
    noteThreadRowFrame('t-fork');
    noteThreadPatchFrame('t-fork', { title: 'patched' });
    const held = row('t-fork', { forkPreparing: true, title: 'patched', model: 'held-model' });
    // The ready frame has not arrived: the answer overtook it.
    expect(threadReplyRow(row('t-fork'), mark, held)).toEqual(row('t-fork', { title: 'patched' }));
    expect(threadReplyRow(row('t-fork', { forkPreparing: false }), mark, held)).toEqual(
      row('t-fork', { forkPreparing: false, title: 'patched' }),
    );
  });

  it('keeps the frame over an answer that is no more ready than the held row', () => {
    const mark = threadRowFrameMark();
    noteThreadRowFrame('t-fork-same');
    const preparing = row('t-fork-same', { forkPreparing: true });
    expect(threadReplyRow(row('t-fork-same', { forkPreparing: true }), mark, preparing)).toBeNull();
    // The ready frame arrived first: it is the newer row.
    expect(threadReplyRow(row('t-fork-same'), mark, row('t-fork-same', { title: 'frame' }))).toBeNull();
    expect(threadReplyRow(row('t-fork-same', { forkPreparing: true }), mark, row('t-fork-same'))).toBeNull();
    expect(threadReplyRow(row('t-fork-same'), mark, undefined)).toBeNull();
  });

  it('keeps the held value of each field a later patch named', () => {
    const mark = threadRowFrameMark();
    noteThreadPatchFrame('t-patch', { title: 'patched' });
    const held = row('t-patch', { title: 'patched', model: 'held-model', branch: 'held-branch' });
    expect(threadReplyRow(row('t-patch'), mark, held)).toEqual(
      row('t-patch', { title: 'patched', model: 'reply-model', branch: 'reply-branch' }),
    );
  });

  it('does not count an activity-only patch', () => {
    const mark = threadRowFrameMark();
    noteThreadPatchFrame('t-activity', {});
    const reply = row('t-activity');
    expect(threadReplyRow(reply, mark, row('t-activity', { title: 'held' }))).toBe(reply);
  });

  it('forgets a deleted thread', () => {
    const mark = threadRowFrameMark();
    noteThreadRowFrame('t-deleted');
    forgetThreadRowFrames('t-deleted');
    const reply = row('t-deleted');
    expect(threadReplyRow(reply, mark, undefined)).toBe(reply);
  });
});

describe('threadFramedSince', () => {
  it('counts a whole-row frame and a patch naming a row field, not an activity-only patch', () => {
    const mark = threadRowFrameMark();
    expect(threadFramedSince('t-framed', mark)).toBe(false);
    noteThreadPatchFrame('t-framed', {});
    expect(threadFramedSince('t-framed', mark)).toBe(false);
    noteThreadPatchFrame('t-framed', { title: 'renamed' });
    expect(threadFramedSince('t-framed', mark)).toBe(true);

    const later = threadRowFrameMark();
    expect(threadFramedSince('t-framed', later)).toBe(false);
    noteThreadRowFrame('t-framed');
    expect(threadFramedSince('t-framed', later)).toBe(true);
  });
});

describe('across a reset', () => {
  it('counts a frame recorded after the reset as newer than a mark taken before it', async () => {
    noteThreadRowFrame('t-reset-a');
    noteThreadRowFrame('t-reset-b');
    const mark = threadRowFrameMark();
    expect(await resetRegistry.reset()).toEqual([]); // as between two tests
    noteThreadRowFrame('t-reset-a');
    expect(threadRowFramedSince('t-reset-a', mark)).toBe(true);
  });
});
