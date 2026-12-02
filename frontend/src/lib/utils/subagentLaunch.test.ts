import { describe, expect, it } from 'vitest';
import {
  NO_LOADED_SUBAGENT_CHILDREN,
  EMPTY_SUBAGENT_LABELS,
  agentScopeRootId,
  claudeResumeCarrierIdentity,
  claudeResumeTranscriptRootId,
  codexSubagentLaunchInfo,
  codexSubagentTaskDescription,
  completionAnswerPreview,
  isPotentialSubagentLaunch,
  subagentDisplayLabels,
  subagentLaunchContextFrom,
  subagentLaunchInfo,
} from './subagentLaunch';
import type { Item } from '../types/models';

function mkItem(overrides: Partial<Item> & { id: string }): Item {
  return {
    rev: 0,
    threadId: 'thread-1',
    turnIndex: 0,
    itemIndex: 0,
    kind: 'tool_call',
    role: 'assistant',
    status: 'running',
    summary: '',
    createdAt: 0,
    updatedAt: 0,
    ...overrides,
  };
}

function meta(values: Record<string, unknown>): string {
  return JSON.stringify(values);
}

const NO_CHILDREN = NO_LOADED_SUBAGENT_CHILDREN;

describe('subagentLaunchInfo — Claude Agent / Task', () => {
  it('reads an awaited Agent launch, naming it from subagent_type', () => {
    const info = subagentLaunchInfo(
      mkItem({
        id: 'agent-1',
        toolName: 'Agent',
        meta: meta({ toolName: 'Agent', input: { subagent_type: 'general-purpose' } }),
      }),
      NO_CHILDREN,
    );

    expect(info).toEqual({
      kind: 'agent',
      provider: 'claude',
      background: false,
      name: 'General Purpose',
      agentType: 'general-purpose',
    });
  });

  it('treats the legacy Task tool name as the same launch', () => {
    const info = subagentLaunchInfo(
      mkItem({ id: 'task-1', toolName: 'Task', meta: meta({ toolName: 'Task' }) }),
      NO_CHILDREN,
    );

    expect(info?.kind).toBe('agent');
    // `Task` resolves through the `Agent` label rules so one launch never
    // renders two ways depending on which tool name the build used.
    expect(info?.name).toBe('Agent');
    expect(info?.agentType).toBeUndefined();
  });

  it('marks an async launch background, and treats a missing flag as awaited', () => {
    // claude-wire.md §E5: `is_background` is optional on the wire, so
    // undefined and false both mean awaited.
    const async = subagentLaunchInfo(
      mkItem({ id: 'agent-bg', toolName: 'Agent', isBackground: true }),
      NO_CHILDREN,
    );
    const awaitedExplicit = subagentLaunchInfo(
      mkItem({ id: 'agent-fg', toolName: 'Agent', isBackground: false }),
      NO_CHILDREN,
    );
    const awaitedAbsent = subagentLaunchInfo(
      mkItem({ id: 'agent-none', toolName: 'Agent' }),
      NO_CHILDREN,
    );

    expect(async?.background).toBe(true);
    expect(awaitedExplicit?.background).toBe(false);
    expect(awaitedAbsent?.background).toBe(false);
  });

  it('prefers payloadMeta input over meta input', () => {
    const info = subagentLaunchInfo(
      mkItem({
        id: 'agent-2',
        toolName: 'Agent',
        payloadMeta: meta({ input: { subagent_type: 'Explore' } }),
        meta: meta({ input: { subagent_type: 'stale' } }),
      }),
      NO_CHILDREN,
    );

    expect(info?.name).toBe('Explore');
  });

  it('is not a launch when the row is a completion rather than a call', () => {
    expect(
      subagentLaunchInfo(
        mkItem({ id: 'complete:agent-1', kind: 'tool_completion', toolName: 'Agent' }),
        NO_CHILDREN,
      ),
    ).toBeNull();
  });
});

