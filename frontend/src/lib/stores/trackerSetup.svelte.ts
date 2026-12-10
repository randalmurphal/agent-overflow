// A project's tracker setup file as this window holds it (the Status
// groups page, every ticket of the project and its Start work form), and
// the one way it is changed. One entry per project, held while a surface
// holds it, keyed by the project: the project route takes each call to its
// computer.
//
// The held view is read when the first surface holds it, again on
// `tracker:setup_updated` from the project's computer and when that
// computer connects again (after the save, when a save is running), and is
// replaced by the `stored` of every save's answer. An edit is built only from a view known to be the stored one
// (`current`): one that a read or a save answered with no failure since.
// A failed read keeps the view it had; a failed first read holds none.
//
// A save (`editTrackerSetup`) applies a transform of the held setup and
// sends it with the held revision, so it carries every section and every
// site's entry it does not change, and the computer keeps the sections a
// newer build saved. Its outcome is the computer's: `saved`, or `refused`
// with the computer's sentence when the file moved since (the view is then
// the one stored); any failure (the write may or may not have happened,
// a section a newer build saved, a setup the computer refuses) rejects
// with the computer's error and reads again, and never reports saved. One
// save runs at a time for a project. A save with no surface holding the
// project holds it for the save's length.
//
// The status marks of the project's tickets read its status groups from
// the held setup (`trackerRegroupsOf`): the ticket screen holds its
// project's, the thread rows and header theirs (`threadLinkMarks`).
//
// The pages' statuses (`ProjectTrackerStatuses`) are held the same way,
// read on hold, on the event and on reconnect: the statuses the setup
// regroups off the boards, and the places its Start work defaults name,
// are part of their answer.
//
// The Points and credit page's boards with the pace of each Jira board
// (`ProjectTrackerPace`) are held the same way as the statuses: read on
// hold, on the event and on reconnect, since the unit it is in and the
// status groups it counts done by are the setup's.
//
// The Fields page's fields to pin are held by site
// (`ProjectTrackerSiteFields`), each its own read, so a site that fails
// or stalls holds up no other: read on hold, on reconnect and on the
// site's Try again. A tracker read, which no change of the setup moves;
// the page holds a site again when the connections that reach it change.
//
// The Time screen's support tickets of a board (`ProjectTrackerSupport`)
// are held by the project, the board and the week's issues, read on hold,
// on the event and on reconnect: which tickets are support and the hours
// a point are the setup's, read from the board's copy on its computer.
//
// The Points and credit page's forge accounts of a connection
// (`TrackerForgeAccounts`) are held by the computer and the connection,
// read on hold, on reconnect and on Read again: this computer's copy of
// who each account is, which its own background reads move and no event
// tells a page. A person's word on an account (`SetTrackerForgeAccount`)
// answers the list as it then is; the words of a connection are sent one
// at a time, and a read asked for meanwhile runs once they have settled,
// so no answer older than a word lands over it.
//
// The Time page's check of its tickets (`TrackerLookup`) is held by the
// connection asked and the keys, one read for every ticket of a
// connection, read on hold, on reconnect and on Try again: the page's
// computer's tracker read, which a new ticket makes a new read of.

import { SvelteSet } from 'svelte/reactivity';
import type { AgentRules, BoardPace, CreditRules, ForgeAccountInput, ForgeAccountsView, LookupView, PinField, ProjectStatuses, Setup, SetupView, SiteStatuses, StartPlace, SupportView, TimeTicket, UserListView } from '../../../bindings/agent-overflow/internal/trackerapp/models';
import { ProjectTrackerPace, ProjectTrackerSetup, ProjectTrackerSiteFields, ProjectTrackerStatuses, ProjectTrackerSupport, SetProjectTrackerSetup, SetTrackerForgeAccount, TrackerForgeAccounts, TrackerLookup, TrackerPeople } from './bindings';
import { withBackendTarget } from '../transport/backends';
import { HOME_BACKEND, type BackendKey } from '../transport/backendKey';
import { projectBackend } from '../transport/entityIndex';
import { hasScope, pageGrantsResolved } from '../transport/scopes';
import { onBackendStatusChange } from './transportStatus.svelte';
import { ignoreRejection } from '../utils/ignoreFailure';
import { onTrackerSetupUpdated } from './trackerBoardEvents';
import { createTrackerHolds, type TrackerHold } from './trackerHolds.svelte';
import { createStore } from '../utils/store.svelte';
import type { Regroups } from './statusMarkGroup';

