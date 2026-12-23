import type { ProviderID } from './providers';
import type { ReasoningEffort } from './settings';
import type { ThreadTicketLink } from '../../../bindings/agent-overflow/internal/store/models';
import type { ForgeFailureWire } from '../utils/forgeFailure';

// Wire shapes re-exported so feature code does not import from the
// generated bindings tree: what a delete removes with a thread
// (GetDeleteDependents), whether Claude's and Codex's own memory is on
// (GetNativeMemoryStatus, one ProviderMemory each), and what an archive or
// a delete left undone (ArchiveThread, DeleteThread, DeleteProject).
export type {
  ArchiveThreadResult,
  DeleteDependents,
  DeleteThreadResult,
  NativeMemoryStatus,
  WorkerFailure,
} from '../../../bindings/agent-overflow/internal/app/models';

export type RuntimeMode =
  | "read-only"
  | "approval-required"
  | "auto-accept-edits"
  | "auto"
  | "full-access";

/** Where the sidebar shows a thread (`Thread.placement`). */
export type ThreadPlacement = 'owned' | 'grouped' | 'standalone';

/** The kinds of attention an agent can flag (store.AttentionDecision and the rest). */
export type AttentionKind = 'decision' | 'review' | 'problem';

/** The flag a thread's agent raised for the user (`Thread.attention`). */
export interface ThreadAttention {
  kind: AttentionKind;
  /** The one-line reason the agent gave. */
  reason: string;
  /** Unix-ms when it was raised. */
  at: number;
}

