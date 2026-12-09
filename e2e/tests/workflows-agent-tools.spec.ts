// The workflow tools (docs/specs/agent-workflow-tools.md, D77) driven by mock
// provider sessions that make REAL MCP calls against the app's
// `ao-workflow-tools` server: an interactive Claude or Codex thread starts
// runs and hears each rest once (from the wait that returned it, or from the
// wake when the wait ended first), and a workflow phase on either provider
// works inside the grants its definition declared. Everything past the mock's
// HTTP call is production code: session registration, the capability URL,
// tool scoping, and the bound workflow methods.
//
// No mock speaks claude-tui, so the claude-tui leg is proven at the argv level
// and at the app level through the real threadmcp transport, and the only
// unproven step is the real Claude TUI binary reading --mcp-config and
// --allowedTools, which the manual provider smoke covers.

import { test, expect } from './fixtures.js';
import { awaitTurnCompleted, setScenario, threadToolsScenario, type ProviderName } from './thread-tools-helpers.js';
import {
  ALL_WORKFLOW_TOOLS,
  captureRunFromThread,
  START_RUN_PATTERN,
  WORKFLOW_TOOLS_SERVER,
  answerPhasesDone,
  awaitWorkflowAnswer,
  doneFlowYaml,
  finishMigration,
  inputsNaming,
  migratorTurns,
  MODELS,
  otherProvider,
  seedToolsProject,
  sendMigration,
  setPhaseScenario,
  threadScenario,
  type Migration,
  type MockInput,
  type StartAnswer,
} from './workflows-agent-tools-helpers.js';
import { start, waitForWorkflowState, type WorkflowDetail } from './workflows-helpers.js';

const PROVIDERS: ProviderName[] = ['claude', 'codex'];

for (const provider of PROVIDERS) {
  test(`${provider}: an interactive thread hears each run's rest once, from the wait or from a wake`, async ({
    harness,
    page,
  }) => {
    const phaseProvider = otherProvider(provider);
    const project = await seedToolsProject(
      harness,
      `workflow-tools-${provider}`,
      [
        { name: 'importer', yaml: doneFlowYaml('importer', phaseProvider) },
        { name: 'migrator', yaml: doneFlowYaml('migrator', phaseProvider) },
      ],
      { title: 'Workflow driver', provider },
    );

    // Turn 1 lists the tools, starts `importer` and waits for its rest,
    // then reads its outputs: the call is the delivery, so no wake follows.
    // Turns 2 and 3 are the migrator's: its wait ends first, and its rest
    // wakes the thread exactly once.
    const W = WORKFLOW_TOOLS_SERVER;
    await answerPhasesDone(harness, phaseProvider);
    await setScenario(
      harness,
      project.path,
      threadToolsScenario({
        name: threadScenario(provider),
        provider,
        echoUserMessage: true,
        turns: [
          {
            steps: [
              { list: { server: W } },
              {
                call: {
                  server: W,
                  tool: 'run_start',
                  args: { workflow_id: 'importer', goal: 'Ship the importer', seeds: { goal: 'Ship the importer' }, wait_seconds: 120 },
                  timeoutMs: 150_000,
                },
              },
              { capture: { var: 'RUN', from: '${MCP_RESULT}', pattern: START_RUN_PATTERN } },
              { call: { server: W, tool: 'run_output', args: { run_id: '${RUN}' } } },
            ],
            text: 'The importer ran to completion while I waited.',
          },
          ...migratorTurns(),
        ],
        afterTurns: 'repeatLast',
      }),
    );
    // A wake for the importer's rest names its workflow (wake/compose.go
    // headline). Armed before the first send, since the run id is known only
    // once the wait answers.
    const importerWake = harness.watchEvents<MockInput>(
      'harness:mock',
      (event) =>
        event.scenario === threadScenario(provider) &&
        event.report.kind === 'user_input' &&
        (event.report.input ?? '').includes('(workflow "importer")'),
    );
    await harness.send(project.threadId, 'Run the importer workflow and tell me how it went.');
    const listing = await harness.awaitMcpTools({ server: W, cwd: project.path, timeoutMs: 60_000 });
    expect(listing.isError, listing.error).toBe(false);
    const restedAnswer = await awaitWorkflowAnswer<StartAnswer>(harness, 'run_start', { cwd: project.path, timeoutMs: 180_000 });
    expect(restedAnswer.isError, restedAnswer.text).toBe(false);
    const restedOutput = await awaitWorkflowAnswer(harness, 'run_output', { cwd: project.path });
    expect(restedOutput.isError, restedOutput.text).toBe(false);
    await awaitTurnCompleted(harness, project.threadId);
    // The barrier is the whole migrator flow: a wake for the importer's
    // rest would reach the thread with the next message, during its turn,
    // or beside the migrator's own wake.
    let migration!: Migration;
    await importerWake.expectNoneThrough(async () => {
      await sendMigration(harness, provider, project);
      migration = await finishMigration(harness, provider, project);
    }, 'the importer rest the wait returned also woke the thread');

    // An interactive thread in a project holds every tool, and its guide
    // is the one the server built for it.
    expect(listing.tools).toEqual(ALL_WORKFLOW_TOOLS);
    expect(listing.instructions).toContain('`run_start`');

    // D17: each run is bound to the thread that started it. The importer's
    // wait saw it rest; that answer is the delivery.
    const rested = restedAnswer.value!;
    expect(rested.start).toMatchObject({ workflowId: 'importer', workflowScope: 'project', boundThreadId: project.threadId });
    expect(rested.start.skipped ?? false).toBe(false);
    expect(rested.outcome).toBe('resting');
    expect(rested.run).toMatchObject({ itemId: rested.start.itemId, state: 'done', resting: true });
    expect(rested.notify).toBeUndefined();
    expect(restedOutput.value).toMatchObject({ itemId: rested.start.itemId, outputs: { verdict: true }, artifacts: [] });

    // The migrator's wait ended first: the answer says the rest will arrive
    // as a message, and it did, exactly once.
    const backgrounded = migration.backgrounded;
    expect(backgrounded.start).toMatchObject({ workflowId: 'migrator', boundThreadId: project.threadId });
    expect(backgrounded.outcome).toBe('backgrounded');
    expect(backgrounded.run).toMatchObject({ itemId: backgrounded.start.itemId, resting: false });
    expect(backgrounded.notify?.armed).toBe(true);
    expect(migration.output).toMatchObject({ itemId: backgrounded.start.itemId, outputs: { verdict: true } });
    await waitForWorkflowState(harness, backgrounded.start.itemId, 'done');
    expect(inputsNaming(harness, provider, backgrounded.start.itemId)).toBe(1);

    await captureRunFromThread(
      harness,
      page,
      'Workflow driver',
      backgrounded.start.itemId,
      `workflow-tools-${provider}-desktop.png`,
    );
  });
}