/** A held read: its answer, whether it is the stored one, its failure. */
abstract class HeldRead<T> {
  value = $state<T | null>(null);
  /** A read or a save answered, and nothing failed since. */
  current = $state(false);
  /** The last read's failure, cleared by the next read that answers. */
  error = $state<unknown>(null);
  /** Bumped by every read start and every save, so only the newest lands. */
  protected generation = 0;
  /** The newest read while it runs. */
  protected reading: Promise<void> | null = null;

  constructor(readonly project: string) {}

  protected abstract call(): Promise<T>;

  /** The project's computer, when this window knows it. */
  backend(): BackendKey | undefined {
    return projectBackend(this.project);
  }

  read(): Promise<void> {
    const reading = this.readOnce();
    this.reading = reading;
    void reading.finally(() => {
      if (this.reading === reading) this.reading = null;
    });
    return reading;
  }

  private async readOnce(): Promise<void> {
    const generation = ++this.generation;
    const backend = this.backend();
    if (backend === HOME_BACKEND) await pageGrantsResolved();
    if (generation !== this.generation) return;
    if (backend !== undefined && !hasScope('tracker:read', backend)) {
      this.error = new Error("This device may not read this project's tracker setup on its computer.");
      this.current = false;
      return;
    }
    try {
      const value = await this.call();
      if (generation !== this.generation) return;
      this.settle(value);
    } catch (err) {
      if (generation !== this.generation) return;
      // A dropped connection included: the reconnect reads again, and
      // until a read answers nothing is built from this value.
      this.error = err;
      this.current = false;
    }
  }

  protected settle(value: T): void {
    this.value = value;
    this.error = null;
    this.current = true;
  }
}

class HeldSetup extends HeldRead<SetupView> {
  saving = $state(false);
  /** Each site's statuses the setup regroups, by `siteKey`. */
  readonly regroups = $derived(regroupsOf(this.value));
  /** A change was told while a save ran: read once it has settled. */
  readOwed = false;

  protected call(): Promise<SetupView> {
    return ProjectTrackerSetup(this.project);
  }

  async save(edit: SetupEdit): Promise<SetupSaveOutcome> {
    if (this.saving) throw new Error("The project's tracker setup is still saving; try again once it has saved.");
    // Reserved before the first await: a second save waiting on the same
    // read would otherwise send too.
    this.saving = true;
    try {
      if (!this.current) await (this.reading ?? this.read());
      const view = this.value;
      if (!this.current || !view) throw this.error ?? new Error("The project's tracker setup could not be read; try again once it shows.");
      return await this.send(view, edit);
    } finally {
      this.saving = false;
      if (this.readOwed) {
        this.readOwed = false;
        void this.read();
      }
    }
  }

  private async send(view: SetupView, edit: SetupEdit): Promise<SetupSaveOutcome> {
    const generation = ++this.generation;
    try {
      const answer = await SetProjectTrackerSetup(this.project, view.revision, edit(view.setup));
      if (generation === this.generation) this.settle(answer.stored);
      if (answer.saved) return { kind: 'saved' };
      // The computer names why with every refusal (setupChangedSentence).
      return { kind: 'refused', sentence: answer.refused ?? "this change was not saved: the project's tracker setup changed after it was read; it is shown as it is now" };
    } catch (err) {
      // The file may hold the change or not: read what it holds.
      if (generation === this.generation) {
        this.current = false;
        this.readOwed = true;
      }
      throw err;
    }
  }
}

class HeldStatuses extends HeldRead<ProjectStatuses> {
  protected call(): Promise<ProjectStatuses> {
    return ProjectTrackerStatuses(this.project);
  }
}

class HeldPace extends HeldRead<BoardPace[]> {
  protected call(): Promise<BoardPace[]> {
    return ProjectTrackerPace(this.project);
  }
}

class HeldSiteFields extends HeldRead<PinField[]> {
  constructor(project: string, readonly tracker: string, readonly site: string) {
    super(project);
  }