export interface Thread {
  /** Monotonic move ownership; absent on older hosts means zero. */
  ownershipEpoch?: number;
  id: string;
  title: string;
  provider: ProviderID;
  sessionRef?: string;
  pendingForkRef?: string;
  forkPreparing?: boolean;
  workspacePath: string;
  projectPath: string;
  /**
   * FK into the projects table. Added in Wave 1/2; optional at the TS layer
   * until all fixtures pass it through so hand-built test stubs don't have
   * to set it. Sidebar code must tolerate missing values.
   */
  projectId?: string;
  worktreePath?: string;
  branch?: string;
  /**
   * Canonical mode column.
   * "chat" | "plan" | "terminal" plus the
   * workflow-owned modes and "scratch", which listing surfaces exclude by
   * mode. Optional in the TS layer so older fixtures omit it cleanly; new UI
   * code defaults to "chat" when missing. A "terminal" thread is a
   * terminal pane that lives as long as its shells. It has no provider
   * session and renders through TerminalView instead of the chat surface.
   * A "scratch" thread is a side chat or an agent's ask: an ordinary chat
   * that renders through the same surface, hidden from listings until Keep
   * restores its recorded mode.
   */
  mode?:
    | "chat"
    | "plan"
    | "terminal"
    | "scratch"
    | "workflow"
    | "workflow-studio"
    | "workflow-triage";
  /**
   * Reasoning effort tier. The canonical union lives in ./settings — a second
   * copy here had already drifted (it was missing Codex's `ultra`, so a thread
   * the backend can persist was not expressible in this type). The selected
   * provider/model controls which subset is valid; the type is the outer bound.
   */
  reasoningEffort?: ReasoningEffort;
  /**
   * When true, the provider uses its native fast execution tier.
   */
  fastMode?: boolean;
  contextOverride?: import('../../../bindings/agent-overflow/internal/provider/contextpolicy/models').Preference;
  contextWindow?: number;
  autoCompactStandardPercent?: number;
  autoCompactExtendedPercent?: number;
  // Backend always populates this (CHECK constraint + default in v12),
  // but it's optional at the TS layer so test fixtures and hand-built
  // thread stubs from external callers don't have to set it. Consumers
  // that branch on the value MUST fall back to "full-access" when absent.
  runtimeMode?: RuntimeMode;
  forkedFromThreadId?: string;
  lastTokenUsage?: string;
  model: string;
  createdAt: number;
  updatedAt: number;
  /**
   * Latest completed turn timestamp. Sidebar completed/unread state keys off
   * this rather than broad thread updatedAt so metadata-only changes do not
   * look like new agent output.
   */
  latestTurnCompletedAt?: number;
  archived: boolean;
  /** The assistant whose current thread this is; absent for any other thread. */
  agentId?: string;
  /** The assistant a handoff superseded this thread for; absent otherwise. */
  pastAgentId?: string;
  /** Unix ms when that handoff superseded it. */
  agentSupersededAt?: number | null;
  /**
   * The assistant this thread is a helper of: one it spawned without a
   * project, which lives under it outside every project
   * (docs/specs/standing-agents.md ruling 38).
   */
  helperOfAgentId?: string;
  /**
   * The assistant whose new thread this is: New Thread, Same Assistant
   * opened it, and the assistant moves to it at the person's first send
   * here (docs/specs/standing-agents.md, "Next thread").
   */
  nextOfAgentId?: string;
  /** On an assistant's current thread: it serves every project. */
  agentAllProjects?: boolean;
  /** On an assistant's current thread: the projects it serves, unless all. */
  agentProjectIds?: string[];
  /** The local thread whose thread_spawn made this one; absent when the user started it. */
  spawnedByThreadId?: string;
  /**
   * The paired computer whose thread spawned this one as its worker, while
   * that spawn's link stands; absent otherwise.
   */
  spawnedByComputerId?: string;
  /**
   * Where the sidebar shows the row (docs/specs/standing-agents.md ruling
   * 36): nowhere while it is owned by the thread that spawned it, in
   * `groupId`'s group, or as a plain row of its project. A row from a
   * backend older than placement has none, and lists as standalone or
   * grouped by its `groupId`.
   */
  placement?: ThreadPlacement | '';
  /**
   * The tracker ticket the thread is linked to, as its computer reads it
   * (store.ThreadTicketLink); absent when it has none, and on a computer
   * older than ticket links.
   */
  ticketLink?: ThreadTicketLink | null;
  /**
   * The hidden copy an agent's thread_ask runs in: it takes no message
   * from a person and cannot be kept, and it is deleted once it answers.
   */
  askCopy?: boolean;
  /**
   * Unix-ms timestamp of when the user last viewed the thread. New rows
   * start with a creation-time baseline; undefined means "never tracked"
   * for legacy rows and is treated as read so sidebar pills don't flood
   * on first deploy. Written by MarkThreadReadShown / MarkThreadsRead;
   * explicit MarkThreadUnread persists 0.
   */
  lastReadAt?: number;
  /**
   * The attention flag the thread's agent raised (a post's needs), or
   * absent. Pending while lastReadAt is before its `at`, as an unread
   * completion is, so a read of the thread clears it.
   */
  attention?: ThreadAttention | null;
  /**
   * Unix-ms timestamp of when the user pinned the thread. Undefined /
   * null means unpinned. Pinned threads sort into front/back blocks above
   * needs-attention; the timestamp is metadata, not an ordering key.
   * Set by PinThread / cleared by UnpinThread.
   */
  pinnedAt?: number;
  /**
   * Manual pinned attention group. Undefined / null and 0 are front burner;
   * 1 is back burner. Unpinned rows never carry a group.
   */
  pinGroup?: number;
  /**
   * Derived by ListThreads from the latest assistant proposed plan. True when
   * the latest plan is completed and has not been implemented yet, so sidebar
   * boot state can show Plan Ready before any live event arrives.
   */
  hasActionableProposedPlan?: boolean;
  /**
   * Derived by ListThreads from the newest unseen turn row. True means the
   * prior app process closed or crashed while that turn was active; it is
   * historical Interrupted state, not live Working state.
   */
  hasIncompleteTurn?: boolean;
  /**
   * Derived by ListThreads from the newest turn: it settled with an error,
   * or an `error` row was persisted at or after it, and the thread has not
   * been read since. The durable Failed pill: reading clears it like
   * Interrupted, and the next turn start supersedes it.
   */
  hasFailedTurn?: boolean;
  /**
   * The time of the thread's newest turn error, the time hasFailedTurn
   * compares with the read marker for an error with no turn of its own. A
   * pane's read carries it among the times it held.
   */
  newestTurnErrorAt?: number;
  /**
   * The durable half of the per-project worktree setup run this thread's
   * worktree was cut with: 'running', 'failed', or '' / undefined for
   * nothing to say. The streaming panel state is in-memory and dies with
   * the backend process; this is what a restart still knows, and what the
   * sidebar's Setup Failed pill falls back to.
   */
  worktreeSetupState?: string;
  /**
   * True when no items have been persisted for the thread. The sidebar
   * renders a draft indicator and pins draft rows to the top of their
   * project group. Project sort excludes drafts from "last activity" so
   * creating or configuring an unsent thread does not move the project to
   * the top — only real activity (first message send and onward) counts.
   */
  isDraft?: boolean;
  /**
   * Which provider's session file this thread was imported from
   * ('claude' | 'codex'), or '' / undefined for a thread Agent Overflow
   * created itself. Write-once at import time.
   *
   * It gates the "Check for Provider Updates" context-menu item and NOTHING
   * else — it is never rendered as a badge, and an imported thread is not
   * meant to look different from any other. (`sessionRef` cannot gate that
   * item: every thread that has run a turn has one.)
   */
  importSource?: string;
  /**
   * FK into thread_groups. Set means the thread renders inside that named
   * sidebar group instead of at the project's top level. A grouped thread
   * pins inside its group; entering or leaving a group clears the pin.
   */
  groupId?: string;
}

/**
 * A named, collapsible sidebar row gathering threads of ONE project.
 * Mirrors store.ThreadGroup. It is not a thread: no session, no status of
 * its own, and everything it displays (status dot, activity, sort position)
 * bubbles from its members. Not pinnable: groups form their own sidebar
 * section above the pin blocks, and their members pin like any thread.
 */
