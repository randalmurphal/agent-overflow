import { describe, expect, it } from 'vitest';
import { makeItem } from '../../test/helpers/chat';
import {
  inPostsTurn,
  isOutputRow,
  isPostRow,
  isPostsFoldedMember,
  postsMetaFacts,
} from './postsRows';
import { isActivityRunMemberRow } from './activityRunSpans';
import { itemTimelineStructureChanged } from './timelineStructure';
import type { Item } from '../types/models';

const NONE: ReadonlySet<string> = new Set();

const row = (kind: string, posts: number | undefined, meta: unknown = {}): Item =>
  makeItem({ id: 'r', kind, posts, meta: typeof meta === 'string' ? meta : JSON.stringify(meta) });

const prose = (posts: number | undefined, meta: unknown = {}) => row('assistant_text', posts, meta);

describe('the posts reading of a row', () => {
  it('reads an ordinary row as ordinary, whatever its meta says', () => {
    for (const posts of [undefined, 0]) {
      for (const meta of ['', '{', { posts: true }, { posts: true, post: { id: 'p' } }]) {
        expect(inPostsTurn(prose(posts, meta))).toBe(false);
        expect(isOutputRow(prose(posts, meta), NONE)).toBe(true);
        expect(isPostRow(prose(posts, meta))).toBe(false);
        expect(isPostsFoldedMember(prose(posts, meta))).toBe(false);
      }
    }
  });

  it('folds a posts turn’s prose and generated image into the run', () => {
    const image = prose(1, { generatedImage: { sourceItemId: 't1' }, attachments: [{ id: 'img' }] });
    for (const item of [prose(1), prose(1, ''), image]) {
      expect(inPostsTurn(item)).toBe(true);
      expect(isOutputRow(item, NONE)).toBe(false);
      expect(isPostRow(item)).toBe(false);
      expect(isPostsFoldedMember(item)).toBe(true);
      expect(isActivityRunMemberRow(item)).toBe(true);
    }
  });

  it('keeps a post as the output, whatever its meta says', () => {
    for (const meta of [{}, { questions: [{ id: 'q' }] }, { generatedImage: { error: 'missing' } }]) {
      const post = prose(2, meta);
      expect(inPostsTurn(post)).toBe(true);
      expect(isOutputRow(post, NONE)).toBe(true);
      expect(isPostRow(post)).toBe(true);
      expect(isPostsFoldedMember(post)).toBe(false);
      expect(isActivityRunMemberRow(post)).toBe(false);
    }
  });

  it('leaves a discarded post out of the output, marked by the server or by the window', () => {
    const post = prose(2);
    expect(isOutputRow({ ...post, discardedBy: 'record' }, NONE)).toBe(false);
    expect(isOutputRow(post, new Set([post.id]))).toBe(false);
    expect(isPostRow({ ...post, discardedBy: 'record' })).toBe(true);
    // An ordinary answer is the answer until another follows it.
    expect(isOutputRow({ ...prose(0), discardedBy: 'record' }, new Set([post.id]))).toBe(true);
  });

  it('keeps a question card outside the run and out of the output', () => {
    const card = prose(1, { questions: [{ id: 'q' }] });
    expect(postsMetaFacts(card).questionCard).toBe(true);
    expect(isPostsFoldedMember(card)).toBe(false);
    expect(isActivityRunMemberRow(card)).toBe(false);
    expect(isOutputRow(card, NONE)).toBe(false);
    expect(postsMetaFacts(prose(1, { questions: {} })).questionCard).toBe(false);
  });

  it('folds only assistant_text: a posts turn’s error is not a member', () => {
    expect(isPostsFoldedMember(row('error', 1))).toBe(false);
    expect(isActivityRunMemberRow(row('error', 1))).toBe(false);
    expect(isOutputRow(row('error', 1), NONE)).toBe(false);
    expect(inPostsTurn(row('error', 1))).toBe(true);
  });

  // The shape both importers write when the import fails
  // (internal/triage/codex_generated_image.go): the reason, no attachments.
  it('keeps a failed image import outside the run and out of the output', () => {
    const failed = prose(1, { generatedImage: { sourceItemId: 't1', error: 'the image file is missing' } });
    expect(postsMetaFacts(failed).failedImage).toBe(true);
    expect(isPostsFoldedMember(failed)).toBe(false);
    expect(isActivityRunMemberRow(failed)).toBe(false);
    expect(isOutputRow(failed, NONE)).toBe(false);
    // Only a non-empty string is a failure, read as written (no trim).
    for (const error of ['', 3, null, { reason: 'x' }]) {
      const image = prose(1, { generatedImage: { sourceItemId: 't1', error } });
      expect(postsMetaFacts(image).failedImage).toBe(false);
      expect(isPostsFoldedMember(image)).toBe(true);
    }
    expect(postsMetaFacts(prose(1, { generatedImage: { error: ' ' } })).failedImage).toBe(true);
    expect(postsMetaFacts(prose(1, { generatedImage: ['error'] })).failedImage).toBe(false);
  });

  it('reads meta facts only on a posts-turn row', () => {
    const meta = { questions: [], generatedImage: { error: 'missing' } };
    for (const posts of [undefined, 0, 2]) {
      expect(postsMetaFacts(prose(posts, meta))).toEqual({ questionCard: false, failedImage: false });
    }
    expect(postsMetaFacts(prose(1, meta))).toEqual({ questionCard: true, failedImage: true });
  });
});

describe('the posts reading is timeline structure', () => {
  const at = (kind: string, posts: number | undefined, meta: unknown = {}) => ({ ...row(kind, posts, meta), id: 'same' });

  it('regroups when a row’s posts, question card or import failure changes', () => {
    const cases: [Item, Item][] = [
      [at('assistant_text', undefined), at('assistant_text', 1)],
      [at('assistant_text', 1), at('assistant_text', 2)],
      [at('assistant_text', 1), at('assistant_text', 1, { questions: [] })],
      // A retried import replaces the failure with the attachment in place.
      [
        at('assistant_text', 1, { generatedImage: { sourceItemId: 't1', error: 'missing' } }),
        at('assistant_text', 1, { generatedImage: { sourceItemId: 't1' }, attachments: [{ id: 'img' }] }),
      ],
      // A tool row's posts is the run's mode.
      [at('tool_call', 0), at('tool_call', 1)],
    ];
    for (const [before, after] of cases) {
      expect(itemTimelineStructureChanged(before, after)).toBe(true);
      expect(itemTimelineStructureChanged(after, before)).toBe(true);
    }
  });

  it('does not regroup on any other change', () => {
    expect(itemTimelineStructureChanged(at('assistant_text', undefined), at('assistant_text', 0))).toBe(false);
    expect(itemTimelineStructureChanged(
      at('assistant_text', 1, { generatedImage: { prompt: 'a' } }),
      at('assistant_text', 1, { generatedImage: { prompt: 'b' } }),
    )).toBe(false);
    expect(itemTimelineStructureChanged(
      at('assistant_text', 0, { questions: [] }),
      at('assistant_text', 0, { questions: [], other: 1 }),
    )).toBe(false);
  });
});