  protected call(): Promise<PinField[]> {
    return ProjectTrackerSiteFields(this.project, this.tracker, this.site);
  }
}

class HeldSupport extends HeldRead<SupportView> {
  constructor(project: string, readonly connection: string, readonly board: string, readonly issues: readonly string[]) {
    super(project);
  }

  protected call(): Promise<SupportView> {
    return ProjectTrackerSupport(this.project, this.connection, this.board, [...this.issues]);
  }
}

class HeldTicketCheck extends HeldRead<LookupView> {
  constructor(project: string, readonly on: BackendKey, readonly connection: string, readonly keys: readonly string[]) {
    super(project);
  }

  override backend(): BackendKey {
    return this.on;
  }

  protected call(): Promise<LookupView> {
    return withBackendTarget(this.on, () => TrackerLookup(this.connection, [...this.keys]));
  }
}

class HeldForgeAccounts extends HeldRead<ForgeAccountsView> {
  /** The accounts whose word is being sent, by `forgeAccountKey`. */
  readonly saving = new SvelteSet<string>();
  /** A read is out. */
  busy = $state(false);
  private words: Promise<void> = Promise.resolve();
  private readOwed = false;

  constructor(project: string, readonly on: BackendKey, readonly connection: string) {
    super(project);
  }

  override backend(): BackendKey {
    return this.on;
  }

  protected call(): Promise<ForgeAccountsView> {
    return withBackendTarget(this.on, () => TrackerForgeAccounts(this.connection));
  }

  override read(): Promise<void> {
    if (this.saving.size > 0) {
      this.readOwed = true;
      return this.words;
    }
    this.busy = true;
    const reading = super.read();
    void reading.finally(() => {
      if (this.reading === null) this.busy = false;
    });
    return reading;
  }

  say(word: ForgeAccountInput): Promise<void> {
    const key = forgeAccountKey(word.host, word.login);
    if (this.saving.has(key)) return Promise.reject(new Error('This account is still saving; try again once it has saved.'));
    this.saving.add(key);
    const sent = this.words.then(() => this.send(word));
    this.words = ignoreRejection(sent, 'observed-elsewhere').finally(() => {
      this.saving.delete(key);
      if (this.saving.size === 0 && this.readOwed) {
        this.readOwed = false;
        void this.read();
      }
    });
    return sent;
  }

  private async send(word: ForgeAccountInput): Promise<void> {
    // A read out when the word is sent does not land over its answer.
    const generation = ++this.generation;
    try {
      const view = await withBackendTarget(this.on, () => SetTrackerForgeAccount(this.connection, word));
      if (generation === this.generation) this.settle(view);
    } catch (err) {
      // The computer may hold the word or not: read what it holds.
      this.readOwed = true;
      throw err;
    }
  }
}

// None leaves with its computer: an entry goes when its last holder
// releases it.
const store = createStore();
const setups = store.collection(createTrackerHolds<string, HeldSetup>());
const forgeAccounts = store.collection(createTrackerHolds<string, HeldForgeAccounts>());
const statuses = store.collection(createTrackerHolds<string, HeldStatuses>());
const paces = store.collection(createTrackerHolds<string, HeldPace>());
const fields = store.collection(createTrackerHolds<string, HeldSiteFields>());
const checks = store.collection(createTrackerHolds<string, HeldTicketCheck>());
const supports = store.collection(createTrackerHolds<string, HeldSupport>());

/** A project's setup as a surface shows it. */
export interface TrackerSetupState {
  /** The setup as last read or saved; null until a read answers. */
  readonly view: SetupView | null;
  /** An edit can be built from the view: it is the stored one. */
  readonly current: boolean;
  /** The last read's failure; null when it answered. */
  readonly error: unknown;
  readonly saving: boolean;
}

const NO_SETUP: TrackerSetupState = { view: null, current: false, error: null, saving: false };

/** Holds `project`'s setup while the caller shows it, reading it now; the
 * returned function releases the hold. */
export function acquireTrackerSetup(project: string): () => void {
  return holdSetup(project).release;
}