export interface ThreadGroup {
  id: string;
  projectId: string;
  name: string;
  createdAt: number;
  updatedAt: number;
}

/**
 * Item.kind discriminates how the timeline renders a persisted row.
 * Values mirror the CHECK enum on items.kind in the Go store (v1
 * baseline in internal/store/schema_v1.go, last extended by migration
 * v11 `compaction_reasoning_item_kind`).
 *
 * - `terminal_interaction` is the Codex-only background-terminal wait or
 *   interaction marker persisted from typed `write_stdin` notifications.
 * - `notification` is a provider notification row that must not mutate
 *   tool/task lifecycle state. `meta.kind` discriminates renderers:
 *   `session_died`, and `abandoned_blocks`, the record that Claude
 *   discarded the streamed rows named in `meta.item_ids` after a stalled
 *   response (`utils/discardedItems.ts` derives their muted marking).
 * - `command_result` is the output of a slash command the provider CLI ran
 *   itself (`/usage`, `/context`, a skill). Role `system`, written completed
 *   in one shot, never streams, and never model output — it must not render
 *   as an assistant bubble. See `internal/triage/command_result.go`.
 * - `session` is the row a session switch writes in its boundary turn
 *   (v194); its meta names the session ended and the one started, and it
 *   renders as `SessionDivider`. See `docs/specs/thread-sessions.md`.
 */
export type ItemKind =
  | "user_text"
  | "assistant_text"
  | "thinking"
  | "compaction_reasoning"
  | "tool_call"
  | "tool_completion"
  | "error"
  | "compaction"
  | "terminal_interaction"
  | "notification"
  | "api_retry"
  | "api_error"
  | "command_result"
  | "session";

/**
 * One validated file-path reference for the chat surface's auto
 * linkifier. Produced by `internal/pathlinks` Go-side and shipped on
 * `Item.meta` (key: `pathRefs`). The frontend trusts each entry as a
 * confirmed file path and emits a marked `link` token with an
 * `agent-overflow:open?path=…` href during the initial markdown parse
 * (`utils/pathLinkExtension.ts`). A document-level click delegate
 * forwards the click to `OpenInEditor`. An `@` preceding the
 * occurrence is widened into the wrapped span at tokenizer time; the
 * `path` here always carries the real file path without any `@`
 * prefix.
 */
export interface PathRef {
  path: string;
  line?: number;
  col?: number;
}

export interface Item {
  /** Launch context carried by a completion; never a positional timeline row. */
  completionLaunch?: Item;
  /**
   * Id of the abandonment record naming this row as one Claude discarded
   * after a stalled response. Attached by the server when it serves the
   * row, so the mark holds whether or not the record is in the loaded
   * window; a live row carries it from the wire refresh that follows the
   * record, and until then the window derives it from the record itself
   * (utils/discardedItems.ts).
   */
  discardedBy?: string;
  id: string;
  threadId: string;
  turnIndex: number;
  itemIndex: number;
  kind: ItemKind | string;
  role: string;
  status:
    | "streaming"
    | "running"
    | "completed"
    | "errored"
    | "declined"
    | "killed"
    | "parked";
  summary: string;
  payloadId?: string;
  payloadKind?: string;
  payloadMeta?: string;
  /**
   * Version-stamped highlight span blob (JSON, Go: PersistedPatchSpans)
   * for the inline-diff preview patches in `payloadMeta`. Ingested at
   * row mount via `stores/persistedSpans.ts` so cold-mounted diff cards
   * paint highlighted without an RPC; absent/empty means "not computed"
   * and the RPC path covers.
   */
  payloadPreviewSpans?: string;
  inputPayloadId?: string;
  parentId?: string;
  isBackground?: boolean;
  completionOf?: string;
  toolName?: string;
  decision?: "" | "approved" | "declined" | "amended" | "lost";
  /**
   * JSON-shaped metadata blob. Existing top-level keys include
   * `task_id` (used for background-task pairing, indexed by
   * `idx_items_meta_task_id`) and `pathRefs` (`PathRef[]`, written by the
   * pathlinks settle hook on assistant_text rows). Always parse
   * defensively — pre-pathlinks items predate the `pathRefs` key.
   */
  meta?: string;
  /**
   * The row's place in a posts turn (`items.posts`): 0 or absent for an
   * ordinary row, 1 for a top-level row of a posts turn, 2 for a post
   * (`utils/postsRows.ts`).
   */
  posts?: number;
  createdAt: number;
  updatedAt: number;
  /**
   * Where a streaming `assistant_text`, `thinking` or
   * `compaction_reasoning` row's text ends, in UTF-8 bytes of the whole
   * streamed text: the offset its next delta starts at. `summary` ends
   * there, so a tail-trimmed summary starts at `streamEnd` minus its own
   * byte length. Absent on every other row, on a settled row, and from a
   * backend that does not position deltas. The pane places deltas and
   * reconciles reads of the row by it (`threadRevealRouting.ts`).
   */
  streamEnd?: number;
  /**
   * The owning thread's `history_rev` at the moment this row's read
   * result last changed (docs/architecture/thread-replica-sync.md §3.1).
   * Two reads of the same `(id, rev)` are byte-identical except for
   * `payloadPreviewSpans`, a derived highlight cache the client
   * version-checks (`utils/payloadVersion.ts`) rather than trusting the
   * row stamp for. That is what lets a pane describe the window it holds
   * by its `(id, rev)` pairs instead of shipping the rows back
   * (`stores/threadWindowDigest.ts`).
   *
   * Stamped only by the store's item triggers. Imported history rows
   * read as -1; a window containing one is refused by the server rather
   * than verified. A row the client mutated locally (a streaming delta,
   * a mid-stream `meta` action) keeps the rev of its last stamped write, which
   * understates and costs one page fetch — never a false `fresh`.
   */
  rev: number;
}