describe('subagentLaunchInfo — forked Skill (claude-wire.md §E9)', () => {
  const skill = (overrides: Partial<Item> = {}): Item =>
    mkItem({
      id: 'skill-1',
      toolName: 'Skill',
      summary: 'Skill: code-review',
      meta: meta({ toolName: 'Skill', input: { skill: 'code-review', args: 'medium' } }),
      ...overrides,
    });

  it('detects the fork from an attributed child row', () => {
    // Signal 1 — "did this Skill fork" is answered by the first row
    // attributed to its tool_use, never by a skill-name list.
    const items = [skill(), mkItem({ id: 'child', parentId: 'skill-1', kind: 'assistant_text' })];
    const info = subagentLaunchInfo(items[0], subagentLaunchContextFrom(items));

    expect(info).toEqual({
      kind: 'skill',
      provider: 'claude',
      background: false,
      name: 'code-review',
    });
  });

  it('detects the fork from the parser skillFork stamp with no children loaded', () => {
    // Signal 2 — the completion's `tool_use_result {status:"forked",
    // agentId, commandName}`, merged onto the launch row by triage.
    const info = subagentLaunchInfo(
      skill({
        meta: meta({
          toolName: 'Skill',
          input: { skill: 'code-review' },
          skillFork: { agentId: 'a40feadb631d41a04', commandName: 'code-review' },
        }),
      }),
      NO_CHILDREN,
    );

    expect(info?.kind).toBe('skill');
    expect(info?.name).toBe('code-review');
  });

  it('detects the fork from its own local_agent task before any child row', () => {
    // Claude 2.1.284+ announces the fork with a task_started bound to the
    // Skill call; triage stamps its task on the launch row.
    const info = subagentLaunchInfo(
      skill({
        meta: meta({
          toolName: 'Skill',
          input: { skill: 'code-review' },
          task_id: 'a54d4ffe0c745a254',
          task_type: 'local_agent',
        }),
      }),
      NO_CHILDREN,
    );

    expect(info?.kind).toBe('skill');
    expect(info?.background).toBe(false);
    expect(info?.name).toBe('code-review');
  });

  it('names the fork from skillFork.commandName when the input is unavailable', () => {
    const info = subagentLaunchInfo(
      skill({
        meta: meta({ skillFork: { agentId: 'a1', commandName: 'post-task-review' } }),
      }),
      NO_CHILDREN,
    );

    expect(info?.name).toBe('post-task-review');
  });

  it('detects the fork from the store descendant-count decoration', () => {
    // Signal 3 — the only one available on a history window, which loads
    // no child rows at all.
    const info = subagentLaunchInfo(
      skill({
        meta: meta({
          toolName: 'Skill',
          input: { skill: 'brainstorm' },
          subagentDescendantCount: 12,
        }),
      }),
      NO_CHILDREN,
    );

    expect(info?.kind).toBe('skill');
    expect(info?.name).toBe('brainstorm');
  });

  it('is NOT a launch for an inline skill with none of the three signals', () => {
    // A skill that did not fork gets zero attributed rows and an immediate
    // `Launching skill: <name>` result. It stays an ordinary tool row.
    const items = [skill(), mkItem({ id: 'unrelated', kind: 'assistant_text' })];

    expect(subagentLaunchInfo(items[0], subagentLaunchContextFrom(items))).toBeNull();
    expect(subagentLaunchInfo(skill(), NO_CHILDREN)).toBeNull();
  });

  it('ignores a zero or malformed descendant-count decoration', () => {
    expect(
      subagentLaunchInfo(skill({ meta: meta({ subagentDescendantCount: 0 }) }), NO_CHILDREN),
    ).toBeNull();
    expect(
      subagentLaunchInfo(
        skill({ meta: meta({ subagentDescendantCount: 'lots' }) }),
        NO_CHILDREN,
      ),
    ).toBeNull();
    expect(
      subagentLaunchInfo(skill({ meta: meta({ skillFork: 'forked' }) }), NO_CHILDREN),
    ).toBeNull();
  });
});