function holdSetup(project: string): TrackerHold<HeldSetup> {
  return setups.hold(project, () => new HeldSetup(project));
}

/** `project`'s setup as held; nothing while none is held. Reactive. */
export function trackerSetupOf(project: string): TrackerSetupState {
  const entry = setups.get(project);
  return entry ? { view: entry.value, current: entry.current, error: entry.error, saving: entry.saving } : NO_SETUP;
}

/** The statuses `project`'s setup puts in another group than the
 * tracker's on `tracker`'s site `site`, while its setup is held and read;
 * none otherwise. Reactive. */
export function trackerRegroupsOf(project: string, tracker: string, site: string): Regroups | undefined {
  return setups.get(project)?.regroups.get(siteKey(tracker, site));
}

function siteKey(tracker: string, site: string): string {
  return `${tracker}\u0000${site}`;
}

function regroupsOf(view: SetupView | null): ReadonlyMap<string, Regroups> {
  const out = new Map<string, Regroups>();
  for (const entry of view?.setup.status_groups ?? []) {
    out.set(siteKey(entry.tracker, entry.site), new Map(Object.entries(entry.statuses) as [string, string][]));
  }
  return out;
}

/** Reads `project`'s setup again if a surface holds it. */
export function refreshTrackerSetup(project: string): Promise<void> {
  return setups.get(project)?.read() ?? Promise.resolve();
}

/** A change of a setup: the whole setup to save, built from the held one. */
export type SetupEdit = (setup: Setup) => Setup;

/** A save's outcome, as the computer answered it. */
export type SetupSaveOutcome =
  | { readonly kind: 'saved' }
  /** The file moved since it was read: nothing was saved, and the held
   * view is the one stored. `sentence` is the computer's, as Go words it
   * (lower case, no closing period). */
  | { readonly kind: 'refused'; readonly sentence: string };

/** Saves `edit` of `project`'s held setup. Rejects with the computer's
 * error when the save failed, whatever the file holds after it, and while
 * an earlier save of the project runs. */
export async function editTrackerSetup(project: string, edit: SetupEdit): Promise<SetupSaveOutcome> {
  const { entry, release } = holdSetup(project);
  try {
    return await entry.save(edit);
  } finally {
    release();
  }
}

/** The groups a status may be put in, as the setup names them. */
export const STATUS_GROUPS = ['backlog', 'todo', 'in_progress', 'done', 'canceled', 'left_out'] as const;
export type StatusGroup = (typeof STATUS_GROUPS)[number];

/** `setup` with status `status` of a site in `group`, or back in the
 * tracker's group (its entry removed) for null; a site left regrouping
 * nothing is dropped. */
export function withStatusGroup(setup: Setup, tracker: string, site: string, status: string, group: StatusGroup | null): Setup {
  const entries = setup.status_groups ?? [];
  const at = entries.findIndex((e) => e.tracker === tracker && e.site === site);
  const statuses: { [id: string]: string | undefined } = { ...(at >= 0 ? entries[at].statuses : {}) };
  if (group === null) delete statuses[status];
  else statuses[status] = group;
  const others = entries.filter((_, i) => i !== at);
  return { ...setup, status_groups: Object.keys(statuses).length > 0 ? [...others, { tracker, site, statuses }] : others };
}

/** A project's statuses as the Status groups and Starting work pages
 * show them. */
export interface TrackerStatusesState {
  readonly sites: readonly SiteStatuses[] | null;
  readonly places: readonly StartPlace[] | null;
  readonly error: unknown;
}

const NO_STATUSES: TrackerStatusesState = { sites: null, places: null, error: null };

/** Holds `project`'s statuses while the caller shows them, reading them
 * now; the returned function releases the hold. */
export function acquireTrackerStatuses(project: string): () => void {
  return statuses.hold(project, () => new HeldStatuses(project)).release;
}

/** `project`'s statuses as held. Reactive. */
export function trackerStatusesOf(project: string): TrackerStatusesState {
  const entry = statuses.get(project);
  return entry ? { sites: entry.value?.sites ?? null, places: entry.value?.places ?? null, error: entry.error } : NO_STATUSES;
}

/** Reads `project`'s statuses again if a surface holds them. */
export function refreshTrackerStatuses(project: string): Promise<void> {
  return statuses.get(project)?.read() ?? Promise.resolve();
}