// DiffMeta and ToolInlineDiffMeta look similar but map to different
// backend wire shapes — keep them separate. DiffMeta is single-file
// (e.g. per-turn EventDiff upgrade path) and carries the patch text
// inline in `preview`. ToolInlineDiffMeta is multi-file (Codex
// apply_patch with N files; Claude Edit/Write/MultiEdit produce a
// single-entry list through the same shape) and the patch text lives
// in the lazy-loaded payload — only metadata is here. ToolCallCard
// normalizes both into a per-file render via DiffFileBlock; don't
// merge the types.
export interface DiffMeta {
  filePath: string;
  changeKind: "added" | "modified" | "deleted" | "renamed";
  insertions: number;
  deletions: number;
  preview: string;
}

export interface CommandOutputMeta {
  command: string;
  exitCode?: number;
  lineCount: number;
  preview?: string;
  errorMessage?: string;
  outputFileState?: string;
  /**
   * Loopback URL this command announced (vite/next/rails-style startup
   * banner), detected in triage and normalized for the browser. While the
   * row streams this reflects the latest flush window only; CommandOutput
   * keeps the first detection for the row's visible lifetime.
   */
  devServerUrl?: string;
}

export interface ToolInlineDiffFile {
  path: string;
  previousPath?: string;
  kind?: DiffMeta["changeKind"];
  insertions?: number;
  deletions?: number;
  previewPatch?: string;
  previewLineCount?: number;
  previewTruncated?: boolean;
  /**
   * The wire projection removed this file's `previewPatch` — either the
   * client did not ask for inline previews, or the row was over the
   * preview byte budget (internal/itemwire).
   *
   * A render-time signal, not a content state: the stored payload is
   * complete, the file's chrome (path, counts, kind) is untouched, and
   * expanding the file fetches the patch through
   * `GetThreadItemProjectionSource`. Distinct from `previewTruncated`,
   * which means the STORED patch is a prefix of a larger diff.
   *
   * Never true and `previewPatch` set at the same time: the projection
   * drops the field and sets the marker together, so a row cannot be
   * elided without saying so or say so without being elided.
   */
  previewElided?: boolean;
}

export interface ToolInlineDiffMeta {
  availability: "summary_only" | "exact_patch";
  files: ToolInlineDiffFile[];
  totalFiles?: number;
  omittedFiles?: number;
  filesTruncated?: boolean;
  insertions?: number;
  deletions?: number;
}

export interface ToolResultMeta {
  itemType: string;
  title: string;
  detail?: string;
  preview?: string;
  inlineDiff?: ToolInlineDiffMeta;
}

export interface ProposedPlanMeta {
  title: string;
  lineCount: number;
  charCount: number;
  preview: string;
  signature?: string;
  previewTruncated?: boolean;
}

export interface ProposedPlanItemMeta {
  planImplementedAt?: number;
  planImplementedByThreadId?: string;
  planImplementedByItemId?: string;
  planCommentCounts?: {
    draft?: number;
    sent?: number;
    resolved?: number;
  };
}

export interface SourceProposedPlan {
  threadId?: string;
  itemId: string;
  payloadId?: string;
  title?: string;
}

export type DiffReviewScope = "workspace" | "branch" | "pr" | "edits";

export interface SourceDiffReview {
  threadId?: string;
  scope: DiffReviewScope;
  sourceKey: string;
  pr?: DiffReviewPRContext;
}

export interface DiffReviewPRContext {
  number: number;
  url: string;
  comments: DiffReviewPRContextEntry[];
}

export interface DiffReviewPRContextEntry {
  commentId: string;
  hunkExcerpt: string;
  /** A held reply's thread as the pane showed it, quoted to the agent. */
  thread?: DiffReviewThreadContext;
}

export interface DiffReviewThreadContext {
  path?: string;
  line?: number;
  startLine?: number;
  comments: { author: string; body: string }[];
}