describe('subagentLaunchInfo — SendMessage resume carrier (claude-wire.md §E6)', () => {
  it('reads a backgrounded SendMessage bound to a task id as an agent launch', () => {
    const info = subagentLaunchInfo(
      mkItem({
        id: 'toolu_resume',
        toolName: 'SendMessage',
        isBackground: true,
        summary: 'Agent: Frontend transitive suppression fix',
        meta: meta({
          toolName: 'SendMessage',
          task_id: 'a464e54e96a45cd0c',
          resumes_tool_use_id: 'toolu_original',
          description: 'Frontend transitive suppression fix',
        }),
      }),
      NO_CHILDREN,
    );

    expect(info).toEqual({
      kind: 'agent',
      provider: 'claude',
      background: true,
      name: 'Frontend transitive suppression fix',
    });
  });

  it('preserves provider=agy for an Antigravity SendMessage resume carrier', () => {
    const agyItem = mkItem({
      id: 'call_send_2',
      toolName: 'SendMessage',
      isBackground: true,
      summary: 'Agent: Track 2 Implementer',
      meta: meta({
        toolName: 'SendMessage',
        provider: 'agy',
        task_id: 'b3e34c87-e1cf-4024-a90a-ea95dc3ee16d',
        transcript_root_id: 'call_launch_1',
        subagent_type: 'self',
        description: 'Track 2 Implementer',
        subagent_model: 'gemini-4-neon',
        run_effort: 'high',
      }),
    });

    expect(subagentLaunchInfo(agyItem, NO_CHILDREN)).toEqual({
      kind: 'agent',
      provider: 'agy',
      background: true,
      name: 'Self',
      model: 'gemini-4-neon',
      agentType: 'self',
    });
    expect(agentScopeRootId(agyItem)).toBe('call_launch_1');
  });

  it('carries the original agent identity when the triage stamps are present', () => {
    // Parser stamps subagent_type + description off the rebind
    // task_started; triage copies subagent_model and subagent_effort from
    // the original launch row in the keep-running flip. With them present
    // the carrier renders exactly like the original launch: title-cased
    // type as the name, model affix, description beside it.
    const item = mkItem({
      id: 'toolu_resume',
      toolName: 'SendMessage',
      isBackground: true,
      summary: 'Agent: Frontend transitive suppression fix',
      meta: meta({
        task_id: 'a464e54e96a45cd0c',
        resumes_tool_use_id: 'toolu_original',
        description: 'Frontend transitive suppression fix',
        subagent_type: 'general-purpose',
        subagent_model: 'claude-opus-4-7',
        subagent_effort: 'xhigh',
      }),
    });

    expect(subagentLaunchInfo(item, NO_CHILDREN)).toEqual({
      kind: 'agent',
      provider: 'claude',
      background: true,
      name: 'General Purpose',
      model: 'claude-opus-4-7',
      agentType: 'general-purpose',
    });

    expect(claudeResumeCarrierIdentity(item)).toEqual({
      name: 'General Purpose',
      agentType: 'general-purpose',
      model: 'claude-opus-4-7',
      effort: 'xhigh',
      effortAlternatives: [],
      description: 'Frontend transitive suppression fix',
    });
  });

  it('reads the resumed round\'s effort: the launch\'s named one, else the carrier\'s own', () => {
    const carrier = (fields: Record<string, unknown>) => mkItem({
      id: 'toolu_resume',
      toolName: 'SendMessage',
      isBackground: true,
      summary: 'Agent: x',
      meta: meta({ task_id: 'a1', resumes_tool_use_id: 'toolu_original', ...fields }),
    });
    expect(claudeResumeCarrierIdentity(carrier({ subagent_effort: 'max', inherited_effort: 'low' })).effort).toBe('max');
    expect(claudeResumeCarrierIdentity(carrier({ inherited_effort: 'low' })).effort).toBe('low');
    expect(claudeResumeCarrierIdentity(carrier({ subagent_effort: 'higher', inherited_effort: 'low' })).effort).toBe('');
    expect(claudeResumeCarrierIdentity(carrier({})).effort).toBe('');
    // The tiers the carrier's inherited effort may stand for go with it,
    // and not with an effort the launch named.
    const alternatives = ['xhigh'];
    expect(
      claudeResumeCarrierIdentity(carrier({ inherited_effort: 'high', inherited_effort_alternatives: alternatives }))
        .effortAlternatives,
    ).toEqual(['xhigh']);
    expect(
      claudeResumeCarrierIdentity(
        carrier({ subagent_effort: 'low', inherited_effort: 'high', inherited_effort_alternatives: alternatives }),
      ).effortAlternatives,
    ).toEqual([]);
    // The effort the round's request reported wins.
    const reported = claudeResumeCarrierIdentity(
      carrier({ run_effort: 'medium', subagent_effort: 'max', inherited_effort: 'high', inherited_effort_alternatives: alternatives }),
    );
    expect(reported.effort).toBe('medium');
    expect(reported.effortAlternatives).toEqual([]);
  });

  it('suppresses the description line when it already is the name', () => {
    // No subagent_type stamp: the description doubles as the name, so
    // the identity's description is empty and no surface renders the
    // same line twice.
    const identity = claudeResumeCarrierIdentity(
      mkItem({
        id: 'toolu_resume',
        toolName: 'SendMessage',
        isBackground: true,
        meta: meta({ task_id: 'a1', description: 'investigate the leak' }),
      }),
    );
    expect(identity.name).toBe('investigate the leak');
    expect(identity.description).toBe('');
  });

  it('falls back to un-prefixing the rewritten summary when no description was stamped', () => {
    // The reconnect edge: `resumes_tool_use_id` is unknown, so the parser
    // stamps no description, but triage still rewrote the Summary.
    const info = subagentLaunchInfo(
      mkItem({
        id: 'toolu_resume',
        toolName: 'SendMessage',
        isBackground: true,
        summary: 'Agent: investigate the leak',
        meta: meta({ task_id: 'a464e54e96a45cd0c' }),
      }),
      NO_CHILDREN,
    );

    expect(info?.name).toBe('investigate the leak');
  });

  it('is NOT a launch for an ordinary SendMessage, or for one with no task id', () => {
    expect(
      subagentLaunchInfo(
        mkItem({ id: 'send-1', toolName: 'SendMessage', meta: meta({ task_id: 'a1' }) }),
        NO_CHILDREN,
      ),
    ).toBeNull();
    expect(
      subagentLaunchInfo(
        mkItem({ id: 'send-2', toolName: 'SendMessage', isBackground: true }),
        NO_CHILDREN,
      ),
    ).toBeNull();
  });
});