/** A project's boards with the pace of each Jira board, as the Points
 * and credit page shows them. */
export interface TrackerPaceState {
  readonly boards: readonly BoardPace[] | null;
  readonly error: unknown;
}

const NO_PACE: TrackerPaceState = { boards: null, error: null };

/** Holds `project`'s pace while the caller shows it, reading it now; the
 * returned function releases the hold. */
export function acquireTrackerPace(project: string): () => void {
  return paces.hold(project, () => new HeldPace(project)).release;
}

/** `project`'s pace as held. Reactive. */
export function trackerPaceOf(project: string): TrackerPaceState {
  const entry = paces.get(project);
  return entry ? { boards: entry.value, error: entry.error } : NO_PACE;
}

/** Reads `project`'s pace again if a surface holds it. */
export function refreshTrackerPace(project: string): Promise<void> {
  return paces.get(project)?.read() ?? Promise.resolve();
}

/** A site's fields to pin as the Fields page shows them. */
export interface TrackerSiteFieldsState {
  readonly fields: readonly PinField[] | null;
  readonly error: unknown;
}

const NO_FIELDS: TrackerSiteFieldsState = { fields: null, error: null };

/** The held read of `site`'s fields for `project`'s page; `holds` names
 * what it was read under (the connections that reach the site), so a
 * change of them is a new read. */
function siteFieldsKey(project: string, tracker: string, site: string, holds: string): string {
  return `${project}\u0000${tracker}\u0000${site}\u0000${holds}`;
}

/** Holds `site`'s fields to pin for `project` while the caller shows them,
 * reading them now; the returned function releases the hold. A new
 * `holds` is a new read. */
export function acquireTrackerSiteFields(project: string, tracker: string, site: string, holds: string): () => void {
  return fields.hold(siteFieldsKey(project, tracker, site, holds), () => new HeldSiteFields(project, tracker, site)).release;
}

/** `site`'s fields to pin for `project` as held. Reactive. */
export function trackerSiteFieldsOf(project: string, tracker: string, site: string, holds: string): TrackerSiteFieldsState {
  const entry = fields.get(siteFieldsKey(project, tracker, site, holds));
  return entry ? { fields: entry.value, error: entry.error } : NO_FIELDS;
}

/** Reads `site`'s fields for `project` again if a surface holds them. */
export function refreshTrackerSiteFields(project: string, tracker: string, site: string, holds: string): Promise<void> {
  return fields.get(siteFieldsKey(project, tracker, site, holds))?.read() ?? Promise.resolve();
}

/** An Agents setting of a project: Change tickets, or Ask before
 * changing several at once. */
export type AgentRule = keyof AgentRules;

/** Whether the setup's Agents settings turn `rule` on: absent is on, the
 * app's built-in rule. */
export function agentRuleOn(setup: Setup | null | undefined, rule: AgentRule): boolean {
  return setup?.agents?.[rule] !== false;
}

/** `setup` with Agents setting `rule` on or off. The computer stores a
 * rule turned on as none (trackerapp's validateSetup). */
export function withAgentRule(setup: Setup, rule: AgentRule, on: boolean): Setup {
  return { ...setup, agents: { ...setup.agents, [rule]: on } };
}

/** The roles a project's time settings name a ticket for. */
export type TimeTicketRole = 'meetings' | 'time_off';

/** `setup` with the ticket `role`'s time goes on, or none for null. */
export function withTimeTicket(setup: Setup, role: TimeTicketRole, ticket: TimeTicket | null): Setup {
  return { ...setup, time: { ...setup.time, [role]: ticket } };
}

/** Whether the setup keeps an agent's time draft off epics: absent is
 * on, the app's built-in rule (trackerapp.TimeSettings.RefusesEpics). */
export function neverEpicsOn(setup: Setup | null | undefined): boolean {
  return setup?.time?.never_epics !== false;
}

/** `setup` with Never log to an epic on or off. The computer stores it
 * turned on as none (trackerapp's validateSetup). */
export function withNeverEpics(setup: Setup, on: boolean): Setup {
  return { ...setup, time: { ...setup.time, never_epics: on } };
}

