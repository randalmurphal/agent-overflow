// The top-up: the slice of use the candidate writes into the corpus at its
// own schema. The release check runs it after the migration so the corpus
// the next release inherits carries rows every release since the feature
// landed has written; the coverage gate runs it on a fresh store to prove
// it still writes what the schema can hold. The steps are fixed: one thread
// per library scenario in topUpScenarios, driven through the mock provider
// the way a user's turn runs, then the sidebar and workflow operations.
import { execFileSync } from 'node:child_process';
import { mkdir, writeFile } from 'node:fs/promises';
import { DatabaseSync } from 'node:sqlite';
import { randomBytes, randomUUID } from 'node:crypto';
import * as path from 'node:path';
import { expect } from '@playwright/test';
import type { HarnessApp } from '../src/harness.js';
import { topUpScenarios, type TopUpScenario } from './upgrade-corpus-config.js';
import type { CensusGrowth } from './upgrade-corpus-helpers.js';
import { writePeerSpawns, writeReviewDrafts, writeThreadRequests } from './upgrade-corpus-topup-records.js';
import { dbQuery, timed } from './upgrade-corpus-tools.js';
import { compactBoundaryLine } from './agent-visibility-helpers.js';
import { BOARD_ID, JIRA_ACCOUNT, JIRA_SITE, JIRA_TOKEN, SPRINT_ID, seedFakeJira, type TrackerConnection } from './tracker-helpers.js';
import { assistantHome, awaitToolAnswer, awaitTurnCompleted, expectTurnAnswered, handOffAssistant, plainScenario, postText, postTurn, threadToolsScenario } from './thread-tools-helpers.js';
import {
  doneResult,
  humanGateWorkflow,
  questionResult,
  seedWorkflowProject,
  setClaudeScenario,
  singlePhaseWorkflow,
  startWorkflow,
} from './workflows-helpers.js';

const TURN_TIMEOUT_MS = 120_000;
const WORKFLOW_TIMEOUT_MS = 120_000;
const MODEL = { claude: 'claude-opus-4-7', codex: 'gpt-5.5' } as const;
/** The catalog model that declares the ultra effort (internal/provider/models.go). */
const ULTRA_CODEX_MODEL = 'gpt-5.6-sol';
/** A 1x1 PNG: the attachment the draft carries. */
const PNG_BYTES = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==',
  'base64',
);

export interface TopUp {
  projectId: string;
  /** What the top-up adds to the entities a census counts, for the check that follows it. */
  growth: CensusGrowth;
  /** Every thread the top-up created, scenario threads, the fork and the side chat included. */
  threadIds: string[];
  /** Scenario name to the thread its turn ran in. */
  scenarioThreads: Record<string, string>;
  /** The work item the workflow run finished. */
  workItemId: string;
  /** Milliseconds per step, for the report. */
  ms: Record<string, number>;
}

interface LibraryEntry {
  name: string;
  provider: 'claude' | 'codex';
}

interface MockEvent {
  mockId: string;
  report: { kind: string; detail?: string };
}

interface ApprovalEvent {
  action: string;
  request?: { requestId: string; threadId: string };
}

/**
 * topUp writes the fixed slice into `harness`'s store. `version` names the
 * candidate, so the project the slice lands in says which release wrote it.
 */