/** Where a line comment sits; a held reply (`reply`) has no line. */
export type DiffReviewLineSide = "file" | "old" | "new" | "context";

export interface DiffReviewComment {
  id: string;
  threadId: string;
  scope: DiffReviewScope;
  sourceKey: string;
  commitSha?: string;
  filePath: string;
  status: "draft" | "sent" | "resolved";
  oldLine?: number;
  newLine?: number;
  side: DiffReviewLineSide | "reply";
  /** A range's first line, as oldLine/newLine give its last; 0 or absent
   * for one line. */
  startOldLine?: number;
  startNewLine?: number;
  /** A held reply (side `reply`, pr scope): the forge thread it answers
   * and that thread's first comment's database id. */
  replyThreadId?: string;
  replyRootId?: number;
  selectedText: string;
  body: string;
  sentAt?: number;
  sentTurnId?: string;
  createdAt: number;
  updatedAt: number;
}

export interface DiffReviewCommentInput {
  scope: DiffReviewScope;
  sourceKey: string;
  commitSha?: string;
  filePath: string;
  oldLine?: number;
  newLine?: number;
  side: DiffReviewComment["side"];
  startOldLine?: number;
  startNewLine?: number;
  replyThreadId?: string;
  replyRootId?: number;
  selectedText: string;
  body: string;
}

export interface DiffReviewCommentUpdate {
  body: string;
}

export interface PRDetail {
  number: number;
  title: string;
  body: string;
  authorLogin: string;
  authorName?: string;
  state: string;
  draft: boolean;
  headRefName: string;
  baseRefName: string;
  /** The base branch's tip the forge compares against; empty while GitLab
   *  prepares the merge request's diff. */
  baseRefSHA: string;
  headSHA: string;
  url: string;
  additions: number;
  deletions: number;
  changedFiles: number;
  viewerIsAuthor: boolean;
  reviewDecision: string;
  latestReviews: ReviewVerdict[];
  checks: CheckSummary;
  mergeability: string;
  /** Can it merge, and what stands in the way (git.MergeReadiness). */
  readiness: MergeReadiness;
  /** What the project allows and what the viewer may do (git.MergeOptions). */
  merge: MergeOptions;
  mergedAt?: string;
  mergedBy?: string;
  closedAt?: string;
  /** The Details section and the management controls (git.PRManage);
   *  absent from an older backend, which offers none of them. */
  manage?: PRManage;
  /** A sentence for each optional part the forge would not answer (team
   *  reviewers, check runs, workflow runs). */
  unavailable?: string[];
}

/** Mirrors git.PRManage. */
export interface PRManage {
  reviewers: PRReviewer[];
  assignees: PRPerson[];
  labels: PRLabel[];
  can: PRManageCan;
  /** One sentence when the management read failed: every flag is false
   *  and the lists are empty. */
  unavailable?: string;
}

/** Mirrors git.PRManageCan: one flag per control, from the forge's answer. */
export interface PRManageCan {
  editTitle: boolean;
  editDescription: boolean;
  reviewers: boolean;
  assignees: boolean;
  labels: boolean;
  close: boolean;
  reopen: boolean;
  convertToDraft: boolean;
  markReady: boolean;
  rerequest: boolean;
  dismiss: boolean;
  bypass: boolean;
  reviewerTeams: boolean;
}

/** A user, or on GitHub a team (`login` "org/slug"); `id` is GitLab's user id. */
export interface PRPerson {
  login: string;
  name?: string;
  id?: string;
  team?: boolean;
}

/** APPROVED, CHANGES_REQUESTED, COMMENTED or PENDING. */
export interface PRReviewer extends PRPerson {
  state: string;
  /** GitHub: the review is on an older commit than the head. */
  stale?: boolean;
}

/** GitHub addresses a label by `id`, GitLab by `name`. `color` is "#rrggbb". */
export interface PRLabel {
  id?: string;
  name: string;
  color?: string;
}

export interface PRPeopleChange {
  add: PRPerson[];
  remove: PRPerson[];
}

export interface PRLabelChange {
  add: PRLabel[];
  remove: PRLabel[];
}

/** A merge commit's title and body (git.MergeMessage). */
export interface MergeMessage {
  title: string;
  body: string;
}

/** A GitHub review that requested changes and blocks the merge. */
export interface ChangeRequest {
  reviewId: string;
  authorLogin: string;
  authorName?: string;
}

/** The merge's state and its conditions; mirrors git.MergeReadiness. */
export interface MergeReadiness {
  /** ready, blocked, checking, draft, merged or closed. */
  state: string;
  /** What stands in the way, in the forge's order. */
  blockers: MergeBlocker[];
  /** Conditions already met, so a ready PR's section is never empty. */
  settled: MergeBlocker[];
}

export type MergeBlockerKind =
  | 'approvals' | 'checks' | 'threads' | 'conflicts' | 'rebase' | 'draft' | 'rules' | 'changes_requested' | 'other';