/** Whether the project counts its Jira boards' tickets in place of their
 * estimates: absent counts the estimates (trackerapp.Estimates). */
export function countsTickets(setup: Setup | null | undefined): boolean {
  return setup?.estimates?.count === 'tickets';
}

/** `setup` counting tickets or the boards' estimates. The computer stores
 * the estimates as none (trackerapp's checkEstimates). */
export function withCountTickets(setup: Setup, on: boolean): Setup {
  return { ...setup, estimates: { ...setup.estimates, count: on ? 'tickets' : 'estimates' } };
}

/** Whether the project's tickets offer planning poker: absent is on. */
export function pokerOn(setup: Setup | null | undefined): boolean {
  return setup?.estimates?.poker !== false;
}

/** `setup` with planning poker on or off. The computer stores it turned
 * on as none. */
export function withPoker(setup: Setup, on: boolean): Setup {
  return { ...setup, estimates: { ...setup.estimates, poker: on } };
}

/** The support read of `issues` on `project`'s `board` of `connection`. */
function supportKey(project: string, connection: string, board: string, issues: readonly string[]): string {
  return [project, connection, board, ...issues].join('\u0000');
}

/** Holds which of `issues` are support tickets of `project` on `board`
 * of `connection` while the caller shows them, reading them now; the
 * returned function releases the hold. Other issues are a new read. */
export function acquireTrackerSupport(project: string, connection: string, board: string, issues: readonly string[]): () => void {
  return supports.hold(supportKey(project, connection, board, issues), () => new HeldSupport(project, connection, board, issues)).release;
}

/** Which of a week's issues are support tickets as a surface shows it. */
export interface TrackerSupportState {
  /** The support tickets, the hours a point and the unit; null before a
   * read answers or while the last read failed, when the screen shows no
   * line. */
  readonly support: SupportView | null;
  /** The last read's failure; null when it answered. */
  readonly error: unknown;
}

const NO_SUPPORT: TrackerSupportState = { support: null, error: null };

/** Which of `issues` are support tickets as held. Reactive. */
export function trackerSupportOf(project: string, connection: string, board: string, issues: readonly string[]): TrackerSupportState {
  const entry = supports.get(supportKey(project, connection, board, issues));
  if (!entry) return NO_SUPPORT;
  return { support: entry.error == null ? entry.value : null, error: entry.error };
}

/** Reads which of `issues` are support tickets again if a surface holds
 * them: the surface's Refresh, its retry, and a change of the board's
 * mirror, which can make a ticket support or not (an estimate, a label, a
 * type, the board's rows). */
export function refreshTrackerSupport(project: string, connection: string, board: string, issues: readonly string[]): Promise<void> {
  return supports.get(supportKey(project, connection, board, issues))?.read() ?? Promise.resolve();
}

/** The least time between two reads of a week's support tickets that the
 * board's changes ask for, as a dashboard's counts. */
export const SUPPORT_CHANGE_INTERVAL_MS = 5_000;

/** Whether the project counts credit: its credit section is on. A
 * project with no section reads as off (trackerapp's heldSetup.credit). */
export function creditOn(setup: Setup | null | undefined): boolean {
  return setup?.credit?.on === true;
}

/** `setup` counting credit or not. Off keeps the rules, the snapshots
 * and the support picks, so on again loses nothing. */
export function withCreditOn(setup: Setup, on: boolean): Setup {
  return { ...setup, credit: { ...setup.credit!, on } };
}

/** One change to the credit rules, as the person chose it: a value to
 * set, or whether a review action counts. It holds no step relative to a
 * snapshot's own value, so every snapshot it is made in ends with the
 * value chosen. */
export type CreditChange =
  | { readonly review_share: number }
  | { readonly review_need: number }
  | { readonly hours_per_point: number }
  | { readonly action: string; readonly on: boolean };

function withCreditChange(r: CreditRules, change: CreditChange): CreditRules {
  if (!('action' in change)) return { ...r, ...change };
  const actions = r.review_actions.filter((a) => a !== change.action);
  if (change.on) actions.push(change.action);
  // Fewer actions lower the number needed to the actions left.
  return { ...r, review_actions: actions, review_need: Math.min(r.review_need, actions.length) };
}