export async function topUp(harness: HarnessApp, version: string): Promise<TopUp> {
  const ms: Record<string, number> = {};
  // Every step returns with the turns it started at rest (assertAtRest).
  // A thread the store held before the top-up is not one of its own: in
  // the release check a loop an earlier top-up armed can wake it.
  const inherited = storeThreads(harness);
  // `atRest` is what the checks took together.
  ms.atRest = 0;
  const step = async <T>(name: string, run: () => Promise<T>): Promise<T> => {
    const done = await timed(run);
    ms[name] = done.ms;
    ms.atRest += (await timed(() => assertAtRest(harness, name, inherited))).ms;
    return done.value;
  };
  const library = await harness.rpc<{ library: LibraryEntry[] }>('HarnessListScenarios');
  const providers = new Map(library.library.map((entry) => [entry.name, entry.provider]));

  // One project per candidate version, reused when a run at the same
  // version already made it (a re-run, or a pull request before the
  // version bump).
  const project = await step('project', () => ensureTopUpProject(harness, version));
  const unverified = await step('unverifiedProject', () => ensureUnverifiedProject(harness, version));
  const { projectId, projectPath } = project;
  const nonce = randomBytes(3).toString('hex');

  const scenarioThreads: Record<string, string> = {};
  const threadIds: string[] = [];
  for (const scenario of topUpScenarios) {
    const provider = providers.get(scenario.name);
    if (!provider) throw new Error(`topUpScenarios names ${scenario.name}, which the library does not have`);
    const key = scenario.approve === 'deny' ? `${scenario.name}:deny` : scenario.name;
    const thread = await step(`turn:${key}`, () => runScenarioTurn(harness, projectId, scenario, provider, version));
    scenarioThreads[key] = thread;
    threadIds.push(thread);
  }

  await step('sidebar', async () => {
    for (const forked of ['tool-call', 'file-edit-diff']) {
      const fork = await harness.rpc<{ id: string }>('ForkThread', scenarioThreads[forked], null);
      threadIds.push(fork.id);
    }
    // A side chat lives until it is promoted or the next boot sweeps it;
    // promoted, it stays a thread of the corpus.
    const sideChat = await harness.rpc<{ id: string }>('ForkSideChat', scenarioThreads['streaming-text']);
    await harness.rpc('PromoteScratchThread', sideChat.id);
    threadIds.push(sideChat.id);

    // A draft with an image, a file and a terminal capture attached.
    const drafted = scenarioThreads['thinking-then-text'];
    const image = await uploadAttachment(harness, drafted, 'topup.png', 'image/png', PNG_BYTES);
    const file = await uploadAttachment(harness, drafted, 'topup.txt', 'text/plain', Buffer.from(`Top-up v${version}\n`));
    await harness.rpc('SaveDraft', drafted, `Top-up draft v${version} [Image #1] [File #2]`, [image, file],
      [{ id: 'capture', label: 'shell', preview: 'captured', content: 'captured output', createdAt: 1 }], null);
    // The thumbnail is generated and cached on the row at first request.
    await harness.rpc('GetAttachmentThumbnail', drafted, image);

    // A second Codex turn, then the first message reverted and resent edited.
    const reverted = scenarioThreads['codex-revert-paginated'];
    const second = harness.waitForEvent<{ threadId?: string }>('provider:turn_completed', (ev) => ev.threadId === reverted, TURN_TIMEOUT_MS);
    await harness.send(reverted, 'Second top-up question.');
    await second;
    const rows = await harness.items<{ id: string; kind: string; summary: string }>(reverted, false);
    const target = rows.find((row) => row.kind === 'user_text' && row.summary === 'Second top-up question.');
    if (!target) throw new Error('codex-revert-paginated: the second user message is not in the timeline');
    const resent = harness.waitForEvent<{ threadId?: string }>('provider:turn_completed', (ev) => ev.threadId === reverted, TURN_TIMEOUT_MS);
    await harness.rpc('RevertConversationAndResendMessage', reverted, target.id, { content: 'Second top-up question, rephrased.' });
    await resent;

    // A composer shell command: its output is stored as a file attachment
    // that records the command, and sent as one more message of the thread.
    const shellSent = harness.waitForEvent<{ threadId?: string; phase?: string; state?: string; error?: string }>(
      'shell:command', (ev) => ev.threadId === reverted && ev.phase === 'finished', TURN_TIMEOUT_MS);
    const shellAnswered = harness.waitForEvent<{ threadId?: string }>('provider:turn_completed', (ev) => ev.threadId === reverted, TURN_TIMEOUT_MS);
    await harness.rpc('RunThreadShellCommand', reverted, { runId: randomUUID(), command: `echo "top-up v${version}"` });
    const shellResult = await shellSent;
    if (shellResult.state !== 'sent') throw new Error(`codex-revert-paginated: the shell command ended ${shellResult.state}: ${shellResult.error ?? ''}`);
    await shellAnswered;

    await harness.rpc('PinThread', scenarioThreads['tool-call']);
    await harness.rpc('PinThread', scenarioThreads['file-edit']);
    await harness.rpc('SetThreadPinGroup', scenarioThreads['file-edit'], 1);
    const group = await harness.rpc<{ id: string }>('CreateThreadGroup', projectId, `Top-up v${version} ${nonce}`);
    await harness.rpc('SetThreadGroup', [scenarioThreads['codex-basic'], scenarioThreads['codex-approval']], group.id);
    await harness.rpc('ArchiveThread', scenarioThreads['session-death']);
    await harness.rpc('RenameThread', scenarioThreads['usage-limit-claude'], `Top-up v${version}: renamed after its usage limit`);
    // Two assistants made by New Assistant, one serving every project and
    // one moved to a new thread by New Thread, Same Assistant, which leaves
    // a past thread. Each opening and handoff message takes a turn, which
    // posts its answer, as an assistant does. A new assistant takes the
    // provider of the thread created last, so a Claude thread goes first.
    const remembered = await harness.rpc<{ id: string }>('CreateThread', {
      projectId,
      title: `Top-up v${version}: the profile New Assistant takes`,
      provider: 'claude',
      model: MODEL.claude,
      mode: 'chat',
    });
    threadIds.push(remembered.id);
    await harness.rpc('HarnessSetScenario', {
      scenario: threadToolsScenario({ name: 'topup-assistants', provider: 'claude', turns: [postTurn('Noted.')], afterTurns: 'repeatLast' }),
    });
    await harness.rpc('UpdateSettings', { assistantsEnabled: true });
    const assistant = async (name: string, allProjects = false): Promise<string> => {
      // Enabling assistants converges asynchronously (convergeAssistants clears
      // the store pause after UpdateSettings returns), so the first CreateAssistant
      // immediately after the toggle can briefly observe the pre-convergence pause.
      let created: { id: string } | undefined;
      await expect.poll(async () => {
        try {
          created = await harness.rpc<{ id: string }>('CreateAssistant', { name, projectIds: allProjects ? [] : [projectId], allProjects });
          return true;
        } catch (err) {
          if (!String(err).includes('Assistants are turned off')) throw err;
          return false;
        }
      }, { timeout: 10_000, intervals: [25, 50, 100] }).toBe(true);
      const id = created!.id;
      await expectTurnAnswered(harness, { cwd: await assistantHome(harness, id), timeoutMs: TURN_TIMEOUT_MS });
      await awaitTurnCompleted(harness, id, TURN_TIMEOUT_MS);
      threadIds.push(id);
      return id;
    };
    await assistant(`Top-up v${version} ${nonce}: every project`, true);
    const moved = await assistant(`Top-up v${version} ${nonce}: moved on`);
    // Unsent text with an attachment, which the handoff moves to the new
    // thread and records on the past thread's row.
    const note = await uploadAttachment(harness, moved, 'handoff.txt', 'text/plain', Buffer.from(`Handoff v${version}\n`));
    await harness.rpc('SaveDraft', moved, `Top-up handoff draft v${version} [File #1]`, [note], [], null);
    const successor = await handOffAssistant(harness, moved, `Top-up v${version}: carry on`);
    await expectTurnAnswered(harness, { cwd: await assistantHome(harness, successor.id), timeoutMs: TURN_TIMEOUT_MS });
    await awaitTurnCompleted(harness, successor.id, TURN_TIMEOUT_MS);
    threadIds.push(successor.id);
    // New Thread, Same Assistant again, not sent in yet: the next thread
    // the assistant's record names.
    threadIds.push((await harness.rpc<{ id: string }>('StartNextAssistantThread', successor.id)).id);
    // An assistant that spawned a helper of its own work and set itself a
    // loop and a watch through the thread tools, an hour out, and stopped a
    // second loop. The helper runs on Codex in the home, from a script of
    // its own. The hourly watch is run once now and keeps its stderr, and
    // a second hourly one, run once in a missing directory, keeps its
    // failure notice; a
    // short watch fires once, and the turn its wake starts cancels it
    // before a second fire is due; a long-running watch is started and
    // stopped. Nothing is left running for a later boot of the corpus to
    // restart.
    const agent = { id: await assistant(`Top-up v${version} ${nonce}: loop and watch`) };
    const record = await harness.rpc<{ home: string }>('GetStandingAgent', agent.id);
    const home = record.home;
    // The scenario below applies to the session it starts.
    await harness.stopSession(agent.id);
    await harness.rpc('HarnessSetScenario', {
      cwd: home,
      scenario: plainScenario({ name: 'topup-helper', provider: 'codex', texts: ['Collected the notes.', 'Added your note.'] }),
    });
    await harness.rpc('HarnessSetScenario', {
      scenario: threadToolsScenario({
        name: 'topup-wakes',
        provider: 'claude',
        turns: [{
          steps: [
            { call: { tool: 'thread_spawn', args: { prompt: 'Collect the inbox notes.', title: `Top-up v${version}: helper`, provider: 'codex', instructions: 'Keep each note to one line.', wait_seconds: 0 } } },
            { call: { tool: 'thread_remind', args: { label: 'board', note: 'look at the board', every_seconds: 3600 } } },
            // A run prints nothing on stdout, so it wakes nobody, and the
            // line on stderr is kept on the row (last_stderr).
            { call: { tool: 'thread_watch', args: { label: 'inbox', command: 'echo "inbox: nothing new" >&2', cwd: home, every_seconds: 3600, timeout_seconds: 30 } } },
            // Its directory does not exist, so its run cannot start and the
            // watch raises its failure notice (failure_noticed_at).
            { call: { tool: 'thread_watch', args: { label: 'mailbox', command: 'true', cwd: path.join(home, 'mailbox'), every_seconds: 3600 } } },
            { call: { tool: 'thread_remind', args: { label: 'retired', note: 'an old check', every_seconds: 3600 } } },
            { call: { tool: 'thread_cancel', args: { label: 'retired' } } },
            {
              call: {
                tool: 'thread_watch',
                args: {
                  label: 'once',
                  command: 'echo "once: checked the inbox" >&2; [ -e once.done ] || { : > once.done; echo found; }',
                  cwd: home,
                  every_seconds: 10,
                  timeout_seconds: 30,
                },
              },
            },
            { call: { tool: 'thread_watch', args: { label: 'tail', command: 'sleep 600', cwd: home, long_running: true } } },
            { call: { tool: 'thread_watch', args: { label: 'tail', stop: true } } },
          ],
          text: postText('Scheduled.'),
        }, {
          // The turn compacts first, so the corpus holds a compaction row.
          // It then posts with needs review, which flags the thread for
          // the user (attention_kind and the rest).
          steps: [
            { emitLines: [compactBoundaryLine('topup-compaction-${TURN}')] },
            { call: { tool: 'thread_cancel', args: { label: 'once' } } },
          ],
          text: `Stopped the one-off watch.\n${postText('The inbox has a note for you', 'review')}`,
        }],
        afterTurns: 'silent',
      }),
    });
    await harness.startSession(agent.id);
    const scheduled = awaitTurnCompleted(harness, agent.id, TURN_TIMEOUT_MS);
    await harness.send(agent.id, 'Look at the board and the inbox every hour.');
    const spawned = await awaitToolAnswer<{ thread_id: string }>(harness, { tool: 'thread_spawn', timeoutMs: TURN_TIMEOUT_MS });
    if (spawned.isError || !spawned.value) throw new Error(`top-up thread_spawn of a helper was refused: ${spawned.text}`);
    await awaitTurnCompleted(harness, spawned.value.thread_id, TURN_TIMEOUT_MS);
    threadIds.push(spawned.value.thread_id);
    for (const label of ['inbox', 'mailbox', 'once', 'tail', 'tail stopped']) {
      const answer = await awaitToolAnswer(harness, { tool: 'thread_watch', timeoutMs: TURN_TIMEOUT_MS });
      if (answer.isError) throw new Error(`top-up thread_watch ${label} was refused: ${answer.text}`);
    }
    await scheduled;
    // The two cancels in order: the retired loop in the first turn, then the
    // short watch, whose one fire is waited for by its effect: the turn its
    // wake starts cancels the watch.
    for (const [label, kind] of [['retired', 'loop'], ['once', 'watch']] as const) {
      const cancelled = await awaitToolAnswer<{ label?: string; kind?: string; state?: string }>(
        harness, { tool: 'thread_cancel', timeoutMs: TURN_TIMEOUT_MS });
      const value = cancelled.value;
      if (cancelled.isError || value?.label !== label || value.kind !== kind || value.state !== 'cancelled') {
        throw new Error(`top-up thread_cancel of the ${kind} ${label} did not cancel it: ${cancelled.text}`);
      }
    }
    // The assistant's posts in its home after its opening one, in order:
    // the scheduling turn's, then the one with needs review.
    await expectTurnAnswered(harness, { cwd: home, timeoutMs: TURN_TIMEOUT_MS });
    await expectTurnAnswered(harness, { cwd: home, timeoutMs: TURN_TIMEOUT_MS });
    await awaitTurnCompleted(harness, agent.id, TURN_TIMEOUT_MS);
    const flag = await harness.rpc<{ attention?: { kind: string } | null }>('GetThread', agent.id);
    if (flag.attention?.kind !== 'review') throw new Error(`top-up post with needs review left the flag ${JSON.stringify(flag.attention)}`);
    // The person's message to the helper, which has no sidebar row, is a
    // nudge: its work is a run of the assistant's (thread_requests.nudge).
    const nudged = awaitTurnCompleted(harness, spawned.value.thread_id, TURN_TIMEOUT_MS);
    await harness.send(spawned.value.thread_id, 'Add one more note.');
    await nudged;
    // A cancel keeps nothing the row carried, so the hourly watch, run once
    // now, is the row that keeps a stderr tail. It stays armed an hour out.
    // The mailbox watch, run once now, cannot start, so it keeps its
    // failure notice; it too stays armed an hour out.
    type WakeRow = { id: string; label: string; state: string; lastRunAt?: number; lastOutcome?: string };
    const watch = async (label: string) =>
      (await harness.rpc<{ rows: WakeRow[] }>('ListThreadWakes', agent.id)).rows.find((row) => row.label === label);
    for (const label of ['inbox', 'mailbox']) {
      const armed = await watch(label);
      if (!armed) throw new Error(`top-up watch ${label} is not listed`);
      await harness.rpc('WakeThreadWakeNow', agent.id, 'watch', armed.id);
      await expect
        .poll(async () => {
          const row = await watch(label);
          return row?.state === 'armed' && (row.lastRunAt ?? 0) > 0;
        }, { timeout: TURN_TIMEOUT_MS })
        .toBe(true);
    }
    const failed = await watch('mailbox');
    if (!failed?.lastOutcome?.startsWith('error: ')) throw new Error(`top-up watch mailbox ran without failing: ${failed?.lastOutcome}`);

    // Threads at every chat-bar setting the schema enumerates, drafts only.
    // Claude fast mode is offered only on a model the CLI reports fast, so
    // the fast variant waits for the startup probe's report.
    await expect.poll(async () => {
      const catalog = await harness.rpc<{ provenance: string }>('GetModelsForProvider', 'claude');
      return catalog.provenance;
    }, { timeout: TURN_TIMEOUT_MS }).toBe('probed');
    for (const variant of THREAD_VARIANTS) {
      const thread = await harness.rpc<{ id: string }>('CreateThread', {
        projectId,
        title: `Top-up v${version}: ${variant.title}`,
        provider: variant.provider ?? 'claude',
        model: variant.model ?? MODEL[variant.provider ?? 'claude'],
        ...variant.options,
        ...(variant.options.worktreeBranch ? { worktreeBranch: `${variant.options.worktreeBranch as string}-${nonce}` } : {}),
      });
      threadIds.push(thread.id);
    }
  });

  await step('reviews', () => writeReviewDrafts(harness, scenarioThreads['codex-revert-paginated'], version, nonce));

  const workItemId = await step('workflow', async () => {
    const done = [{ steps: [{ emit: { lines: [doneResult({ complete: true })] } }] }];
    await setClaudeScenario(harness, 'topup-workflow', done);
    const item = await startWorkflow(harness, projectId, 'topup-flow', `Top-up run v${version}`);
    await awaitWorkflowState(harness, 'workflow run', item.id, 'done');

    // A gated run approved by a human, a run that asks a question, and a
    // run cancelled while stepping.
    const gated = await startWorkflow(harness, projectId, 'topup-gate', `Top-up gated run v${version}`);
    await awaitWorkflowState(harness, 'gated run', gated.id, 'needs-human', 'gate');
    await harness.rpc('WorkflowResolveGate', gated.id, 'approve', 'approved by the top-up');
    await awaitWorkflowState(harness, 'gated run', gated.id, 'done');

    await setClaudeScenario(harness, 'topup-question', [
      { steps: [{ emit: { lines: [questionResult('Which branch should the top-up use?')] } }] },
      ...done,
    ]);
    const asked = await startWorkflow(harness, projectId, 'topup-flow', `Top-up questioned run v${version}`);
    await awaitWorkflowState(harness, 'questioned run', asked.id, 'needs-human', 'question');
    await harness.rpc('WorkflowAnswerQuestion', asked.id, 'main');
    await awaitWorkflowState(harness, 'questioned run', asked.id, 'done');

    const stepped = await startWorkflow(harness, projectId, 'topup-flow', `Top-up cancelled run v${version}`, undefined, true);
    await harness.rpc('WorkflowCancelItem', stepped.id);
    await awaitWorkflowState(harness, 'cancelled run', stepped.id, 'cancelled');

    const fanOutDone = [{ steps: [{ emit: { lines: [doneResult({ report: 'ok' })] } }] }];
    await setClaudeScenario(harness, 'topup-fanout', fanOutDone);
    const fanOut = await startWorkflow(harness, projectId, 'topup-fanout', `Top-up fan-out run v${version}`);
    await awaitWorkflowState(harness, 'fan-out run', fanOut.id, 'done');
    return item.id;
  });

  await step('projects', async () => {
    await harness.rpc('SetProjectWorktreeSetup', projectId, { copy: ['README.md'], run: [['true']], timeout: '1m' });
    const archived = await seedWorkflowProject(harness, `topup-archived-v${version}-${nonce}`, [], [], '', { 'README.md': '# archived\n' });
    await harness.rpc('RenameProject', archived.projectId, `Top-up archived v${version}`);
    await harness.rpc('UpdateProjectSortPositions', [archived.projectId, projectId]);
    await harness.rpc('ArchiveProject', archived.projectId);
    return archived.projectId;
  });

  threadIds.push(await step('importSession', () => importSyntheticSession(harness, projectPath, version, nonce)));

  await step('trackers', () => connectTrackers(harness, projectId, scenarioThreads['streaming-text']));

  threadIds.push(...await step('threadRequests', () => writeThreadRequests(harness, version, nonce)));
  threadIds.push(...(await step('peerSpawns', () => writePeerSpawns(harness, version, nonce))).threadIds);
  // After the trackers, so a Jira connection is on, and after turns ran.
  await step('activity', () => recordActivity(harness, threadIds[0], threadIds));

  // Workflow runs add a thread per phase beside the threads listed here,
  // so the thread counts are floors. The thread-request and peer-spawn
  // projects are new on every run.
  const growth: CensusGrowth = {
    exact: { projects: (project.created ? 1 : 0) + (unverified.created ? 1 : 0) + 2, archivedProjects: 1, pinned: 2, groups: 1 },
    atLeast: { threads: threadIds.length - 1, archived: 1 },
  };
  return { projectId, growth, threadIds, scenarioThreads, workItemId, ms };
}