// A read-only phase that holds start-run and introspect: the tools it sees
// are its grants plus the grant-free reads, and everything else is refused by
// name with the reason, never narrowed.
for (const provider of PROVIDERS) {
  test(`${provider}: a read-only phase works inside its grants, and the rest is refused by name`, async ({ harness }) => {
    const childProvider = otherProvider(provider);
    await answerPhasesDone(harness, childProvider);
    await setPhaseScenario(
      harness,
      provider,
      `granted-${provider}`,
      [
        { list: true },
        { call: 'run_start', args: { workflow_id: 'child-flow', seeds: { goal: 'Started by a phase' } } },
        { capture: 'CHILD', pattern: START_RUN_PATTERN },
        { call: 'run_start', args: { workflow_id: 'child-flow', seeds: { goal: 'Started by a phase' } } },
        { call: 'run_list', args: {} },
        { capture: 'PARENT', pattern: '"itemId":"([^"]+)","workflowId":"granting-flow"' },
        { call: 'run_control', args: { run_id: '${PARENT}', action: 'cancel' } },
        { call: 'run_resolve', args: { run_id: '${CHILD}', decision: 'approve' } },
        { call: 'memory_add', args: { kind: 'learning', text: 'The child run starts once.' } },
        { call: 'workflow_new', args: { starter: 'blank', id: 'from-a-phase', scope: 'project' } },
        { call: 'workflow_list', args: {} },
      ],
      { complete: true },
    );
    const project = await seedToolsProject(harness, `workflow-tools-grants-${provider}`, [
      { name: 'granting-flow', yaml: grantingFlowYaml(provider) },
      { name: 'child-flow', yaml: doneFlowYaml('child-flow', childProvider) },
    ]);

    const parent = await start(harness, project.projectId, 'granting-flow');

    const listing = await harness.awaitMcpTools({ server: 'ao-workflow-tools', timeoutMs: 60_000 });
    expect(listing.isError, listing.error).toBe(false);
    expect(listing.tools).toEqual([
      'workflow_list',
      'workflow_validate',
      'workflow_schema',
      'run_start',
      'run_status',
      'run_watch',
      'run_output',
      'run_inspect',
      'run_narrative',
      'run_list',
      'run_control',
      'run_amend',
      'run_guide',
      'run_steer',
      'memory_list',
    ]);
    // The guide names only what the phase holds, and points its memory at
    // the envelope it always had.
    expect(listing.instructions).not.toContain('run_resolve');
    expect(listing.instructions).not.toContain('`memory_add`');
    expect(listing.instructions).toContain("envelope's `memory` field");

    // A read-only phase's start-run grant takes effect, and the run it
    // starts binds to nothing.
    const first = await awaitWorkflowAnswer<StartAnswer>(harness, 'run_start');
    expect(first.isError, first.text).toBe(false);
    expect(first.value!.start).toMatchObject({ workflowId: 'child-flow', workflowScope: 'project' });
    expect(first.value!.start.skipped ?? false).toBe(false);
    expect(first.value!.start.boundThreadId ?? '').toBe('');

    // Surface-and-skip: the same call from the same phase answers with the
    // first run and starts nothing.
    const replay = await awaitWorkflowAnswer<StartAnswer>(harness, 'run_start');
    expect(replay.isError, replay.text).toBe(false);
    expect(replay.value!.start).toMatchObject({ itemId: first.value!.start.itemId, skipped: true });

    const listed = await awaitWorkflowAnswer<Array<{ itemId: string; workflowId: string }>>(harness, 'run_list');
    expect(listed.isError, listed.text).toBe(false);
    expect(listed.value!.map((run) => run.itemId)).toContain(parent.id);
    expect(listed.value!.filter((run) => run.workflowId === 'child-flow')).toHaveLength(1);

    // Row-level authority is the bound method's: a phase acts only on the
    // runs it started, not on the run it is a phase of.
    const cancelOwn = await awaitWorkflowAnswer(harness, 'run_control');
    expect(cancelOwn.isError).toBe(true);
    expect(cancelOwn.text).toContain('may only act on the runs it started');

    // A tool the grants do not admit is refused with the grant it needs.
    const resolved = await awaitWorkflowAnswer(harness, 'run_resolve');
    expect(resolved.isError).toBe(true);
    expect(resolved.text).toContain('[workflow_grant_required]');
    expect(resolved.text).toContain('"resolve"');

    // A read-only phase keeps the memory channel it had, whatever it was
    // granted: the two tools that write are refused for its access level.
    for (const tool of ['memory_add', 'workflow_new']) {
      const refused = await awaitWorkflowAnswer(harness, tool);
      expect(refused.isError, tool).toBe(true);
      expect(refused.text).toContain('[workflow_read_only]');
      expect(refused.text).toContain('read-only');
    }
    const workflows = await awaitWorkflowAnswer<{ workflows: Array<{ id: string }> }>(harness, 'workflow_list');
    expect(workflows.value!.workflows.map((entry) => entry.id).sort()).toEqual(['child-flow', 'granting-flow']);

    await waitForWorkflowState(harness, first.value!.start.itemId, 'done');
    await waitForWorkflowState(harness, parent.id, 'done');
  });
}