/** `setup` with `change` made to its credit rules: for every sprint, in
 * each snapshot, each keeping when it took effect; else from this sprint,
 * as a new newest snapshot with no time, which the computer stamps from
 * the save (trackerapp's stampCredit). For every sprint, an earlier
 * snapshot that counts fewer kinds of action than the number needed
 * needs all it counts, since the page's bound is the newest snapshot's. */
export function withCreditRules(setup: Setup, change: CreditChange, everySprint: boolean): Setup {
  const credit = setup.credit!;
  const newest = credit.rules.length - 1;
  const rules = everySprint
    ? credit.rules.map((r, i) => withCreditChange(r, i < newest && 'review_need' in change
      ? { review_need: Math.min(change.review_need, r.review_actions.length) } : change))
    : [...credit.rules, { ...withCreditChange(credit.rules[credit.rules.length - 1], change), from: undefined }];
  return { ...setup, credit: { ...credit, rules } };
}

/** Whether turning review action `action` off would leave a snapshot of
 * `rules` that the change reaches counting none: the newest, and for
 * every sprint each earlier one. The computer refuses such a rule. */
export function creditActionIsLast(rules: readonly CreditRules[], action: string, everySprint: boolean): boolean {
  return (everySprint ? rules : rules.slice(-1)).some((r) => r.review_actions.length === 1 && r.review_actions[0] === action);
}

/** One change to which tickets of a site are support, as the person
 * chose it: whether a type, a label or a board is picked. Like a
 * CreditChange it holds no flip, so the setup it is made in ends with the
 * pick chosen, whatever that setup picked. */
export interface SupportChange {
  readonly list: 'types' | 'labels' | 'boards';
  readonly id: string;
  readonly on: boolean;
}

/** `setup` with `change` made to which tickets of `tracker`'s site `site`
 * are support. The computer drops an entry that names none. */
export function withSupport(setup: Setup, tracker: string, site: string, change: SupportChange): Setup {
  const credit = setup.credit!;
  const i = credit.support.findIndex((s) => s.tracker === tracker && s.site === site);
  const support = [...credit.support];
  const entry = i >= 0 ? support[i] : { tracker, site, types: [], labels: [], boards: [] };
  const list = entry[change.list].filter((id) => id !== change.id);
  if (change.on) list.push(change.id);
  const next = { ...entry, [change.list]: list };
  if (i >= 0) support[i] = next;
  else support.push(next);
  return { ...setup, credit: { ...credit, support } };
}

/** A check of the tickets `keys` through `connection` on computer
 * `backend` for `project`'s Time page. */
function ticketCheckKey(project: string, backend: BackendKey, connection: string, keys: readonly string[]): string {
  return [project, backend, connection, ...keys].join('\u0000');
}

/** Holds the check of `keys` through `connection` on `backend` while the
 * caller shows it, reading it now; the returned function releases the
 * hold. Other keys are a new read. */
export function acquireTrackerTicketCheck(project: string, backend: BackendKey, connection: string, keys: readonly string[]): () => void {
  return checks.hold(ticketCheckKey(project, backend, connection, keys), () => new HeldTicketCheck(project, backend, connection, keys)).release;
}

/** A check of tickets as the Time page shows it. */
export interface TrackerTicketCheckState {
  readonly found: LookupView | null;
  readonly error: unknown;
}

const NO_CHECK: TrackerTicketCheckState = { found: null, error: null };

/** The check of `keys` through `connection` as held. Reactive. */
export function trackerTicketCheckOf(project: string, backend: BackendKey, connection: string, keys: readonly string[]): TrackerTicketCheckState {
  const entry = checks.get(ticketCheckKey(project, backend, connection, keys));
  return entry ? { found: entry.value, error: entry.error } : NO_CHECK;
}

/** Checks `keys` through `connection` again if a surface holds them. */
export function refreshTrackerTicketCheck(project: string, backend: BackendKey, connection: string, keys: readonly string[]): Promise<void> {
  return checks.get(ticketCheckKey(project, backend, connection, keys))?.read() ?? Promise.resolve();
}

/** A forge account of a connection: its login on its host. */
export function forgeAccountKey(host: string, login: string): string {
  return `${host}\u0000${login}`;
}