describe('agentScopeRootId', () => {
  // claude-wire.md §E6: only the task LIFECYCLE rebinds onto the carrier.
  // Every round's rows — tool calls, prose, nested launches, background
  // Bash — stay parented to the ORIGINAL launch, so the scope a pane or a
  // hydration call opens must be that launch, never the carrier.
  const carrier = (overrides: Record<string, unknown> = {}): Item =>
    mkItem({
      id: 'toolu_resume_2',
      toolName: 'SendMessage',
      isBackground: true,
      meta: meta({
        task_id: 'a464e54e96a45cd0c',
        resumes_tool_use_id: 'toolu_original',
        transcript_root_id: 'toolu_original',
        subagent_type: 'general-purpose',
        subagent_model: 'claude-opus-4-7',
        ...overrides,
      }),
    });

  it('resolves a resume carrier to the original launch', () => {
    expect(agentScopeRootId(carrier())).toBe('toolu_original');
    expect(claudeResumeTranscriptRootId(carrier())).toBe('toolu_original');
  });

  it('names the ORIGINAL launch for round three, never the previous carrier', () => {
    // The stamp is one hop deep by construction: the backend always
    // writes the original's id, so no surface ever walks a chain.
    const roundThree = carrier({ resumes_tool_use_id: 'toolu_resume_2' });
    expect(agentScopeRootId(roundThree)).toBe('toolu_original');
  });

  it('is the row itself for every other launch, and for an unstamped carrier', () => {
    const launch = mkItem({
      id: 'agent-1',
      toolName: 'Agent',
      meta: meta({ toolName: 'Agent', input: { subagent_type: 'Explore' } }),
    });
    expect(agentScopeRootId(launch)).toBe('agent-1');
    expect(claudeResumeTranscriptRootId(launch)).toBe('');

    // A carrier whose ack has not landed yet carries no stamp: it scopes
    // to itself rather than to nothing.
    const unstamped = mkItem({
      id: 'toolu_resume_2',
      toolName: 'SendMessage',
      isBackground: true,
      meta: meta({ task_id: 'a1' }),
    });
    expect(agentScopeRootId(unstamped)).toBe('toolu_resume_2');

    // A self-referential stamp is refused rather than trusted.
    expect(agentScopeRootId(carrier({ transcript_root_id: 'toolu_resume_2' }))).toBe(
      'toolu_resume_2',
    );

    // An ordinary SendMessage is not a carrier at all, whatever it carries.
    const ordinary = mkItem({
      id: 'send-1',
      toolName: 'SendMessage',
      meta: meta({ transcript_root_id: 'toolu_original' }),
    });
    expect(agentScopeRootId(ordinary)).toBe('send-1');
  });
});