/**
 * A screen's input on threadId, on the desktop and then on the phone, and
 * the days of the threads whose turns the steps since the trackers started,
 * as the activity recorder writes them at its flush (activity-flush in
 * HARNESS_TIMING), polled until this run's rows are in the database: the
 * two spans that start at the reports, and a day of one of this run's
 * threads today.
 */
async function recordActivity(harness: HarnessApp, threadId: string, threadIds: readonly string[]): Promise<void> {
  const since = Date.now();
  await harness.rpc('RecordActivity', threadId, false, 0);
  await harness.rpc('RecordActivity', threadId, true, 0);
  const { dbPath } = await harness.rpc<{ dbPath: string }>('HarnessInfo');
  const today = new Date(since);
  const day = `${today.getFullYear()}-${String(today.getMonth() + 1).padStart(2, '0')}-${String(today.getDate()).padStart(2, '0')}`;
  const ids = threadIds.map((id) => `'${id.replaceAll("'", "''")}'`).join(', ');
  const mine = `thread_id = '${threadId.replaceAll("'", "''")}' AND start_ms >= ${since}`;
  await expect.poll(async () => {
    const [written] = await dbQuery<{ desk: number; phone: number; days: number }>(dbPath,
      `SELECT (SELECT count(*) FROM activity_spans WHERE ${mine} AND phone = 0) AS desk,
              (SELECT count(*) FROM activity_spans WHERE ${mine} AND phone = 1) AS phone,
              (SELECT count(*) FROM thread_days WHERE day = '${day}' AND thread_id IN (${ids})) AS days`);
    return Math.min(written.desk, written.phone, written.days) > 0;
  }, { timeout: 30_000, message: "the recorder wrote this run's desktop span, phone span and thread day" }).toBe(true);
}