export interface MergeBlocker {
  kind: MergeBlockerKind | string;
  text: string;
  detail?: string;
  url?: string;
  /** changes_requested, GitHub: the reviews DismissPRReview can dismiss. */
  changeRequests?: ChangeRequest[];
  /** changes_requested, GitLab: BypassPRRequestedChanges is offered. */
  bypassable?: boolean;
  /** A settled changes_requested row: the requested changes were bypassed. */
  bypassed?: boolean;
}

/** Mirrors git.MergeOptions: methods the project allows (default first). */
export interface MergeOptions {
  /** merge, squash, rebase; the project default first. */
  methods: string[];
  deleteBranchOffered: boolean;
  deleteBranchDefault: boolean;
  autoMergeAvailable: boolean;
  autoMerge?: AutoMergeRequest | null;
  viewerCanMerge: boolean;
  viewerCanApprove: boolean;
  viewerApproved: boolean;
  cannotApproveReason?: string;
  cannotMergeReason?: string;
  /** What the forge lets the viewer do beside merging, each with why not
   * where its control would show. Go always sends the flags; absent reads
   * as not allowed. */
  viewerCanUpdateBranch?: boolean;
  cannotUpdateBranchReason?: string;
  viewerCanUnapprove?: boolean;
  cannotUnapproveReason?: string;
  viewerCanMarkReady?: boolean;
  cannotMarkReadyReason?: string;
  /** The merge queue the target branch merges through (a GitLab merge train or a GitHub merge queue). */
  queue?: MergeQueue | null;
}

/** Mirrors git.MergeQueue: a target branch's merge queue as this PR sees it. */
export interface MergeQueue {
  /** Every merge goes through it: Merge now adds the PR, auto-merge adds it once ready. */
  required: boolean;
  /** In the queue now; an armed auto-merge that is not queued waits to join. */
  queued: boolean;
  /** 1-based place and the queue's length; absent when unknown. */
  position?: number;
  size?: number;
  /** The viewer may take it out (CancelPRAutoMerge). */
  canRemove: boolean;
}

export interface AutoMergeRequest {
  method: string;
  byLogin: string;
  byName?: string;
  at: string;
  waitsFor: string;
  canCancel: boolean;
}

/** One forge activity row in the Conversation feed (git.ReviewEvent). */
export interface ReviewEvent {
  id: string;
  /** approved, unapproved, review_dismissed, merged, closed, reopened,
   *  marked_draft, marked_ready, auto_merge_set, auto_merge_canceled,
   *  force_pushed, rebased, review_requested, base_changed. */
  kind: string;
  actorLogin: string;
  actorName?: string;
  /** RFC 3339. */
  at: string;
  text?: string;
  /** A SHA or branch the event names. */
  ref?: string;
}

export interface MergeOutcome {
  merged: boolean;
  autoMerge: boolean;
  sha?: string;
}

export interface ReviewVerdict {
  authorLogin: string;
  authorName?: string;
  state: string;
  submittedAt: string;
  body: string;
  commitSHA: string;
}

export interface CheckSummary {
  total: number;
  success: number;
  pending: number;
  failure: number;
  skipped: number;
  canceled: number;
  checks: CheckStatus[];
}

export interface CheckStatus {
  kind: string;
  name: string;
  workflow?: string;
  status: string;
  conclusion?: string;
  detailsURL?: string;
  startedAt?: string;
  completedAt?: string;
}

// Normalized CI shapes mirroring internal/git/ci.go. "Stage" is the
// GitLab pipeline stage or the GitHub workflow name.
export interface CIPipeline {
  /** The forge's pipeline or workflow run id; empty for a GitHub PR's
   * head checks, which span runs. */
  id?: string;
  status: string;
  url?: string;
  ref?: string;
  sha?: string;
  stages: CIStage[];
  /** Absent on a read from before the actions existed. */
  actions?: CIPipelineActions;
  /** Why some actions are not offered: a read behind their flags failed
   * and the flags it would have set are absent. Absent when every flag
   * was read. */
  actionsUnavailable?: string;
}

/** Whether one CI action applies and whether the viewer may take it:
 * absent or '' does not apply, 'allowed' may, 'denied' applies but this
 * login may not (internal/git CIAction). */
export type CIActionFlag = '' | 'allowed' | 'denied';

export interface CIPipelineActions {
  retryFailed?: CIActionFlag;
  cancel?: CIActionFlag;
  /** GitHub: a completed run of the pipeline keeps artifacts. */
  artifacts?: CIActionFlag;
}

export interface CIJobActions {
  retry?: CIActionFlag;
  /** GitLab only. */
  cancel?: CIActionFlag;
  /** GitLab only: a manual job. */
  play?: CIActionFlag;
  /** GitLab only: the job holds an artifacts archive. */
  artifacts?: CIActionFlag;
}

export interface CIStage {
  name: string;
  status: string;
  jobs: CIJob[];
}

