// Structural enforcement for the state-ownership doctrine in
// frontend/CLAUDE.md → "State Boundaries". These rules are the part of that
// doctrine a reviewer would otherwise have to remember: they read the tree, so
// a regression fails `pnpm test` instead of surviving to a bug report.
//
// Both rules use the same allowlist mechanic and it is SHRINK-ONLY: a new
// offender fails, and so does an allowlist entry that no longer offends. An
// exception that has been fixed must be deleted, or the list stops describing
// the tree and starts hiding it.
//
// The walk, the exclusion set and the allowlist comparison are shared with
// `themeTokens.test.ts` through `test/sourceScan.ts`.

import { dirname, join, resolve, sep } from 'node:path';
import ts from 'typescript';
import { findPureEffectMirrors } from '../test/pureMirrorScan';
import { describe, expect, it } from 'vitest';
import {
  SRC_ROOT,
  expectAllowlistExact,
  expectSiteAllowlistExact,
  repoPath,
  scannedSources,
} from '../test/sourceScan';
import {
  findCompositorSourceFindings,
  findDirectAnimateCalls,
  findInlineCustomPropertyFindings,
  findInlineMaskImageFindings,
  findStyleDirectiveFindings,
  GPU_SURFACE_KINDS,
} from '../test/compositorSourceScan';
import { findContextMenuPropagationFindings } from '../test/contextMenuSourceScan';
import { findPopoverSurfaceFindings, findPopoverUses } from '../test/popoverSurfaceSourceScan';
import { wiringExports } from '../test/config/testResets';
import { NUMBERED_KINDS } from './stores/browserActionWire';
import { BRIDGE_EVENT_CHANNELS } from './transport/protocol';

// What this suite scans (test/sourceScan.ts).
const SCANNED = scannedSources(import.meta.glob<string>(
  ['/src/**/*.{ts,svelte,css}', '!/src/test/**', '!**/*.{test,spec}.{ts,js}', '!**/*.manual.ts'],
  { query: '?raw', import: 'default', eager: true },
));

const STORES_DIR = join(SRC_ROOT, 'lib', 'stores');
const BINDINGS_MODULE = join(STORES_DIR, 'bindings');
// The Wails-generated tree, one level up from src/. Importing an RPC straight
// out of here bypasses `stores/bindings.ts` entirely.
const GENERATED_BINDINGS_DIR = resolve(SRC_ROOT, '..', 'bindings');

// ---------------------------------------------------------------------------
// Rule 1 — entity-owned RPCs are store-only.
//
// State is keyed by its ENTITY, and the entity store built on
// `stores/entityStore.svelte.ts` is that entity's single write chokepoint: one
// subscription, one observation, every consumer `$derived` from it. A surface
// that calls the underlying RPC itself gets a private copy that nothing else
// can heal — which is how two panes on one worktree disagreed about whether
// there was anything to commit for minutes at a time (audit 2026-08-08).
//
// This is deliberately NOT "components may not import stores/bindings". 87
// non-test component files import bindings today and almost all of them are
// imperative commands (GitCommit, WorkflowStartRun) — calls, not
// state. A blanket rule would need an 87-entry allowlist that a new
// `GetGitStatus` caller would simply be pre-approved by. Naming the RPCs an
// entity store owns is the rule that actually catches the regression.
//
// The rule covers `stores/` too, per OWNER: an entity store may import the
// RPCs it owns and no others. Two stores reaching the same subscribe RPC is
// the same defect one directory in — the second one gets a private copy, and
// "it's already in stores/" is exactly the reasoning that would wave it
// through.
//
// A new entity store adds its RPCs here. That is the registry's whole job.
interface EntityOwnedBinding {
  /** Repo-relative (src/-relative) path of the store that owns the RPC. */
  readonly owner: string;
  /** Where inside that store it is called, for the failure message. */
  readonly where: string;
}

function owned(owner: string, where: string): EntityOwnedBinding {
  return { owner, where };
}

const GIT_STATUS_STORE = 'lib/stores/gitStatusStore.svelte.ts';
const PR_REVIEW_STORE = 'lib/stores/prReviewStore.svelte.ts';
const PR_REVIEW_CONFLICTS = 'lib/stores/prReviewConflicts.svelte.ts';
const PULLS_PAGE_STORE = 'lib/stores/pullsPage.svelte.ts';
const PIPELINE_CI_STORE = 'lib/stores/pipelineCI.svelte.ts';
const PR_DRAFTS_STORE = 'lib/stores/prDiffReviewComments.svelte.ts';
const MCP_SERVERS_STORE = 'lib/stores/mcpServers.svelte.ts';
const CHAT_BAR_FAVORITES_STORE = 'lib/stores/chatBarFavorites.svelte.ts';
const WORKFLOW_RUN_MAP_STORE = 'lib/stores/workflowRunMap.svelte.ts';
const BACKGROUND_TASK_OUTPUT_STORE = 'lib/stores/backgroundTaskOutput.svelte.ts';
const APPEARANCE_STORE = 'lib/stores/appearance.svelte.ts';
const SOUNDS_STORE = 'lib/stores/sounds.svelte.ts';
const EDITORS_STORE = 'lib/stores/editors.svelte.ts';
const BROWSER_COMPANION_STORE = 'lib/stores/browserCompanion.svelte.ts';
const BROWSER_FIND_STORE = 'lib/stores/browserFind.svelte.ts';
const PROVIDER_ACCOUNTS_STORE = 'lib/stores/computerAccounts.svelte.ts';
const SYSTEMS_STORE = 'lib/stores/systems.svelte.ts';
const SERVICE_UPDATE_STORE = 'lib/stores/serviceUpdate.svelte.ts';
const DEV_SERVERS_STORE = 'lib/stores/devServers.svelte.ts';
const PROVIDER_UPDATES_STORE = 'lib/stores/providerUpdates.svelte.ts';
const THREADS_STORE = 'lib/stores/threads.svelte.ts';
const TRACKER_CONNECTIONS_STORE = 'lib/stores/trackerConnections.svelte.ts';
const TRACKER_PROJECT_BOARDS_STORE = 'lib/stores/trackerProjectBoards.svelte.ts';
const ATTACHMENT_TRANSFER = 'lib/transport/attachmentTransfer.ts';

const ENTITY_OWNED_BINDINGS: Record<string, EntityOwnedBinding> = {
  BrowserCompanionPaneAttach: owned(BROWSER_COMPANION_STORE, 'attachBrowserCompanion()'),
  BrowserCompanionPaneDetach: owned(BROWSER_COMPANION_STORE, 'the attachment release()'),
  BrowserCompanionPaneRect: owned('lib/stores/browserPaneRectReports.ts', 'reportBrowserPaneRect()'),
  BrowserCompanionDo: owned('lib/stores/browserActionWire.ts', 'sendFromPane() / sendForThread()'),
  BrowserCompanionRecentAddresses: owned('lib/stores/browserActionWire.ts', 'readRecentAddresses()'),
  BrowserCompanionRevealPageFile: owned('lib/stores/browserActionWire.ts', 'revealPageFile()'),
  BrowserCompanionThreadState: owned(BROWSER_COMPANION_STORE, 'hydrateBrowserCompanionState()'),
  BrowserCompanionFind: owned(BROWSER_FIND_STORE, 'createBrowserFind()'),
  // The read marker is the one thread-row field where the newest value is
  // not the largest one (explicit unread persists as epoch 0), so the
  // merge in threadRowMerge.ts can only tell a local write from a stale
  // wire row by asking whether one is in flight. Both RPCs are made under
  // that claim (threadReadWrites.ts) and a caller that made either one
  // directly would produce exactly the row the claim exists to settle.
  MarkThreadReadShown: owned(THREADS_STORE, 'markThreadRead()'),
  MarkThreadUnread: owned(THREADS_STORE, 'markThreadUnread()'),
  GetGitStatus: owned(GIT_STATUS_STORE, 'refreshGitStatus()'),
  GitStatusSubscribe: owned(GIT_STATUS_STORE, 'attachGitStatus()'),
  GitStatusUnsubscribe: owned(GIT_STATUS_STORE, 'the attachment release()'),
  UpdateThreadBranch: owned(GIT_STATUS_STORE, 'the onApply branch reconciliation'),
  SubscribePRUpdates: owned(PR_REVIEW_STORE, 'attachPR()'),
  UnsubscribePRUpdates: owned(PR_REVIEW_STORE, 'the attachment release()'),
  SetPRUpdatesActive: owned(PR_REVIEW_STORE, 'handlePRVisibilityChange()'),
  GetPRMergeConflicts: owned(PR_REVIEW_CONFLICTS, 'openPRConflicts()'),
  GetMergeConflictFile: owned(PR_REVIEW_CONFLICTS, 'ensurePRConflictFile()'),
  RefreshPRCI: owned(PR_REVIEW_STORE, 'the CI handle refreshPRCI() addresses'),
  SetPRCILogFollows: owned(PR_REVIEW_STORE, 'the CI handle setPRCILogFollow() addresses'),
  GetPRCILogLines: owned('lib/stores/ciLogBlocks.svelte.ts', 'ciLogFetch()'),
  // The Pull requests page: the list pump's handle, a repository
  // pipeline's pump, and the drafts a PR owns.
  SubscribePRList: owned(PULLS_PAGE_STORE, 'attachPullsPage()'),
  UnsubscribePRList: owned(PULLS_PAGE_STORE, 'detachPullsPage()'),
  SetPRListActive: owned(PULLS_PAGE_STORE, 'the visibility votes'),
  RefreshPRList: owned(PULLS_PAGE_STORE, 'refreshPullsPage()'),
  SubscribePipeline: owned(PIPELINE_CI_STORE, 'attachPipelineCI()'),
  UnsubscribePipeline: owned(PIPELINE_CI_STORE, 'the attachment release()'),
  SetPipelineActive: owned(PIPELINE_CI_STORE, 'handlePipelineVisibilityChange()'),
  SetPipelineFollows: owned(PIPELINE_CI_STORE, 'the CI handle setPRCILogFollow() addresses'),
  RefreshPipeline: owned(PIPELINE_CI_STORE, 'the CI handle refreshPRCI() addresses'),
  ListPRDiffReviewComments: owned(PR_DRAFTS_STORE, 'refreshPRDiffReviewComments()'),
  CreatePRDiffReviewComment: owned(PR_DRAFTS_STORE, 'createPRDiffReviewComment()'),
  UpdatePRDiffReviewComment: owned(PR_DRAFTS_STORE, 'updatePRDiffReviewComment()'),
  DeletePRDiffReviewComment: owned(PR_DRAFTS_STORE, 'deletePRDiffReviewComment()'),
  SendPRDiffReviewComments: owned(PR_DRAFTS_STORE, 'sendPRDiffReviewComments()'),
  ListThreadMcpServers: owned(MCP_SERVERS_STORE, 'attachMcpServers()'),
  ListWorkspaceMcpServers: owned(MCP_SERVERS_STORE, 'attachMcpServers()'),
  SetThreadMcpServerEnabled: owned(MCP_SERVERS_STORE, 'setMcpServerEnabled()'),
  SetWorkspaceMcpServerEnabled: owned(MCP_SERVERS_STORE, 'setMcpServerEnabled()'),
  GetMcpServerStatus: owned(MCP_SERVERS_STORE, 'the shared row status on peekMcpServers()'),
  RefreshMcpServerStatus: owned(MCP_SERVERS_STORE, 'refreshMcpServerStatus()'),
  ReconnectMcpServer: owned(MCP_SERVERS_STORE, 'reconnectMcpServer()'),
  TriggerMcpAuth: owned(MCP_SERVERS_STORE, 'triggerMcpAuth()'),
  TriggerWorkspaceMcpAuth: owned(MCP_SERVERS_STORE, 'triggerMcpAuth()'),
  ListChatBarFavorites: owned(
    CHAT_BAR_FAVORITES_STORE,
    'ensureChatBarFavorites() + peekChatBarFavorites()',
  ),
  WorkflowGetRunMap: owned(WORKFLOW_RUN_MAP_STORE, 'the run-map entity source'),
  WatchBackgroundTaskOutput: owned(BACKGROUND_TASK_OUTPUT_STORE, 'attachBackgroundTaskOutput()'),
  UnwatchBackgroundTaskOutput: owned(BACKGROUND_TASK_OUTPUT_STORE, 'the attachment release()'),
  // Appearance is one app-global value over one directory, so its store is a
  // plain module store rather than an entityStore — but the ownership rule is
  // the same one, and it has teeth here: a settings section that called
  // SetAppearance itself would hold a selection the applier never sees, and a
  // surface that called SetWindowBackgroundColor outside the store would race
  // the cache the next launch reads.
  GetThemeFiles: owned('lib/stores/appearanceFiles.ts', 'readAppearanceFiles() / copyAppearanceFiles()'),
  GetSpinnerFiles: owned('lib/stores/appearanceFiles.ts', 'readWorkingSpriteFiles() / copyAppearanceFiles()'),
  // The cue library is one directory on one host with two mutations that
  // invalidate the listing. A section calling PutSoundFile itself would hold a
  // library the store never re-read, and would leave its object URLs to the
  // garbage collector that cannot reclaim them.
  GetSoundFiles: owned(SOUNDS_STORE, 'the sounds entity source'),
  PutSoundFile: owned(SOUNDS_STORE, 'addCustomSound()'),
  DeleteSoundFile: owned(SOUNDS_STORE, 'deleteCustomSound()'),
  SetAppearance: owned(APPEARANCE_STORE, 'setAppearance()'),
  SetWindowBackgroundColor: owned(APPEARANCE_STORE, 'syncWindowBackground()'),
  // The provider-account surface is one listing and one credential slot per
  // provider, and every mutation on it invalidates the others. A component
  // calling one of these directly would hold a listing the store never sees,
  // or start a sign-in the panel showing sign-ins knows nothing about.
  ListProviderAccounts: owned(PROVIDER_ACCOUNTS_STORE, 'runLoad()'),
  SwitchProviderAccount: owned(PROVIDER_ACCOUNTS_STORE, 'switchProviderAccount()'),
  RemoveProviderAccount: owned(PROVIDER_ACCOUNTS_STORE, 'removeProviderAccount()'),
  RefreshProviderAccountUsage: owned(
    PROVIDER_ACCOUNTS_STORE,
    'refreshProviderAccountUsage()',
  ),
  StartProviderLogin: owned(PROVIDER_ACCOUNTS_STORE, 'startProviderLogin()'),
  ListActiveProviderLogins: owned(PROVIDER_ACCOUNTS_STORE, 'hydrateProviderLogins()'),
  SubmitProviderLoginCode: owned(PROVIDER_ACCOUNTS_STORE, 'submitProviderLoginCode()'),
  CancelProviderLogin: owned(PROVIDER_ACCOUNTS_STORE, 'cancelProviderLogin()'),
  // The attached-machine list is one fact with a two-step pairing hanging
  // off it: a section calling AddBackend itself would show a verification
  // number the backend:attach frame has no way to retire.
  ListBackends: owned(SYSTEMS_STORE, 'loadSystems()'),
  AddBackend: owned(SYSTEMS_STORE, 'addSystem()'),
  RemoveBackend: owned(SYSTEMS_STORE, 'removeSystem()'),
  // Updating a supervised machine is one status box per backend fed by two
  // channels and one request. A card calling RequestServiceUpdate itself
  // would start a flow the box the card renders from never marked as its
  // own, and a second reader of GetServiceUpdateStatus would hold a status
  // the frames never converge.
  GetServiceUpdateStatus: owned(SERVICE_UPDATE_STORE, 'loadMachineUpdate()'),
  ListServiceReleases: owned(SERVICE_UPDATE_STORE, 'loadServiceReleases()'),
  RequestServiceUpdate: owned(SERVICE_UPDATE_STORE, 'requestServiceUpdate()'),
  // Provider CLI updates are one snapshot per computer fed by one channel.
  // A page calling RunProviderUpdate itself would start a run the Update
  // control never shows as busy, and a second reader of the snapshot would
  // hold a state the frames never converge.
  GetProviderUpdates: owned(PROVIDER_UPDATES_STORE, 'loadProviderUpdates()'),
  CheckProviderUpdates: owned(PROVIDER_UPDATES_STORE, 'checkProviderUpdates()'),
  GetProviderUpdateNotes: owned(PROVIDER_UPDATES_STORE, 'openProviderUpdateNotes()'),
  RunProviderUpdate: owned(PROVIDER_UPDATES_STORE, 'runProviderUpdate()'),
  // One machine's shareable ports is one list per backend fed by one
  // channel, and the two mutations reconcile against it. A markdown link
  // or a settings row calling AllowPreviewPort itself would share a port
  // the list the link renders from never learns about, and a second
  // reader of GetDevServers would answer from a snapshot the frames never
  // converge. MintPreviewURL spends a single-use ticket, so a caller
  // outside the store could mint one nothing opens.
  GetDevServers: owned(DEV_SERVERS_STORE, 'loadDevServers()'),
  AllowPreviewPort: owned(DEV_SERVERS_STORE, 'allowPreviewPort()'),
  DisallowPreviewPort: owned(DEV_SERVERS_STORE, 'disallowPreviewPort()'),
  MintPreviewURL: owned('lib/stores/previewOpen.ts', 'openComputerPreview()'),
  MintFilePreviewURL: owned('lib/stores/previewOpen.ts', 'openComputerPreview()'),
  MintBrowserPreviewURL: owned('lib/stores/previewOpen.ts', 'openComputerPreview()'),
  GetBrowserPreview: owned('lib/stores/browserPreview.svelte.ts', 'watchBrowserPreview()'),
  ListAvailableEditors: owned(EDITORS_STORE, 'startLoad()'),
  GetEditorSettings: owned(EDITORS_STORE, 'startLoad()'),
  SetEditorSettings: owned(EDITORS_STORE, 'setEditorPreference()'),
  // A computer's tracker connection list has one writer, its read, which
  // every action waits for; a caller of an action outside the store would
  // leave the list showing the state before it.
  TrackerConnections: owned(TRACKER_CONNECTIONS_STORE, 'HeldConnections.fetch()'),
  AddTrackerConnection: owned(TRACKER_CONNECTIONS_STORE, 'addTrackerConnection()'),
  RenameTrackerConnection: owned(TRACKER_CONNECTIONS_STORE, 'renameTrackerConnection()'),
  SetTrackerConnectionEnabled: owned(TRACKER_CONNECTIONS_STORE, 'setTrackerConnectionEnabled()'),
  SetTrackerConnectionTokenExpiry: owned(TRACKER_CONNECTIONS_STORE, 'setTrackerConnectionTokenExpiry()'),
  RemoveTrackerConnection: owned(TRACKER_CONNECTIONS_STORE, 'removeTrackerConnection()'),
  VerifyTrackerConnection: owned(TRACKER_CONNECTIONS_STORE, 'verifyTrackerConnection()'),
  EditTrackerKeyFile: owned(TRACKER_CONNECTIONS_STORE, 'editTrackerKeyFile()'),
  // A project's board list is written by its read and by its save's
  // answer, one save at a time.
  ProjectTrackerBoards: owned(TRACKER_PROJECT_BOARDS_STORE, 'HeldBoards.read()'),
  SetProjectTrackerBoards: owned(TRACKER_PROJECT_BOARDS_STORE, 'HeldBoards.save()'),
  // A transfer ticket is single-use: the call that mints it spends it on
  // the HTTP transfer, so only the transfer module mints one.
  MintAttachmentUploadTicket: owned(ATTACHMENT_TRANSFER, 'uploadAttachmentBytes()'),
  MintAttachmentDownloadTicket: owned(ATTACHMENT_TRANSFER, 'fetchAttachmentBytes()'),
  MintDictationChunkTicket: owned(ATTACHMENT_TRANSFER, 'uploadDictationPiece()'),
  MintTrackerAttachmentUploadTicket: owned(ATTACHMENT_TRANSFER, 'uploadTrackerAttachmentBytes()'),
  MintTrackerAttachmentDownloadTicket: owned(ATTACHMENT_TRANSFER, 'fetchTrackerAttachmentBytes()'),
};

// Every home-routed browser binding the window can call, and how a call of
// it is checked against this page hosting the thread's browser
// (nativeBrowserRefusal) and the pane's attachment. A new one is added here
// with its check, and is routed through its owner above when it acts from a
// pane; the test below fails until it is.
const BROWSER_BINDING_CHECKS: Record<string, string> = {
  BrowserCompanionDo: 'sendFromPane / sendForThread: the host check and the pane attachment at the send',
  BrowserCompanionRecentAddresses: 'readRecentAddresses: the host check and the pane attachment at the send and at the answer',
  BrowserCompanionRevealPageFile: 'revealPageFile: the host check and the pane attachment at the send and at the answer',
  BrowserCompanionPaneAttach: 'the entity source refuses with nativeBrowserRefusal before it attaches',
  BrowserCompanionThreadState: 'a read, made only where canUseNativeBrowser, whose answer is admitted per observation',
  BrowserCompanionPaneDetach: 'the release of the mount its attach made: never refused, so no mount is left behind',
  BrowserCompanionPaneRect: 'sent for browserPaneMountId alone, which is null without a valid attachment',
  BrowserCompanionFind: 'a start names browserPaneMountId, null without a valid attachment; a stop is cleanup that must reach the backend',
  GetBrowserPreview: 'a mounted header reads the verified owner with preview:open',
  MintBrowserPreviewURL: 'openComputerPreview verifies the thread owner and grant before and after minting',
  ClearBrowserSiteData: "a settings action on the home computer's browser, for no thread or pane: its scope is the check",
  VerifyBrowserUnlock: "the connected browser's own unlock, not the thread's browser",
};