/**
 * The fake Jira's connection, checked and with its token's expiry, the
 * Tempo connection under it, a renamed Linear connection that is off,
 * the fake Jira's two boards listed on the version's project, the scrum
 * board read into the mirror (including an assigned issue under an epic
 * parent), one top-up thread linked to that ticket, and its ticket body
 * opened into the cache before the subscription is released. One site and
 * account holds one connection, so a run after an earlier one reuses the
 * connections it made.
 */
async function connectTrackers(harness: HarnessApp, projectId: string, linkedThreadId: string): Promise<void> {
  const resolvedAt = new Date(Date.now() - 24 * 3600_000).toISOString();
  await seedFakeJira(harness, {
    projects: [],
    boards: [{ id: 2, name: 'WEB kanban', type: 'kanban', project: 'WEB', columns: [{ name: 'To Do', statuses: ['10000'] }] }],
    issues: [
      { id: '10104', key: 'WEB-4', project: 'WEB', type: '10000', status: '10001', summary: 'Top-up epic' },
      {
        id: '10105',
        key: 'WEB-5',
        project: 'WEB',
        type: '10001',
        status: '10002',
        summary: 'Assigned story under epic',
        sprints: [1],
        assignee: 'acc-user1',
        parent: '10104',
        priority: '2',
        labels: ['topup'],
        resolved: resolvedAt,
        description: {
          type: 'doc',
          version: 1,
          content: [{ type: 'paragraph', content: [{ type: 'text', text: 'Top-up ticket body.' }] }],
        },
      },
    ],
  });
  const connections = await harness.rpc<TrackerConnection[]>('TrackerConnections');
  // A connection's site is the https origin the app made of the one given.
  const jira = connections.find((c) => c.kind === 'jira' && c.site === `https://${JIRA_SITE}` && c.account === JIRA_ACCOUNT)
    ?? await harness.rpc<TrackerConnection>('AddTrackerConnection', { kind: 'jira', site: JIRA_SITE, account: JIRA_ACCOUNT });
  // The token a person would paste into the key file the app named.
  await writeFile(jira.keyFilePath, JIRA_TOKEN, { mode: 0o600 });
  const verified = await harness.rpc<TrackerConnection>('VerifyTrackerConnection', jira.id);
  if (verified.problem) throw new Error(`the fake Jira refused the connection: ${JSON.stringify(verified.problem)}`);
  await harness.rpc('SetTrackerConnectionTokenExpiry', jira.id, Date.now() + 90 * 24 * 3600_000);
  if (!connections.some((c) => c.parentId === jira.id)) {
    await harness.rpc('AddTrackerConnection', { kind: 'tempo', site: '', parentId: jira.id });
  }
  if (!connections.some((c) => c.kind === 'linear')) {
    const linear = await harness.rpc<TrackerConnection>('AddTrackerConnection', { kind: 'linear', site: 'example' });
    await harness.rpc('RenameTrackerConnection', linear.id, 'Top-up Linear');
    await harness.rpc('SetTrackerConnectionEnabled', linear.id, false);
  }
  // Built from the list the project holds: a run after an earlier one at
  // this version reuses its project.
  const listed = await harness.rpc<Array<{ connection: string; board: string; opens_first: boolean }>>('ProjectTrackerBoards', projectId);
  const built = listed.map(({ connection, board, opens_first }) => ({ connection, board, opens_first }));
  await harness.rpc('SetProjectTrackerBoards', projectId, built, [
    { connection: jira.id, board: BOARD_ID, opens_first: true, name: 'WEB board', tracker_project: 'WEB' },
    { connection: jira.id, board: '2', opens_first: false, name: 'WEB kanban', tracker_project: 'WEB' },
  ]);

  // The scrum board read into the mirror as a client opening it reads it
  // (tracker-board-wire.spec.ts). A refresh returns once its read ran
  // (structure, delta, reconcile and history), so the rows the corpus
  // keeps are written by answers, never by a tick's timing. A refresh the
  // tracker refused also returns, over the rows an earlier run left, so
  // the board's sync state is what says this read ran and was answered.
  const sprint = [{ kind: 'sprint', sprint: SPRINT_ID }];
  const sub = await harness.rpc<{ id: string }>('SubscribeTrackerBoard', projectId, jira.id, BOARD_ID, sprint, true);
  const asked = Date.now();
  await harness.rpc('RefreshTrackerSubscription', sub.id);
  type Rows = { rows: Array<{ card: { key: string } }> };
  const view = await harness.rpc<{ name: string; sync: { read_at?: number; failure?: unknown }; sections: Rows[] }>('TrackerBoard', sub.id, sprint);
  const keys = (page: Rows) => page.rows.map((r) => r.card.key).sort();
  if (view.sync.failure !== undefined || (view.sync.read_at ?? 0) < asked) {
    throw new Error(`the fake Jira's board was not read: its sync state is ${JSON.stringify(view.sync)}`);
  }
  if (view.name !== 'WEB board' || keys(view.sections[0]).join() !== 'WEB-1,WEB-2,WEB-5') {
    throw new Error(`the fake Jira's board read as ${view.name} with sprint rows ${keys(view.sections[0]).join()}`);
  }
  const backlog = await harness.rpc<Rows>('TrackerSectionRows', sub.id, { kind: 'backlog' }, null);
  if (keys(backlog).join() !== 'WEB-3') throw new Error(`the fake Jira's backlog read as ${keys(backlog).join()}`);
  await harness.rpc('ReleaseTrackerSubscription', sub.id);

  // Link a top-up thread to WEB-5 and open its ticket body into the cache,
  // then release the subscription so no transient open-ticket row stays live.
  await harness.rpc('SetThreadTicket', linkedThreadId, { kind: 'jira', site: verified.site, issueId: '10105' });
  const ticketSub = await harness.rpc<{ id: string; seq: number }>('SubscribeTrackerTicket', jira.id, '10105', true);
  await harness.rpc('RefreshTrackerSubscription', ticketSub.id);
  const ticket = await harness.rpc<{ loaded: boolean; detail?: { card: { key: string } } }>('TrackerTicket', ticketSub.id);
  if (!ticket.loaded || ticket.detail?.card.key !== 'WEB-5') {
    throw new Error(`the fake Jira ticket WEB-5 did not load: ${JSON.stringify(ticket)}`);
  }
  await harness.rpc('ReleaseTrackerSubscription', ticketSub.id);
}