export interface CIJob {
  id?: string;
  name: string;
  status: string;
  durationSeconds?: number;
  url?: string;
  allowFailure?: boolean;
  logsAvailable: boolean;
  steps?: CIStep[];
  /** A GitHub Actions job's workflow run id. */
  runId?: string;
  actions?: CIJobActions;
}

export interface CIStep {
  /** GitHub's step number; numbers have gaps. */
  number: number;
  name: string;
  status: string;
  /** RFC 3339, to the second; absent until the step starts or ends. */
  startedAt?: string;
  completedAt?: string;
}

/** One row of a CI job log, as internal/cilog Section: a GitHub step, a
 * GitLab top-level section, a run of GitLab lines outside every section,
 * or the whole log when nothing splits it. Lines [start, end) of the log
 * are its text; a step the log has not reached has none. */
export interface CILogSection {
  /** Stable for the job while its log grows. */
  key: string;
  name: string;
  /** A CI status, or `done` for a closed GitLab section and `output` for
   * lines outside every section. */
  status: string;
  durationSeconds?: number;
  start: number;
  end: number;
  lines: number;
  /** The size of the row's lines with their newlines. */
  bytes: number;
}

/** A window of a cached CI log, as internal/cilog Lines. */
export interface CILogLines {
  from: number;
  lines: string[];
  /** Lines (by number) shown clipped: longer than the read's line bound. */
  clipped?: number[] | null;
  /** The size and version of the log the window was read from. */
  totalLines: number;
  version: number;
}

/** A find over a cached CI log, as internal/cilog Search: the lines
 * holding matches, in line order, with how many each holds. */
export interface CILogSearch {
  version: number;
  totalLines: number;
  hits: { line: number; count: number }[];
  matches: number;
  capped: boolean;
}

/** One PR discussion: a file-anchored review thread (path set) or a
 * PR-level conversation thread (path empty). */
export interface ReviewThread {
  id: string;
  path: string;
  line?: number | null;
  startLine?: number | null;
  /** Set when the forge reports the line the thread was written against
   * (GitHub outdated threads). */
  originalLine?: number | null;
  originalStartLine?: number | null;
  side: string;
  /** The half startLine is on ("left" or "right"); differs from side when a
   * range starts on a removed line and ends on an unchanged or added one. */
  startSide?: string;
  /** False for flat conversation comments with no resolve state. */
  isResolvable: boolean;
  isResolved: boolean;
  isOutdated: boolean;
  comments: ReviewComment[];
  /** Why the viewer may not resolve (or reopen) this thread, or reply to
   * it; absent when they may or the forge does not say. */
  cannotResolveReason?: string;
  cannotReplyReason?: string;
}

export interface ReviewComment {
  /** What an edit or a delete names (CommentTarget.commentId). */
  id: string;
  authorLogin: string;
  authorName?: string;
  body: string;
  createdAt: string;
  /** When the forge says the body was last edited; GitHub only. */
  editedAt?: string;
  databaseID: number;
  replyTo?: { id: string; databaseID: number };
  /** The forge's answer for the signed-in viewer. */
  viewerCanEdit: boolean;
  viewerCanDelete: boolean;
  /** The forge's link to the comment (GitLab: the MR's URL with `#note_<id>`). */
  url?: string;
  /** The body's suggestion blocks, in body order. */
  suggestions?: CommentSuggestion[];
  /** One entry per reaction present, by GitLab award name. */
  reactions?: CommentReaction[];
  /** Why the forge does not let the viewer react here (GitHub's
   * viewerCanReact), absent when it does or does not say. */
  cannotReactReason?: string;
}

/** One suggestion block of a comment (gitops.CommentSuggestion). `from`
 * is the replaced text when `fromKnown` (GitLab); GitHub sends none and
 * the pane reads it from the diff it holds. `startLine`/`endLine` are the
 * new-side lines it replaces, absent when the anchor names none. */
export interface CommentSuggestion {
  index: number;
  id?: string;
  startLine?: number;
  endLine?: number;
  from?: string[];
  fromKnown?: boolean;
  to: string[];
  appliable: boolean;
  applied?: boolean;
  /** The block's place in the comment's body: 0-based lines of the body
   * split on "\n", its opening fence through its closing one. Meaningful
   * only when `bodyPlaced` (GitLab places none when its suggestions do
   * not match the body's fences one to one). */
  bodyStartLine: number;
  bodyEndLine: number;
  bodyPlaced: boolean;
  /** The block's identity as loaded (64 hex); Apply passes it as read. */
  digest: string;
}

/** One reaction on a comment (gitops.CommentReaction): its GitLab award
 * name, how many, whether the viewer reacted, and who (GitLab only). */
export interface CommentReaction {
  name: string;
  count: number;
  viewerReacted: boolean;
  users?: string[];
}