// Every kind of action the window sends on the thread's browser, whether it
// takes a number in its pane mount's order, and why. A kind that reads or
// changes the tab strip's selection, order or membership is numbered, so no
// later one from the same pane overtakes it. A new kind is added here with
// its choice; the test below fails until the backend's companionSpecs, which
// NUMBERED_KINDS is generated from, agree with it.
const NUMBERED_WIRE_KINDS: Record<string, readonly [numbered: boolean, why: string]> = {
  activate: [true, 'selects a tab'],
  step: [true, 'selects the tab beside the active one in strip order'],
  new: [true, 'adds a tab and selects it'],
  reopen: [true, 'adds the last closed tab at its place and selects it'],
  duplicate: [true, 'adds a tab beside the one it names and selects it'],
  'download-open': [true, 'adds a tab showing the file and selects it'],
  'show-browser': [true, 'opens a tab when the thread has none'],
  close: [true, 'takes a tab out and picks the next active one'],
  'close-others': [true, 'takes every other tab out'],
  'close-right': [true, 'takes out the tabs after the one it names, in strip order'],
  move: [true, 'reorders the strip'],
  back: [false, 'acts on the page it names'],
  forward: [false, 'acts on the page it names'],
  reload: [false, 'acts on the page it names'],
  stop: [false, 'acts on the page it names'],
  navigate: [false, 'acts on the page it names'],
  devtools: [false, 'acts on the page it names'],
  restore: [false, 'restores the tab it names only while it is still the active one, and selects nothing'],
  hide: [false, 'hides the pane and changes no tab'],
  jar: [false, "bound to its pane's mount; suspends and restores the tabs where they are"],
  'download-cancel': [false, 'acts on a download row'],
  'download-reveal': [false, 'acts on a download row'],
  'downloads-clear': [false, 'clears the download rows'],
  'focus-page': [false, 'a focus intent of the page it names'],
  'focus-page-withdraw': [false, 'withdraws a focus intent'],
};

// Kinds the backend accepts that the window never sends.
const BACKEND_ONLY_WIRE_KINDS = new Set(['show']);

// `stores/bindings.ts` is the typed wrapper the whole rule is phrased in terms
// of: it imports every generated RPC by definition, so it cannot be an
// offender without the rule contradicting itself.
const BINDINGS_WRAPPER = 'lib/stores/bindings.ts';
const OPEN_IN_EDITOR_OWNER = 'lib/stores/openInEditor.ts';
const OPEN_EXTERNAL_URL_OWNER = 'lib/stores/externalLinks.ts';

// Files that still reach an entity-owned RPC they do not own.
// Currently none — phases 1-3 moved every one of them behind a store, and the
// empty list is the claim that there are no exceptions left to grandfather.
const ENTITY_BINDING_ALLOWLIST: Record<string, string> = {};

// ---------------------------------------------------------------------------
// Rule 2 — wire subscriptions live in stores/.
//
// A `wailsEventOn` in a component is a second, unshared copy of whatever the
// event carries, with the component's lifetime instead of the entity's. Events
// are entity-keyed (see internal/transport/AGENTS.md), so the routing belongs
// once, in the store that owns that entity.
//
// `wailsEventOn` is the wrapper, not the door: `Events.On` from
// `@wailsio/runtime` (which the vite alias points at `lib/transport/runtime.ts`)
// is the same subscription one layer down, and a component reaching for it
// would pass a rule that only knew the wrapper's name.
//
// The exceptions below are all the same shape: the payload is consumed and
// dropped — a refetch trigger, a lifecycle signal, a byte stream written into a
// widget — so there is no entity state to share. Counts include the import
// finding and each subscription call.
const WAILS_EVENT_ALLOWLIST: Record<string, { count: number; reason: string }> = {
  'lib/components/composer/activityRailBackground.svelte.ts':
    { count: 2, reason: 'a transport gap on its thread is a rate-bounded refetch trigger for the tray; no payload state is kept (the tray\'s deltas arrive through stores/eventsBackgroundTray.ts)' },
  'lib/components/composer/workspace/EnvPicker.svelte':
    { count: 6, reason: 'turn/background activity re-fetches the OPEN popover\'s worktree rows; the subscription lives and dies with the popover' },
  'lib/components/takecontrol/TakeControlPane.svelte':
    { count: 2, reason: 'provider:session_died is this pane\'s own close signal — pane lifecycle, not shared state' },
  'lib/components/takecontrol/TakeControlTerminal.svelte':
    { count: 3, reason: 'provider:terminal_output is written into this pane\'s xterm; transport:gap reports interruptions to the terminal' },
};

// Authored promotion creates a second paint position outside the scrollTop
// chokepoint and can leave WebView2 presenting stale layer pixels. `will-change`
// is prohibited app-wide. ONE value is carved out below:
// `will-change: scroll-position` on the pane scroll surfaces (app.css
// `.pane-scroll-surface`) composits the scrollTop chokepoint's own mechanism —
// there is no second paint position, the scroll offset IS the chokepoint's
// value — and without it every offset change runs a full main-frame Layerize
// (measured 2026-08-25, user-approved same day). Transform state is
// additionally reviewed across the whole chat/virtual/scroll tree,
// not a list of today's plane files: adding a new row component must not
// create an enforcement blind spot.
const SCROLL_PRESENTATION_PREFIXES = [
  'lib/components/chat/',
  'lib/components/virtual/',
  'lib/utils/scroll/',
] as const;
const AUTHORIZED_SCROLL_PRESENTATION_STATE = [
  // Two ambient-indicator keyframes. Neither is scroll content: the owners are
  // a fixed-size SVG spinner glyph and the composer's one-frame sprite window,
  // both leaves outside the timeline planes. They animate transform precisely
  // so Blink runs them off the main thread — see the notes in app.css.
  'app.css|will-change declaration|will-change: scroll-position;',
  'app.css|transform declaration or keyframe|to { transform: rotate(360deg); }',
  'app.css|transform declaration or keyframe|to { transform: translateX(calc(-1 * var(--working-sprite-strip-w))); }',
  // createSidebarMotion sets this attribute only on sidebar rows during a
  // 180 ms reorder, outside the timeline. compact-pin-motion.spec.ts checks
  // that the transform does not promote individual rows.
  'app.css|transform declaration or keyframe|[data-sidebar-sliding] {',
  // The disclosure chevron of a <details> in review prose: a static quarter
  // turn on open, the same glyph CompactionDivider and
  // TranscriptDisclosureHeader rotate with `rotate-90`. No animation.
  'app.css|transform declaration or keyframe|.markdown-body.review-prose details[open] > summary::before {',
  'lib/components/chat/CompactionDivider.svelte|Tailwind transform utility|class:rotate-90={expanded}',
  // The pan and zoom of the two full-viewport viewers (utils/panZoom.svelte.ts):
  // one transform on the content host, outside any scroller.
  'lib/components/chat/DiagramModal.svelte|Svelte transform style directive|style:transform={view.transform}',
  'lib/components/chat/ExpandedImageDialog.svelte|Svelte transform style directive|style:transform={view.transform}',
  'lib/components/chat/ExpandedImageDialog.svelte|Tailwind transform utility|class="absolute left-4 top-1/2 -translate-y-1/2 rounded-full bg-scrim-fg/10 p-2 text-scrim-fg transition hover:bg-scrim-fg/20 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-scrim-fg/70"',
  'lib/components/chat/ExpandedImageDialog.svelte|Tailwind transform utility|class="absolute right-4 top-1/2 -translate-y-1/2 rounded-full bg-scrim-fg/10 p-2 text-scrim-fg transition hover:bg-scrim-fg/20 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-scrim-fg/70"',
  'lib/components/chat/MessageNavRail.svelte|transform declaration or keyframe|return transform ? `${base};transform:${transform}` : base;',
  "lib/components/chat/MessageNavRail.svelte|transform declaration or keyframe|return `left:${NAV_RAIL_HIT_WIDTH_PX}px;top:${card?.top ?? '0px'};transform:${card?.translateY ?? 'none'}`;",
  'lib/components/chat/MessageNavRail.svelte|Tailwind transform utility|class="absolute h-[3px] w-[3px] -translate-x-1/2 -translate-y-1/2 rounded-full bg-accent/75"',
  'lib/components/chat/ProposedPlanReviewSurface.svelte|Tailwind transform utility|class="pointer-events-none absolute left-1/2 top-full h-0 w-0 -translate-x-1/2 -translate-y-px border-x-[6px] border-t-[6px] border-x-transparent border-t-surface-2"',
  'lib/components/chat/ProposedPlanReviewSurface.svelte|Tailwind transform utility|class="pointer-events-none absolute left-1/2 top-full h-0 w-0 -translate-x-1/2 border-x-[7px] border-t-[7px] border-x-transparent border-t-border"',
  'lib/components/chat/ProposedPlanReviewSurface.svelte|transform declaration or keyframe|style={`top: ${pendingSelection.composerTop}px; left: ${pendingSelection.composerLeft}px; transform: translate(-50%, 0);`}',
  'lib/components/chat/ProposedPlanReviewSurface.svelte|transform declaration or keyframe|style={`top: ${pendingSelection.triggerTop}px; left: ${pendingSelection.triggerLeft}px; transform: translate(-50%, -100%);`}',
  "lib/components/chat/TailClampedText.svelte|DOM transform property assignment|inner.style.transform = quantized > 0 ? `translateY(${quantized}px)` : '';",
  'lib/components/chat/TranscriptDisclosureHeader.svelte|Tailwind transform utility|class:rotate-90={expandable && expanded}',
  "lib/components/chat/messageNavRailSync.ts|DOM transform property assignment|strip.style.transform = clip > 0 ? `translateY(${-clip}px)` : '';",
] as const;
// Continuous rotation (`animate-spin`) asks the compositor for a frame every
// vsync while it shows, so it is kept to transient loading feedback that ends
// with the read or action it reports. A standing indicator uses
// primitives/SteppedSpinner.svelte. Shrink-only.
const TRANSIENT_SPIN_SITES: Record<string, { count: number; reason: string }> = {
  'lib/components/accounts/AccountSwitcher.svelte': { count: 1, reason: 'an account usage refresh' },
  'lib/components/issues/IssuesPane.svelte': { count: 3, reason: 'the board, dashboard and time refreshes' },
  'lib/components/issues/TicketScreen.svelte': { count: 1, reason: 'a ticket refresh' },
  'lib/components/primitives/Button.svelte': { count: 1, reason: 'the loading ring a pending button press shows' },
  'lib/components/pulls/PullsPane.svelte': { count: 1, reason: 'a list refresh or the pump\'s first read' },
  'lib/components/review/ReviewCIChips.svelte': { count: 1, reason: 'a CI refresh' },
  'lib/components/review/ReviewCILogView.svelte': { count: 1, reason: 'a log reload' },
  'lib/components/review/ReviewIconButton.svelte': { count: 1, reason: 'the action its caller marks as running' },
  'lib/components/review/ReviewMergeSection.svelte': { count: 1, reason: 'a merge until the pump reports it' },
  'lib/components/review/ReviewThreadFooter.svelte': { count: 1, reason: 'a thread resolve' },
  'lib/components/review/ReviewToolbar.svelte': { count: 1, reason: 'a review reload' },
  'lib/components/settings/ProviderAccountsSettings.svelte': { count: 1, reason: 'an account usage refresh' },
};
// GPU surface triggers app-wide (test/compositorSourceScan.ts
// GPU_SURFACE_KINDS). Each can give an element its own backing store or an
// offscreen pass in WebKit and Blink, and WebKit composites any later
// positioned content that may overlap a composited layer, so one new site can
// cost a pane-sized surface. Keyed `path|kind`. Shrink-only.
const GPU_SURFACE_SITES: Record<string, { count: number; reason: string }> = {
  'app.css|filter': { count: 1, reason: 'the light-theme outline of the working sprite, shown while a turn runs' },
  'app.css|scroll-driven animation': { count: 2, reason: 'the @supports and @supports not feature queries gating the pan-x fade and overscroll containment on engines with scroll-driven animations' },
  'lib/components/chat/DiagramModal.svelte|backdrop filter': { count: 1, reason: 'the diagram viewer scrim, mounted only while open' },
  'lib/components/chat/UserMessageBody.svelte|mask image': { count: 2, reason: 'the collapsed long-message fade, prefixed and unprefixed' },
  'lib/components/issues/BacklogScreen.svelte|sticky position': { count: 1, reason: 'the zero-height backlog header anchor' },
  'lib/components/issues/TicketComments.svelte|sticky position': { count: 1, reason: 'the comment composer frame' },
  'lib/components/issues/listCarry.ts|3D transform function': { count: 1, reason: 'the card carried during a drag, removed on drop' },
  'lib/components/panes/PaneTitleHandle.svelte|mask image': { count: 2, reason: 'the pane title overflow fade, prefixed and unprefixed' },
  'lib/components/primitives/Modal.svelte|3D transform function': { count: 2, reason: 'the open modal scrim and panel, isolated from the page' },
  'lib/components/primitives/Modal.svelte|backdrop filter': { count: 1, reason: 'the open modal scrim' },
  'lib/components/primitives/OverlayShell.svelte|3D transform function': { count: 2, reason: 'the open overlay scrim and panel, isolated from the page' },
  'lib/components/primitives/OverlayShell.svelte|backdrop filter': { count: 1, reason: 'the open overlay scrim' },
  'lib/components/pulls/PullsListBody.svelte|sticky position': { count: 1, reason: 'the zero-height list header anchor' },
  'lib/components/shared/ToastItem.svelte|backdrop filter': { count: 1, reason: 'a shown toast, unmounted on dismiss' },
  'lib/components/workflows/WorkflowActionRow.svelte|sticky position': { count: 1, reason: 'the workflow action footer' },
  'lib/components/workflows/WorkflowRunMap.svelte|sticky position': { count: 1, reason: 'the run map corner controls' },
  'lib/utils/maskSprite.ts|mask image': { count: 2, reason: 'the shared stylesheet rule generator for same-document sprite masks, prefixed and unprefixed' },
  'lib/utils/panXFade.ts|scroll-driven animation': { count: 1, reason: 'the app.css @supports condition the fade writes under, a feature query' },
};
// Inline CSS custom properties (`--*`) written on elements mint a fresh
// StyleCustomPropertyData* pointer per mount in WebKit and force descendants to
// miss MatchedDeclarationsCache. Keep only these audited leaf/root/low-churn
// sites. Shrink-only.
const INLINE_CUSTOM_PROPERTY_SITES: Record<string, { count: number; reason: string }> = {
  'lib/components/chat/ActivityRun.svelte': { count: 1, reason: 'empty leaf .scroll-top-fade overlay depth' },
  'lib/components/chat/BackgroundTaskLiveTail.svelte': { count: 1, reason: 'empty leaf .scroll-top-fade overlay depth' },
  'lib/components/chat/DiffFileBlock.svelte': { count: 1, reason: 'diff hunk line-number gutter width' },
  'lib/components/chat/MessageTimeline.svelte': { count: 1, reason: 'empty leaf .scroll-top-fade overlay depth' },
  'lib/components/chat/SubagentBodyClip.svelte': { count: 1, reason: 'empty leaf .scroll-top-fade overlay depth' },
  'lib/components/composer/WorkingSprite.svelte': { count: 2, reason: 'leaf working-sprite aspect ratio and frame count' },
  'lib/components/panes/PaneHeaderLine.svelte': { count: 1, reason: 'empty leaf pane-header status hairline color' },
  'lib/components/panes/PaneTitleHandle.svelte': { count: 2, reason: 'pane-title horizontal overflow left/right fade masks' },
  'lib/components/review/ReviewRail.svelte': { count: 1, reason: 'user-resizable review rail width' },
  'lib/components/shared/ProviderAccountLimits.svelte': { count: 9, reason: 'account-limits responsive grid coordinates inside Settings and AccountSwitcher' },
  'lib/components/workflows/WorkflowRunMapFan.svelte': { count: 2, reason: 'workflow run-map lane min/max width bounds' },
  'lib/utils/ambientPhase.ts': { count: 1, reason: 'root documentElement --dpr updated once per device-pixel-ratio change' },
  'lib/utils/ambientTicker.ts': { count: 1, reason: 'ambient glow phase written on active working-line leaf spans' },
  'lib/utils/cssColorProbe.ts': { count: 1, reason: 'non-literal setProperty(COLOR_SLOTS[i], ...) writes standard CSS color properties (not --*) on a temporary offscreen probe removed immediately after reading' },
  'lib/utils/fonts.ts': { count: 1, reason: 'root documentElement --font-sans / --font-mono override updated only when font settings change' },
  'lib/utils/panXFade.ts': { count: 1, reason: 'pan-x scroll fade --pan-x-fade-start / --pan-x-fade-end on horizontally scrollable frames' },
};
// Single WAAPI entry point so every Animation detaches effect/timeline on
// finish or release in WebKit.
const WAAPI_ANIMATE_OWNER = 'lib/utils/releaseAnimation.ts';
// Hot pane/timeline/virtualizer components cleaned of `style:` directives so
// Svelte emits single `style="..."` patches that hit WebKit's inlineStyleCache.
const HOT_STYLE_DIRECTIVE_VIRTUAL_PREFIX = 'lib/components/virtual/';
const HOT_STYLE_DIRECTIVE_FILES = new Set([
  'lib/components/panes/PaneHost.svelte',
  'lib/components/panes/PaneHeaderLine.svelte',
  'lib/components/chat/ChatView.svelte',
  'lib/components/chat/MessageTimeline.svelte',
  'lib/components/chat/MessageNavRail.svelte',
  'lib/components/chat/ActivityRun.svelte',
  'lib/components/chat/SubagentBodyClip.svelte',
  'lib/components/chat/BackgroundTaskLiveTail.svelte',
  'lib/components/sidebar/SidebarTreeList.svelte',
]);
const PATCH_SOURCES = import.meta.glob<string>('../../patches/**/*.patch', { query: '?raw', import: 'default', eager: true });
const PERFPROBE_SOURCES = import.meta.glob<string>('../../../scripts/perfprobe/**/*.mjs', { query: '?raw', import: 'default', eager: true });

// ---------------------------------------------------------------------------
// Rule 4 — the harness bridge is reachable only by dynamic import.
//
// `lib/harness/` is the agent test harness's in-page tooling: a document-wide
// MutationObserver, a rAF frame meter, a whitelisted read of the diagnostic
// globals. None of it may run in an ordinary boot, and the mechanism that
// guarantees that is bundling, not discipline — a STATIC import from anywhere
// in the app graph pulls the whole thing into the startup chunk, where it is
// fetched, parsed and evaluated on every launch by every user. The failure is
// silent: the modules do nothing until armed, so the only symptom is a bigger
// startup graph nobody looks at.
//
// The one door is the `import('../harness/bridge')` inside
// `stores/harnessBridge.ts`, which is why that file is the sole allowance and
// why the allowance is spelled as a DYNAMIC import: a static one from the same
// file would defeat the split just as thoroughly.
const HARNESS_DIR = join(SRC_ROOT, 'lib', 'harness');
const HARNESS_BRIDGE_OWNER = 'lib/stores/harnessBridge.ts';
// Files outside lib/harness/ that statically import from it. Empty, and it is
// the claim that the chunk boundary is real.
const HARNESS_STATIC_IMPORT_ALLOWLIST: Record<string, string> = {};

// ---------------------------------------------------------------------------
// Rule 4b — the Issues pane's stores load with the pane, not at startup.
//
// The board store, its model, the board choices, the pane's state, the
// ticket's store, model and writes, and the Time screen's weeks and
// writes hold visibility and connection listeners, a pump-vote queue and
// every rule of the board, the ticket and logged time, which a person who
// never opens Issues has no use for. The pane is the
// dynamic `import('../issues/IssuesPane.svelte')` in ToolPane.svelte, a
// ticket pane's body the dynamic import in TicketPane.svelte, and
// the always-loaded stores reach those stores only through
// `stores/trackerBoardEvents.ts`, where they register when they load. A
// static import of one of them from anything the entry reaches folds it into
// the startup chunk. The rule walks the static, non-type imports from
// `main.ts`.
const APP_ENTRY = join(SRC_ROOT, 'main.ts');
const ISSUES_LAZY_MODULES = [
  'lib/stores/trackerBoard.svelte.ts',
  'lib/stores/trackerBoardModel.ts',
  'lib/stores/trackerBoardChoices.svelte.ts',
  'lib/stores/issuesPane.svelte.ts',
  'lib/stores/trackerTicket.svelte.ts',
  'lib/stores/trackerTicketModel.ts',
  'lib/stores/trackerTicketWrites.svelte.ts',
  'lib/stores/trackerTime.svelte.ts',
  'lib/stores/trackerTimeModel.ts',
  'lib/stores/trackerTimeWrites.svelte.ts',
  'lib/stores/trackerWriteOutcome.ts',
  'lib/stores/ticketWork.svelte.ts',
  'lib/stores/trackerDashboard.svelte.ts',
  'lib/stores/trackerDashboardModel.ts',
  'lib/stores/boardTicketSet.svelte.ts',
  'lib/stores/trackerSetup.svelte.ts',
  'lib/utils/timeSpent.ts',
  'lib/utils/ticketBranch.ts',
] as const;

// Rule 4b2 — the Review pane's stores load on first review open, not at
// startup. `ReviewPane.svelte` is a dynamic import in `CompanionPane.svelte`,
// and `openReviewCompanion` (`stores/threadPaneCompanions.ts`) dynamically
// imports `stores/reviewPane.svelte.ts`. Startup callers only need
// `stores/reviewOpenIntent.ts` (subject derivation and pending open state).
const REVIEW_LAZY_MODULES = [
  'lib/stores/reviewPane.svelte.ts',
  'lib/stores/reviewPanePinned.svelte.ts',
  'lib/stores/reviewPaneLoad.ts',
  'lib/stores/reviewDiffStream.ts',
  'lib/stores/reviewDiffFiles.ts',
  'lib/stores/reviewDiffMedia.svelte.ts',
  'lib/stores/reviewCommentActions.svelte.ts',
  'lib/stores/reviewCommentExtras.svelte.ts',
  'lib/stores/reviewCommentWrites.svelte.ts',
  'lib/stores/reviewConversationFeed.svelte.ts',
  'lib/stores/reviewEditorPreview.svelte.ts',
  'lib/stores/reviewForgeOps.svelte.ts',
  'lib/stores/reviewHideResolved.svelte.ts',
  'lib/stores/reviewPRIdentity.svelte.ts',
  'lib/stores/reviewPRLineIndex.svelte.ts',
  'lib/stores/reviewRangeComments.ts',
  'lib/stores/reviewReactions.svelte.ts',
  'lib/stores/reviewSuggestions.svelte.ts',
  'lib/stores/prDiffReviewComments.svelte.ts',
  'lib/stores/prManage.svelte.ts',
  'lib/utils/reviewRows.ts',
] as const;