test('a write phase records campaign memory and scaffolds a definition without a grant', async ({ harness }) => {
  await setPhaseScenario(
    harness,
    'claude',
    'write-phase',
    [
      { call: 'memory_add', args: { kind: 'learning', text: 'The importer needs the schema first.' } },
      { call: 'memory_list', args: {} },
      { call: 'workflow_new', args: { starter: 'blank', id: 'from-a-phase', scope: 'project' } },
      { call: 'run_start', args: { workflow_id: 'writer-flow' } },
    ],
    { complete: true },
  );
  const project = await seedToolsProject(harness, 'workflow-tools-write', [
    { name: 'writer-flow', yaml: writerFlowYaml },
  ]);
  const item = await start(harness, project.projectId, 'writer-flow');

  const added = await awaitWorkflowAnswer<{ itemId: string; rootId: string; kind: string }>(harness, 'memory_add');
  expect(added.isError, added.text).toBe(false);
  expect(added.value).toMatchObject({ itemId: item.id, rootId: item.id, kind: 'learning' });
  const notes = await awaitWorkflowAnswer<{ notes: Array<{ text: string }>; total: number }>(harness, 'memory_list');
  expect(notes.value!.total).toBe(1);
  expect(notes.value!.notes[0]?.text).toBe('The importer needs the schema first.');
  const scaffolded = await awaitWorkflowAnswer<{ created: string[] }>(harness, 'workflow_new');
  expect(scaffolded.isError, scaffolded.text).toBe(false);
  expect(scaffolded.value!.created.some((path) => path.endsWith('from-a-phase.yaml'))).toBe(true);
  // Without start-run the phase cannot start work.
  const refused = await awaitWorkflowAnswer(harness, 'run_start');
  expect(refused.isError).toBe(true);
  expect(refused.text).toContain('[workflow_grant_required]');
  expect(refused.text).toContain('"start-run"');

  await waitForWorkflowState(harness, item.id, 'done');
  const detail = await harness.rpc<WorkflowDetail>('WorkflowGetItem', item.id);
  expect(detail.phases[0]?.threadId).toBeTruthy();
});

function grantingFlowYaml(provider: ProviderName): string {
  return `id: granting-flow
name: granting-flow
inputs:
  goal:
    schema:
      type: string
phases:
  - id: work
    driver: agent
    provider: ${provider}
    model: ${MODELS[provider]}
    prompt: granting-flow.md
    access: read-only
    grants:
      - start-run
      - introspect
    inputs:
      goal:
        schema:
          type: string
    outputs:
      complete:
        schema:
          type: boolean
    gate:
      routes:
        - to: done
cleanup: manual
`;
}

const writerFlowYaml = `id: writer-flow
name: writer-flow
inputs:
  goal:
    schema:
      type: string
phases:
  - id: write
    driver: agent
    provider: claude
    model: ${MODELS.claude}
    prompt: writer-flow.md
    access: write
    inputs:
      goal:
        schema:
          type: string
    outputs:
      complete:
        schema:
          type: boolean
    gate:
      routes:
        - to: done
cleanup: manual
`;