export interface SubmitPRReviewResult {
  postedReview: boolean;
  postedFileComments: number;
  /** Held replies GitHub posted after the review. */
  postedReplies?: number;
  partialFailurePath?: string;
  /** The thread of a held reply that failed after the review posted. */
  partialFailureThreadId?: string;
  partialFailure?: string;
  partialFailureKind?: string;
  /** Drafts marked sent, and the ones posted with text edited since, which stay drafts. */
  sentDraftIds?: string[];
  editedDraftIds?: string[];
  /** A draft submit's own fact that the forge took a review from it. */
  posted?: boolean;
  /** A draft submit the forge did not confirm: it may be on the PR, and
   * its drafts stay drafts. */
  unconfirmed?: boolean;
}

/** What a submit attempt did (GetPRReviewSubmitOutcome). */
export interface PRReviewSubmitOutcome {
  /** unknown: this process never received the attempt; forgotten: it may
   * have, and no longer keeps the outcome. */
  state: 'posted' | 'unconfirmed' | 'failed' | 'unknown' | 'forgotten';
  result?: SubmitPRReviewResult;
  code?: string;
  message?: string;
}

export interface ProposedPlanComment {
  id: string;
  threadId: string;
  planItemId: string;
  status: "draft" | "sent" | "resolved";
  startLine: number;
  endLine: number;
  selectedText: string;
  body: string;
  sentAt?: number;
  sentTurnId?: string;
  createdAt: number;
  updatedAt: number;
}

/**
 * Project mirrors internal/store.Project: a user-defined grouping of threads
 * rooted at a directory.
 */
export interface Project {
  id: string;
  path: string;
  name: string;
  color?: string;
  /**
   * Derived repository identity, computed by the backend that owns the
   * checkout (remote-access §10, wave 7d): the `origin` remote as git
   * reports it, and the smallest root commit of HEAD. Both absent for a
   * directory that is not a repository. The client merges projects across
   * backends by `utils/repoKey.ts`, never by path.
   */
  repositoryID?: string;
  /**
   * Why the last identity read of this checkout failed, absent once it
   * succeeds. The previous identity is kept meanwhile.
   */
  identityError?: string;
  sortPosition: number;
  createdAt: number;
  updatedAt: number;
  archived: boolean;
}

/**
 * ProjectWithCounts is the sidebar-lightweight view: the project row plus
 * its thread count and the timestamp of the most recently touched thread.
 * Mirrors internal/store.ProjectWithCounts.
 */
export interface ProjectWithCounts {
  project: Project;
  threadCount: number;
  lastActive?: number;
}

/**
 * DirectoryEntry is one row inside a DirectoryListing. Mirrors the Go
 * dirbrowse.Entry struct in internal/dirbrowse.
 */
export interface DirectoryEntry {
  name: string;
  isDir: boolean;
  hidden: boolean;
  isRepo: boolean;
}

/**
 * DirectoryListing is the structured result of BrowseDirectory. `parent`
 * is "" at filesystem roots; `separator` is "/" on Unix, "\\" on Windows.
 * `exists` is false when the requested path is missing or points at a
 * file rather than a directory — the server treats those as empty-
 * listing UI states rather than errors, so the frontend can drive
 * typeahead (prefix-filter the parent) without flooding the server log
 * with ERR lines on every keystroke.
 */
export interface DirectoryListing {
  path: string;
  parent: string;
  separator: string;
  entries: DirectoryEntry[];
  truncated: boolean;
  exists: boolean;
}

/** A thread's live status, as the sidebar pill and pane header read it. */
export type ThreadLiveStatus =
  | 'idle'
  | 'running'
  | 'awaiting-input'
  | 'pending-approval'
  // 'plan-ready' and 'setup-failed' are never pushed as live statuses: both
  // are resolved from durable thread-row columns
  // (hasActionableProposedPlan, worktreeSetupState) by
  // resolveEffectiveThreadStatus. The plan flag used to have a live mirror
  // here fed by proposed_plan item upserts; it was removed when
  // `provider:item_event` was narrowed to watched threads, since a sidebar
  // pill exists precisely for the threads with no pane. The backend now
  // broadcasts the row on `thread:updated` whenever a proposed-plan write
  // moves the column.
  | 'plan-ready'
  | 'error'
  | 'setup-failed'
  | 'interrupted';

/** A followed job's log as the wire's PRCILogState carries it: the index
 * of the version the backend's cache holds, never its text. */
export interface PRCILogWireState extends ForgeFailureWire {
  /** The version the lines belong to; 0 while the cache holds none. */
  version: number;
  totalLines: number;
  totalBytes: number;
  /** How many leading lines of version - 1 this version keeps. */
  stableLines: number;
  /** The job's rows; a GitHub job's steps are listed before its log. */
  sections: CILogSection[] | null;
  /** False while the forge cannot serve the log: it has not published
   * it yet (GitHub until the job's log blob exists, running or
   * completed). A version held from before stays readable. */
  available: boolean;
  /** A cut download resumes on the backend's next poll. */
  downloading: boolean;
  error: string;
  seq: number;
}