// Rule 4c — the ticket's parts used by few load on first use: planning
// poker when its section opens, the link form and the Log time form when
// they open. The ticket is its own chunk (TicketHost.svelte's dynamic
// import), and a static import from anything it reaches folds the part in.
const TICKET_SCREEN = join(SRC_ROOT, 'lib', 'components', 'issues', 'TicketScreen.svelte');
const TICKET_FIRST_USE_MODULES = [
  'lib/components/issues/TicketPoker.svelte',
  'lib/components/issues/TicketLinkForm.svelte',
  'lib/components/issues/WorklogForm.svelte',
] as const;

// Rule 4d — an import() splits a chunk off only when its target is outside
// the startup graph. One that names a module `main.ts` already reaches
// statically costs an await and loads nothing. Each entry here is such a
// call kept on purpose, with the number of calls and why.
const INEFFECTIVE_DYNAMIC_IMPORT_ALLOWLIST: Record<string, { count: number; reason: string }> = {
  'lib/harness/bridge.ts': {
    count: 5,
    reason: 'a static import would pull the pane, thread, settings, zoom and patch-memory stores into every unit test that loads the bridge',
  },
  'lib/stores/revealDrainProbe.ts': {
    count: 1,
    reason: 'keeps the drain arithmetic unit-testable without instantiating the pane registry',
  },
};

// Rule 4e — packages that load with the feature that uses them: the
// terminal, diagrams, math, the pairing QR code and the phone shell's
// plugins. Rule 4d sees only local modules, so a static import of one of
// these from anything the entry reaches is caught here. A name ending in
// `/` is a scope.
const LAZY_PACKAGES = ['@xterm/', 'mermaid', 'katex', 'uqr', '@capacitor/', '@aparajita/'] as const;

function lazyPackageOf(specifier: string): string | null {
  return LAZY_PACKAGES.find((name) => name.endsWith('/')
    ? specifier.startsWith(name)
    : specifier === name || specifier.startsWith(`${name}/`)) ?? null;
}

// ---------------------------------------------------------------------------
// Rule 5 — an event-driven refresh uses the scheduler, never a plain debounce.
//
// `utils/debounce` is a pure TRAILING debounce: every call clears the standing
// timer and arms a new one. Wrapped around a refresh driven by a provider event
// stream, that is a starvation bug and not a tuning choice — while events keep
// arriving closer together than the delay, the refresh is postponed forever and
// the surface shows whatever it last saw. Three modules had independently
// hand-rolled it (activity rail background tray, workspace-change lock, env
// picker worktree rows); in production on 2026-08-29 the Background pill read
// 10 against a truth of 3-4, and the other two GATE WORKSPACE MUTATION, where
// staleness is a safety defect.
//
// The rule is the conjunction, because neither half is wrong alone: a debounce
// with no event source is a quiet-edge persist (`paneLayoutPersistence`, which
// is meant to starve for the length of a drag), and an event subscription with
// no debounce has nothing to postpone.
const DEBOUNCE_MODULE = join(SRC_ROOT, 'lib', 'utils', 'debounce');
const REFRESH_SCHEDULER_MODULE = 'lib/utils/refreshScheduler.ts';
// The two ways a module takes a provider event stream. `wailsEventOn` is the
// wire subscription (rule 2 keeps it in stores/ or on its allowlist);
// `onItemUpsert` is the per-item fan-out, which is the higher-rate of the two
// and the one that starved the tray.
const EVENT_SUBSCRIPTION_IMPORTS = ['wailsEventOn', 'onItemUpsert'] as const;
// Empty, and that is the claim: every event-driven refresh in the tree is on
// the scheduler.
const DEBOUNCED_EVENT_REFRESH_ALLOWLIST: Record<string, string> = {};

