// End-to-end validation of Antigravity single-account Settings and dynamic
// agent-delegation, assistant, and workflow gating (`agyAllowAgentDelegation`).
//
// Exercises the real Go backend, SQLite store, ao-mockprovider MCP wire,
// workflow engine, and compiled Svelte UI:
// - Settings -> Antigravity shows single-account chrome ("Account", no
//   multi-account or auto-switch controls) and the opt-in delegation toggle
//   off by default.
// - While off: New Assistant and Agent Profiles omit Antigravity,
//   CreateAssistant refuses `agy`, ao-thread-tools omits `agy` from
//   thread_options and refuses thread_spawn/thread_send/thread_ask targeting
//   `agy` while keeping read-only thread_show working, and workflows with an
//   `agy` phase park on wiring_failed without creating an `agy` thread.
// - Toggling the flag on in Settings persists across reload and dynamically
//   enables Antigravity in New Assistant, Agent Profiles, thread_options,
//   thread_spawn, and workflow thread creation; toggling it back off removes
//   it again.
import { test, expect, type SeedResult } from './fixtures.js';
import { assistantsSection } from './sidebar-sections-helpers.js';
import {
  awaitToolAnswer,
  setScenario,
  threadRows,
  threadToolsScenario,
} from './thread-tools-helpers.js';
import {
  seedWorkflowProject,
  startWorkflow,
  type WorkflowDetail,
} from './workflows-helpers.js';

interface OptionsAnswer {
  providers?: Array<{ provider: string }>;
}

const agyWorkflowYaml = `id: agy-gated-check
name: Agy gated check
inputs:
  goal:
    schema:
      type: string
phases:
  - id: survey
    driver: agent
    provider: agy
    model: gemini-4-neon
    prompt: survey.md
    access: read-only
    outputs:
      complete:
        schema:
          type: boolean
    gate:
      routes:
        - to: done
cleanup: manual
`;

