// Shared fixture for the posts-turn specs (posts-run.spec.ts,
// compact-posts-run.spec.ts). A posts turn's rows carry `posts` 1 and its
// posts `posts` 2 (items.posts); nothing in a running app writes either
// yet, so the thread is seeded with them (HarnessSeedItem.posts), and its
// images are stored as real attachments of the thread
// (HarnessSeedItem.images).
import type { Page } from '@playwright/test';
import { PNG_BASE64 } from './attachment-fixture.js';
import type { SeedResult } from './fixtures.js';
import type { HarnessApp } from '../src/harness-app.js';
import { methodIdByName } from './offhost-helpers.js';

const POSTS = { posts: 1 };
const POST = { posts: 2 };

/** The seeded tool row of the posts turn, which a prompt can name. */
export const POSTS_TOOL_ID = 'posts-tool';
/** The image the posts turn generated, folded into its run. */
export const POSTS_IMAGE = 'card.png';
/** The image an ordinary turn generated, always on screen. */
export const PLAIN_IMAGE = 'plain.png';
export const FOLDED_PROSE = 'Folded narration while drawing.';
export const FIRST_POST = 'First post: the card is ready.';
export const SECOND_POST = 'Second post: one more detail.';
export const FINAL_POST = 'Final post: that is everything.';
export const ORDINARY_ANSWER = 'Ordinary answer.';

export interface PostsThread {
  threadId: string;
  /** The attachment id of each seeded image, by filename. */
  attachmentIds: Map<string, string>;
}

/**
 * One thread of two turns. The ordinary turn: a generated image, a tool
 * call, and the answer. The posts turn: a tool call, folded prose, a
 * generated image and thinking (one run), then a post, an async question
 * card, an error, and two more posts.
 */
export async function seedPostsThread(harness: HarnessApp, project: string, title: string): Promise<PostsThread> {
  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [{
      name: project,
      repo: { commits: [{ message: 'init', files: { 'README.md': '# fixture\n' } }] },
      threads: [{
        title,
        provider: 'claude',
        turns: [
          {
            userText: 'Show me the plain picture.',
            items: [
              {
                kind: 'assistant_text', summary: '',
                meta: { generatedImage: { sourceItemId: 'plain-source', provider: 'codex' } },
                images: [{ filename: PLAIN_IMAGE, data: PNG_BASE64 }],
              },
              { kind: 'tool_call', toolName: 'Bash', summary: 'ls' },
              { kind: 'assistant_text', summary: ORDINARY_ANSWER },
            ],
          },
          {
            userText: 'Draw the card and post it.',
            items: [
              { id: POSTS_TOOL_ID, kind: 'tool_call', toolName: 'Bash', summary: 'render card', ...POSTS },
              { kind: 'assistant_text', summary: FOLDED_PROSE, ...POSTS },
              {
                kind: 'assistant_text', summary: '', ...POSTS,
                meta: { generatedImage: { sourceItemId: POSTS_TOOL_ID, provider: 'codex' } },
                images: [{ filename: POSTS_IMAGE, data: PNG_BASE64 }],
              },
              { kind: 'thinking', summary: 'Weighing the colours.', ...POSTS },
              { kind: 'assistant_text', summary: FIRST_POST, ...POST },
              {
                kind: 'assistant_text', summary: 'Which colour?', ...POSTS,
                meta: { questions: [{ title: 'Which colour?', options: ['Red', 'Blue'] }] },
              },
              { kind: 'error', summary: 'The printer is offline.', ...POSTS },
              { kind: 'assistant_text', summary: SECOND_POST, ...POST },
              { kind: 'assistant_text', summary: FINAL_POST, ...POST },
            ],
          },
        ],
      }],
    }],
  });
  const threadId = seed.projects[0].threadIds[0];
  const items = await harness.items<{ meta?: string }>(threadId, false);
  const attachmentIds = new Map<string, string>();
  for (const item of items) {
    const attachments = (JSON.parse(item.meta || '{}') as { attachments?: { id: string; filename: string }[] }).attachments;
    for (const attachment of attachments ?? []) attachmentIds.set(attachment.filename, attachment.id);
  }
  if (attachmentIds.size !== 2) throw new Error(`seeded images: ${JSON.stringify([...attachmentIds])}`);
  return { threadId, attachmentIds };
}

/**
 * The attachment ids the page asked `GetAttachmentThumbnail` for, in the
 * order its frames were sent. Install before the page opens its socket.
 */
export function recordThumbnailRequests(page: Page): string[] {
  const method = methodIdByName('GetAttachmentThumbnail');
  const requested: string[] = [];
  page.on('websocket', (ws) => {
    ws.on('framesent', (frame) => {
      const text = String(frame.payload);
      if (!text.startsWith('{')) return;
      const parsed = JSON.parse(text) as { type?: string; methodId?: number; params?: unknown[] };
      if (parsed.type === 'rpc' && parsed.methodId === method) requested.push(String(parsed.params?.[1]));
    });
  });
  return requested;
}