// ---------------------------------------------------------------------------
// Rule 6 — random identifiers come from the one mint.
//
// `crypto.randomUUID` is a SECURE-CONTEXT API. A plain-HTTP LAN page is a
// shipped context for this app (docs/specs/remote-access.md §15 constraint 6:
// a phone reaching the desk over the LAN has no https and gets no secure
// context), and there the property is not merely restricted — it is ABSENT,
// so a call is a TypeError.
//
// That is a boot-time crash, not a degraded feature, which is why this one
// API gets a rule while its secure-context siblings do not. `wsClient`'s
// `generateId` mints the id of every RPC, so the throw landed on the first
// call of the boot fan-out and a freshly paired browser rendered a blank
// page — no error surface, because the code that would have drawn one had
// not mounted (found by the harness, 2026-08-31). `crypto.subtle` is absent
// on the same page and is fine: `transport/deviceKey.ts` feature-tests it
// and the device enrols with a bearer identifier instead. `navigator.clipboard`
// is absent too, and fails a CLICK rather than a launch.
//
// `lib/utils/randomId.ts` is the one place the fallback is written, and it
// falls back to `crypto.getRandomValues` — which is NOT secure-context gated,
// so the answer stays a CSPRNG rather than `Math.random` on the pages that
// need it most. The allowlist is empty and stays that way: a second call site
// is a second remembered answer, and the last four were four different ones.
const RANDOM_ID_OWNER = 'lib/utils/randomId.ts';
// A CALL, not the word: the comments at the converted call sites name the API
// they no longer reach for, and must not read as offenders.
const RANDOM_UUID_CALL = /\brandomUUID\s*\(/;
// Every animation read hands script a wrapper per animation it returns, and
// the wrappers keep the engine's animation objects alive until a full GC; a
// read of the document or of a wide subtree wraps every scroll-driven fade,
// transition and FLIP under it. One module owns the reads and keeps them to
// the elements it aligns. Any mention outside it is an offender, so no
// receiver (`document`, `documentElement`, `ownerDocument`, optional chains)
// slips past.
const GET_ANIMATIONS_OWNER = 'lib/utils/ambientPhase.ts';
const GET_ANIMATIONS_MENTION = /\bgetAnimations\b/;
// An app-wide request between modules is a typed channel
// (stores/uiChannels.ts), not an event on the window: the window bus has no
// type, no owner and no reset between tests. Every dispatch on the window
// counts, whatever builds the event, so one held in a variable is refused too.
const WINDOW_DISPATCH_CALL = /\b(?:window|globalThis|self)\s*\.\s*dispatchEvent\s*\(/g;
const WINDOW_DISPATCH_SITES: Record<string, { count: number; reason: string }> = {
  'lib/stores/browserPageChords.ts': {
    count: 1,
    reason: 'replays a native browser page\'s keyboard chord as a KeyboardEvent to the window\'s own key handlers',
  },
};
// Legacy pre-0.1.0 wire texts of a dispatcher refusal: no production code
// matches or displays them. Only dispatchRefusal.ts imports the generated
// refusal sentences table.
const DISPATCH_REFUSAL_TEXT = /method not registered|params, got \d|too many parameters|bad parameter \d/;
const DISPATCH_REFUSAL_OWNER = 'lib/transport/dispatchRefusal.ts';
const DISPATCH_REFUSAL_TABLE = 'lib/generated/dispatchRefusalConstants.ts';
const RANDOM_ID_ALLOWLIST: Record<string, string> = {};

// 7. A send is built by the one builder that mints its idempotency id.
//
// A frame re-sent over a replacement socket is answered from the first
// arrival's record, and the id is the whole basis of that match. A send vector
// that assembles its own options object therefore looks like a NEW message on
// every retry — which is one turn started twice. `implementProposedPlan` was
// exactly that: an inline literal, no id, until this rule existed.
//
// The rule is on the IMPORT rather than the call, because the call's third
// argument is a variable at most sites and matching its provenance textually
// would be a guess. A module that reaches one of these RPCs either BUILDS its
// options (imports `buildSendOptions`) or was HANDED them already built (names
// `OutgoingSendOptions`, the only type that shape has) — a pass-through like
// `sendQueue.registerQueueItem` is the second. Inlining an object literal is
// neither, and that is the whole offence. The allowlist is empty.
const SEND_RPCS = ['SendMessageWithOptions', 'RegisterQueueItem'] as const;
const SEND_OPTIONS_BUILDER = 'buildSendOptions';
// A TEXT probe rather than an import name: the type arrives through
// `import type`, which `parseClause` deliberately drops as a non-runtime read.
const SEND_OPTIONS_TYPE = /\bOutgoingSendOptions\b/;
const SEND_OPTIONS_OWNER = 'lib/utils/sendOptions.ts';
const SEND_OPTIONS_ALLOWLIST: Record<string, string> = {};

// ---------------------------------------------------------------------------

interface ParsedImport {
  /** Module specifier as written. */
  readonly specifier: string;
  /** Named (non-type) bindings pulled in. */
  readonly names: readonly string[];
  /** `import * as x` or `import('…')` — grants the module's whole surface. */
  readonly wholeModule: boolean;
  /** `import('…')`, which puts the target in its own chunk rather than this one. */
  readonly dynamic: boolean;
  /** `import type` or `export type … from`: erased, so no edge of the module graph. */
  readonly typeOnly: boolean;
}

/**
 * The rules are about imports, so the walk is `.ts` / `.svelte` only.
 * `stores/` IS included; rule 1 scopes per owner and rule 2 filters it out.
 */
const SOURCE_EXTENSIONS = /\.(ts|svelte)$/;

/** Whether a specifier resolves to a module that re-exports generated RPCs. */
function isBindingsModule(fromFile: string, specifier: string): boolean {
  const local = resolveLocalModule(fromFile, specifier);
  if (local === null) return false;
  return local === BINDINGS_MODULE || local.startsWith(GENERATED_BINDINGS_DIR + sep);
}

// Anchored on the import/export keyword and stopped at the statement's `;`, so
// a non-greedy clause match can never run past the statement it started in.
const STATIC_IMPORT = /(?:^|[;{}\n])\s*(?:import|export)\s+([^;]*?)\s+from\s*(['"])([^'"]+)\2/g;
const SIDE_EFFECT_IMPORT = /(?:^|[;{}\n])\s*import\s*(['"])([^'"]+)\1/g;
const MENTIONS_IMPORT_CALL = /\bimport\s*\(/;
// Markup has no syntax tree here, so a call is told from a type by what is
// around it: `typeof import('x')` and `import('x').T` are types, a call
// followed by a Promise method is a call.
const MARKUP_DYNAMIC_IMPORT = /\bimport\s*\(\s*(['"])([^'"]+)\1\s*\)(?:\s*\.\s*([A-Za-z_$][\w$]*))?/g;
const PROMISE_METHODS = new Set(['then', 'catch', 'finally']);

/** `file`'s imports. `file` names the language: a component's markup can
 * hold `import()` calls (a `load` prop, an `{#await import(...)}` block),
 * a module's cannot. */
function parseImports(source: string, file: string): ParsedImport[] {
  const imports: ParsedImport[] = [];
  for (const match of source.matchAll(STATIC_IMPORT)) {
    imports.push({ specifier: match[3]!, ...parseClause(match[1]!), dynamic: false, typeOnly: isTypeOnlyClause(match[1]!) });
  }
  for (const match of source.matchAll(SIDE_EFFECT_IMPORT)) {
    imports.push({ specifier: match[2]!, names: [], wholeModule: false, dynamic: false, typeOnly: false });
  }
  for (const specifier of dynamicImportSpecifiers(file, source)) {
    imports.push({ specifier, names: [], wholeModule: true, dynamic: true, typeOnly: false });
  }
  return imports;
}

/** The specifiers of `file`'s runtime `import()` calls. Scripts are read by
 * syntax tree, so a comment and a type (`typeof import('x')`,
 * `import('x').T`) are not calls. */
function dynamicImportSpecifiers(file: string, text: string): string[] {
  if (!MENTIONS_IMPORT_CALL.test(text)) return [];
  const specifiers: string[] = [];
  const visit = (node: ts.Node): void => {
    if (ts.isCallExpression(node) && node.expression.kind === ts.SyntaxKind.ImportKeyword) {
      const [argument] = node.arguments;
      if (argument && ts.isStringLiteralLike(argument)) specifiers.push(argument.text);
    }
    ts.forEachChild(node, visit);
  };
  for (const code of scriptBlocksOf(file, text)) {
    if (MENTIONS_IMPORT_CALL.test(code)) visit(ts.createSourceFile(file, code, ts.ScriptTarget.Latest, false, ts.ScriptKind.TS));
  }
  if (!file.endsWith('.svelte')) return specifiers;
  const markup = text.replace(HTML_COMMENT_RE, '').replace(SCRIPT_BLOCK_RE, '');
  for (const match of markup.matchAll(MARKUP_DYNAMIC_IMPORT)) {
    if (/\btypeof\s*$/.test(markup.slice(Math.max(0, match.index - 16), match.index))) continue;
    if (match[3] !== undefined && !PROMISE_METHODS.has(match[3])) continue;
    specifiers.push(match[2]!);
  }
  return specifiers;
}

interface ParsedExports {
  /** Exported name → the specifier and name it is re-exported from ('*' for a namespace). */
  readonly reexports: ReadonlyMap<string, { readonly specifier: string; readonly name: string }>;
  /** `export * from` specifiers. */
  readonly stars: readonly string[];
  /** Names this module declares and exports itself. */
  readonly declares: ReadonlySet<string>;
}

const REEXPORT_NAMED = /(?:^|[;{}\n])\s*export\s*(type\s+)?\{([^}]*)\}\s*from\s*(['"])([^'"]+)\3/g;
const REEXPORT_STAR = /(?:^|[;{}\n])\s*export\s*\*\s*(?:as\s+([A-Za-z_$][\w$]*)\s*)?from\s*(['"])([^'"]+)\2/g;
const EXPORT_LOCAL = /(?:^|[;{}\n])\s*export\s*(type\s+)?\{([^}]*)\}(?!\s*from)/g;
const EXPORT_DECLARED = /(?:^|[;{}\n])\s*export\s+(?:declare\s+)?(?:async\s+)?(?:function\*?|const|let|var|class|enum)\s+([A-Za-z_$][\w$]*)/g;
const IMPORT_BINDINGS = /(?:^|[;{}\n])\s*import\s+(?!type\s)([^;]*?)\s+from\s*(['"])([^'"]+)\2/g;

/** `a as b` pieces of a brace list, type-only pieces dropped: [local, exported]. */
function bracePieces(list: string): [string, string][] {
  const out: [string, string][] = [];
  for (const raw of list.split(',')) {
    const piece = raw.trim();
    if (!piece || /^type\s/.test(piece)) continue;
    const [local, exported] = piece.split(/\s+as\s+/).map((part) => part.trim());
    if (local) out.push([local, exported ?? local]);
  }
  return out;
}

function parseExports(source: string): ParsedExports {
  const reexports = new Map<string, { specifier: string; name: string }>();
  const stars: string[] = [];
  const declares = new Set<string>();
  for (const match of source.matchAll(REEXPORT_NAMED)) {
    if (match[1]) continue;
    for (const [local, exported] of bracePieces(match[2]!)) reexports.set(exported, { specifier: match[4]!, name: local });
  }
  for (const match of source.matchAll(REEXPORT_STAR)) {
    if (match[1]) reexports.set(match[1], { specifier: match[3]!, name: '*' });
    else stars.push(match[3]!);
  }
  // A binding this module imported and exports again is a re-export too.
  const imported = new Map<string, { specifier: string; name: string }>();
  for (const match of source.matchAll(IMPORT_BINDINGS)) {
    const clause = match[1]!.trim();
    const specifier = match[3]!;
    const namespace = clause.match(/\*\s+as\s+([A-Za-z_$][\w$]*)/);
    if (namespace) imported.set(namespace[1]!, { specifier, name: '*' });
    const braces = clause.match(/\{([\s\S]*)\}/);
    if (braces) for (const [name, local] of bracePieces(braces[1]!)) imported.set(local, { specifier, name });
    const fallback = clause.match(/^([A-Za-z_$][\w$]*)\s*(?:,|$)/);
    if (fallback) imported.set(fallback[1]!, { specifier, name: 'default' });
  }
  for (const match of source.matchAll(EXPORT_LOCAL)) {
    if (match[1]) continue;
    for (const [local, exported] of bracePieces(match[2]!)) {
      const from = imported.get(local);
      if (from) reexports.set(exported, from);
      else declares.add(exported);
    }
  }
  for (const match of source.matchAll(EXPORT_DECLARED)) declares.add(match[1]!);
  return { reexports, stars, declares };
}

function parseClause(clause: string): { names: string[]; wholeModule: boolean } {
  const trimmed = clause.trim();
  if (/(^|,)\s*\*\s+as\s+/.test(trimmed)) return { names: [], wholeModule: true };
  // `import type { … }` brings in no runtime value, so it cannot be a state read.
  const typeOnlyStatement = /^type\b/.test(trimmed);
  const braces = trimmed.match(/\{([\s\S]*)\}/);
  if (!braces) return { names: [], wholeModule: false };
  const names: string[] = [];
  for (const raw of braces[1]!.split(',')) {
    const piece = raw.trim();
    if (!piece || typeOnlyStatement || /^type\s/.test(piece)) continue;
    const name = piece.split(/\s+as\s+/)[0]!.trim();
    if (name) names.push(name);
  }
  return { names, wholeModule: false };
}

/** Whether an import or re-export clause brings in no runtime value: `type
 * { … }`, or braces whose every piece is `type X`. A default or namespace
 * binding beside them is a value. */
function isTypeOnlyClause(clause: string): boolean {
  const trimmed = clause.trim();
  if (/^type\b/.test(trimmed)) return true;
  const braces = trimmed.match(/^\{([\s\S]*)\}$/);
  if (!braces) return false;
  const pieces = braces[1]!.split(',').map((piece) => piece.trim()).filter(Boolean);
  return pieces.length > 0 && pieces.every((piece) => /^type\s/.test(piece));
}

/** Absolute, extensionless path a specifier points at, or null when external. */
function resolveLocalModule(fromFile: string, specifier: string): string | null {
  let path: string;
  if (specifier.startsWith('.')) {
    path = resolve(dirname(fromFile), specifier);
  } else if (specifier.startsWith('~/')) {
    // tsconfig maps `~/*` to `src/*`.
    path = join(SRC_ROOT, specifier.slice(2));
  } else {
    return null;
  }
  return withoutModuleExtension(path);
}

function withoutModuleExtension(path: string): string {
  return path.replace(/\.svelte\.(ts|js)$/, '').replace(/\.(ts|js|svelte)$/, '');
}

// Rule: under components/sidebar/, only the entry projection reads the
// projects store and the sidebar's entry continuity.
//
// A repository checked out on several computers is one sidebar row, so what
// that row shows is a fact about the entry and not about any one checkout.
// `sidebarEntries.ts` builds the entry value from those two stores, and a
// new fact about a row is added to that value instead of derived beside it.
// The rule is by module and default-deny: from either store a file here may
// import only the names listed below for it, and everything else, a name
// added later included, fails. Each import is resolved through re-exports
// (`export { x } from`, `export *`, and an imported binding exported again)
// to the module that declares it, so another module re-exporting a read
// does not open a way around. What the rule does not see is a function in
// another module that calls a read and returns its answer.
const SIDEBAR_DIR = join(SRC_ROOT, 'lib', 'components', 'sidebar');
const PROJECTS_STORE = join(STORES_DIR, 'projects');
const ENTRY_CONTINUITY_STORE = join(STORES_DIR, 'sidebarEntryContinuity');
const SIDEBAR_ENTRY_OWNER = 'lib/components/sidebar/sidebarEntries.ts';
const ANY_SIDEBAR_FILE = '*';
// Fenced module → name → the files under components/sidebar that may import
// it, or ANY_SIDEBAR_FILE. Writers only: none of them answers a question
// about a row.
const SIDEBAR_FENCED_IMPORTS: ReadonlyMap<string, Readonly<Record<string, string>>> = new Map<string, Readonly<Record<string, string>>>([
  [PROJECTS_STORE, {
    updateProjectLocal: ANY_SIDEBAR_FILE,
    removeProjectLocal: ANY_SIDEBAR_FILE,
    // The delete action confirms a deletion, which forgets the entry's disclosure.
    deleteProjectLocal: 'lib/components/sidebar/ProjectContextMenu.svelte',
    reorderProjects: ANY_SIDEBAR_FILE,
  }],
  [ENTRY_CONTINUITY_STORE, {
    revealProject: ANY_SIDEBAR_FILE,
    // A row reports a toggle to the list that has the entry rather than
    // writing its disclosure itself.
    setEntryExpanded: 'lib/components/sidebar/ProjectsSection.svelte',
    setEntryListLimit: 'lib/components/sidebar/SidebarTreeList.svelte',
    resetEntryListLimit: 'lib/components/sidebar/SidebarTreeList.svelte',
  }],
]);
// Shrink-only. Project-level surfaces that happen to live in this directory,
// not readers of the sidebar tree.
const SIDEBAR_PROJECT_READ_ALLOWLIST: Record<string, { count: number; reason: string }> = {
  'lib/components/sidebar/AssistantProjectsPicker.svelte#lib/stores/projects#getProjects':
    { count: 1, reason: 'ticks the projects one assistant serves, which is a list of projects and not the sidebar tree' },
  'lib/components/sidebar/AssistantsSection.svelte#lib/stores/projects#getProjectLabelText':
    { count: 1, reason: "labels the projects an assistant serves on its card, which is not a project row's label" },
};

// Rule: under components/sidebar/, a group's and the Assistants section's list
// sizes are read and written by the list that renders them.
//
// A row reports a "Show more" or "Show less" to the list, which owns the
// limit it renders by. Resolved through re-exports like the rule above. A
// project's own list sizes and folds are the next rule's.
const THREAD_LIST_SIZES: Record<string, string> = {
  getThreadListVisibleLimit: 'lib/components/sidebar/SidebarTreeList.svelte',
  setThreadListVisibleLimit: 'lib/components/sidebar/SidebarTreeList.svelte',
  collapseThreadList: 'lib/components/sidebar/SidebarTreeList.svelte',
};
const SIDEBAR_STORE = join(STORES_DIR, 'sidebar');
// Shrink-only, and empty.
const SIDEBAR_LIST_SIZE_ALLOWLIST: Record<string, string> = {};

// Rule: a disclosure record is made only by the store that keeps it.
//
// A record constructor takes any storage key, so a module that made one
// under a key another store keeps would write over that store's record. The
// sidebar store makes the groups', the sections' and the Assistants' records;
// the entry continuity store makes a project entry's. Default-deny over every
// source outside tests: only the continuity store may import a constructor,
// resolved through re-exports like the rules above, and a whole-module import
// that reaches the sidebar store is refused anywhere else. What the rule does
// not see is a write through appStorage under the same key.
const RECORD_CONSTRUCTORS = new Set(['keySetRecord', 'listLimitRecord']);
const RECORD_CONSTRUCTOR_IMPORTER = 'lib/stores/sidebarEntryContinuity.svelte.ts';
// Shrink-only, and empty.
const RECORD_CONSTRUCTOR_ALLOWLIST: Record<string, string> = {};

// Rule: a computer's kept catalog records are written only by its write queue.
//
// Every write of the three records is the computer's whole tree, made by the
// one queue per computer (stores/computerCatalogWriter.ts), which writes only
// while the computer's three catalogs are one tree and only under the stamps
// this window holds. A second caller could write catalogs that were never
// held together, or a request the queue is still holding. Default-deny over
// every source outside tests: only the queue may import the write, resolved
// through re-exports like the rules above, and a whole-module import that
// reaches the replica session is refused anywhere else.
const REPLICA_CATALOG_WRITES = new Set(['putReplicaTree']);
const REPLICA_SESSION = join(SRC_ROOT, 'lib', 'replica', 'session');
const REPLICA_CATALOG_WRITER = 'lib/stores/computerCatalogWriter.ts';
// Shrink-only, and empty.
const REPLICA_CATALOG_WRITE_ALLOWLIST: Record<string, string> = {};

// A call, not the words: the comments in lib/transport/ discuss `Events.On`
// by name and must not read as subscriptions.
const EVENTS_ON_CALL = /\bEvents\s*\.\s*On\s*\(/;
// A raw `setInterval(` or a Lifetime's `life.interval(`.
const SET_INTERVAL_CALL = /\bsetInterval\s*\(|\.interval\s*\(/;
const WEIGHTED_LRU_MODULE = join(SRC_ROOT, 'lib', 'utils', 'weightedLruCache');
const DRAFT_SOURCE_CACHE_MODULE = join(SRC_ROOT, 'lib', 'stores', 'draftSourceCache');
const IDLE_CACHE_TRIM_MODULES = new Set([
  join(SRC_ROOT, 'lib', 'stores', 'idleCacheTrim'),
  join(SRC_ROOT, 'lib', 'stores', 'idleCacheTrimRegistry'),
]);

// Shrink-only: components that intentionally run their own bounded interval
// (a shared ticker or a modal/section RPC poll). Countdown and relative-time
// clocks belong on `createSharedNowClock` / `minuteClock`.
const COMPONENT_SET_INTERVAL_ALLOWLIST: Record<string, string> = {
  'lib/components/chat/useRunningElapsed.svelte.ts':
    'owns the shared 1s elapsed-time ticker subscribed to by running tool and turn rows',
  'lib/components/settings/DevicesSection.svelte':
    '3s pairing-status RPC poll active only while pending links exist',
  'lib/components/settings/NetworkSection.svelte':
    'bounded network-status RPC poll active only while the Settings Network section is open',
  'lib/components/settings/PairDeviceModal.svelte':
    'pairing-status RPC poll active only while the pairing modal is open',
};

// Shrink-only: weighted LRU caches that deliberately survive idle trim.
const WEIGHTED_LRU_IDLE_TRIM_ALLOWLIST: Record<string, string> = {
  'lib/components/chat/markdown/renderedHeightCache.ts':
    'retains rendered-height entries (keyed by source length and 64-bit FNV-1a hash, capped at 200 math and 100 mermaid entries) across idle trim so remounted blocks keep their measured height without layout jumps',
};

// Shrink-only, and empty: every createDraftSourceCache caller wires idle trim.
const DRAFT_SOURCE_CACHE_IDLE_TRIM_ALLOWLIST: Record<string, string> = {};

const REACTIVE_COLLECTION_CONSTRUCTORS = new Set(['Map', 'Set', 'SvelteMap', 'SvelteSet']);
const NATIVE_COLLECTION_CONSTRUCTORS = new Set(['Map', 'Set']);
const READONLY_COLLECTION_TYPES = new Set(['ReadonlyMap', 'ReadonlySet']);
const HTML_COMMENT_RE = /<!--[\s\S]*?-->/g;
const SCRIPT_BLOCK_RE = /<script\b[^>]*>([\s\S]*?)<\/script>/gi;

function scriptBlocksOf(file: string, text: string): string[] {
  if (!file.endsWith('.svelte')) return [text];
  const withoutComments = text.replace(HTML_COMMENT_RE, '');
  const blocks: string[] = [];
  for (const match of withoutComments.matchAll(SCRIPT_BLOCK_RE)) blocks.push(match[1]);
  return blocks;
}

function typeNodeContainsMutableNativeCollection(node: ts.TypeNode | undefined): string | null {
  if (!node) return null;
  if (ts.isTypeReferenceNode(node) && ts.isIdentifier(node.typeName) && NATIVE_COLLECTION_CONSTRUCTORS.has(node.typeName.text)) {
    return node.typeName.text;
  }
  if (ts.isParenthesizedTypeNode(node)) return typeNodeContainsMutableNativeCollection(node.type);
  if (ts.isUnionTypeNode(node)) {
    for (const member of node.types) {
      const found = typeNodeContainsMutableNativeCollection(member);
      if (found) return found;
    }
  }
  return null;
}

function typeNodeIsReadonlyCollection(node: ts.TypeNode | undefined): boolean {
  if (!node) return false;
  if (ts.isTypeReferenceNode(node) && ts.isIdentifier(node.typeName)) {
    return READONLY_COLLECTION_TYPES.has(node.typeName.text);
  }
  if (ts.isParenthesizedTypeNode(node)) return typeNodeIsReadonlyCollection(node.type);
  if (ts.isUnionTypeNode(node)) {
    let hasReadonly = false;
    for (const member of node.types) {
      if (typeNodeIsReadonlyCollection(member)) {
        hasReadonly = true;
      } else if (
        (ts.isLiteralTypeNode(member) && member.literal.kind === ts.SyntaxKind.NullKeyword)
        || member.kind === ts.SyntaxKind.UndefinedKeyword
      ) {
        continue;
      } else {
        return false;
      }
    }
    return hasReadonly;
  }
  return false;
}

function unwrapExpression(expr: ts.Expression): ts.Expression {
  let cur = expr;
  while (
    ts.isParenthesizedExpression(cur)
    || ts.isVoidExpression(cur)
    || ts.isAsExpression(cur)
    || ts.isSatisfiesExpression(cur)
  ) {
    cur = cur.expression;
  }
  return cur;
}

function isDollarEffectRootCall(expr: ts.Expression): boolean {
  const unwrapped = unwrapExpression(expr);
  return (
    ts.isCallExpression(unwrapped)
    && ts.isPropertyAccessExpression(unwrapped.expression)
    && ts.isIdentifier(unwrapped.expression.expression)
    && unwrapped.expression.expression.text === '$effect'
    && unwrapped.expression.name.text === 'root'
  );
}

interface SourceAstScan {
  readonly reactiveCollectionFindings: string[];
  readonly discardedEffectRoots: string[];
  readonly wireSubscriptionCalls: string[];
  /** Specifiers named in type position: `import('x').T`, `typeof import('x')`. */
  readonly importTypeSpecifiers: string[];
  /** Specifiers of every `import … from`, `import 'x'` and `export … from`
   * declaration, type-only included, read from the syntax tree. */
  readonly declarationSpecifiers: string[];
}

function scanSourceAst(file: string, text: string): SourceAstScan {
  const reactiveCollectionFindings: string[] = [];
  const discardedEffectRoots: string[] = [];
  const wireSubscriptionCalls: string[] = [];
  const importTypeSpecifiers: string[] = [];
  const declarationSpecifiers: string[] = [];

  for (const code of scriptBlocksOf(file, text)) {
    const sf = ts.createSourceFile(file, code, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
    const eventNames = new Set(['wailsEventOn']);
    const eventNamespaces = new Set<string>();
    for (const statement of sf.statements) {
      if ((ts.isImportDeclaration(statement) || ts.isExportDeclaration(statement))
        && statement.moduleSpecifier && ts.isStringLiteral(statement.moduleSpecifier)) {
        declarationSpecifiers.push(statement.moduleSpecifier.text);
      }
      if (!ts.isImportDeclaration(statement) || !statement.importClause || statement.importClause.isTypeOnly) continue;
      const bindings = statement.importClause.namedBindings;
      if (bindings && ts.isNamedImports(bindings)) {
        for (const binding of bindings.elements) {
          if (!binding.isTypeOnly && (binding.propertyName ?? binding.name).text === 'wailsEventOn') eventNames.add(binding.name.text);
        }
      } else if (bindings && ts.isNamespaceImport(bindings) && ts.isStringLiteral(statement.moduleSpecifier)
        && /(?:^|\/)wailsEvents$/.test(statement.moduleSpecifier.text)) {
        eventNamespaces.add(bindings.name.text);
      }
    }
    const visit = (node: ts.Node): void => {
      if (ts.isImportTypeNode(node) && ts.isLiteralTypeNode(node.argument) && ts.isStringLiteral(node.argument.literal)) {
        importTypeSpecifiers.push(node.argument.literal.text);
      }
      if (ts.isCallExpression(node)) {
        const callee = node.expression;
        if ((ts.isIdentifier(callee) && eventNames.has(callee.text))
          || (ts.isPropertyAccessExpression(callee) && ts.isIdentifier(callee.expression)
            && eventNamespaces.has(callee.expression.text) && callee.name.text === 'wailsEventOn')) {
          wireSubscriptionCalls.push('calls wailsEventOn');
        } else if (ts.isPropertyAccessExpression(callee) && ts.isIdentifier(callee.expression)
          && callee.expression.text === 'Events' && callee.name.text === 'On') {
          wireSubscriptionCalls.push('calls Events.On, the raw subscription behind wailsEventOn');
        }
      }
      if (ts.isExpressionStatement(node) && isDollarEffectRootCall(node.expression)) {
        discardedEffectRoots.push('discards the disposer returned by a standalone $effect.root(...) statement');
      }
      if (ts.isCallExpression(node)) {
        const firstArg = node.arguments[0] ? unwrapExpression(node.arguments[0]) : undefined;
        const ctor =
          firstArg
          && ts.isNewExpression(firstArg)
          && ts.isIdentifier(firstArg.expression)
          && REACTIVE_COLLECTION_CONSTRUCTORS.has(firstArg.expression.text)
            ? firstArg.expression.text
            : null;
        const parentType =
          ts.isVariableDeclaration(node.parent) || ts.isPropertyDeclaration(node.parent)
            ? node.parent.type
            : undefined;
        const explicitType = node.typeArguments?.[0] ?? parentType;

        if (ts.isIdentifier(node.expression) && node.expression.text === '$state') {
          if (ctor) {
            reactiveCollectionFindings.push(
              `wraps \`new ${ctor}()\` in \`$state(...)\` — use \`SvelteMap\`/\`SvelteSet\` directly or \`$state.raw<ReadonlyMap/ReadonlySet>(new Map/Set())\``,
            );
          } else {
            const mutableType = typeNodeContainsMutableNativeCollection(explicitType);
            if (mutableType) {
              reactiveCollectionFindings.push(
                `types \`$state(...)\` as a mutable \`${mutableType}\` — use \`Svelte${mutableType}\` or \`$state.raw<Readonly${mutableType}>(...)\``,
              );
            }
          }
        } else if (
          ts.isPropertyAccessExpression(node.expression)
          && ts.isIdentifier(node.expression.expression)
          && node.expression.expression.text === '$state'
          && node.expression.name.text === 'raw'
        ) {
          if (ctor && NATIVE_COLLECTION_CONSTRUCTORS.has(ctor)) {
            const typedReadonly =
              typeNodeIsReadonlyCollection(node.typeArguments?.[0])
              || typeNodeIsReadonlyCollection(parentType);
            if (!typedReadonly) {
              reactiveCollectionFindings.push(
                `types \`$state.raw(new ${ctor}())\` as a mutable \`${ctor}\` — annotate as \`Readonly${ctor}\` so in-place mutations fail type-checking`,
              );
            }
          } else {
            const mutableType = typeNodeContainsMutableNativeCollection(explicitType);
            if (mutableType) {
              reactiveCollectionFindings.push(
                `types \`$state.raw(...)\` as a mutable \`${mutableType}\` — annotate as \`Readonly${mutableType}\` so in-place mutations fail type-checking`,
              );
            }
          }
        }
      }
      ts.forEachChild(node, visit);
    };
    visit(sf);
  }

  return {
    reactiveCollectionFindings,
    discardedEffectRoots,
    wireSubscriptionCalls,
    importTypeSpecifiers,
    declarationSpecifiers,
  };
}

// ---------------------------------------------------------------------------
// Rule: frontend layers point down, and lib/transport/ is acyclic.
//
// components/ -> stores/ -> transport/. A transport module that imports a
// store drags store code into the eager `transport-vendor` chunk and lets
// transport evaluation depend on store initialization; a store that imports
// a component puts DOM and UI code behind state every surface reads. Both
// are refused outright, with no allowlist to grandfather an exception.
// lib/utils/ sits below stores/ and components/ and imports neither: a util
// that needs a store's value takes it as an argument or an installed reader,
// and one that reads or changes store state is a store.
// Inside lib/transport/, every import form (runtime, type-only, re-export,
// dynamic and `import('x').T`) is an edge and the graph must stay a DAG: a
// type edge is a value edge one refactor away.
const LIB_DIR = join(SRC_ROOT, 'lib');

/** Where an import edge points: the scanned file when the module is one,
 * else the extensionless `src/`-relative module path. */
interface ModuleEdge {
  readonly target: string;
  /** The top-level directory under lib/ the target lives in, or null. */
  readonly layer: string | null;
}

/** The lib/ layer of an absolute, extensionless module path. */
function libLayerOf(module: string): string | null {
  if (!module.startsWith(LIB_DIR + sep)) return null;
  return module.slice(LIB_DIR.length + 1).split(sep)[0] ?? null;
}

/** Every specifier a file names, one per import site, through every import
 * form: static, type-only, side-effect, `export … from` (all read from the
 * syntax tree), dynamic `import()` (markup included) and the type-position
 * `import('x').T`. */
function moduleSpecifiers(imports: readonly ParsedImport[], ast: SourceAstScan): string[] {
  return [
    ...ast.declarationSpecifiers,
    ...ast.importTypeSpecifiers,
    ...imports.filter((entry) => entry.dynamic).map((entry) => entry.specifier),
  ];
}

/** The local modules `specifiers` name from `file`. A directory resolves to
 * its `index` module, as the bundler resolves it. */
function moduleEdges(file: string, specifiers: readonly string[], fileOf: ReadonlyMap<string, string>): ModuleEdge[] {
  const edges: ModuleEdge[] = [];
  for (const specifier of specifiers) {
    const module = resolveLocalModule(file, specifier);
    if (module === null) continue;
    const target = fileOf.get(module) ?? fileOf.get(join(module, 'index')) ?? repoPath(module);
    edges.push({ target, layer: libLayerOf(module) });
  }
  return edges;
}

/** Extensionless absolute module path → `src/`-relative file, for the files scanned. */
function moduleFileIndex(files: readonly string[]): Map<string, string> {
  const index = new Map<string, string>();
  for (const file of files) index.set(withoutModuleExtension(file), repoPath(file));
  return index;
}

/** The import cycles of `graph`: each strongly connected component with more
 * than one module, or one module importing itself (Tarjan). */
function importCycles(graph: ReadonlyMap<string, ReadonlySet<string>>): string[][] {
  const index = new Map<string, number>();
  const low = new Map<string, number>();
  const onStack = new Set<string>();
  const stack: string[] = [];
  const cycles: string[][] = [];
  const connect = (node: string): void => {
    index.set(node, index.size);
    low.set(node, index.get(node)!);
    stack.push(node);
    onStack.add(node);
    for (const next of graph.get(node) ?? []) {
      if (!index.has(next)) {
        connect(next);
        low.set(node, Math.min(low.get(node)!, low.get(next)!));
      } else if (onStack.has(next)) {
        low.set(node, Math.min(low.get(node)!, index.get(next)!));
      }
    }
    if (low.get(node) !== index.get(node)) return;
    const component: string[] = [];
    let member: string;
    do {
      member = stack.pop()!;
      onStack.delete(member);
      component.push(member);
    } while (member !== node);
    if (component.length > 1 || graph.get(node)?.has(node)) cycles.push(component.sort());
  };
  for (const node of graph.keys()) if (!index.has(node)) connect(node);
  return cycles;
}

describe('architecture', () => {
  // Each file's text is read, reduced to the facts the rules need, and
  // dropped — holding ~800 whole sources for the lifetime of the suite bought
  // nothing but resident bytes.
  const sources = SCANNED.files(SOURCE_EXTENSIONS).map((file) => {
    const text = SCANNED.text(file);
    const sourceAst = scanSourceAst(file, text);
    const imports = parseImports(text, file);
    return {
      file,
      path: repoPath(file),
      imports,
      exports: parseExports(text),
      callsEventsOn: EVENTS_ON_CALL.test(text),
      callsRandomUUID: RANDOM_UUID_CALL.test(text),
      mentionsGetAnimations: GET_ANIMATIONS_MENTION.test(text),
      windowDispatches: text.match(WINDOW_DISPATCH_CALL)?.length ?? 0,
      callsSetInterval: SET_INTERVAL_CALL.test(text),
      namesSendOptionsType: SEND_OPTIONS_TYPE.test(text),
      reactiveCollectionFindings: sourceAst.reactiveCollectionFindings,
      discardedEffectRoots: sourceAst.discardedEffectRoots,
      wireSubscriptionCalls: sourceAst.wireSubscriptionCalls,
      moduleSpecifiers: moduleSpecifiers(imports, sourceAst),
      namesDispatchRefusalText: DISPATCH_REFUSAL_TEXT.test(text),
      inStores: file.startsWith(STORES_DIR + sep),
    };
  });

  const moduleFiles = moduleFileIndex(sources.map((source) => source.file));
  const edges = sources.map((source) => ({
    source,
    layer: libLayerOf(source.file),
    edges: moduleEdges(source.file, source.moduleSpecifiers, moduleFiles),
  }));
  const layerImports = (from: string, to: string): string[] => edges
    .filter((entry) => entry.layer === from)
    .flatMap((entry) => entry.edges.filter((edge) => edge.layer === to).map((edge) => `${entry.source.path} -> ${edge.target}`));

  it('keeps every frontend layer import pointing down', () => {
    expect(edges.filter((entry) => entry.layer === 'transport').length).toBeGreaterThan(20);
    expect(edges.filter((entry) => entry.layer === 'stores').length).toBeGreaterThan(50);
    expect(edges.filter((entry) => entry.layer === 'utils').length).toBeGreaterThan(50);
    expect(layerImports('stores', 'transport').length).toBeGreaterThan(0);

    expect(layerImports('transport', 'stores'), 'lib/transport/ imports lib/stores/. Pass the value in, or install a resolver from the store at load (transport/selectedRoute.ts).').toEqual([]);
    expect(layerImports('transport', 'components'), 'lib/transport/ imports lib/components/.').toEqual([]);
    expect(layerImports('stores', 'components'), 'lib/stores/ imports lib/components/. Move state or pure logic down out of components/, or take the UI capability as a hook.').toEqual([]);
    expect(layerImports('utils', 'stores'), 'lib/utils/ imports lib/stores/. Take the value as an argument or an installed reader, or move a module that reads or changes store state into stores/.').toEqual([]);
    expect(layerImports('utils', 'components'), 'lib/utils/ imports lib/components/. Move the shared logic down into lib/utils/.').toEqual([]);
  });

  it.each([
    ['transport', 20, 40],
    ['stores', 200, 400],
  ] as const)('keeps lib/%s/ acyclic over every import form', (layer, minFiles, minEdges) => {
    const graph = new Map<string, Set<string>>();
    let edgeCount = 0;
    for (const entry of edges) {
      if (entry.layer !== layer) continue;
      const targets = new Set(entry.edges.filter((edge) => edge.layer === layer).map((edge) => edge.target));
      graph.set(entry.source.path, targets);
      edgeCount += targets.size;
    }
    expect(graph.size).toBeGreaterThan(minFiles);
    expect(edgeCount).toBeGreaterThan(minEdges);
    expect(
      importCycles(graph),
      `Import cycles inside lib/${layer}/. Move the shared declaration into the lower module.`,
    ).toEqual([]);
  });

  it('reads every import form as a module edge and finds every cycle shape', () => {
    const file = join(LIB_DIR, 'transport', 'probe.ts');
    const text = [
      "import { a } from './a';",
      "import type { B } from './b';",
      "import './c';",
      "export { d } from './d';",
      "export type { E } from './e';",
      "export * from './f';",
      "const g = () => import('./g');",
      "let h: import('./h').H;",
      "let i: typeof import('./i');",
      "import { j } from '~/lib/stores/j';",
      "import { k } from 'svelte';",
      "export{ l } from './l';",
      "import { m } from /* note */ './m';",
      "import { n } from './barrel';",
    ].join('\n');
    const barrel = new Map([[join(LIB_DIR, 'transport', 'barrel', 'index'), 'lib/transport/barrel/index.ts']]);
    const found = moduleEdges(file, moduleSpecifiers(parseImports(text, file), scanSourceAst(file, text)), barrel);
    expect(found.map((edge) => `${edge.layer}:${edge.target}`).sort()).toEqual([
      'stores:lib/stores/j',
      ...'abcdefghilm'.split('').map((name) => `transport:lib/transport/${name}`),
      'transport:lib/transport/barrel/index.ts',
    ].sort());

    const graph = (pairs: string): Map<string, Set<string>> => {
      const out = new Map<string, Set<string>>();
      for (const pair of pairs.split(' ')) {
        const [from, to] = pair.split('>') as [string, string];
        out.set(from, (out.get(from) ?? new Set()).add(to));
        if (!out.has(to)) out.set(to, new Set());
      }
      return out;
    };
    expect(importCycles(graph('a>b b>c c>d'))).toEqual([]);
    expect(importCycles(graph('a>b b>a c>d d>e e>c f>f g>h')).sort()).toEqual([['a', 'b'], ['c', 'd', 'e'], ['f']]);
  });

  it('keeps every entity-owned RPC with the store that owns it', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (source.path === BINDINGS_WRAPPER) continue;
      const reasons: string[] = [];
      for (const parsed of source.imports) {
        const fromBindings = isBindingsModule(source.file, parsed.specifier);
        if (fromBindings && parsed.wholeModule) {
          reasons.push(
            `imports the whole ${parsed.specifier} surface, which includes every entity-owned RPC`,
          );
          continue;
        }
        // Names are matched on ANY specifier, not just stores/bindings: the
        // generated `bindings/agent-overflow/app` module exports the same
        // functions, and a rule that only knew the wrapper would wave through
        // the one import path that skips it.
        for (const name of parsed.names) {
          const owner = ENTITY_OWNED_BINDINGS[name];
          if (!owner || owner.owner === source.path) continue;
          reasons.push(`${name} is owned by ${owner.owner} — ${owner.where}`);
        }
      }
      if (reasons.length > 0) offenders.set(source.path, reasons);
    }
    expectAllowlistExact(
      offenders,
      ENTITY_BINDING_ALLOWLIST,
      'New violations.',
      'Read the entity through its store instead of re-fetching it; see frontend/CLAUDE.md → State Boundaries.',
    );
  });

  // Every module's exports, by its extensionless path, for resolving an
  // import to the module that declares it.
  const exportsByModule = new Map(sources.map((source) => [
    source.file.replace(/(\.svelte)?\.(ts|js|svelte)$/, ''),
    { file: source.file, ...source.exports },
  ]));

  /** The module that declares `name` as `module` exports it, through re-exports. */
  function originOf(module: string, name: string, seen = new Set<string>()): { module: string; name: string } {
    const key = `${module}#${name}`;
    if (seen.has(key)) return { module, name };
    seen.add(key);
    const info = exportsByModule.get(module);
    if (info === undefined) return { module, name };
    const named = info.reexports.get(name);
    if (named !== undefined) {
      const target = resolveLocalModule(info.file, named.specifier);
      if (target === null) return { module, name };
      return named.name === '*' ? { module: target, name: '*' } : originOf(target, named.name, seen);
    }
    if (info.declares.has(name)) return { module, name };
    for (const specifier of info.stars) {
      const target = resolveLocalModule(info.file, specifier);
      if (target === null) continue;
      const found = originOf(target, name, seen);
      if (found.module !== target || exportsByModule.get(target)?.declares.has(name)) return found;
    }
    return { module, name };
  }

  /** Which of `fenced` a whole-module import of `module` reaches. */
  function reachedBehind(module: string, fenced: ReadonlySet<string>, seen = new Set<string>()): string[] {
    if (fenced.has(module)) return [module];
    if (seen.has(module)) return [];
    seen.add(module);
    const info = exportsByModule.get(module);
    if (info === undefined) return [];
    const reached = new Set<string>();
    for (const name of info.reexports.keys()) {
      const origin = originOf(module, name);
      if (fenced.has(origin.module)) reached.add(origin.module);
    }
    for (const specifier of info.stars) {
      const target = resolveLocalModule(info.file, specifier);
      if (target !== null) for (const found of reachedBehind(target, fenced, seen)) reached.add(found);
    }
    return [...reached];
  }
  const FENCED_STORES = new Set(SIDEBAR_FENCED_IMPORTS.keys());

  function sidebarProjectFindings(source: typeof sources[number], ownerReads: Set<string>): Map<string, string[]> {
    const findings = new Map<string, string[]>();
    const add = (site: string, reason: string): void => {
      const key = `${source.path}#${site}`;
      findings.set(key, [...(findings.get(key) ?? []), reason]);
    };
    for (const parsed of source.imports) {
      const module = resolveLocalModule(source.file, parsed.specifier);
      if (module === null) continue;
      if (parsed.wholeModule) {
        for (const fenced of reachedBehind(module, FENCED_STORES)) {
          if (source.path === SIDEBAR_ENTRY_OWNER) ownerReads.add(fenced);
          else add(`${repoPath(fenced)}#*`, `imports the whole of ${parsed.specifier}, which reaches ${repoPath(fenced)}`);
        }
        continue;
      }
      for (const name of parsed.names) {
        const origin = originOf(module, name);
        const allowed = SIDEBAR_FENCED_IMPORTS.get(origin.module);
        if (allowed === undefined) continue;
        if (source.path === SIDEBAR_ENTRY_OWNER) {
          ownerReads.add(origin.module);
          continue;
        }
        const who = allowed[origin.name];
        if (who === ANY_SIDEBAR_FILE || who === source.path) continue;
        add(`${repoPath(origin.module)}#${origin.name}`, who === undefined
          ? `${name} (${repoPath(origin.module)}#${origin.name}) is not one of the names this directory may import from there`
          : `${name} (${repoPath(origin.module)}#${origin.name}) is ${who}'s to import`);
      }
    }
    return findings;
  }

  it('keeps every read of the projects and their entries in the sidebar entry projection', () => {
    const offenders = new Map<string, string[]>();
    const ownerReads = new Set<string>();
    for (const source of sources) {
      if (!source.file.startsWith(SIDEBAR_DIR + sep)) continue;
      for (const [site, reasons] of sidebarProjectFindings(source, ownerReads)) offenders.set(site, reasons);
    }
    // The projection must still be what reads both stores: with its reads
    // gone the rule would hold over a directory that had found another way.
    expect([...ownerReads].map(repoPath).sort(), `${SIDEBAR_ENTRY_OWNER} reads the stores it projects`)
      .toEqual([...SIDEBAR_FENCED_IMPORTS.keys()].map(repoPath).sort());
    expectSiteAllowlistExact(
      offenders,
      SIDEBAR_PROJECT_READ_ALLOWLIST,
      'New violations.',
      'Take the fact off the SidebarEntry the component is given (components/sidebar/sidebarEntries.ts); add it there if it is missing.',
    );
  });

  it('pins sidebar exceptions to resolved symbols and rejects whole-module imports', () => {
    const source = sources.find((item) => item.path === 'lib/components/sidebar/AssistantProjectsPicker.svelte');
    expect(source).toBeDefined();
    const check = (imports: string): void => expectSiteAllowlistExact(
      sidebarProjectFindings({ ...source!, imports: parseImports(imports, source!.file) }, new Set()),
      { 'lib/components/sidebar/AssistantProjectsPicker.svelte#lib/stores/projects#getProjects': SIDEBAR_PROJECT_READ_ALLOWLIST['lib/components/sidebar/AssistantProjectsPicker.svelte#lib/stores/projects#getProjects']! },
      'New violations.', 'Use the sidebar entry.',
    );
    check("import { getProjects } from '../../stores/projects.svelte';");
    check("import { getProjects as projectsForAssistant } from '../../stores/projects.svelte';");
    expect(() => check("import * as projects from '../../stores/projects.svelte';")).toThrow('New violations.');
    expect(() => check("import { entryIdFor } from '../../stores/projects.svelte';")).toThrow('New violations.');
    expect(() => check("import { getProjects, entryIdFor } from '../../stores/projects.svelte';")).toThrow('New violations.');
    expect(() => check('')).toThrow('shrink-only');
  });

  it("keeps a group's and the Assistants section's list sizes with the list that renders them", () => {
    const sidebarStore = new Set([SIDEBAR_STORE]);
    const offenders = new Map<string, string[]>();
    const owners = new Set<string>();
    for (const source of sources) {
      if (!source.file.startsWith(SIDEBAR_DIR + sep)) continue;
      const reasons: string[] = [];
      for (const parsed of source.imports) {
        const module = resolveLocalModule(source.file, parsed.specifier);
        if (module === null) continue;
        if (parsed.wholeModule) {
          if (reachedBehind(module, sidebarStore).length > 0) {
            reasons.push(`imports the whole of ${parsed.specifier}, which reaches the list sizes`);
          }
          continue;
        }
        for (const name of parsed.names) {
          const origin = originOf(module, name);
          if (origin.module !== SIDEBAR_STORE) continue;
          const owner = THREAD_LIST_SIZES[origin.name];
          if (owner === undefined) continue;
          if (owner === source.path) {
            owners.add(origin.name);
            continue;
          }
          reasons.push(`${name} (${repoPath(origin.module)}#${origin.name}) is ${owner}'s to read and write`);
        }
      }
      if (reasons.length > 0) offenders.set(source.path, reasons);
    }
    // The list still holds its names: with nothing importing them, this rule
    // would hold over a directory that had moved the sizes somewhere else.
    expect([...owners].sort()).toEqual(Object.keys(THREAD_LIST_SIZES).sort());
    expectAllowlistExact(
      offenders,
      SIDEBAR_LIST_SIZE_ALLOWLIST,
      'New violations.',
      'Report the change to the list that renders the rows (SidebarTreeList.svelte).',
    );
  });

  it('makes each disclosure record only in the store that keeps it', () => {
    const sidebarStore = new Set([SIDEBAR_STORE]);
    const offenders = new Map<string, string[]>();
    const imported = new Set<string>();
    for (const source of sources) {
      const reasons: string[] = [];
      for (const parsed of source.imports) {
        const module = resolveLocalModule(source.file, parsed.specifier);
        if (module === null) continue;
        if (parsed.wholeModule) {
          if (source.path !== RECORD_CONSTRUCTOR_IMPORTER && reachedBehind(module, sidebarStore).length > 0) {
            reasons.push(`imports the whole of ${parsed.specifier}, which reaches the record constructors`);
          }
          continue;
        }
        for (const name of parsed.names) {
          const origin = originOf(module, name);
          if (origin.module !== SIDEBAR_STORE || !RECORD_CONSTRUCTORS.has(origin.name)) continue;
          if (source.path === RECORD_CONSTRUCTOR_IMPORTER) {
            imported.add(origin.name);
            continue;
          }
          reasons.push(`${name} (${repoPath(origin.module)}#${origin.name}) makes a record only its keeper may make`);
        }
      }
      if (reasons.length > 0) offenders.set(source.path, reasons);
    }
    // The continuity store still makes its records with them: with its
    // imports gone the rule would hold over records made some other way.
    expect([...imported].sort()).toEqual([...RECORD_CONSTRUCTORS].sort());
    expectAllowlistExact(
      offenders,
      RECORD_CONSTRUCTOR_ALLOWLIST,
      'New violations.',
      'Read or write the disclosure through the store that keeps the record (sidebar.svelte.ts or sidebarEntryContinuity.svelte.ts).',
    );
  });

  it("writes a computer's kept catalogs only through its write queue", () => {
    const session = new Set([REPLICA_SESSION]);
    const offenders = new Map<string, string[]>();
    const imported = new Set<string>();
    for (const source of sources) {
      if (source.path === repoPath(`${REPLICA_SESSION}.ts`)) continue;
      const reasons: string[] = [];
      for (const parsed of source.imports) {
        const module = resolveLocalModule(source.file, parsed.specifier);
        if (module === null) continue;
        if (parsed.wholeModule) {
          if (source.path !== REPLICA_CATALOG_WRITER && reachedBehind(module, session).length > 0) {
            reasons.push(`imports the whole of ${parsed.specifier}, which reaches the catalog writes`);
          }
          continue;
        }
        for (const name of parsed.names) {
          const origin = originOf(module, name);
          if (origin.module !== REPLICA_SESSION || !REPLICA_CATALOG_WRITES.has(origin.name)) continue;
          if (source.path === REPLICA_CATALOG_WRITER) {
            imported.add(origin.name);
            continue;
          }
          reasons.push(`${name} (${repoPath(origin.module)}#${origin.name}) writes a kept catalog outside its computer's queue`);
        }
      }
      if (reasons.length > 0) offenders.set(source.path, reasons);
    }
    // The queue still writes through them: with its imports gone the rule
    // would hold over records written some other way.
    expect([...imported].sort()).toEqual([...REPLICA_CATALOG_WRITES].sort());
    expectAllowlistExact(
      offenders,
      REPLICA_CATALOG_WRITE_ALLOWLIST,
      'New violations.',
      "Change a catalog through its store's writer, or ask for a tree with persistCatalogTree (computerCatalogWriter.ts).",
    );
  });

  it('names the check of every browser binding the window can call', () => {
    const routes = SCANNED.text(join(SRC_ROOT, 'lib', 'transport', 'methodRoutes.ts'));
    const methods = new Set([...routes.matchAll(/\/\/ (\w+)$/gm)].map((match) => match[1]));
    const wrapper = SCANNED.text(join(SRC_ROOT, BINDINGS_WRAPPER));
    const exported = [...wrapper.matchAll(/^\s+(\w*Browser\w*),?$/gm)].map((match) => match[1]);
    const browserBindings = exported.filter((name) => methods.has(name)).sort();
    expect(browserBindings).toEqual(Object.keys(BROWSER_BINDING_CHECKS).sort());
    // The pane's calls on the thread's browser go through the one send path.
    for (const name of ['BrowserCompanionDo', 'BrowserCompanionRecentAddresses', 'BrowserCompanionRevealPageFile']) {
      expect(ENTITY_OWNED_BINDINGS[name]?.owner, name).toBe('lib/stores/browserActionWire.ts');
    }
  });

  it('numbers every wire kind that reads or changes the tab strip, on both sides', () => {
    const decided = Object.fromEntries(Object.entries(NUMBERED_WIRE_KINDS).map(([kind, [numbered]]) => [kind, numbered]));
    // NUMBERED_KINDS is generated from the backend's companionSpecs.
    const backend: Record<string, boolean> = { ...NUMBERED_KINDS };
    for (const kind of BACKEND_ONLY_WIRE_KINDS) delete backend[kind];
    expect(backend).toEqual(decided);
  });

  it('keeps OpenInEditor behind its view-only gate', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (source.path === BINDINGS_WRAPPER || source.path === OPEN_IN_EDITOR_OWNER) continue;
      const reasons: string[] = [];
      for (const parsed of source.imports) {
        if (!isBindingsModule(source.file, parsed.specifier)) continue;
        if (parsed.wholeModule || parsed.names.includes('OpenInEditor')) {
          reasons.push(
            `imports OpenInEditor from '${parsed.specifier}' instead of the view-only-gated owner`,
          );
        }
      }
      if (reasons.length > 0) offenders.set(source.path, reasons);
    }
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      `Call openInEditor() from ${OPEN_IN_EDITOR_OWNER} so view-only sessions cannot reach the host-scoped RPC.`,
    );
  });

  it('keeps OpenExternalURL behind handleExternalURL', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (source.path === BINDINGS_WRAPPER || source.path === OPEN_EXTERNAL_URL_OWNER) continue;
      const reasons: string[] = [];
      for (const parsed of source.imports) {
        if (!isBindingsModule(source.file, parsed.specifier)) continue;
        if (parsed.wholeModule || parsed.names.includes('OpenExternalURL')) {
          reasons.push(
            `imports OpenExternalURL from '${parsed.specifier}' instead of handleExternalURL`,
          );
        }
      }
      if (reasons.length > 0) offenders.set(source.path, reasons);
    }
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      `Call handleExternalURL() from ${OPEN_EXTERNAL_URL_OWNER} so URL validation, remote browser fallback, and error reporting stay in one place.`,
    );
  });

  it('keeps wire subscriptions inside stores/', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (source.inStores) continue;
      const reasons = source.imports
        .filter((parsed) => parsed.names.includes('wailsEventOn'))
        .map((parsed) => `subscribes to backend events via wailsEventOn (from '${parsed.specifier}')`);
      for (const parsed of source.imports) {
        if (parsed.specifier !== '@wailsio/runtime') continue;
        reasons.push('imports @wailsio/runtime directly, which carries the raw Events surface');
      }
      reasons.push(...source.wireSubscriptionCalls);
      if (reasons.length > 0) offenders.set(source.path, reasons);
    }
    expectSiteAllowlistExact(
      offenders,
      WAILS_EVENT_ALLOWLIST,
      'New violations.',
      'Route the event through the store that owns the entity it describes; see frontend/CLAUDE.md → State Boundaries.',
    );
  });

  it('counts each wire subscription call, including aliases, without counting comments', () => {
    const findings = scanSourceAst('sample.svelte', `
      <script lang="ts">
        import { wailsEventOn as onEvent } from '../stores/wailsEvents';
        import * as events from '../stores/wailsEvents';
        onEvent('one', handler);
        onEvent('two', handler);
        events.wailsEventOn('three', handler);
        Events.On('four', handler);
        // onEvent('ignored', handler);
      </script>
    `).wireSubscriptionCalls;
    expect(findings).toEqual(['calls wailsEventOn', 'calls wailsEventOn', 'calls wailsEventOn',
      'calls Events.On, the raw subscription behind wailsEventOn']);
  });

  it('keeps lib/harness/ behind its one dynamic import', () => {
    const offenders = new Map<string, string[]>();
    let door = 0;
    for (const source of sources) {
      const inHarness = source.file.startsWith(HARNESS_DIR + sep);
      const reasons: string[] = [];
      for (const parsed of source.imports) {
        const local = resolveLocalModule(source.file, parsed.specifier);
        if (local === null || !local.startsWith(HARNESS_DIR + sep)) continue;
        if (parsed.dynamic) {
          if (source.path === HARNESS_BRIDGE_OWNER) door += 1;
          continue;
        }
        if (inHarness) continue;
        reasons.push(
          `statically imports '${parsed.specifier}', which pulls the harness chunk into the startup graph`,
        );
      }
      if (reasons.length > 0) offenders.set(source.path, reasons);
    }
    // Without this the rule would keep passing after the door itself was
    // deleted or renamed, and a passing rule over a tree it no longer
    // describes is worse than no rule.
    expect(door, `${HARNESS_BRIDGE_OWNER} must reach the bridge by import()`).toBeGreaterThan(0);
    expectAllowlistExact(
      offenders,
      HARNESS_STATIC_IMPORT_ALLOWLIST,
      'New violations.',
      `Reach the bridge through the dynamic import in ${HARNESS_BRIDGE_OWNER}; see frontend/CLAUDE.md → Layout, src/lib/harness/.`,
    );
  });

  // An import names a module without its extension, and `x.svelte.ts` as
  // `x.svelte`: every name a file can be imported by leads to it.
  const sourcesByModule = new Map<string, (typeof sources)[number][]>();
  for (const source of sources) {
    const names = [source.file.replace(/\.(ts|svelte)$/, '')];
    if (source.file.endsWith('.svelte.ts')) names.push(source.file.slice(0, -'.svelte.ts'.length));
    for (const name of names) sourcesByModule.set(name, [...(sourcesByModule.get(name) ?? []), source]);
  }

  interface StaticGraph {
    readonly reached: (path: string) => boolean;
    readonly chain: (path: string) => string;
    /** Each package specifier imported for its value, with the module that imported it first. */
    readonly packages: ReadonlyMap<string, string>;
  }
  const staticGraphs = new Map<string, StaticGraph>();

  /** The modules `entryFile`'s static, non-type imports reach, each with
   * the chain that reached it first, and the packages they import. The
   * module `without` names is not entered. */
  function staticGraph(entryFile: string, without?: string): StaticGraph {
    const cacheKey = `${entryFile}\u0000${without ?? ''}`;
    const known = staticGraphs.get(cacheKey);
    if (known) return known;
    const entry = sources.find((source) => source.file === entryFile);
    expect(entry, `${entryFile} is where the walk starts`).toBeDefined();
    // Each module reached, with the module that reached it first.
    const reachedFrom = new Map<string, string>([[entry!.path, '']]);
    const packages = new Map<string, string>();
    const queue = [entry!];
    while (queue.length > 0) {
      const source = queue.shift()!;
      for (const parsed of source.imports) {
        if (parsed.dynamic || parsed.typeOnly) continue;
        const local = resolveLocalModule(source.file, parsed.specifier);
        if (local === null) {
          if (!packages.has(parsed.specifier)) packages.set(parsed.specifier, source.path);
          continue;
        }
        for (const target of sourcesByModule.get(local) ?? []) {
          if (reachedFrom.has(target.path) || target.path === without) continue;
          reachedFrom.set(target.path, source.path);
          queue.push(target);
        }
      }
    }
    const graph: StaticGraph = {
      reached: (path) => reachedFrom.has(path),
      chain: (path) => {
        const out = [path];
        for (let at = reachedFrom.get(path); at; at = reachedFrom.get(at)) out.push(at);
        return out.reverse().join(' → ');
      },
      packages,
    };
    staticGraphs.set(cacheKey, graph);
    return graph;
  }

  it('reads runtime import() calls and nothing else as dynamic imports', () => {
    const dynamic = (file: string, text: string): string[] =>
      parseImports(text, file).filter((parsed) => parsed.dynamic).map((parsed) => parsed.specifier);
    expect(dynamic('/m.ts', [
      "type A = typeof import('./a');",
      "type B = (typeof import('./b'))['k'];",
      "let c: import('./c').T;",
      "// import('./d')",
      "/* import('./e') */",
      "const f = import('./f');",
      "void import('./g').then((m) => m);",
      "void import('./h').catch(() => {});",
      "const i = (await import('./i')).default;",
    ].join('\n'))).toEqual(['./f', './g', './h', './i']);
    expect(dynamic('/C.svelte', [
      "<script lang=\"ts\">",
      "  // import('./a')",
      "  let b: typeof import('./b');",
      "  const c = () => import('./c.svelte');",
      "</script>",
      "<!-- {#await import('./d.svelte')} -->",
      "{#snippet row(x: import('svelte').Snippet)}{/snippet}",
      "<LazyOverlay load={() => import('./e.svelte')} />",
      "{#await import('./f.svelte') then m}<m.default />{/await}",
      "{#if typeof import('./g') === 'object'}{/if}",
      "<button onclick={() => import('./h').then((m) => m.run())}>h</button>",
    ].join('\n'))).toEqual(['./c.svelte', './e.svelte', './f.svelte', './h']);
  });

  it('opens every lazy chunk with an import() of a module the startup graph does not reach', () => {
    const graph = staticGraph(APP_ENTRY);
    const offenders = new Map<string, string[]>();
    let doors = 0;
    for (const source of sources) {
      for (const parsed of source.imports) {
        if (!parsed.dynamic) continue;
        const local = resolveLocalModule(source.file, parsed.specifier);
        if (local === null) continue;
        const eager = (sourcesByModule.get(local) ?? []).find((target) => graph.reached(target.path));
        if (!eager) {
          doors += 1;
          continue;
        }
        offenders.set(source.path, [
          ...(offenders.get(source.path) ?? []),
          `import('${parsed.specifier}') opens no chunk: ${graph.chain(eager.path)}`,
        ]);
      }
    }
    // Without this the rule would pass over a parser that found no doors.
    expect(doors, 'the scan finds the lazy doors').toBeGreaterThan(15);
    expectSiteAllowlistExact(
      offenders,
      INEFFECTIVE_DYNAMIC_IMPORT_ALLOWLIST,
      'An import() names a module the startup graph already loads, so it splits nothing.',
      'Import it statically, or remove the static path that pulls the target into the startup graph.',
    );
  });

  it('keeps the heavy lazy packages out of the startup graph', () => {
    const graph = staticGraph(APP_ENTRY);
    // Without these the rule would pass over a walk that saw no packages.
    expect(graph.packages.has('svelte'), 'the walk reaches svelte').toBe(true);
    expect([...graph.packages.keys()].some((specifier) => specifier.startsWith('@lucide/svelte')), 'the walk reaches the icons').toBe(true);
    const offenders = [...graph.packages]
      .filter(([specifier]) => lazyPackageOf(specifier) !== null)
      .map(([specifier, importer]) => `${graph.chain(importer)} → ${specifier}`);
    expect(
      offenders,
      'A package that loads with its feature is in the startup graph. Import it from the feature\'s lazy chunk or with import().',
    ).toEqual([]);
    // A package the tree no longer imports at run time is a stale entry.
    const imported = new Set(sources.flatMap((source) => source.imports
      .filter((parsed) => !parsed.typeOnly)
      .map((parsed) => lazyPackageOf(parsed.specifier))));
    expect(LAZY_PACKAGES.filter((name) => !imported.has(name)), 'every listed package is still imported').toEqual([]);
  });

  it('keeps the Issues stores out of the startup graph', () => {
    const graph = staticGraph(APP_ENTRY);
    // Without this the rule would pass over a walk that reached nothing.
    expect(graph.reached('lib/stores/trackerBoardEvents.ts'), 'the walk reaches the registration module').toBe(true);
    const offenders = ISSUES_LAZY_MODULES.filter(graph.reached).map(graph.chain);
    expect(
      offenders,
      'An Issues store is in the startup graph. Reach it through stores/trackerBoardEvents.ts or the pane\'s dynamic import; see frontend/CLAUDE.md → Performance-sensitive rules.',
    ).toEqual([]);
  });

  it('keeps the Review stores out of the startup graph', () => {
    const graph = staticGraph(APP_ENTRY);
    expect(graph.reached('lib/stores/reviewOpenIntent.ts'), 'the walk reaches the review intent leaf').toBe(true);
    const offenders = REVIEW_LAZY_MODULES.filter(graph.reached).map(graph.chain);
    expect(
      offenders,
      'A Review store is in the startup graph. Import openReviewCompanion from stores/threadPaneCompanions.ts or reviewSubjectForPane/types from stores/reviewOpenIntent.ts.',
    ).toEqual([]);
  });

  // A module's registrations into other modules are its `wire…` export
  // (utils/store.svelte.ts `store.wiring`). The startup graph's stores are
  // wired by the composition root, never as they load; a module outside it
  // (a lazy chunk), or one the stores layer cannot import, wires itself as it
  // loads, and the root never names it. The startup graph is read without
  // the root, whose imports would otherwise make any store it names eager.
  it('wires every startup store through wireAppStores, and lets only the rest wire themselves', () => {
    const ROOT = 'lib/stores/wireAppStores.ts';
    expect(staticGraph(APP_ENTRY).reached(ROOT), 'main.ts reaches the root').toBe(true);
    const graph = staticGraph(APP_ENTRY, ROOT);
    const root = SCANNED.text(sources.find((source) => source.path === ROOT)!.file);
    const wiredByRoot = new Set([...root.matchAll(/^ {2}(wire[A-Z]\w*),$/gm)].map((match) => match[1]!));
    const offenders: string[] = [];
    let wirings = 0;
    for (const source of sources) {
      if (source.path === ROOT) continue;
      const text = SCANNED.text(source.file);
      const { declared, other } = wiringExports(text);
      for (const name of other) offenders.push(`${source.path}: ${name} is exported other than as \`export function ${name}()\`, which the test transform refuses`);
      for (const name of declared) {
        wirings += 1;
        const selfWired = new RegExp(`^\\s*${name}\\(\\);$`, 'm').test(text);
        const startupStore = source.inStores && graph.reached(source.path);
        if (startupStore && selfWired) offenders.push(`${source.path}: ${name} wires itself at load; wireAppStores installs a startup store's wiring`);
        if (startupStore && !wiredByRoot.has(name!)) offenders.push(`${source.path}: ${name} is never installed; add it to wireAppStores`);
        if (!startupStore && wiredByRoot.has(name!)) offenders.push(`${source.path}: ${name} is outside the startup stores, so wireAppStores must not name it; call it at the module's load`);
        if (!startupStore && !selfWired) offenders.push(`${source.path}: ${name} is never installed; call it at the module's load`);
      }
    }
    // Without these the rule would pass over a scan that found nothing.
    expect(wirings, 'the scan finds the wirings').toBeGreaterThan(40);
    expect(wiredByRoot.size, 'the scan reads the root').toBeGreaterThan(30);
    expect(offenders).toEqual([]);
  });

  it('reads a wiring in every export form', () => {
    expect(wiringExports([
      'export function wireA(): () => void { return wiring(); }',
      '\texport async function wireB() {}',
      'export const wireC = () => wiring();',
      'export let wireD = wiring;',
      'function wireE() {}',
      'export { wireE, other as wireF, wireG as renamed };',
      "export { wireH } from './elsewhere';",
      'export function wirePerson(person) {}',
      'export function wireless() {}',
    ].join('\n'))).toEqual({ declared: ['wireA', 'wireB', 'wirePerson'], other: ['wireC', 'wireD', 'wireE', 'wireF'] });
  });

  // The Workflows pane is the dynamic import in ToolPane.svelte. Surfaces
  // outside it that show runs (the composer's tray rows) read the stores
  // and never import a component of the pane, which would fold the pane
  // into the startup chunk.
  it('keeps the Workflows pane\'s components out of the startup graph', () => {
    const graph = staticGraph(APP_ENTRY);
    expect(graph.reached('lib/components/composer/WorkflowRunTrayRow.svelte'), 'the walk reaches the composer\'s workflow rows').toBe(true);
    const offenders = sources
      .map((source) => source.path)
      .filter((path) => path.startsWith('lib/components/workflows/') && graph.reached(path))
      .map(graph.chain);
    expect(
      offenders,
      'A Workflows pane component is in the startup graph. Read the workflow stores instead, or load it through the pane\'s dynamic import in ToolPane.svelte.',
    ).toEqual([]);
  });

  it('keeps planning poker, the link form and the Log time form out of the ticket\'s chunk', () => {
    const graph = staticGraph(TICKET_SCREEN);
    expect(graph.reached('lib/components/issues/TicketLinks.svelte'), 'the walk reaches the linked tickets').toBe(true);
    const offenders = TICKET_FIRST_USE_MODULES.filter(graph.reached).map(graph.chain);
    expect(
      offenders,
      'A ticket part that loads on first use is in the ticket\'s chunk. Load it with a dynamic import at its section or form; see frontend/CLAUDE.md → Performance-sensitive rules.',
    ).toEqual([]);
  });

  it('keeps Work\'s code out of the board\'s chunk: a card\'s Ask and Start work load it when chosen', () => {
    const graph = staticGraph(join(SRC_ROOT, 'lib', 'components', 'issues', 'IssuesPane.svelte'));
    expect(graph.reached('lib/components/issues/BoardCardMenu.svelte'), 'the walk reaches the card menu').toBe(true);
    const work = ['lib/stores/ticketWork.svelte.ts', 'lib/components/issues/TicketWork.svelte', 'lib/components/issues/StartWorkForm.svelte'];
    expect(
      work.filter(graph.reached).map(graph.chain),
      'Work\'s code is in the board\'s chunk. The card menu says why Ask and Start work cannot run through ticketWorkGate.ts and loads Work with a dynamic import when one is chosen.',
    ).toEqual([]);
  });

  it('keeps the Dashboards screen and the summary row out of the board\'s chunk: they load on first use', () => {
    const graph = staticGraph(join(SRC_ROOT, 'lib', 'components', 'issues', 'IssuesPane.svelte'));
    expect(graph.reached('lib/components/issues/BoardScreen.svelte'), 'the walk reaches the board').toBe(true);
    const dashboards = [
      'lib/components/issues/DashboardScreen.svelte',
      'lib/stores/trackerDashboard.svelte.ts',
      'lib/stores/trackerDashboardModel.ts',
      'lib/components/issues/charts/BarChart.svelte',
      'lib/components/issues/BoardSummaryRow.svelte',
      'lib/stores/boardTicketSet.svelte.ts',
    ];
    expect(
      dashboards.filter(graph.reached).map(graph.chain),
      'The Dashboards screen, the summary row or its filter is in the board\'s chunk. IssuesPane.svelte loads the screen on the first switch to Dashboards, the row for the first board that pins a widget, and the filter with the first tile picked.',
    ).toEqual([]);
  });

  it('keeps the week cache out of what the log form imports', () => {
    // A ticket's Log time loads the log form; the weeks the Time screen
    // holds, and their listeners, load with the Time screen alone.
    const graph = staticGraph(join(SRC_ROOT, 'lib', 'components', 'issues', 'WorklogForm.svelte'));
    expect(graph.reached('lib/stores/trackerTimeWrites.svelte.ts'), 'the walk reaches the worklog writes').toBe(true);
    const weeks = 'lib/stores/trackerTime.svelte.ts';
    expect(
      graph.reached(weeks) ? [graph.chain(weeks)] : [],
      'The log form imports the week cache; the Time host owns the weeks and their invalidation.',
    ).toEqual([]);
  });

  it('never dynamically imports protocol-mismatch handling modules and keeps protocolMismatchBanner in startup', () => {
    const mismatchModuleSet = new Set<string>([
      'lib/stores/protocolMismatchBanner.ts',
      'lib/stores/protocolMismatch.svelte.ts',
      'lib/stores/versionMismatch.ts',
      'lib/transport/protocol.ts',
    ]);
    const knownPaths = new Set(sources.map((s) => s.path));
    for (const expectedPath of mismatchModuleSet) {
      expect(knownPaths.has(expectedPath), `mismatch guard target ${expectedPath} must exist`).toBe(true);
    }
    const dynamicOffenders: string[] = [];
    for (const source of sources) {
      for (const parsed of source.imports) {
        if (!parsed.dynamic) continue;
        const local = resolveLocalModule(source.file, parsed.specifier);
        if (local === null) continue;
        const target = (sourcesByModule.get(local) ?? []).find((candidate) => mismatchModuleSet.has(candidate.path));
        if (target) {
          dynamicOffenders.push(`${source.path} dynamically imports ${target.path}`);
        }
      }
    }
    expect(
      dynamicOffenders,
      'Mismatch-handling UI and stores must be statically imported so a stale served tab never hits a 404 chunk load on upgrade.',
    ).toEqual([]);

    const graph = staticGraph(APP_ENTRY);
    expect(
      graph.reached('lib/stores/protocolMismatchBanner.ts'),
      'lib/stores/protocolMismatchBanner.ts must be statically reachable from main.ts',
    ).toBe(true);
  });

  it('keeps event-driven refresh on the rate-bounded scheduler', () => {
    const offenders = new Map<string, string[]>();
    let debounceImporters = 0;
    for (const source of sources) {
      const debounces = source.imports.some(
        (parsed) =>
          resolveLocalModule(source.file, parsed.specifier) === DEBOUNCE_MODULE
          && (parsed.wholeModule || parsed.names.includes('debounce')),
      );
      if (!debounces) continue;
      debounceImporters += 1;
      const subscriptions: string[] = [];
      for (const parsed of source.imports) {
        for (const name of EVENT_SUBSCRIPTION_IMPORTS) {
          if (parsed.names.includes(name)) subscriptions.push(`${name} (from '${parsed.specifier}')`);
        }
      }
      if (source.callsEventsOn) subscriptions.push('Events.On');
      if (subscriptions.length === 0) continue;
      offenders.set(source.path, [
        `debounces while subscribing to ${subscriptions.join(', ')} — a trailing`
        + ' debounce restarts its timer on every event, so a stream that never'
        + ' pauses postpones the refresh forever',
      ]);
    }
    // Without this the rule would keep passing after utils/debounce moved or
    // was renamed — a rule scanning for a module nobody imports finds nothing
    // and says so cheerfully.
    expect(
      debounceImporters,
      `no module imports ${repoPath(DEBOUNCE_MODULE)}; this rule is scanning for nothing`,
    ).toBeGreaterThan(0);
    expectAllowlistExact(
      offenders,
      DEBOUNCED_EVENT_REFRESH_ALLOWLIST,
      'New violations.',
      `Drive the refresh with ${REFRESH_SCHEDULER_MODULE}, whose absolute deadline fires`
      + ' under a stream that never goes quiet. Plain debounce stays correct only for a'
      + ' quiet-edge persist that nothing reads mid-burst.',
    );
  });

  it('keeps random identifiers on the secure-context-safe mint', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (source.path === RANDOM_ID_OWNER) continue;
      if (!source.callsRandomUUID) continue;
      offenders.set(source.path, [
        'calls crypto.randomUUID(), which is absent on a plain-HTTP LAN page and throws there',
      ]);
    }
    expectAllowlistExact(
      offenders,
      RANDOM_ID_ALLOWLIST,
      'New violations.',
      `Call randomId() from ${RANDOM_ID_OWNER}, which falls back to crypto.getRandomValues`
      + ' on the pages where crypto.randomUUID does not exist.',
    );
  });

  it('sends no app-wide request as an event on the window', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (source.windowDispatches > 0) {
        offenders.set(source.path, Array.from({ length: source.windowDispatches }, () => 'dispatches an event on the window'));
      }
    }
    expectSiteAllowlistExact(
      offenders,
      WINDOW_DISPATCH_SITES,
      'New window dispatches.',
      'Add a typed request and listener to stores/uiChannels.ts; a component registers in an effect'
      + ' and returns the unsubscribe. An event local to a component subtree dispatches on its element.',
    );
  });

  it('words a refusal by the computer\'s dispatcher only through the transport', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (source.path === DISPATCH_REFUSAL_OWNER) continue;
      const reasons: string[] = [];
      if (source.namesDispatchRefusalText) reasons.push('matches or shows the wire text of a dispatcher refusal');
      for (const parsed of source.imports) {
        if (resolveLocalModule(source.file, parsed.specifier) === join(SRC_ROOT, DISPATCH_REFUSAL_TABLE.replace(/\.ts$/, ''))) {
          reasons.push(`imports the refusal sentences table '${parsed.specifier}' its owner alone reads`);
        }
      }
      if (reasons.length > 0) offenders.set(source.path, reasons);
    }
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      'Read TransportError.dispatchRefusal; the error\'s message is already the'
      + ' sentence for the refusal (transport/dispatchRefusal.ts).',
    );
    const main = SCANNED.text(join(SRC_ROOT, 'main.ts'));
    expect(main, 'src/main.ts installs the named wording (stores/versionMismatch.ts)').toMatch(/^installVersionMismatchWording\(\);$/m);
  });

  it('keeps bindings.ts free of raw generic Error throws', () => {
    const bindings = SCANNED.text(join(SRC_ROOT, BINDINGS_WRAPPER));
    expect(bindings, `${BINDINGS_WRAPPER} must not swallow typed transport errors with throw new Error(...)`).not.toMatch(/throw new Error\(/);
  });

  it('keeps every send on the builder that mints its idempotency id', () => {
    const offenders = new Map<string, string[]>();
    let senders = 0;
    for (const source of sources) {
      if (source.path === BINDINGS_WRAPPER || source.path === SEND_OPTIONS_OWNER) continue;
      const reached = new Set<string>();
      let buildsOptions = false;
      for (const parsed of source.imports) {
        for (const name of parsed.names) {
          if ((SEND_RPCS as readonly string[]).includes(name)) reached.add(name);
          if (name === SEND_OPTIONS_BUILDER) buildsOptions = true;
        }
      }
      if (reached.size === 0) continue;
      senders += 1;
      if (buildsOptions || source.namesSendOptionsType) continue;
      offenders.set(source.path, [
        `calls ${[...reached].sort().join(' / ')} while neither importing ${SEND_OPTIONS_BUILDER}`
        + ' nor taking built OutgoingSendOptions, so its options carry no send id and a retried'
        + ' frame starts a second turn',
      ]);
    }
    // A rule scanning for RPCs nobody imports any more finds nothing and says
    // so cheerfully; the renames these names could take are exactly the case.
    expect(
      senders,
      `no module imports ${SEND_RPCS.join(' or ')}; this rule is scanning for nothing`,
    ).toBeGreaterThan(0);
    expectAllowlistExact(
      offenders,
      SEND_OPTIONS_ALLOWLIST,
      'New violations.',
      `Build the options with ${SEND_OPTIONS_BUILDER} from ${SEND_OPTIONS_OWNER}. It is the`
      + ' one place a sendId is minted, and one call is one send.',
    );
  });

  it('keeps scroll content free of authored compositor state', () => {
    const actual = new Set<string>();
    for (const file of SCANNED.files(/\.(css|svelte|ts)$/)) {
      const path = repoPath(file);
      const inScrollPresentationTree =
        path === 'app.css'
        || SCROLL_PRESENTATION_PREFIXES.some((prefix) => path.startsWith(prefix));
      for (const finding of findCompositorSourceFindings(SCANNED.text(file))) {
        if (GPU_SURFACE_KINDS.has(finding.kind)) continue;
        const isPromotion = /^will(?:-change|Change)/.test(finding.kind);
        if (!isPromotion && !inScrollPresentationTree) continue;
        actual.add(`${path}|${finding.kind}|${finding.source}`);
      }
    }
    const sortedActual = [...actual].sort();
    expect(
      sortedActual,
      'Authored scroll-presentation state changed. New entries need a bounded visual owner; removed entries must leave this shrink-only inventory.',
    ).toEqual([...AUTHORIZED_SCROLL_PRESENTATION_STATE].sort());

    const offenders = new Map<string, string[]>();
    for (const [file, text] of Object.entries(PERFPROBE_SOURCES)) {
      if (!text.includes('scroll-composited-content')) continue;
      const path = file.replace(/^(\.\.\/)+/, '');
      offenders.set(path, ['queries the deleted composited-content class']);
    }
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      'Drive visible motion through scrollTop. Do not add compositor state to controller surfaces or restore probes that query the deleted layer class.',
    );
  });

  it('keeps GPU surface triggers to their audited sites', () => {
    const offenders = new Map<string, string[]>();
    for (const file of SCANNED.files(/\.(css|svelte|ts)$/)) {
      for (const finding of findCompositorSourceFindings(SCANNED.text(file))) {
        if (!GPU_SURFACE_KINDS.has(finding.kind)) continue;
        const key = `${repoPath(file)}|${finding.kind}`;
        offenders.set(key, [...(offenders.get(key) ?? []), `${finding.line}: ${finding.source}`]);
      }
    }
    expectSiteAllowlistExact(
      offenders,
      GPU_SURFACE_SITES,
      'New GPU surface triggers.',
      'Each can allocate a backing store per element, and later overlapping content is composited with it.'
      + ' Measure the surface on WebKit (vmmap owned graphics) before adding a site, and keep it mounted only while shown.',
    );
  });

  // Inline `mask-image: url(#...)` bypasses WebKit's inlineStyleCache and
  // retains un-evicted Style::CachedImage / MatchedDeclarationsCache entries
  // per mount. Every sprite mask must apply its shape via a generated CSS
  // class in a shared `<style data-mask-sprite-styles>` sheet.
  it('forbids inline mask-image declarations across production sources and dependency patches', () => {
    const offenders = new Map<string, string[]>();
    for (const file of SCANNED.files(/\.(svelte|ts)$/)) {
      const findings = findInlineMaskImageFindings(SCANNED.text(file))
        .map((finding) => `${finding.line} (${finding.kind}): ${finding.source}`);
      if (findings.length > 0) offenders.set(repoPath(file), findings);
    }
    const patchFiles = Object.entries(PATCH_SOURCES);
    expect(patchFiles.length, 'the patch scan found no files; it would pass vacuously').toBeGreaterThan(0);
    for (const [file, text] of patchFiles) {
      // Inspect only added lines in unified diffs (skipping `+++` headers).
      const addedSource = text
        .split(/\r?\n/)
        .map((line) => (line.startsWith('+') && !line.startsWith('+++') ? line.slice(1) : ''))
        .join('\n');
      const findings = findInlineMaskImageFindings(addedSource)
        .map((finding) => `${finding.line} (${finding.kind}): ${finding.source}`);
      if (findings.length > 0) {
        offenders.set(file.replace(/^(\.\.\/)+/, ''), findings);
      }
    }
    expectAllowlistExact(
      offenders,
      {},
      'Inline mask-image violations.',
      'Register sprite masks in a shared `<style data-mask-sprite-styles>` class (`utils/maskSprite.ts` or the `@lucide/svelte` patch) instead of writing inline `mask-image` styles.',
    );
  });

  // Direct `.animate(...)`, `new Animation(...)`, and `new KeyframeEffect(...)`
  // calls without explicit effect/timeline detachment leak WebAnimation,
  // KeyframeEffect, target elements, and JSEventListener retainers on WebKit's
  // DocumentTimeline. Route every call through `utils/releaseAnimation.ts#animateAndRelease`.
  it('routes all Web Animations .animate() calls across frontend/src/ through releaseAnimation.ts', () => {
    const offenders = new Map<string, string[]>();
    let ownerCalls = 0;
    for (const file of SCANNED.files(/\.(svelte|ts)$/)) {
      const path = repoPath(file);
      const findings = findDirectAnimateCalls(SCANNED.text(file));
      if (path === WAAPI_ANIMATE_OWNER) {
        ownerCalls += findings.length;
        continue;
      }
      if (findings.length > 0) {
        offenders.set(path, findings.map((finding) => `${finding.line} (${finding.kind}): ${finding.source}`));
      }
    }
    expect(
      ownerCalls,
      `${WAAPI_ANIMATE_OWNER} no longer calls .animate(); this rule would pass vacuously`,
    ).toBeGreaterThan(0);
    expectAllowlistExact(
      offenders,
      {},
      'Direct WAAPI violations.',
      'Use `animateAndRelease` from `utils/releaseAnimation.ts` instead of direct `el.animate(...)`, `new Animation(...)`, or `new KeyframeEffect(...)` so finished/cancelled animations detach `effect` and `timeline` in WebKit.',
    );
  });

  // Inline CSS custom properties (`--*`) on mounted containers mint a fresh
  // StyleCustomPropertyData* pointer per mount in WebKit and cause every
  // descendant to miss MatchedDeclarationsCache.
  it('keeps inline CSS custom properties across frontend/src/ to their audited sites', () => {
    const offenders = new Map<string, string[]>();
    for (const file of SCANNED.files(/\.(svelte|ts)$/)) {
      const findings = findInlineCustomPropertyFindings(SCANNED.text(file), { svelte: file.endsWith('.svelte') })
        .map((finding) => `${finding.line} (${finding.kind}): ${finding.source}`);
      if (findings.length > 0) offenders.set(repoPath(file), findings);
    }
    expectSiteAllowlistExact(
      offenders,
      INLINE_CUSTOM_PROPERTY_SITES,
      'New inline CSS custom-property sites.',
      'Inline CSS custom properties (`--*`) on mounted containers mint a fresh `StyleCustomPropertyData*` pointer per mount in WebKit and force every descendant to miss `MatchedDeclarationsCache`. Define them in a static CSS class in `app.css` or a bounded shared stylesheet (like `utils/composerHeightClass.ts`).',
    );
  });

  // Svelte `style:` directives compile to per-property `el.style.setProperty`
  // calls, creating MutableStyleProperties that bypass WebKit's inlineStyleCache
  // on hot pane/timeline/virtualizer rows.
  it('forbids Svelte style: directives in hot pane, timeline, and virtualizer components', () => {
    const offenders = new Map<string, string[]>();
    const seenNamed = new Set<string>();
    let virtualFiles = 0;
    for (const file of SCANNED.files(/\.svelte$/)) {
      const path = repoPath(file);
      const isVirtual = path.startsWith(HOT_STYLE_DIRECTIVE_VIRTUAL_PREFIX) && !path.endsWith('Harness.svelte');
      const isNamed = HOT_STYLE_DIRECTIVE_FILES.has(path);
      if (!isVirtual && !isNamed) continue;
      if (isVirtual) virtualFiles += 1;
      if (isNamed) seenNamed.add(path);
      const findings = findStyleDirectiveFindings(SCANNED.text(file))
        .map((finding) => `${finding.line}: ${finding.source}`);
      if (findings.length > 0) offenders.set(path, findings);
    }
    expect(virtualFiles, 'expected at least one production virtualizer component').toBeGreaterThan(0);
    expect([...seenNamed].sort(), 'every named hot-path file must exist so renames cannot silently bypass this rule').toEqual([...HOT_STYLE_DIRECTIVE_FILES].sort());
    expectAllowlistExact(
      offenders,
      {},
      'Hot-path style: directive violations.',
      'Avoid `style:` directives (`el.style.setProperty`, `MutableStyleProperties`) on hot pane/timeline surfaces; use static CSS classes or a single `style="..."` attribute so Svelte\'s `set-style-attr` patch hits WebKit\'s `inlineStyleCache`.',
    );
  });

  it('keeps continuous spin to transient loading feedback', () => {
    const offenders = new Map<string, string[]>();
    for (const file of SCANNED.files(/\.(css|svelte|ts)$/)) {
      const spins = findCompositorSourceFindings(SCANNED.text(file))
        .filter((finding) => finding.kind === 'continuous spin animation')
        .map((finding) => `${finding.line}: ${finding.source}`);
      if (spins.length > 0) offenders.set(repoPath(file), spins);
    }
    expectSiteAllowlistExact(
      offenders,
      TRANSIENT_SPIN_SITES,
      'New animate-spin sites.',
      'A standing indicator uses primitives/SteppedSpinner.svelte; transient loading feedback uses Button\'s loading state.',
    );
  });

  // The native-menu guard runs after every app handler (window, bubble
  // phase; utils/browserHistoryGuard.ts). A `contextmenu` handler that stops
  // propagation hides the event from it, so it must claim the event first.
  it('keeps every contextmenu that stops propagation claimed first', () => {
    const offenders = new Map<string, string[]>();
    let handlersSeen = 0;
    for (const file of SCANNED.files(SOURCE_EXTENSIONS)) {
      const text = SCANNED.text(file);
      if (text.includes('contextmenu')) handlersSeen += 1;
      const findings = findContextMenuPropagationFindings(file, text);
      if (findings.length > 0) offenders.set(repoPath(file), findings);
    }
    expect(handlersSeen, 'the scan found no contextmenu handlers; it would pass vacuously').toBeGreaterThan(5);
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      'Call event.preventDefault() (the handler opened its own menu) or suppressNativeContextMenu(event)'
      + ' from utils/browserHistoryGuard.ts before stopping propagation, and declare the handler in the'
      + ' same file so its body can be checked.',
    );
  });

  // A local Enter handler owns plain Enter and Shift+Enter only
  // (utils/localEnter.ts): the global dispatcher declines a prevented event,
  // so a menu item, row or field that takes every Enter swallows the app's
  // Enter chords (alt+shift+enter, pane.togglePromoted). An Enter key is
  // read through `isLocalEnter`, or `isEnterKey` where the handler checks
  // the modifiers itself; a `case 'Enter':` applies `isLocalEnter` on its
  // first line.
  it('reads the Enter key only through the local Enter rule', () => {
    const offenders = new Map<string, string[]>();
    let enterReads = 0;
    for (const file of SCANNED.files(SOURCE_EXTENSIONS)) {
      if (repoPath(file) === 'lib/utils/localEnter.ts') continue;
      const lines = SCANNED.text(file).split('\n');
      if (lines.some((line) => /\bis(?:Local)?Enter(?:Key)?\(/.test(line))) enterReads += 1;
      const findings: string[] = [];
      lines.forEach((line, index) => {
        if (/\bkey\s*[!=]==?\s*['"]Enter['"]/.test(line)) {
          findings.push(`line ${index + 1}: compares the key with 'Enter'`);
        } else if (/\bcase\s+['"]Enter['"]\s*:/.test(line)) {
          const next = lines.slice(index + 1).find((candidate) => candidate.trim() !== '' && !/^\s*case\b/.test(candidate)) ?? '';
          if (!next.includes('isLocalEnter(')) findings.push(`line ${index + 1}: a case 'Enter' that does not apply isLocalEnter first`);
        }
      });
      if (findings.length > 0) offenders.set(repoPath(file), findings);
    }
    expect(enterReads, 'the scan found no Enter handlers; it would pass vacuously').toBeGreaterThan(20);
    expectSiteAllowlistExact(
      offenders,
      {
        'lib/components/composer/composerKeyboard.ts':
          { count: 1, reason: 'popoverNav reduces key names; popoverYieldsKey applies the rule before any caller consults it.' },
      },
      'New violations.',
      'Read the key with isLocalEnter(event) from utils/localEnter.ts, or isEnterKey(event) where the handler'
      + ' checks the modifiers itself (a ctrl/meta+Enter chord).',
    );
  });

  // A workspace lets the parser claim `![x](/abs/path.png)`, and the bytes
  // are read from the THREAD's computer (StreamdownImageHost's `backend`,
  // from ChatMarkdown's `threadId`). A call site that names a workspace
  // without the thread would read every such image from the page's own
  // backend, which on a paired browser is the wrong machine.
  it('names the thread beside every workspace a ChatMarkdown is given', () => {
    const offenders = new Map<string, string[]>();
    let withWorkspace = 0;
    for (const file of SCANNED.files(/\.svelte$/)) {
      const text = SCANNED.text(file);
      const findings: string[] = [];
      for (const match of text.matchAll(/<ChatMarkdown\b[^>]*?(?:\/>|>)/gs)) {
        const tag = match[0];
        if (!/\bworkspacePath\b/.test(tag)) continue;
        withWorkspace += 1;
        if (/\bthreadId\b/.test(tag)) continue;
        const line = text.slice(0, match.index).split('\n').length;
        findings.push(`line ${line}: <ChatMarkdown> passes workspacePath without threadId`);
      }
      if (findings.length > 0) offenders.set(repoPath(file), findings);
    }
    expect(withWorkspace, 'the scan found no workspace-bearing ChatMarkdown; it would pass vacuously').toBeGreaterThan(5);
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      'Pass threadId (the item or pane thread the markdown belongs to) beside workspacePath.',
    );
  });

  // A control a grant switches off says why through `grantBlockedTitle`
  // (transport/scopeRefusal.ts), given the three-way `ScopeGrant`, so a
  // computer that has not answered in this window is never described as
  // having refused this device. The parameter type keeps a boolean out; a
  // type cannot keep out a string literal written into a title, nor a call
  // made only on one side of a two-way check, so this scan does.
  it('says why a grant switches a control off only through grantBlockedTitle', () => {
    const owner = 'lib/transport/scopeRefusal.ts';
    const offenders = new Map<string, string[]>();
    let ownerCalls = 0;
    for (const file of SCANNED.files(SOURCE_EXTENSIONS)) {
      if (repoPath(file) === owner) continue;
      const findings: string[] = [];
      SCANNED.text(file).split('\n').forEach((line, index) => {
        if (/granted to this device/i.test(line)) findings.push(`line ${index + 1}: writes the refusal sentence itself`);
        for (const call of line.matchAll(/(\?\s*)?\bgrantBlockedTitle\(\s*(['"`])?/g)) {
          ownerCalls += 1;
          if (call[2]) findings.push(`line ${index + 1}: passes grantBlockedTitle a literal grant`);
          else if (call[1]) findings.push(`line ${index + 1}: calls grantBlockedTitle on one side of a two-way check`);
        }
      });
      if (findings.length > 0) offenders.set(repoPath(file), findings);
    }
    expect(ownerCalls, 'the scan found no grantBlockedTitle calls; it would pass vacuously').toBeGreaterThan(30);
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      'Derive the ScopeGrant (scopeGrant, threadScopeGrant, projectScopeGrant, workflowItemScopeGrant) and'
      + ' set the title to grantBlockedTitle(grant) ?? <the title the control has when granted>.',
    );
  });

  // A component holds only the grant (`scopeGrant` and the entity
  // `…ScopeGrant`), never the yes/no answer, so a control it switches off
  // has its reason in hand: the yes/no answer is false for a refusal, for a
  // computer that has not answered, and for an item no computer is known to
  // hold, and a title built from it says the wrong one. Stores keep the
  // yes/no helpers for gates that show nothing. TypeScript cannot keep an
  // export out of one directory, so this scan does.
  it('keeps the yes/no grant helpers out of components', () => {
    const offenders = new Map<string, string[]>();
    let grantReads = 0;
    for (const file of SCANNED.files(SOURCE_EXTENSIONS)) {
      if (!repoPath(file).startsWith('lib/components/')) continue;
      const findings: string[] = [];
      SCANNED.text(file).split('\n').forEach((line, index) => {
        if (/ScopeGrant\(|\bscopeGrant\(/.test(line)) grantReads += 1;
        if (/\b(?:threadHasScope|projectHasScope)\b/.test(line)) {
          findings.push(`line ${index + 1}: uses an entity's yes/no grant helper`);
        } else if (/\bhasScope\(\s*(?!['"]host['"])/.test(line)) {
          findings.push(`line ${index + 1}: asks hasScope for a grant`);
        }
      });
      if (findings.length > 0) offenders.set(repoPath(file), findings);
    }
    expect(grantReads, 'the scan found no grant reads in components; it would pass vacuously').toBeGreaterThan(30);
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      'Read the grant (scopeGrant, threadScopeGrant, projectScopeGrant, workflowItemScopeGrant). A control it'
      + " switches off takes grantBlockedTitle(grant) as its reason; a gate that shows nothing compares it with 'granted'.",
    );
  });

  // Popover paints nothing unless given `panel`; a Menu brings its own
  // surface. Any other content with neither renders straight over the page
  // behind it, which is how five Issues forms shipped with no background.
  it('gives every popover content a surface to paint on', () => {
    const offenders = new Map<string, string[]>();
    let popovers = 0;
    for (const file of SCANNED.files(/\.svelte$/)) {
      // A test harness mounts bare content to exercise the primitive.
      if (repoPath(file).includes('/__tests__/')) continue;
      const text = SCANNED.text(file);
      popovers += findPopoverUses(text).length;
      const findings = findPopoverSurfaceFindings(text);
      if (findings.length > 0) offenders.set(repoPath(file), findings);
    }
    expect(popovers, 'the scan found too few Popover uses; it would pass vacuously').toBeGreaterThan(40);
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      'Pass `panel` to the Popover so it paints the floating surface, or put the content in a Menu.'
      + ' A Menu beside other content in a `panel` Popover takes `embedded`.',
    );
  });

  // Per-component `setInterval` timers duplicate wakeups across mounted rows
  // and keep firing in background tabs. Shared wall clocks belong on
  // `createSharedNowClock` / `minuteClock` (stores/minuteClock.svelte.ts).
  it('keeps component timers off per-component setInterval', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (!source.path.startsWith('lib/components/')) continue;
      if (source.callsSetInterval) {
        offenders.set(source.path, ['runs its own interval (setInterval() or life.interval()) inside a component']);
      }
    }
    expectAllowlistExact(
      offenders,
      COMPONENT_SET_INTERVAL_ALLOWLIST,
      'New violations.',
      'Use createSharedNowClock() or getMinuteNow() from stores/minuteClock.svelte.ts for UI clocks.'
      + ' Do not add new per-component setInterval timers; COMPONENT_SET_INTERVAL_ALLOWLIST is shrink-only.',
    );
  });

  // Svelte 5 does not proxy native Map/Set mutations. Wrapping one in `$state`
  // or leaving a `$state.raw` Map/Set typed as mutable lets `.set()` / `.add()`
  // compile while silently failing to notify readers.
  it('uses SvelteMap/SvelteSet or readonly $state.raw for reactive collections', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (source.reactiveCollectionFindings.length > 0) {
        offenders.set(source.path, source.reactiveCollectionFindings);
      }
    }
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      'Use `new SvelteMap()` / `new SvelteSet()` for in-place keyed writes, or `$state.raw<ReadonlyMap/ReadonlySet>(...)` for wholesale snapshots.',
    );
  });

  // Standalone `$effect.root(...)` statements in module/script blocks discard
  // the returned disposer, leaking their reactive subscriptions permanently.
  it('forbids standalone $effect.root statements that discard their disposer', () => {
    const offenders = new Map<string, string[]>();
    for (const source of sources) {
      if (source.discardedEffectRoots.length > 0) {
        offenders.set(source.path, source.discardedEffectRoots);
      }
    }
    expectAllowlistExact(
      offenders,
      {},
      'New violations.',
      'Capture or return the disposer from `$effect.root(...)` and invoke it on teardown.',
    );
  });

  it('catches non-raw collection state, mutable $state.raw collections, and standalone $effect.root in both .ts and .svelte files', () => {
    const badTs = scanSourceAst('sample.svelte.ts', `
      let a = $state(new Map<string, number>());
      let b = $state<Set<string>>(new Set());
      let c = $state.raw(new Map<string, number>());
      let d = $state.raw((new Map<string, number>()));
      let e = $state.raw<Map<string, number> | null>(null);
      $effect.root(() => {});
      void $effect.root(() => {});
    `);
    expect(badTs.reactiveCollectionFindings).toHaveLength(5);
    expect(badTs.discardedEffectRoots).toHaveLength(2);

    const badSvelte = scanSourceAst('Sample.svelte', `
      <!-- <script lang="ts">$effect.root(() => {});</script> -->
      <script lang="ts">
        let open = $state(new SvelteSet<string>());
        $effect.root(() => {});
      </script>
      <div>$state(new Map())</div>
    `);
    expect(badSvelte.reactiveCollectionFindings).toHaveLength(1);
    expect(badSvelte.discardedEffectRoots).toHaveLength(1);

    const ok = scanSourceAst('ok.svelte.ts', `
      // $state(new Map()) and $effect.root(() => {}) in comments are ignored
      const live = new SvelteMap<string, number>();
      let snap = $state.raw<ReadonlyMap<string, number>>(new Map());
      let snap2: ReadonlySet<string> = $state.raw(new Set());
      let snapNullable = $state.raw<ReadonlyMap<string, number> | null>(null);
      const stop = $effect.root(() => {});
      export { live, snap, snap2, snapNullable, stop };
    `);
    expect(ok.reactiveCollectionFindings).toEqual([]);
    expect(ok.discardedEffectRoots).toEqual([]);
  });

  it('reads animations only in the module that owns them', () => {
    const offenders = sources
      .filter((source) => source.mentionsGetAnimations && source.path !== GET_ANIMATIONS_OWNER)
      .map((source) => source.path);
    expect(
      offenders,
      `getAnimations() wraps every animation it returns and pins them until a full GC; ${GET_ANIMATIONS_OWNER}`
      + ' owns the reads and keeps them to the elements it aligns',
    ).toEqual([]);
    expect(
      sources.some((source) => source.path === GET_ANIMATIONS_OWNER && source.mentionsGetAnimations),
      `${GET_ANIMATIONS_OWNER} no longer reads animations; this rule is scanning for nothing`,
    ).toBe(true);
  });

  // Module-level weighted LRU caches must release cold entries on idle/hide
  // trim (stores/idleCacheTrim.ts) so long-uptime sessions do not park at their
  // high-water mark after the user switches away.
  it('wires every weighted LRU cache into idle cache trimming', () => {
    const idleTrimSource = sources.find((source) => source.path === 'lib/stores/idleCacheTrim.ts');
    expect(idleTrimSource, 'lib/stores/idleCacheTrim.ts must exist').toBeDefined();
    const idleTrimmedModules = new Set<string>();
    for (const parsed of idleTrimSource!.imports) {
      if (parsed.typeOnly) continue;
      const local = resolveLocalModule(idleTrimSource!.file, parsed.specifier);
      if (local !== null) idleTrimmedModules.add(local);
    }

    const offenders = new Map<string, string[]>();
    let cacheModules = 0;
    for (const source of sources) {
      const usesWeightedLru = source.imports.some(
        (parsed) =>
          !parsed.typeOnly
          && resolveLocalModule(source.file, parsed.specifier) === WEIGHTED_LRU_MODULE
          && (parsed.wholeModule || parsed.names.includes('createWeightedLruCache')),
      );
      if (!usesWeightedLru) continue;
      cacheModules += 1;

      const moduleKey = source.file.replace(/\.svelte\.ts$/, '').replace(/\.ts$/, '').replace(/\.svelte$/, '');
      const trimmedDirectly = idleTrimmedModules.has(moduleKey);
      const text = SCANNED.text(source.file);
      const callsTrimmer = source.imports.some(
        (parsed) =>
          !parsed.typeOnly
          && IDLE_CACHE_TRIM_MODULES.has(resolveLocalModule(source.file, parsed.specifier) ?? '')
          && (parsed.wholeModule || parsed.names.includes('registerIdleCacheTrimmer')),
      ) && text.includes('registerIdleCacheTrimmer(');
      if (!trimmedDirectly && !callsTrimmer) {
        offenders.set(source.path, [
          'constructs a weighted LRU cache without wiring it into stores/idleCacheTrim.ts or calling registerIdleCacheTrimmer()',
        ]);
      }
    }
    expect(cacheModules, 'no createWeightedLruCache callers found; the scan would pass vacuously').toBeGreaterThan(0);
    expectAllowlistExact(
      offenders,
      WEIGHTED_LRU_IDLE_TRIM_ALLOWLIST,
      'New violations.',
      'Wire a trim/clear function into stores/idleCacheTrim.ts (eager modules) or call registerIdleCacheTrimmer()'
      + ' (lazy modules like Mermaid/Math).',
    );
  });

  // Draft source caches release cold entries aggressively on idle trim.
  it('wires every draft source cache into idle cache trimming', () => {
    const idleTrimSource = sources.find((source) => source.path === 'lib/stores/idleCacheTrim.ts');
    expect(idleTrimSource, 'lib/stores/idleCacheTrim.ts must exist').toBeDefined();
    const idleTrimmedModules = new Set<string>();
    for (const parsed of idleTrimSource!.imports) {
      if (parsed.typeOnly) continue;
      const local = resolveLocalModule(idleTrimSource!.file, parsed.specifier);
      if (local !== null) idleTrimmedModules.add(local);
    }

    const offenders = new Map<string, string[]>();
    let cacheModules = 0;
    for (const source of sources) {
      const usesDraftSourceCache = source.imports.some(
        (parsed) =>
          !parsed.typeOnly
          && resolveLocalModule(source.file, parsed.specifier) === DRAFT_SOURCE_CACHE_MODULE
          && (parsed.wholeModule || parsed.names.includes('createDraftSourceCache')),
      );
      if (!usesDraftSourceCache) continue;
      cacheModules += 1;

      const moduleKey = source.file.replace(/\.svelte\.ts$/, '').replace(/\.ts$/, '').replace(/\.svelte$/, '');
      const trimmedDirectly = idleTrimmedModules.has(moduleKey);
      const text = SCANNED.text(source.file);
      const callsTrimmer = source.imports.some(
        (parsed) =>
          !parsed.typeOnly
          && IDLE_CACHE_TRIM_MODULES.has(resolveLocalModule(source.file, parsed.specifier) ?? '')
          && (parsed.wholeModule || parsed.names.includes('registerIdleCacheTrimmer')),
      ) && text.includes('registerIdleCacheTrimmer(');
      if (!trimmedDirectly && !callsTrimmer) {
        offenders.set(source.path, [
          'constructs a draft source cache without idle-trim wiring',
        ]);
      }
    }
    expect(cacheModules, 'no createDraftSourceCache callers found; the scan would pass vacuously').toBeGreaterThan(0);
    expectAllowlistExact(
      offenders,
      DRAFT_SOURCE_CACHE_IDLE_TRIM_ALLOWLIST,
      'New violations.',
      'Wire a trim function via registerIdleCacheTrimmer() or import directly in stores/idleCacheTrim.ts.',
    );
  });
});

describe('pure effect mirrors', () => {
  it('derives private state directly instead of synchronizing it in an effect', () => {
    const findings = SCANNED.files(/\.svelte$/, join(SRC_ROOT, 'lib', 'components')).flatMap((file) =>
      findPureEffectMirrors(SCANNED.text(file)).map((name) => `${repoPath(file)}: ${name}`),
    );
    expect(findings).toEqual([]);
  });

  it('distinguishes pure mirrors from editable state and side effects', () => {
    expect(findPureEffectMirrors(`<script>let mirror = $state(0); let input = $state(1); $effect(() => { mirror = input + 1; });</script>{mirror}`)).toEqual(['mirror']);
    expect(findPureEffectMirrors(`<script>let mirror = $state(0); let input = $state(1); $effect(() => { const next = input + 1; mirror = next; });</script>{mirror}`)).toEqual(['mirror']);
    expect(findPureEffectMirrors(`<script>let value = $state(''); let input = ''; $effect(() => { value = input || value; });</script>{value}`)).toEqual([]);
    expect(findPureEffectMirrors(`<script>let value = $state(''); let input = ''; $effect(() => { const previous = value; value = input || previous; });</script>{value}`)).toEqual([]);
    expect(findPureEffectMirrors(`<script>let draft = $state({label: ''}); let label = 'x'; $effect(() => { draft = {label}; });</script><input bind:value={draft.label} />`)).toEqual([]);
    expect(findPureEffectMirrors(`<script>let draft = $state({label: ''}); let label = 'x'; $effect(() => { draft = {label}; });</script><input oninput={() => draft.label = 'edit'} />`)).toEqual([]);
    expect(findPureEffectMirrors(`<script>let draft = $state({label: ''}); let label = 'x'; $effect(() => { draft = {label}; }); function edit() { draft.label = 'edit'; }</script>{draft.label}`)).toEqual([]);
    expect(findPureEffectMirrors(`<script>let mirror = $state(0); $effect(() => { const next = acquire(); mirror = next; });</script>{mirror}`)).toEqual([]);
    expect(findPureEffectMirrors(`<script>let mirror = $state(null); let input = true; $effect(() => { const next = input; mirror = next ? acquire() : null; });</script>{mirror}`)).toEqual([]);
    expect(findPureEffectMirrors(`<script>let value = $state(0); let input = $state(1); $effect(() => { value = input; });</script><input bind:value />`)).toEqual([]);
    expect(findPureEffectMirrors(`<script>let value = $state(0); let input = $state(1); $effect(() => { value = input; });</script><button onclick={() => value++}>Edit</button>`)).toEqual([]);
    expect(findPureEffectMirrors(`<script>let value = $state(null); $effect(() => { value = acquire(); });</script>{value}`)).toEqual([]);
  });
});

// ---------------------------------------------------------------------------
// v0.1.0 compatibility guardrails (docs/specs/remote-access.md §9).
//
// After the v0.1.0 clean reset:
//   - Wire dialect mismatches are gated once on `hello.protocolVersion` at the
//     inert protocol gate (`transport/protocol.ts`), never by retired pre-0.1.0
//     helpers (`orOlder`, `isMethodUnavailableError`, `olderComputer`, etc.) or
//     new version-skew capability flags.
//   - Bridge event channels admitted under `peer-outdated` stay pinned to the
//     two service-update channels (`service:update-status`, `service:update-outcome`).
//   - Transport `hello.capabilities` reads are restricted to `wsClient.ts` and
//     the 5 deployment-capability owner files, and only the 3 live deployment
//     flags (`browser`, `conversation.transfer.v1`, `preview.files.v1`) may be
//     checked.
//   - Protocol-mismatch UI/remedy modules are statically bundled into startup
//     (never dynamically imported) so a stale served tab holding unsaved drafts
//     after a home upgrade cannot trigger a 404 chunk reload.
//   - Raw RPC dispatch (`Call.ByID`, `Call.ByName`, `.callByID`, `.callByName`)
//     is restricted to the transport layer and harness bridge; all other calls
//     go through generated typed bindings.
// ---------------------------------------------------------------------------
describe('v0.1.0 compatibility guardrails', () => {
  const RETIRED_COMPAT_TOKENS = [
    'orOlder',
    'isMethodUnavailableError',
    'olderComputer',
    'SettingsOlderComputer',
    'computerHasSetting',
    'backendHasCapability',
    'AO_HARNESS_OLDER_COMPUTER',
    'AO_HARNESS_PAGE_PROTOCOL_VERSION',
  ] as const;

  const RETIRED_CAPABILITY_LITERALS = [
    'commands.remote.v1',
    'pairing.networks.v1',
    'pairing.nearby.v1',
    'own-devices.v1',
    'device-name.v1',
    'computer-routes.v1',
    'transport.heartbeat.v1',
    'timeline.scopes.v1',
    'timeline.digests.v1',
    'sends-pending.v1',
    'flush-settlement.v1',
    'thread-find.v1',
    'pr-review-drafts.v1',
    'pr-comment-actions.v1',
    'pr-suggestions-reactions.v1',
    'git-tags.v1',
    'activity-runs.members-on-sight.v1',
    'gap-omits-data.v1',
    'draft.project-transfer.v2',
  ] as const;

  const LIVE_DEPLOYMENT_CAPABILITIES = new Set<string>([
    'browser',
    'conversation.transfer.v1',
    'preview.files.v1',
  ]);

  const HELLO_CAPABILITY_OWNERS = new Set([
    'lib/transport/wsClient.ts',
    'lib/stores/browserTools.ts',
    'lib/stores/browserCompanion.svelte.ts',
    'lib/stores/conversationTransfers.svelte.ts',
    'lib/stores/draftProjectTransfer.ts',
    'lib/stores/filePreviews.ts',
  ]);

  function escapeRegex(value: string): string {
    return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  }

  function lineNumberAt(text: string, index: number): number {
    let line = 1;
    for (let i = 0; i < index; i += 1) {
      if (text.charCodeAt(i) === 10) line += 1;
    }
    return line;
  }

  function scriptBlocksFromText(file: string, raw: string): Array<{ text: string; baseLine: number }> {
    if (!file.endsWith('.svelte')) return [{ text: raw, baseLine: 1 }];
    const blocks: Array<{ text: string; baseLine: number }> = [];
    const re = /<script\b[^>]*>([\s\S]*?)<\/script>/g;
    for (const match of raw.matchAll(re)) {
      const start = (match.index ?? 0) + match[0].indexOf('>') + 1;
      blocks.push({ text: match[1] ?? '', baseLine: lineNumberAt(raw, start) });
    }
    return blocks;
  }

  function scriptBlocksOf(file: string): Array<{ text: string; baseLine: number }> {
    return scriptBlocksFromText(file, SCANNED.text(file));
  }

  function svelteMarkupFromText(file: string, raw: string): string {
    if (!file.endsWith('.svelte')) return '';
    // Preserve newlines so line numbers match the source file.
    return raw.replace(/<script\b[^>]*>[\s\S]*?<\/script>/g, (m) => m.replace(/[^\n]/g, ' '));
  }

  function scanHelloCapabilities(rel: string, raw: string): { findings: string[]; deploymentChecks: number } {
    const findings: string[] = [];
    let deploymentChecks = 0;
    const isOwner = HELLO_CAPABILITY_OWNERS.has(rel);

    // 1. Scan .svelte template markup for any hello*.capabilities property or bracket read.
    if (rel.endsWith('.svelte')) {
      const markup = svelteMarkupFromText(rel, raw);
      const markupRe = /\b\w*[Hh]ello\w*(?:\([^)]*\))?\s*(?:\??\.\s*capabilities\b|(?:\?\.)?\[\s*['"`]capabilities['"`]\s*\])/g;
      for (const match of markup.matchAll(markupRe)) {
        const line = lineNumberAt(markup, match.index ?? 0);
        findings.push(`${rel}:${line}: hello.capabilities read in Svelte markup (${match[0].trim()})`);
      }
    }

    // 2. Scan script AST for property access, bracket access, destructuring,
    // and short-name aliases of TransportHello / ServerHelloFrame / getTransportHello*.
    for (const block of scriptBlocksFromText(rel, raw)) {
      const sf = ts.createSourceFile(rel, block.text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
      const stringConsts = new Map<string, string>();
      const helloAliases = new Set<string>();
      const helloCapsAliases = new Set<string>();

      const resolveString = (node: ts.Node | undefined): string | undefined => {
        if (!node) return undefined;
        if (ts.isStringLiteralLike(node)) return node.text;
        if (ts.isIdentifier(node)) return stringConsts.get(node.text);
        return undefined;
      };

      const unwrap = (expr: ts.Expression): ts.Expression => {
        let cur = expr;
        while (
          ts.isParenthesizedExpression(cur)
          || ts.isNonNullExpression(cur)
          || ts.isAsExpression(cur)
          || ts.isSatisfiesExpression(cur)
        ) {
          cur = cur.expression;
        }
        return cur;
      };

      const typeNamesHello = (typeNode: ts.TypeNode | undefined): boolean => {
        if (!typeNode) return false;
        const text = typeNode.getText(sf);
        return /\b(?:TransportHello|ServerHelloFrame)\b/.test(text);
      };

      const isHelloProducer = (expr: ts.Expression): boolean => {
        const target = unwrap(expr);
        if (ts.isIdentifier(target)) {
          return /[Hh]ello/.test(target.text) || helloAliases.has(target.text);
        }
        if (ts.isCallExpression(target)) {
          const callee = target.expression.getText(sf);
          return /(?:getTransportHello(?:For)?|getHello)\b/.test(callee) || /[Hh]ello/.test(callee);
        }
        if (ts.isPropertyAccessExpression(target)) {
          return /[Hh]ello/.test(target.name.text) || isHelloProducer(target.expression);
        }
        if (ts.isBinaryExpression(target) && (
          target.operatorToken.kind === ts.SyntaxKind.QuestionQuestionToken
          || target.operatorToken.kind === ts.SyntaxKind.BarBarToken
          || target.operatorToken.kind === ts.SyntaxKind.AmpersandAmpersandToken
        )) {
          return isHelloProducer(target.left) || isHelloProducer(target.right);
        }
        if (ts.isConditionalExpression(target)) {
          return isHelloProducer(target.whenTrue) || isHelloProducer(target.whenFalse);
        }
        return false;
      };

      const isHelloCapabilitiesExpr = (expr: ts.Expression): boolean => {
        const target = unwrap(expr);
        if (ts.isIdentifier(target)) return helloCapsAliases.has(target.text);
        if (ts.isPropertyAccessExpression(target) && target.name.text === 'capabilities') {
          return isHelloProducer(target.expression);
        }
        if (
          ts.isElementAccessExpression(target)
          && resolveString(target.argumentExpression) === 'capabilities'
        ) {
          return isHelloProducer(target.expression);
        }
        return false;
      };

      const isHelloCallbackParam = (param: ts.ParameterDeclaration): boolean => {
        if (typeNamesHello(param.type)) return true;
        const fn = param.parent;
        if (!ts.isFunctionLike(fn)) return false;
        const idx = fn.parameters.indexOf(param);
        const call = fn.parent;
        if (ts.isCallExpression(call) && call.arguments.includes(fn as unknown as ts.Expression)) {
          const callee = call.expression.getText(sf);
          if (/\bonHelloChange\b/.test(callee) && idx === 0) return true;
          if (/\bonBackendHelloChange\b/.test(callee) && idx === 1) return true;
        }
        return false;
      };

      // Pass 1: collect string constants, hello aliases, and hello.capabilities aliases.
      const collectAliases = (node: ts.Node): void => {
        if (ts.isVariableDeclaration(node) && node.initializer) {
          if (ts.isIdentifier(node.name)) {
            if (ts.isStringLiteralLike(node.initializer)) {
              stringConsts.set(node.name.text, node.initializer.text);
            }
            if (typeNamesHello(node.type) || isHelloProducer(node.initializer)) {
              helloAliases.add(node.name.text);
            }
            if (isHelloCapabilitiesExpr(node.initializer)) {
              helloCapsAliases.add(node.name.text);
            }
          } else if (
            ts.isObjectBindingPattern(node.name)
            && (typeNamesHello(node.type) || isHelloProducer(node.initializer))
          ) {
            for (const el of node.name.elements) {
              const propName = el.propertyName
                ? (ts.isIdentifier(el.propertyName)
                  ? el.propertyName.text
                  : ts.isStringLiteralLike(el.propertyName)
                    ? el.propertyName.text
                    : undefined)
                : ts.isIdentifier(el.name)
                  ? el.name.text
                  : undefined;
              if (propName === 'capabilities' && ts.isIdentifier(el.name)) {
                helloCapsAliases.add(el.name.text);
              }
            }
          }
        }
        if (ts.isParameter(node) && isHelloCallbackParam(node)) {
          if (ts.isIdentifier(node.name)) {
            helloAliases.add(node.name.text);
          } else if (ts.isObjectBindingPattern(node.name)) {
            for (const el of node.name.elements) {
              const propName = el.propertyName
                ? (ts.isIdentifier(el.propertyName)
                  ? el.propertyName.text
                  : ts.isStringLiteralLike(el.propertyName)
                    ? el.propertyName.text
                    : undefined)
                : ts.isIdentifier(el.name)
                  ? el.name.text
                  : undefined;
              if (propName === 'capabilities' && ts.isIdentifier(el.name)) {
                helloCapsAliases.add(el.name.text);
              }
            }
          }
        }
        ts.forEachChild(node, collectAliases);
      };
      // Two passes catch chained aliases (`const h = getTransportHello(); const c = h.capabilities;`).
      collectAliases(sf);
      collectAliases(sf);

      const reportRead = (node: ts.Node, desc: string): void => {
        if (isOwner) return;
        const line = block.baseLine + sf.getLineAndCharacterOfPosition(node.getStart(sf)).line;
        findings.push(
          `${rel}:${line}: unexpected ${desc} (use ProtocolVersion per docs/specs/remote-access.md §9)`,
        );
      };

      const visit = (node: ts.Node): void => {
        if (
          ts.isPropertyAccessExpression(node)
          && node.name.text === 'capabilities'
          && isHelloProducer(node.expression)
        ) {
          reportRead(node, 'hello.capabilities read');
        } else if (
          ts.isElementAccessExpression(node)
          && resolveString(node.argumentExpression) === 'capabilities'
          && isHelloProducer(node.expression)
        ) {
          reportRead(node, "hello['capabilities'] read");
        } else if (ts.isObjectBindingPattern(node)) {
          const parent = node.parent;
          const destructuresHello =
            (ts.isVariableDeclaration(parent) && (
              typeNamesHello(parent.type) || (parent.initializer !== undefined && isHelloProducer(parent.initializer))
            ))
            || (ts.isParameter(parent) && isHelloCallbackParam(parent));
          if (destructuresHello) {
            for (const el of node.elements) {
              const propName = el.propertyName
                ? (ts.isIdentifier(el.propertyName)
                  ? el.propertyName.text
                  : ts.isStringLiteralLike(el.propertyName)
                    ? el.propertyName.text
                    : undefined)
                : ts.isIdentifier(el.name)
                  ? el.name.text
                  : undefined;
              if (propName === 'capabilities') {
                reportRead(el, 'hello.capabilities destructuring');
              }
            }
          }
        }

        if (
          ts.isCallExpression(node)
          && ts.isPropertyAccessExpression(node.expression)
          && (node.expression.name.text === 'includes' || node.expression.name.text === 'has')
          && isHelloCapabilitiesExpr(node.expression.expression)
        ) {
          deploymentChecks += 1;
          const arg = node.arguments[0];
          const resolved = resolveString(arg);
          const line = block.baseLine + sf.getLineAndCharacterOfPosition(node.getStart(sf)).line;
          if (!resolved || !LIVE_DEPLOYMENT_CAPABILITIES.has(resolved)) {
            findings.push(
              `${rel}:${line}: hello.capabilities check for ${resolved ? JSON.stringify(resolved) : arg?.getText(sf) ?? 'unknown'} is not one of the 3 live deployment flags`,
            );
          }
        }
        ts.forEachChild(node, visit);
      };
      visit(sf);
    }

    return { findings, deploymentChecks };
  }

  it('pins BRIDGE_EVENT_CHANNELS to the two service-update channels', () => {
    expect([...BRIDGE_EVENT_CHANNELS].sort()).toEqual([
      'service:update-outcome',
      'service:update-status',
    ]);
  });

  it('bans retired pre-0.1.0 compatibility helpers and capability literals across production sources', () => {
    // Raw-text scan catches both <script> blocks and .svelte template markup.
    const retiredTokenRe = new RegExp(`\\b(?:${RETIRED_COMPAT_TOKENS.map(escapeRegex).join('|')})\\b`, 'g');
    const retiredCapRe = new RegExp(`['"\`](?:${RETIRED_CAPABILITY_LITERALS.map(escapeRegex).join('|')})['"\`]`, 'g');
    const findings: string[] = [];
    for (const file of SCANNED.files(/\.(ts|svelte)$/)) {
      const raw = SCANNED.text(file);
      for (const match of raw.matchAll(retiredTokenRe)) {
        const line = lineNumberAt(raw, match.index ?? 0);
        findings.push(`${repoPath(file)}:${line}: retired compatibility identifier "${match[0]}"`);
      }
      for (const match of raw.matchAll(retiredCapRe)) {
        const line = lineNumberAt(raw, match.index ?? 0);
        findings.push(`${repoPath(file)}:${line}: retired pre-0.1.0 capability flag ${match[0]}`);
      }
    }
    expect(findings).toEqual([]);
  });

  it('restricts transport hello.capabilities reads to wsClient and the 5 live deployment capability owners', () => {
    const findings: string[] = [];
    let deploymentChecks = 0;

    for (const file of SCANNED.files(/\.(ts|svelte)$/)) {
      const rel = repoPath(file);
      const res = scanHelloCapabilities(rel, SCANNED.text(file));
      findings.push(...res.findings);
      deploymentChecks += res.deploymentChecks;
    }

    expect(deploymentChecks, 'expected to find the 5 deployment capability checks').toBeGreaterThanOrEqual(5);
    expect(findings).toEqual([]);
  });

  it('catches hello.capabilities destructuring, bracket access, and short aliases', () => {
    const sample = `
      const h = getTransportHelloFor(backend);
      const a = h?.capabilities;
      const b = h?.['capabilities'];
      const key = 'capabilities';
      const c = h?.[key];
      const { capabilities } = getTransportHello()!;
      const { capabilities: caps } = h!;
      onBackendHelloChange((_id, x) => {
        x?.capabilities.includes('bogus.v1');
      });
      function inspect({ capabilities: p }: TransportHello) {
        return p.includes('bogus.v2');
      }
    `;
    const { findings } = scanHelloCapabilities('lib/stores/otherStore.ts', sample);
    expect(findings.some((f) => f.includes('hello.capabilities read'))).toBe(true);
    expect(findings.some((f) => f.includes("hello['capabilities'] read"))).toBe(true);
    expect(findings.some((f) => f.includes('hello.capabilities destructuring'))).toBe(true);
    expect(findings.some((f) => f.includes('"bogus.v1"'))).toBe(true);
    expect(findings.some((f) => f.includes('"bogus.v2"'))).toBe(true);

    const svelteBracket = `<div>{getTransportHello()?.['capabilities']}</div>`;
    const svelteRes = scanHelloCapabilities('lib/components/Foo.svelte', svelteBracket);
    expect(svelteRes.findings).toHaveLength(1);
  });

  it('restricts raw RPC dispatch (Call.ByID, Call.ByName, callByID, callByName) to transport internals and harnessBridge', () => {
    const CALL_BY_NAME_ALLOWLIST = new Set(['lib/stores/harnessBridge.ts']);
    const LOW_LEVEL_CALL_ALLOWLIST = new Set([
      'lib/transport/wsClient.ts',
      'lib/transport/backends.ts',
      'lib/transport/runtime.ts',
      'lib/transport/stepUp.ts',
    ]);
    const findings: string[] = [];
    for (const file of SCANNED.files(/\.(ts|svelte)$/)) {
      const rel = repoPath(file);
      for (const block of scriptBlocksOf(file)) {
        const sf = ts.createSourceFile(file, block.text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS);
        const visit = (node: ts.Node): void => {
          if (ts.isCallExpression(node) && ts.isPropertyAccessExpression(node.expression)) {
            const prop = node.expression.name.text;
            const line = block.baseLine + sf.getLineAndCharacterOfPosition(node.getStart(sf)).line;
            if (ts.isIdentifier(node.expression.expression) && node.expression.expression.text === 'Call') {
              if (prop === 'ByID') {
                findings.push(`${rel}:${line}: raw Call.ByID(...) outside generated frontend/bindings/`);
              } else if (prop === 'ByName' && !CALL_BY_NAME_ALLOWLIST.has(rel)) {
                findings.push(`${rel}:${line}: raw Call.ByName(...) outside harnessBridge.ts`);
              }
            } else if ((prop === 'callByID' || prop === 'callByName') && !LOW_LEVEL_CALL_ALLOWLIST.has(rel)) {
              findings.push(`${rel}:${line}: raw .${prop}(...) outside the transport layer`);
            }
          }
          ts.forEachChild(node, visit);
        };
        visit(sf);
      }
    }
    expect(findings).toEqual([]);
  });
});