test('Antigravity single-account UI and dynamic delegation toggle govern pickers, ao-thread-tools, assistants, and workflows', async ({
  page,
  harness,
}) => {
  test.setTimeout(180_000);
  await harness.rpc('UpdateSettings', { assistantsEnabled: true });

  const seed = await harness.rpc<SeedResult>('HarnessSeed', {
    projects: [
      {
        name: 'agy-gate-e2e',
        repo: {},
        threads: [
          { title: 'Claude caller', provider: 'claude' },
          {
            title: 'Agy target',
            provider: 'agy',
            model: 'gemini-4-neon',
            turns: [
              {
                userText: 'summarize the repo',
                items: [{ kind: 'assistant_text', summary: 'Agy transcript marker 42.' }],
              },
            ],
          },
        ],
      },
    ],
  });
  const project = seed.projects[0];
  const callerId = project.threadIds[0];
  const agyTargetId = project.threadIds[1];

  // Script 3 real MCP turns on the Claude caller:
  // 1) While flag is OFF: check thread_options, spawn/send/ask refusals, and thread_show read.
  // 2) While flag is ON: check thread_options includes agy and thread_spawn(agy) succeeds.
  // 3) After toggling flag back OFF: check thread_options omits agy again.
  await setScenario(
    harness,
    project.path,
    threadToolsScenario({
      name: 'agy-gate-caller',
      provider: 'claude',
      turns: [
        {
          steps: [
            { call: { tool: 'thread_options', args: { what: 'models' } } },
            {
              call: {
                tool: 'thread_spawn',
                args: { project_id: project.projectId, provider: 'agy', prompt: 'blocked spawn' },
              },
            },
            {
              call: {
                tool: 'thread_send',
                args: { thread_id: agyTargetId, message: 'blocked send' },
              },
            },
            {
              call: {
                tool: 'thread_ask',
                args: { thread_id: agyTargetId, question: 'blocked ask' },
              },
            },
            { call: { tool: 'thread_show', args: { thread_id: agyTargetId } } },
          ],
          text: 'turn 1 complete',
        },
        {
          steps: [
            { call: { tool: 'thread_options', args: { what: 'models' } } },
            {
              call: {
                tool: 'thread_spawn',
                args: { project_id: project.projectId, provider: 'agy', prompt: 'allowed spawn' },
              },
            },
          ],
          text: 'turn 2 complete',
        },
        {
          steps: [{ call: { tool: 'thread_options', args: { what: 'models' } } }],
          text: 'turn 3 complete',
        },
      ],
    }),
  );

  // 1. Verify single-account Settings chrome & default-OFF delegation toggle.
  await harness.open(page);
  await page.getByTestId('sidebar-settings-button').click();
  const settingsTabs = page.getByRole('tablist', { name: 'Settings Sections' });
  await settingsTabs.getByRole('tab', { name: /^Antigravity/ }).click();
  await expect(page.getByRole('heading', { name: 'Account', exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Log in to another account' })).toHaveCount(0);
  await expect(page.getByTestId('settings-auto-switch-strategy')).toHaveCount(0);

  const delegationToggle = page.getByRole('switch', {
    name: 'Allow Antigravity agent delegation and automation',
  });
  await expect(delegationToggle).toBeVisible();
  await expect(delegationToggle).toHaveAttribute('aria-checked', 'false');

  // Agent profiles provider dropdown omits agy while OFF.
  await settingsTabs.getByRole('tab', { name: /^Agent profiles/ }).click();
  const firstProfileProvider = page.locator('#agent-profile-provider-0');
  await expect(firstProfileProvider).toBeVisible();
  expect(
    await firstProfileProvider.locator('option').evaluateAll((els) => els.map((el) => (el as HTMLOptionElement).value)),
  ).not.toContain('agy');

  // Close Settings and verify New Assistant omits agy while OFF.
  await page.getByRole('button', { name: 'Close Settings' }).click();
  await assistantsSection(page).getByRole('button', { name: 'New Assistant' }).click();
  const assistantProvider = page.getByTestId('new-assistant-provider');
  await expect(assistantProvider).toBeVisible();
  expect(
    await assistantProvider.locator('option').evaluateAll((els) => els.map((el) => (el as HTMLOptionElement).value)),
  ).not.toContain('agy');
  await page.keyboard.press('Escape');

  // Backend CreateAssistant refuses agy while OFF.
  await expect(
    harness.rpc('CreateAssistant', {
      name: 'BlockedAgyAssistant',
      projectIds: [project.projectId],
      provider: 'agy',
    }),
  ).rejects.toThrow(/Settings -> Antigravity/);

  // 2. Real ao-thread-tools MCP turn while OFF.
  const offOptionsP = awaitToolAnswer<OptionsAnswer>(harness, { tool: 'thread_options', cwd: project.path });
  const offSpawnP = awaitToolAnswer(harness, { tool: 'thread_spawn', cwd: project.path });
  const offSendP = awaitToolAnswer(harness, { tool: 'thread_send', cwd: project.path });
  const offAskP = awaitToolAnswer(harness, { tool: 'thread_ask', cwd: project.path });
  const offShowP = awaitToolAnswer(harness, { tool: 'thread_show', cwd: project.path });

  await harness.send(callerId, 'check off state');
  const [offOptions, offSpawn, offSend, offAsk, offShow] = await Promise.all([
    offOptionsP,
    offSpawnP,
    offSendP,
    offAskP,
    offShowP,
  ]);
  await harness.waitForEvent('provider:turn_completed');

  expect(offOptions.isError).toBe(false);
  expect((offOptions.value?.providers ?? []).map((p) => p.provider)).not.toContain('agy');
  expect(offSpawn.isError).toBe(true);
  expect(offSpawn.text).toContain('Settings -> Antigravity');
  expect(offSend.isError).toBe(true);
  expect(offSend.text).toContain('thread_show');
  expect(offAsk.isError).toBe(true);
  expect(offAsk.text).toContain('thread_show');
  expect(offShow.isError).toBe(false);
  expect(offShow.text).toContain('Agy transcript marker 42.');

  // 3. Real workflow engine with an agy phase parks on wiring_failed while OFF.
  const wfProject = await seedWorkflowProject(
    harness,
    'agy-wf-gate-project',
    [{ name: 'agy-gated-check', yaml: agyWorkflowYaml, prompts: { 'survey.md': 'Survey.' } }],
    [],
  );
  const blockedRun = await startWorkflow(harness, wfProject.projectId, 'agy-gated-check', 'blocked run');
  await expect
    .poll(async () => {
      const detail = await harness.rpc<WorkflowDetail>('WorkflowGetItem', blockedRun.id);
      return `${detail.item.state}:${detail.item.reason}`;
    })
    .toBe('needs-human:wiring-error');
  const blockedDetail = await harness.rpc<WorkflowDetail>('WorkflowGetItem', blockedRun.id);
  expect(JSON.stringify(blockedDetail)).toContain('Settings -> Antigravity');
  const rowsBeforeEnable = await threadRows(harness);
  expect(rowsBeforeEnable.filter((r) => r.mode === 'workflow' && r.provider === 'agy')).toHaveLength(0);

  // 4. Toggle agyAllowAgentDelegation ON via Settings UI and verify persistence across reload.
  await page.getByTestId('sidebar-settings-button').click();
  await settingsTabs.getByRole('tab', { name: /^Antigravity/ }).click();
  await delegationToggle.click();
  await expect(delegationToggle).toHaveAttribute('aria-checked', 'true');

  await page.reload();
  await page.getByTestId('sidebar-settings-button').click();
  await settingsTabs.getByRole('tab', { name: /^Antigravity/ }).click();
  await expect(delegationToggle).toHaveAttribute('aria-checked', 'true');

  // Agent profiles and New Assistant dynamically include agy now.
  await settingsTabs.getByRole('tab', { name: /^Agent profiles/ }).click();
  await expect(firstProfileProvider).toBeVisible();
  expect(
    await firstProfileProvider.locator('option').evaluateAll((els) => els.map((el) => (el as HTMLOptionElement).value)),
  ).toContain('agy');
  await page.getByRole('button', { name: 'Close Settings' }).click();

  await assistantsSection(page).getByRole('button', { name: 'New Assistant' }).click();
  await expect(assistantProvider).toBeVisible();
  expect(
    await assistantProvider.locator('option').evaluateAll((els) => els.map((el) => (el as HTMLOptionElement).value)),
  ).toContain('agy');
  await page.keyboard.press('Escape');

  // Real ao-thread-tools MCP turn while ON: thread_options includes agy and spawn succeeds.
  const onOptionsP = awaitToolAnswer<OptionsAnswer>(harness, { tool: 'thread_options', cwd: project.path });
  const onSpawnP = awaitToolAnswer<{ thread_id?: string }>(harness, { tool: 'thread_spawn', cwd: project.path });
  await harness.send(callerId, 'check on state');
  const [onOptions, onSpawn] = await Promise.all([onOptionsP, onSpawnP]);
  await harness.waitForEvent('provider:turn_completed');

  expect(onOptions.isError).toBe(false);
  expect((onOptions.value?.providers ?? []).map((p) => p.provider)).toContain('agy');
  expect(onSpawn.isError).toBe(false);
  expect(onSpawn.value?.thread_id).toBeTruthy();

  // Workflow with agy phase now passes createWorkflowThread and creates an agy workflow thread.
  await startWorkflow(harness, wfProject.projectId, 'agy-gated-check', 'allowed run');
  await expect
    .poll(async () => (await threadRows(harness)).filter((r) => r.mode === 'workflow' && r.provider === 'agy').length)
    .toBeGreaterThanOrEqual(1);

  // 5. Toggle back OFF via Settings UI: pickers & thread_options drop agy again.
  await page.getByTestId('sidebar-settings-button').click();
  await settingsTabs.getByRole('tab', { name: /^Antigravity/ }).click();
  await delegationToggle.click();
  await expect(delegationToggle).toHaveAttribute('aria-checked', 'false');
  await page.getByRole('button', { name: 'Close Settings' }).click();

  await assistantsSection(page).getByRole('button', { name: 'New Assistant' }).click();
  await expect(assistantProvider).toBeVisible();
  expect(
    await assistantProvider.locator('option').evaluateAll((els) => els.map((el) => (el as HTMLOptionElement).value)),
  ).not.toContain('agy');
  await page.keyboard.press('Escape');

  const offAgainOptionsP = awaitToolAnswer<OptionsAnswer>(harness, { tool: 'thread_options', cwd: project.path });
  await harness.send(callerId, 'check off again');
  const offAgainOptions = await offAgainOptionsP;
  await harness.waitForEvent('provider:turn_completed');
  expect(offAgainOptions.isError).toBe(false);
  expect((offAgainOptions.value?.providers ?? []).map((p) => p.provider)).not.toContain('agy');
});