/**
 * Stages a tiny synthetic Claude session transcript inside the harness's
 * disposable home directory and imports it into `projectPath` through the
 * real session import flow.
 */
async function importSyntheticSession(harness: HarnessApp, projectPath: string, version: string, nonce: string): Promise<string> {
  const home = harness.bootstrap.homeDir;
  if (!home) throw new Error('top-up: harness carries no homeDir for synthetic session import');
  const sessionId = randomUUID();
  const dir = path.join(home, '.claude', 'projects', `-topup-import-${nonce}`);
  await mkdir(dir, { recursive: true });
  const at = (offset: number) => new Date(1_700_000_000_000 + offset).toISOString();
  const prompt = `Top-up v${version}: inspect imported session (${nonce})`;
  const toolUseId = `toolu_topup_${nonce}`;
  const rows = [
    {
      type: 'user',
      uuid: `imp-u1-${nonce}`,
      parentUuid: null,
      isSidechain: false,
      timestamp: at(0),
      cwd: projectPath,
      gitBranch: 'main',
      message: { role: 'user', content: prompt },
    },
    {
      type: 'assistant',
      uuid: `imp-a1-${nonce}`,
      parentUuid: `imp-u1-${nonce}`,
      isSidechain: false,
      timestamp: at(1_000),
      cwd: projectPath,
      message: {
        role: 'assistant',
        id: `msg-imp-1-${nonce}`,
        model: 'claude-sonnet-4-5',
        content: [
          { type: 'thinking', thinking: 'Checking the synthetic README.' },
          { type: 'tool_use', id: toolUseId, name: 'Read', input: { file_path: path.join(projectPath, 'README.md') } },
        ],
        usage: { input_tokens: 12, output_tokens: 8, cache_read_input_tokens: 4, cache_creation_input_tokens: 3 },
      },
    },
    {
      type: 'user',
      uuid: `imp-u2-${nonce}`,
      parentUuid: `imp-a1-${nonce}`,
      isSidechain: false,
      timestamp: at(2_000),
      cwd: projectPath,
      gitBranch: 'main',
      message: {
        role: 'user',
        content: [{ type: 'tool_result', tool_use_id: toolUseId, content: `# Top-up v${version}\nSynthetic imported content.\n` }],
      },
    },
    {
      type: 'assistant',
      uuid: `imp-a2-${nonce}`,
      parentUuid: `imp-u2-${nonce}`,
      isSidechain: false,
      timestamp: at(3_000),
      cwd: projectPath,
      message: {
        role: 'assistant',
        id: `msg-imp-2-${nonce}`,
        model: 'claude-sonnet-4-5',
        content: [{ type: 'text', text: `Checked the top-up v${version} README.` }],
        usage: { input_tokens: 20, output_tokens: 6 },
      },
    },
    { type: 'last-prompt', leafUuid: `imp-a2-${nonce}`, lastPrompt: prompt },
  ];
  await writeFile(path.join(dir, `${sessionId}.jsonl`), rows.map((row) => JSON.stringify(row)).join('\n') + '\n');

  const scan = await harness.rpc<{ rows: Array<{ id: string; sessionId: string }> }>('ListImportableSessions', { forceRefresh: true });
  const entry = scan.rows.find((candidate) => candidate.sessionId === sessionId);
  if (!entry) throw new Error(`top-up: ListImportableSessions did not find synthetic session ${sessionId}`);
  const run = await harness.rpc<{ importId: string }>('ImportSessions', { ids: [entry.id] });
  const done = await harness.waitForEvent<{ importId: string; done?: boolean; error?: string }>(
    'session-import:progress', (frame) => frame.importId === run.importId && frame.done === true, TURN_TIMEOUT_MS);
  if (done.error) throw new Error(`top-up: ImportSessions failed: ${done.error}`);

  const { dbPath } = await harness.rpc<{ dbPath: string }>('HarnessInfo');
  const imported = await dbQuery<{ id: string }>(
    dbPath,
    `SELECT id FROM threads WHERE session_ref = '${sessionId.replaceAll("'", "''")}' AND import_source <> '' LIMIT 1`,
  );
  if (imported.length !== 1) throw new Error(`top-up: imported thread for ${sessionId} was not persisted`);
  return imported[0].id;
}