describe('subagentLaunchInfo — Codex spawn_agent', () => {
  it('reads a spawn row as an always-background agent launch', () => {
    const info = subagentLaunchInfo(
      mkItem({
        id: 'spawn-1',
        toolName: 'collab_agent',
        meta: meta({
          toolName: 'collab_agent',
          input: {
            tool: 'spawn_agent',
            newAgentNickname: 'Chandrasekhar',
            newAgentRole: 'reviewer',
          },
        }),
      }),
      NO_CHILDREN,
    );

    expect(info).toEqual({
      kind: 'agent',
      provider: 'codex',
      background: true,
      name: 'Chandrasekhar [reviewer]',
      agentType: 'reviewer',
    });
  });

  it('is NOT a launch for a non-spawn collab tool', () => {
    expect(
      subagentLaunchInfo(
        mkItem({
          id: 'collab-1',
          toolName: 'collab_agent',
          meta: meta({ toolName: 'collab_agent', input: { tool: 'send_input' } }),
        }),
        NO_CHILDREN,
      ),
    ).toBeNull();
  });

  it('brackets the V2 task name after the nickname and carries the effective profile', () => {
    const v2 = (input: Record<string, unknown>) =>
      mkItem({
        id: 'spawn-v2',
        toolName: 'collab_agent',
        meta: meta({
          toolName: 'collab_agent',
          input: { tool: 'spawn_agent', activityKind: 'started', taskName: '/root/migration_bridge', receiverThreadIds: ['child'], ...input },
        }),
      });

    // Before the child's identity lands, the task name is the label.
    const spawnOnly = codexSubagentLaunchInfo(v2({}));
    expect(spawnOnly.agentLabel).toBe('migration_bridge');
    expect(spawnOnly.taskLabel).toBe('migration_bridge');
    expect(spawnOnly.title).toBe('Spawned migration_bridge');
    expect(spawnOnly.modelAffix).toBe('default');
    expect(codexSubagentTaskDescription(spawnOnly)).toBe('');

    const identified = v2({ newAgentNickname: 'Heisenberg', newAgentRole: 'default', model: 'gpt-5.6-sol', reasoningEffort: 'high' });
    const info = codexSubagentLaunchInfo(identified);
    expect(info.agentLabel).toBe('Heisenberg [migration_bridge]');
    expect(info.title).toBe('Spawned Heisenberg [migration_bridge]');
    // The effort reads as the effort picker labels it.
    expect(info.modelAffix).toBe('default · GPT 5.6 Sol · High');
    expect(codexSubagentTaskDescription(info)).toBe('');
    expect(subagentLaunchInfo(identified, NO_CHILDREN)).toEqual({
      kind: 'agent',
      provider: 'codex',
      background: true,
      name: 'Heisenberg [migration_bridge]',
      model: 'gpt-5.6-sol',
      reasoningEffort: 'high',
      agentType: 'default',
    });
  });
});

describe('subagentLaunchInfo — Codex built-in review', () => {
  it('reads the synthetic review launch as an awaited agent with its effective model', () => {
    const info = subagentLaunchInfo(
      mkItem({
        id: 'review-1',
        toolName: 'codex_review',
        meta: meta({
          toolName: 'codex_review',
          input: {
            tool: 'review',
            model: 'gpt-5.6-codex',
            newAgentNickname: 'Code review',
            newAgentRole: 'review',
          },
        }),
      }),
      NO_CHILDREN,
    );

    expect(info).toEqual({
      kind: 'agent',
      provider: 'codex',
      background: false,
      name: 'Code review',
      model: 'gpt-5.6-codex',
      agentType: 'review',
    });
  });
});