function forgeAccountsKey(backend: BackendKey, connection: string): string {
  return `${backend}\u0000${connection}`;
}

/** Holds the forge accounts of `connection` on computer `backend` while
 * the caller shows them for `project`, reading them now; the returned
 * function releases the hold. */
export function acquireForgeAccounts(project: string, backend: BackendKey, connection: string): () => void {
  return forgeAccounts.hold(forgeAccountsKey(backend, connection), () => new HeldForgeAccounts(project, backend, connection)).release;
}

/** A connection's forge accounts as the Points and credit page shows
 * them. */
export interface ForgeAccountsState {
  /** The accounts as last read or answered; null until a read answers. */
  readonly view: ForgeAccountsView | null;
  readonly error: unknown;
  /** A read is out. */
  readonly reading: boolean;
  /** The accounts whose word is being sent, by `forgeAccountKey`. */
  readonly saving: ReadonlySet<string>;
}

const NO_SAVING: ReadonlySet<string> = Object.freeze(new Set<string>());
const NO_FORGE_ACCOUNTS: ForgeAccountsState = { view: null, error: null, reading: false, saving: NO_SAVING };

/** The forge accounts of `connection` on `backend` as held. Reactive. */
export function forgeAccountsOf(backend: BackendKey, connection: string): ForgeAccountsState {
  const entry = forgeAccounts.get(forgeAccountsKey(backend, connection));
  return entry ? { view: entry.value, error: entry.error, reading: entry.busy, saving: entry.saving } : NO_FORGE_ACCOUNTS;
}

/** Reads the forge accounts of `connection` again if a surface holds
 * them. */
export function refreshForgeAccounts(backend: BackendKey, connection: string): Promise<void> {
  return forgeAccounts.get(forgeAccountsKey(backend, connection))?.read() ?? Promise.resolve();
}

/** Sends a person's word on who a forge account of `connection` is; the
 * held accounts then show what the computer answered. Rejects with the
 * computer's refusal or failure, and when no surface holds the accounts. */
export function sayForgeAccount(backend: BackendKey, connection: string, word: ForgeAccountInput): Promise<void> {
  const entry = forgeAccounts.get(forgeAccountsKey(backend, connection));
  if (!entry) return Promise.reject(new Error('The forge accounts are no longer shown; open the page again.'));
  return entry.say(word);
}

/** The people of `connection`'s tracker `text` matches, for picking who
 * a forge account is; `projects` are the tracker projects whose
 * assignable people answer when the site's own search names none. */
export function trackerPeople(backend: BackendKey, connection: string, projects: readonly string[], text: string): Promise<UserListView> {
  return withBackendTarget(backend, () => TrackerPeople(connection, [...projects], text));
}

/** Reads again every held entry of a project on `backend`, or of a project
 * whose computer this window does not know. A setup being saved is read
 * once its save settles: a read sent beside the save may answer the file
 * before the save's write and land after its answer, and the change told
 * may be one made after the save's write, which its answer lacks. */
function readAgainOn(backend: BackendKey): void {
  for (const entry of setups.values()) {
    const owner = entry.backend();
    if (owner !== undefined && owner !== backend) continue;
    if (entry.saving) entry.readOwed = true;
    else void entry.read();
  }
  for (const entry of [...statuses.values(), ...paces.values(), ...supports.values()]) {
    const owner = entry.backend();
    if (owner === undefined || owner === backend) void entry.read();
  }
}

const wiring = store.wiring((life) => {
  life.add(onTrackerSetupUpdated(readAgainOn));
  life.add(onBackendStatusChange((backend, status) => {
    if (status.status !== 'connected') return;
    readAgainOn(backend);
    for (const entry of [...fields.values(), ...checks.values(), ...forgeAccounts.values()]) {
      const owner = entry.backend();
      if (owner === undefined || owner === backend) void entry.read();
    }
  }));
});

/** Reads the tracker setup again when it changes or its computer connects. The setup store loads with a ticket or a Settings page, a lazy chunk, so this wires itself as it loads. */
export function wireTrackerSetup(): () => void {
  return wiring();
}

wireTrackerSetup();
