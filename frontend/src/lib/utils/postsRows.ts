// Posts turns: the client's reading of a row's `posts` (`items.posts`).
//
// 0 (or absent) is an ordinary row, 1 a top-level row of a posts turn, 2 a
// post. In a posts turn only a post is the thread's output; the model's
// other prose and the images it generates fold into the turn's activity
// run. The store's twin is internal/store/posts_rows.go (outputRowSQL,
// IsOutputRow, postsScanSQL); the shared activity-run vectors hold both
// sides to each other. Every client reader of the rule imports it from
// here.

import type { Item } from '../types/models';
import { parseJsonObject } from './parseJsonObject';

/** `posts` of a row of a posts turn that is not a post. */
const POSTS_TURN = 1;
/** `posts` of a post. */
const POSTS_POST = 2;

/** The row belongs to a posts turn: a post or any other of its rows. */
export function inPostsTurn(item: Pick<Item, 'posts'>): boolean {
  return (item.posts ?? 0) !== 0;
}

/** A post: an assistant_text row a posts turn published. */
export function isPostRow(item: Item): boolean {
  return item.kind === 'assistant_text' && item.posts === POSTS_POST;
}

/**
 * The assistant's answer: an assistant_text row that is not a posts turn's
 * folded row, nor a post Claude discarded. Every ordinary assistant_text row
 * is one. `discarded` is the window's live set (utils/discardedItems.ts),
 * which covers a post until it is served marked.
 */
export function isOutputRow(item: Item, discarded: ReadonlySet<string>): boolean {
  if (item.kind !== 'assistant_text' || item.posts === POSTS_TURN) return false;
  return item.posts !== POSTS_POST || (!item.discardedBy && !discarded.has(item.id));
}

/** What a posts-turn row's meta says about its place in the run. */
export interface PostsMetaFacts {
  /** A `questions` array: an async question card. */
  readonly questionCard: boolean;
  /**
   * A `generatedImage` object whose `error` is a non-empty string: a
   * generated image the app could not import
   * (internal/triage/codex_generated_image.go).
   */
  readonly failedImage: boolean;
}

const NO_FACTS: PostsMetaFacts = Object.freeze({ questionCard: false, failedImage: false });

function isObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

/**
 * The meta facts of a posts-turn row (`posts` 1). Any other row reads none
 * without parsing its meta, and so does malformed meta.
 */
export function postsMetaFacts(item: Pick<Item, 'posts' | 'meta'>): PostsMetaFacts {
  if (item.posts !== POSTS_TURN || !item.meta) return NO_FACTS;
  const meta = parseJsonObject(item.meta);
  if (meta === null) return NO_FACTS;
  const image = meta.generatedImage;
  return {
    questionCard: Array.isArray(meta.questions),
    failedImage: isObject(image) && typeof image.error === 'string' && image.error !== '',
  };
}

/**
 * Model output of a posts turn that joins its activity run: prose and
 * generated images (both assistant_text) that are not posts. An async
 * question card stays outside the run, as it does in any turn, and so does
 * a generated image that failed to import: the reason stays in view.
 */
export function isPostsFoldedMember(item: Item): boolean {
  if (item.kind !== 'assistant_text' || item.posts !== POSTS_TURN) return false;
  const facts = postsMetaFacts(item);
  return !facts.questionCard && !facts.failedImage;
}