describe('subagentLaunchContextFrom', () => {
  it('answers hasChildren from any row that names the id as parent', () => {
    const ctx = subagentLaunchContextFrom([
      mkItem({ id: 'a' }),
      mkItem({ id: 'b', parentId: 'a' }),
    ]);

    expect(ctx.hasChildren('a')).toBe(true);
    expect(ctx.hasChildren('b')).toBe(false);
  });

  it('is consulted only for Skill rows, so an Agent-only window builds no index', () => {
    // The index build is what costs; the predicate must not trigger it for
    // any row whose kind it can settle from the tool name alone.
    let reads = 0;
    const ctx = {
      hasChildren(): boolean {
        reads += 1;
        return false;
      },
    };

    subagentLaunchInfo(mkItem({ id: 'agent', toolName: 'Agent' }), ctx);
    subagentLaunchInfo(mkItem({ id: 'bash', toolName: 'Bash' }), ctx);
    subagentLaunchInfo(mkItem({ id: 'send', toolName: 'SendMessage' }), ctx);
    expect(reads).toBe(0);

    subagentLaunchInfo(mkItem({ id: 'skill', toolName: 'Skill' }), ctx);
    expect(reads).toBe(1);
  });
});

describe('isPotentialSubagentLaunch', () => {
  it('is a superset of the real predicate — every launch tool name passes', () => {
    for (const toolName of ['Agent', 'Task', 'Skill', 'SendMessage', 'collab_agent', 'codex_review']) {
      expect(isPotentialSubagentLaunch(mkItem({ id: toolName, toolName }))).toBe(true);
    }
    // Superset: an inline skill is not a launch, but must still trip the
    // grouping pass's fast path so the real predicate gets to run.
    expect(
      subagentLaunchInfo(mkItem({ id: 'skill', toolName: 'Skill' }), NO_CHILDREN),
    ).toBeNull();
  });

  it('rejects ordinary tools and non-tool rows', () => {
    expect(isPotentialSubagentLaunch(mkItem({ id: 'bash', toolName: 'Bash' }))).toBe(false);
    expect(
      isPotentialSubagentLaunch(
        mkItem({ id: 'text', kind: 'assistant_text', toolName: 'Agent' }),
      ),
    ).toBe(false);
  });
});