/** The chat-bar settings the top-up's draft threads carry, one thread each. */
const THREAD_VARIANTS: Array<{ title: string; provider?: 'claude' | 'codex'; model?: string; options: Record<string, unknown> }> = [
  { title: 'plan, read-only, high effort', options: { mode: 'plan', runtimeMode: 'read-only', reasoningEffort: 'high' } },
  { title: 'fast mode, low effort, compaction overrides', options: { fastMode: true, reasoningEffort: 'low', autoCompactStandardPercent: 70, autoCompactExtendedPercent: 85 } },
  { title: 'medium effort, auto-accept edits', options: { reasoningEffort: 'medium', runtimeMode: 'auto-accept-edits' } },
  { title: 'max effort, auto', options: { reasoningEffort: 'max', runtimeMode: 'auto' } },
  { title: 'codex ultra effort', provider: 'codex', model: ULTRA_CODEX_MODEL, options: { reasoningEffort: 'ultra' } },
  { title: 'codex worktree', provider: 'codex', options: { worktreeBranch: 'topup/worktree', worktreeBaseLocal: true } },
];

/** The top-up's project, seeded with its workflow definitions, or found from an earlier run at this version. */
/**
 * A project whose GitHub origin the forge does not have, so its identity
 * read fails and the row carries an identity error. A checkout with no
 * origin carries none: it is a plain folder.
 */
