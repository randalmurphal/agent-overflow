// The item ids a thread's pending prompts name: each prompt's tool use and
// the launch of the subagent that asked. A posts run opens while one names
// a member, so the set must follow arrivals and answers, and keep its
// identity when nothing it names changed.
import { describe, expect, it } from 'vitest';
import { createThreadPendingInteractiveState } from './threadPendingInteractiveState.svelte';
import type { ApprovalRequest, UserInputRequest } from '../types/events';

const approval = (requestId: string, fields: Partial<ApprovalRequest>): ApprovalRequest => ({
  requestId, threadId: 't', toolName: 'Bash', description: '', input: {}, title: '', ...fields,
});
const question = (requestId: string, fields: Partial<UserInputRequest>): UserInputRequest => ({
  requestId, threadId: 't', toolName: 'AskUserQuestion', title: '', questions: [], ...fields,
});

describe('promptedItemIds', () => {
  it('names each prompt’s tool use and asking agent, and drops an answered one', () => {
    const cleanup = $effect.root(() => {
      const state = createThreadPendingInteractiveState();
      expect([...state.promptedItemIds]).toEqual([]);
      state.addApproval(approval('r1', { toolUseId: 'tool-1', parentToolUseId: 'agent-1' }));
      state.addUserInput(question('q1', { toolUseId: 'ask-1' }));
      state.addApproval(approval('r2', {}));
      expect(new Set(state.promptedItemIds)).toEqual(new Set(['tool-1', 'agent-1', 'ask-1']));
      const held = state.promptedItemIds;
      expect(state.promptedItemIds).toBe(held);
      state.removeApproval('r1');
      expect([...state.promptedItemIds]).toEqual(['ask-1']);
      state.clear();
      expect([...state.promptedItemIds]).toEqual([]);
    });
    cleanup();
  });
});