describe('completionAnswerPreview', () => {
  const codexSpawn = mkItem({
    id: 'spawn-1',
    toolName: 'collab_agent',
    meta: meta({ toolName: 'collab_agent', input: { tool: 'spawn_agent', newAgentNickname: 'Reviewer' } }),
  });
  const claudeAgent = mkItem({
    id: 'agent-1',
    toolName: 'Agent',
    isBackground: true,
    meta: meta({ toolName: 'Agent', input: { subagent_type: 'Explore' } }),
  });

  it('is the Codex completion payload preview, trimmed', () => {
    const completion = mkItem({
      id: 'complete:spawn-1:turn:A',
      kind: 'tool_completion',
      completionOf: 'spawn-1',
      payloadMeta: meta({ preview: '  Reviewer verdict.  ' }),
    });
    expect(completionAnswerPreview(codexSpawn, completion)).toBe('Reviewer verdict.');
  });

  it('is the Claude report preview once the output file is the payload', () => {
    const completion = mkItem({
      id: 'complete:agent-1',
      kind: 'tool_completion',
      completionOf: 'agent-1',
      meta: meta({ notification_output_loaded: true }),
      payloadMeta: meta({ preview: 'Reviewed 3 files.' }),
    });
    expect(completionAnswerPreview(claudeAgent, completion)).toBe('Reviewed 3 files.');
  });

  it('never shows a Claude sibling payload that is not the report', () => {
    const completion = mkItem({
      id: 'complete:agent-1',
      kind: 'tool_completion',
      completionOf: 'agent-1',
      meta: meta({ notification_output_loaded: false }),
      payloadMeta: meta({ preview: 'Async agent launched.' }),
    });
    expect(completionAnswerPreview(claudeAgent, completion)).toBe('');
    expect(completionAnswerPreview(claudeAgent, { ...completion, meta: '' })).toBe('');
  });

  it('identifies Antigravity Agent launches via meta.provider or threadProvider and shows their completion preview', () => {
    const agyStamped = mkItem({
      id: 'agy-agent-1',
      toolName: 'Agent',
      meta: meta({ provider: 'agy', input: { subagent_type: 'research', description: 'Check bindings' } }),
    });
    const agyUnstamped = mkItem({
      id: 'agy-agent-2',
      toolName: 'Agent',
      meta: meta({ input: { subagent_type: 'research' } }),
    });
    const completion = mkItem({
      id: 'complete:agy-agent-1',
      kind: 'tool_completion',
      completionOf: 'agy-agent-1',
      payloadMeta: meta({ preview: '  Bindings verified.  ' }),
    });

    expect(subagentLaunchInfo(agyStamped, NO_CHILDREN)?.provider).toBe('agy');
    expect(subagentLaunchInfo(agyUnstamped, { hasChildren: () => false, threadProvider: 'agy' })?.provider).toBe('agy');
    expect(completionAnswerPreview(agyStamped, completion)).toBe('Bindings verified.');
    expect(completionAnswerPreview(agyUnstamped, completion, 'agy')).toBe('Bindings verified.');
  });

  it('is empty without a launch, a completion, or a preview', () => {
    const bare = mkItem({ id: 'complete:spawn-1', kind: 'tool_completion', completionOf: 'spawn-1' });
    expect(completionAnswerPreview(codexSpawn, bare)).toBe('');
    expect(completionAnswerPreview(null, bare)).toBe('');
    expect(completionAnswerPreview(codexSpawn, null)).toBe('');
  });
});

describe('subagentDisplayLabels', () => {
  it('collects labels from actual launches and ignores non-launch tools carrying task_id', () => {
    const agyLaunch = mkItem({
      id: 'launch-1',
      toolName: 'Agent',
      meta: meta({
        provider: 'agy',
        task_id: 'child-1',
        input: { description: 'Track 2 Implementer', subagent_type: 'self' },
      }),
    });
    const nonLaunchWithTaskId = mkItem({
      id: 'bash-1',
      toolName: 'Bash',
      meta: meta({
        task_id: 'child-2',
        description: 'Should not be treated as subagent',
      }),
    });
    const resumeCarrier = mkItem({
      id: 'send-2',
      toolName: 'SendMessage',
      isBackground: true,
      meta: meta({
        provider: 'agy',
        task_id: 'child-3',
        transcript_root_id: 'launch-old',
        description: 'Resumed Auditor',
        subagent_type: 'research',
      }),
    });
    const labels = subagentDisplayLabels([agyLaunch, nonLaunchWithTaskId, resumeCarrier], 'agy');
    expect(labels.get('child-1')).toBe('Track 2 Implementer');
    expect(labels.has('child-2')).toBe(false);
    expect(labels.get('child-3')).toBe('Resumed Auditor');
  });

  it('returns the shared empty map when no launches have labels', () => {
    const plain = mkItem({ id: 'msg-1', kind: 'assistant_text', toolName: undefined });
    expect(subagentDisplayLabels([], 'claude')).toBe(EMPTY_SUBAGENT_LABELS);
    expect(subagentDisplayLabels([plain], 'agy')).toBe(EMPTY_SUBAGENT_LABELS);
  });

  it('preserves Codex nickname and path label rules', () => {
    const codexLaunch = mkItem({
      id: 'spawn-1',
      toolName: 'collab_agent',
      meta: meta({
        input: {
          tool: 'spawn_agent',
          activityKind: 'subagent',
          receiverThreadIds: ['codex-child-1'],
          newAgentNickname: 'Heisenberg',
          taskName: 'migration_bridge',
        },
      }),
    });
    const labels = subagentDisplayLabels([codexLaunch], 'codex');
    expect(labels.get('codex-child-1')).toBe('Heisenberg [migration_bridge]');
  });
});