async function ensureUnverifiedProject(harness: HarnessApp, version: string): Promise<{ created: boolean }> {
  const name = `topup-unverified-v${version}`;
  const rows = (await harness.rpc<Array<{ project: { path: string } }> | null>('ListProjects')) ?? [];
  if (rows.some((row) => path.basename(row.project.path) === name)) return { created: false };
  const seeded = await harness.rpc<{ projects: Array<{ projectId: string; path: string }> }>('HarnessSeed', {
    projects: [{ name, repo: { commits: [{ message: 'init', files: { 'README.md': `# Unverified v${version}\n` } }] } }],
  });
  const [project] = seeded.projects;
  const env = { ...process.env, HOME: path.join(harness.bootstrap.dataRoot, 'home'), GIT_CONFIG_NOSYSTEM: '1' };
  execFileSync('git', ['remote', 'add', 'origin', `https://github.com/ao-corpus/${name}.git`], { cwd: project.path, env, stdio: 'ignore' });
  const refreshed = await harness.rpc<{ identityError?: string }>('RefreshProjectIdentity', project.projectId);
  expect(refreshed.identityError, 'an origin the forge does not have left no identity error').toBeTruthy();
  return { created: true };
}

const TOPUP_FANOUT_YAML = `id: topup-fanout
name: topup-fanout
inputs:
  goal:
    schema:
      type: string
phases:
  - id: fanout
    name: Fan out
    shape: fan-out
    outputs:
      report:
        schema:
          type: string
    fan_out:
      - id: alpha
        provider: claude
        model: claude-opus-4-7
        prompt: topup-fanout-alpha.md
        access: write
        outputs:
          report:
            schema:
              type: string
      - id: beta
        provider: claude
        model: claude-opus-4-7
        prompt: topup-fanout-beta.md
        access: write
        outputs:
          report:
            schema:
              type: string
    join:
      id: merge
      provider: claude
      model: claude-opus-4-7
      prompt: topup-fanout-merge.md
      access: read-only
    gate:
      routes:
        - to: done
cleanup: manual
`;

const TOPUP_FANOUT_PROMPTS: Record<string, string> = {
  'topup-fanout-alpha.md': 'Complete the alpha fan-out unit and return the envelope.',
  'topup-fanout-beta.md': 'Complete the beta fan-out unit and return the envelope.',
  'topup-fanout-merge.md': 'Consolidate {{units}} and return the envelope.',
};

async function ensureTopUpProject(harness: HarnessApp, version: string): Promise<{ projectId: string; projectPath: string; created: boolean }> {
  const name = `topup-v${version}`;
  const rows = (await harness.rpc<Array<{ project: { id: string; path: string; slug: string } }> | null>('ListProjects')) ?? [];
  const existing = rows.find((row) => path.basename(row.project.path) === name);
  if (existing) {
    // A reused project from an earlier release or PR at the same version may
    // predate newly added top-up workflow definitions (such as topup-fanout).
    const configDir = path.join(harness.bootstrap.dataDir, 'projects', existing.project.slug);
    const workflowDir = path.join(configDir, 'workflows');
    await mkdir(workflowDir, { recursive: true });
    await writeFile(path.join(workflowDir, 'topup-fanout.yaml'), TOPUP_FANOUT_YAML, { mode: 0o600 });
    for (const [file, body] of Object.entries(TOPUP_FANOUT_PROMPTS)) {
      await writeFile(path.join(workflowDir, file), body, { mode: 0o600 });
    }
    return { projectId: existing.project.id, projectPath: existing.project.path, created: false };
  }
  const seeded = await seedWorkflowProject(
    harness,
    name,
    [
      { name: 'topup-flow', yaml: singlePhaseWorkflow('topup-flow', '        - to: done', 'write') },
      { name: 'topup-gate', yaml: humanGateWorkflow('topup-gate') },
      { name: 'topup-fanout', yaml: TOPUP_FANOUT_YAML, prompts: TOPUP_FANOUT_PROMPTS },
    ],
    [],
    'base_branch: main\n',
    { 'README.md': `# Top-up v${version}\n` },
  );
  return { projectId: seeded.projectId, projectPath: seeded.path, created: true };
}

async function uploadAttachment(harness: HarnessApp, threadId: string, name: string, mime: string, bytes: Buffer): Promise<string> {
  const ticket = await harness.rpc<string>('MintAttachmentUploadTicket', threadId, name, mime, bytes.length);
  const upload = await fetch(new URL(ticket, harness.url), { method: 'PUT', body: new Uint8Array(bytes) });
  if (upload.status !== 200) throw new Error(`${name}: attachment upload answered ${upload.status}: ${await upload.text()}`);
  return ((await upload.json()) as { id: string }).id;
}

async function awaitWorkflowState(harness: HarnessApp, label: string, itemId: string, state: string, reason?: string): Promise<void> {
  try {
    await harness.waitForEvent<{ itemId: string; to: string; reason?: string }>(
      'workflow:item-state',
      (event) => event.itemId === itemId && event.to === state && (reason === undefined || event.reason === reason),
      WORKFLOW_TIMEOUT_MS,
    );
  } catch (error) {
    const detail = await harness.rpc<{ item: { state: string; reason?: string } }>('WorkflowGetItem', itemId)
      .catch((cause: Error) => ({ item: { state: `unreadable (${cause.message})`, reason: undefined as string | undefined } }));
    throw new Error(`top-up ${label}: the run never reached ${state}${reason ? ` (${reason})` : ''}; ` +
      `it is ${detail.item.state}${detail.item.reason ? ` (${detail.item.reason})` : ''}: ${(error as Error).message}`);
  }
}

/** One live turn of `scenario` in a new thread; returns the thread id once the turn is at rest. */
async function runScenarioTurn(
  harness: HarnessApp,
  projectId: string,
  scenario: TopUpScenario,
  provider: 'claude' | 'codex',
  version: string,
): Promise<string> {
  await harness.rpc('HarnessSetScenario', { name: scenario.name });
  const thread = await harness.rpc<{ id: string }>('CreateThread', {
    projectId,
    title: `Top-up v${version}: ${scenario.name}${scenario.approve === 'deny' ? ' (denied)' : ''}`,
    provider,
    model: MODEL[provider],
    mode: 'chat',
  });
  await harness.startSession(thread.id);
  await harness.waitForEvent<MockEvent>('harness:mock', (ev) => ev.report.kind === 'registered');
  const approval = scenario.approve
    ? harness.waitForEvent<ApprovalEvent>('provider:approval',
      (ev) => ev.action === 'request' && ev.request?.threadId === thread.id, TURN_TIMEOUT_MS)
    : undefined;
  // A session that dies ends its turn when the backend handles the death,
  // after the frames before it: the mock's own exit report travels apart
  // from them and can arrive before the turn has opened.
  const ended = scenario.exits
    ? harness.waitForEvent<{ threadId?: string }>('provider:session_died',
      (ev) => ev.threadId === thread.id, TURN_TIMEOUT_MS)
    : harness.waitForEvent<{ threadId?: string }>('provider:turn_completed',
      (ev) => ev.threadId === thread.id, TURN_TIMEOUT_MS);
  await harness.send(thread.id, `Top-up turn for ${scenario.name}.`);
  if (approval) {
    const pending = await approval;
    await harness.rpc('RespondToApproval', thread.id, { requestId: pending.request!.requestId, decision: scenario.approve });
  }
  await ended;
  await expect.poll(
    async () => (await harness.rpc<{ activeTurn?: unknown }>('GetThreadLiveState', thread.id)).activeTurn,
    { message: `${scenario.name}: the turn did not come to rest`, timeout: TURN_TIMEOUT_MS },
  ).toBeFalsy();
  return thread.id;
}

/** What one thread still runs or owes (HarnessThreadsWorking). */
interface ThreadWork {
  threadId: string;
  activeTurn: boolean;
  pendingSends: boolean;
  waitingOn?: string;
  compacting: boolean;
}

/** The ids of the threads in `harness`'s store: one walk of the threads table's key, about a thousand rows at the release check's scale. */
export function storeThreads(harness: HarnessApp): Set<string> {
  const database = new DatabaseSync(path.join(harness.bootstrap.dataDir, 'agent-overflow.db'), { readOnly: true });
  try {
    return new Set((database.prepare('SELECT id FROM threads').all() as Array<{ id: string }>).map((row) => row.id));
  } finally {
    database.close();
  }
}

/**
 * The open turn rows of the threads a JSON array names, through the
 * partial index of open turns (idx_turns_inflight).
 */
export const OPEN_TURNS_SQL = `SELECT thread_id, turn_index FROM turns
  WHERE thread_id IN (SELECT value FROM json_each(?)) AND completed_at IS NULL
  ORDER BY thread_id, turn_index`;

/**
 * The streaming and running rows of the threads a JSON array names, through
 * the partial index of unsettled rows (idx_items_unsettled), whose predicate
 * the status term repeats so the planner can use it. A background tool
 * call runs past its turn on purpose; a parked stop is history.
 */
export const UNSETTLED_ROWS_SQL = `SELECT thread_id, id, kind, status FROM items
  WHERE thread_id IN (SELECT value FROM json_each(?)) AND status IN ('running', 'streaming')
    AND NOT (kind = 'tool_call' AND is_background = 1)
  ORDER BY thread_id, turn_index, item_index`;

/**
 * assertAtRest fails unless no thread of the top-up's runs or owes a turn,
 * live or in the store: every thread of `harness`'s store but the
 * `inherited` ones, workflow phase threads and the helpers a tool spawned
 * included. The live half is the backend's own answer
 * (HarnessThreadsWorking): an open turn, a message queued or written with
 * its turn still to open, a prompt waiting, or a compaction. The durable
 * half is what the store says, which a reader of the store after the
 * top-up meets, the archive included: an open turn row, or a streaming or
 * running row. The two part when a settlement write fails, since triage
 * ends the live turn either way. Each step waits for the turns it starts
 * and runs this when it returns, so a step that returns mid-turn fails
 * here, naming the step and the thread. The loops, watches and runs the
 * top-up leaves armed or open on purpose are not turns. `step` names the
 * caller in the failure.
 */
export async function assertAtRest(harness: HarnessApp, step: string, inherited: Set<string>): Promise<void> {
  const own = [...storeThreads(harness)].filter((id) => !inherited.has(id));
  if (own.length === 0) return;
  const working = await harness.rpc<ThreadWork[]>('HarnessThreadsWorking', own);
  const database = new DatabaseSync(path.join(harness.bootstrap.dataDir, 'agent-overflow.db'), { readOnly: true });
  const lines: string[] = [];
  try {
    const ids = JSON.stringify(own);
    const open = database.prepare(OPEN_TURNS_SQL).all(ids) as Array<{ thread_id: string; turn_index: number }>;
    const unsettled = database.prepare(UNSETTLED_ROWS_SQL).all(ids) as Array<{ thread_id: string; id: string; kind: string; status: string }>;
    if (working.length === 0 && open.length === 0 && unsettled.length === 0) return;
    const title = (threadId: string) =>
      (database.prepare('SELECT title FROM threads WHERE id = ?').get(threadId) as { title: string } | undefined)?.title ?? '(no row)';
    const name = (threadId: string) => `"${title(threadId)}" (${threadId})`;
    for (const work of working) {
      const what = [
        work.activeTurn ? 'a turn is open' : '',
        work.pendingSends ? 'a message is queued or its turn is still to open' : '',
        work.waitingOn ? `an ${work.waitingOn} waits` : '',
        work.compacting ? 'it is compacting' : '',
      ].filter(Boolean);
      lines.push(`  - ${name(work.threadId)}: ${what.join(', ')}`);
    }
    for (const row of open) lines.push(`  - ${name(row.thread_id)}: turn ${row.turn_index} is open in the store`);
    for (const row of unsettled) lines.push(`  - ${name(row.thread_id)}: ${row.kind} row ${row.id} is ${row.status} in the store`);
  } finally {
    database.close();
  }
  throw new Error(`top-up step ${step} returned while a turn of its own still runs or is owed, live or in the store; ` +
    `it waits for each turn it starts to end:\n${lines.join('\n')}`);
}
