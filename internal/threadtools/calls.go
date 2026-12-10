package threadtools

// The write half of the App contract. Every call below has already been
// validated by this package: ids are resolved, strings are trimmed and
// non-empty, enums are canonical and bounds are inside their limits. An
// implementation still rechecks what only it can know (a provider this
// computer does not offer, a thread that vanished between resolution and
// the call) and returns a public error for it.

// SpawnCall creates a visible thread and runs the prompt there.
type SpawnCall struct {
	Prompt string `json:"prompt"`
	Title  string `json:"title,omitempty"`
	// ComputerID is empty for the caller's own computer.
	ComputerID string `json:"computer_id,omitempty"`
	ProjectID  string `json:"project_id,omitempty"`
	// WorkspacePath selects a checkout of that project. Empty inherits
	// the caller's workspace locally and is refused with ProjectID on
	// another computer unless WorktreeBranch is set.
	WorkspacePath string `json:"workspace_path,omitempty"`
	// WorktreeBranch is the branch of a fresh worktree cut through the
	// same draft-worktree path the sidebar uses, or a tag (bare when no
	// branch has the name, or refs/tags/<name>) checked out detached;
	// refs/heads/<name> names a branch only.
	// Empty means no worktree.
	WorktreeBranch string `json:"worktree_branch,omitempty"`
	// WorktreeBase names the branch, else the tag, the worktree's new
	// branch starts from; a tag is cut locally. Empty means
	// the project's current branch. WorktreeBaseLocal cuts from the local
	// head of that branch with no fetch; otherwise the cut fetches origin
	// and starts from origin's head of it, falling back to the local head
	// when origin cannot be reached. Both are only set with WorktreeBranch.
	WorktreeBase      string `json:"worktree_base,omitempty"`
	WorktreeBaseLocal bool   `json:"worktree_base_local,omitempty"`
	// Group is a sidebar group NAME inside the new thread's own project,
	// created there when it does not exist. Empty leaves the thread
	// ungrouped.
	Group string `json:"group,omitempty"`
	// Placement is owned, grouped or standalone: whether the new thread has
	// a sidebar row, and where. Empty when the
	// call omitted it: the destination resolves it (ResolveSpawnPlacement)
	// and reads the omission to decide what a fork does with its source's
	// group.
	Placement string `json:"placement,omitempty"`
	// FromThread forks that thread's history at its tail first. The fork
	// runs on the source thread's computer, in its project and workspace.
	FromThread         string `json:"from_thread,omitempty"`
	FromThreadComputer string `json:"from_thread_computer,omitempty"`
	// The five inherited settings. Empty means inherit the caller's.
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	Effort      string `json:"effort,omitempty"`
	Mode        string `json:"mode,omitempty"`
	RuntimeMode string `json:"runtime_mode,omitempty"`
	// WaitSeconds is how long the call waits, not how long the work may
	// run. Notify delivers the answer as a message when the wait did not.
	WaitSeconds int  `json:"wait_seconds"`
	Notify      bool `json:"notify"`
	// Profile is the agent profile the call named, already applied to the
	// settings above by the tools layer; carried for the record.
	Profile string `json:"profile,omitempty"`
	// Instructions are appended to the new thread's system prompt for its
	// whole life: the profile's, then the call's own. A fork's are its
	// source's followed by these.
	Instructions string `json:"instructions,omitempty"`
	// Level is the sub-thread level the new thread will have, set by the
	// caller's computer on a spawn it forwards to another, which stores it
	// with the thread and applies its own limit to it. Zero on a local
	// spawn, whose level its spawn link answers.
	Level int `json:"level,omitempty"`
	// HomeFiles are paths relative to the calling standing agent's home
	// whose files are prepended to Prompt. They are read and folded into
	// Prompt on the caller's computer, so a forwarded call never carries
	// them.
	HomeFiles []string `json:"home_files,omitempty"`
}

// SendCall continues an existing thread as if the user had typed it.
type SendCall struct {
	ThreadID    string `json:"thread_id"`
	ComputerID  string `json:"computer_id,omitempty"`
	Message     string `json:"message"`
	WaitSeconds int    `json:"wait_seconds"`
	Notify      bool   `json:"notify"`
	// HomeFiles is SpawnCall.HomeFiles for Message.
	HomeFiles []string `json:"home_files,omitempty"`
}

// AskCall forks the target into a hidden read-only scratch thread.
type AskCall struct {
	ThreadID    string `json:"thread_id"`
	ComputerID  string `json:"computer_id,omitempty"`
	Question    string `json:"question"`
	WaitSeconds int    `json:"wait_seconds"`
	Notify      bool   `json:"notify"`
	// Level is the sub-thread level of the copy that answers, one below
	// the asker's, set by the asker's computer on an ask it forwards to
	// another, which stores it with the copy. Zero on a local ask, whose
	// level the ask itself answers (SpawnCall.Level).
	Level int `json:"level,omitempty"`
}

// ReplyCall settles one request the caller's thread was asked.
type ReplyCall struct {
	Token string `json:"token"`
	Text  string `json:"text"`
	// Decision and Answers answer a worker's prompt: allow or deny for an
	// approval, one answer per question for a question with several parts.
	// Both are empty for an ordinary request.
	Decision string   `json:"decision,omitempty"`
	Answers  []string `json:"answers,omitempty"`
}

// Reply decisions on a worker's approval.
const (
	DecisionAllow = "allow"
	DecisionDeny  = "deny"
)

// StatusCall re-attaches to requests or watches threads.
type StatusCall struct {
	Tokens []string `json:"tokens,omitempty"`
	// ThreadIDs are threads on THIS computer. A reference that resolved to
	// another computer is watched by forwarding the call there, not by
	// naming it here.
	ThreadIDs   []string `json:"thread_ids,omitempty"`
	WaitSeconds int      `json:"wait_seconds"`
	// AfterRevision makes a wait skip what the caller has already seen.
	AfterRevision int64 `json:"after_revision,omitempty"`
	// ToFile writes the answer of the one token to a file when the call
	// ends on a settlement newer than AfterRevision; otherwise the call
	// reports as it would without it.
	ToFile bool `json:"to_file,omitempty"`
}

// ListCall lists the caller's own requests.
type ListCall struct {
	// Offset continues a listing. It comes from this package's cursor.
	Offset int `json:"offset,omitempty"`
	Limit  int `json:"limit,omitempty"`
}

// CancelCall cancels one request or interrupts one thread.
type CancelCall struct {
	Token      string `json:"token,omitempty"`
	ThreadID   string `json:"thread_id,omitempty"`
	ComputerID string `json:"computer_id,omitempty"`
}

// RemindCall arms a clock-settled request.
type RemindCall struct {
	// DueAtUnixMs is the absolute due time. This package resolves
	// after_seconds against the clock before calling.
	DueAtUnixMs int64  `json:"due_at"`
	Note        string `json:"note"`
}

// UpdateCall is one organize patch for threads on one computer.
type UpdateCall struct {
	ThreadIDs []string `json:"thread_ids"`
	// Each field is set only when the tool call carried it.
	Title    *string `json:"title,omitempty"`
	Archived *bool   `json:"archived,omitempty"`
	Pin      *string `json:"pin,omitempty"`
	// Group is a group name in the thread's own project, created when it
	// does not exist. A set pointer to an empty string ungroups.
	Group *string `json:"group,omitempty"`
	// Placement is owned, grouped or standalone. Grouped needs Group,
	// unless the thread is in a group already.
	Placement *string `json:"placement,omitempty"`
}

// Patched reports whether the patch changes anything.
func (c UpdateCall) Patched() bool {
	return c.Title != nil || c.Archived != nil || c.Pin != nil || c.Group != nil || c.Placement != nil
}

// GroupCall renames or deletes one group.
type GroupCall struct {
	GroupID   string `json:"group_id,omitempty"`
	Group     string `json:"group,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
	// Exactly one of the two is set.
	Rename string `json:"rename,omitempty"`
	Delete bool   `json:"delete,omitempty"`
}

// Request states, the source row's lifecycle.
const (
	RequestUnconfirmed = "unconfirmed"
	RequestAccepted    = "accepted"
	RequestRunning     = "running"
	RequestBlocked     = "blocked"
	RequestReplied     = "replied"
	RequestFinished    = "finished"
	RequestErrored     = "errored"
	RequestCancelled   = "cancelled"
	RequestInterrupted = "interrupted"
	RequestExpired     = "expired"
	RequestRefused     = "refused"
)

// Answer kinds. A final fallback is never mistaken for the answer the
// caller asked for because the kind is always stated.
const (
	AnswerReply = "reply"
	AnswerFinal = "final"
	AnswerError = "error"
	AnswerNote  = "note"
)

// Call outcomes. A settled call carries the answer; anything else carries
// the token and the work continues.
const (
	OutcomeSettled      = "settled"
	OutcomeBackgrounded = "backgrounded"
	OutcomeBlocked      = "blocked"
	OutcomeUnconfirmed  = "unconfirmed"
)

// Cancel effects, as reported to the model. They are the vocabulary of
// CancelReport.Effect, shared with the App implementation that decides
// which one happened.
const (
	EffectNothing       = "nothing_to_stop"
	EffectQueuedRemoved = "queued_message_removed"
	EffectInterrupted   = "turn_interrupted"
	// EffectLeftRunning: the request's message had already reached the
	// thread in a turn the request did not start, so the cancel settled the
	// request and left that turn running.
	EffectLeftRunning = "turn_left_running"
	// EffectLeftUnread: the request's message was with the provider and no
	// turn had read it yet, so the cancel settled the request and stopped
	// nothing; the thread may still read the message.
	EffectLeftUnread      = "message_left_unread"
	EffectReminderDropped = "reminder_dropped"
	EffectWakeCancelled   = "loop_or_watch_cancelled"
	// EffectThreadStopped: a thread_cancel by thread id of a thread the
	// caller spawned brought it to rest: its session ended and its queue,
	// loops, watches, reminders and requests, the workflow runs that report
	// to it and the threads it spawned were stopped.
	EffectThreadStopped = "thread_stopped"
)

// RequestAck is what a spawn, send, ask or remind returns: the request's
// state as thread_status would report it, plus how the call itself ended.
type RequestAck struct {
	RequestState
	Outcome string `json:"outcome"`
	// Instructions are what a spawn appended to its thread's system prompt
	// as the thread stores them: a profile's, then the call's, after a
	// fork's source's. They are read from the request's own record, made
	// when the spawn named its thread, so the reply and the spawn's row say
	// the same whatever happens to the thread later.
	Instructions string `json:"instructions,omitempty"`
	// Notice is a sentence the reply's note opens with: what the request
	// came to that the caller did not ask for, such as a computer too old
	// to keep an owned spawn as the caller's worker.
	Notice string `json:"-"`
}

// ReplyAck is what thread_reply returns.
type ReplyAck struct {
	Token string `json:"token"`
	// Accepted is false when the reply repeated one already stored; the
	// state says which, and a retry with the same text is not an error.
	Accepted bool   `json:"accepted"`
	State    string `json:"state"`
	Revision int64  `json:"revision"`
	Late     bool   `json:"late,omitempty"`
	// Target names the thread the reply answered, so the responder can
	// see where it went: the computer is that thread's, its id as the
	// replying computer knows it, empty for one here.
	SourceThreadID   string `json:"source_thread_id,omitempty"`
	SourceComputer   string `json:"source_computer,omitempty"`
	SourceComputerID string `json:"source_computer_id,omitempty"`
	// Prompt is set when the token was a worker's question or approval and
	// the answer went to that worker's open prompt.
	Prompt bool `json:"prompt,omitempty"`
}

// StatusReport answers thread_status.
type StatusReport struct {
	Requests []RequestState `json:"requests,omitempty"`
	Threads  []ThreadState  `json:"threads,omitempty"`
	// WokeOn names the token or thread id that ended a wait, empty when
	// the wait ran out.
	WokeOn string `json:"woke_on,omitempty"`
	// TimedOut is true when the wait ended on its own clock.
	TimedOut bool `json:"timed_out,omitempty"`
	// File is set, and nothing else, when a ToFile call wrote the answer.
	File *ExportFile `json:"file,omitempty"`
}

// RequestState is one request's state in a status report.
type RequestState struct {
	Token      string `json:"token"`
	Kind       string `json:"kind"`
	ThreadID   string `json:"thread_id,omitempty"`
	ComputerID string `json:"computer_id,omitempty"`
	Computer   string `json:"computer,omitempty"`
	Title      string `json:"title,omitempty"`
	State      string `json:"state"`
	AnswerKind string `json:"answer_kind,omitempty"`
	Answer     string `json:"answer,omitempty"`
	Revision   int64  `json:"revision"`
	Notify     bool   `json:"notify"`
	// Delivered is inline, queued or draft once a wake has been handed
	// over, and empty while nothing has been delivered.
	Delivered string `json:"delivered,omitempty"`
	// ExpiresAt is when an uncollected answer is dropped on the computer
	// that holds it, in Unix milliseconds.
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// DueAt is set for a reminder that has not fired.
	DueAt int64 `json:"due_at,omitempty"`
	// WakeQueued is true when a wake for this answer is already in the
	// caller's message queue, so the reply can say it is also arriving.
	WakeQueued bool `json:"wake_queued,omitempty"`
	// WakeIssue is why the message carrying this answer could not be handed
	// to the caller thread, set while the retry runs and kept once it gives
	// up.
	WakeIssue string `json:"wake_issue,omitempty"`
	// WaitingOn is what the thread a spawn made, or a send to a thread
	// the caller spawned, still waits on after its turn ended: background
	// work, a loop, watch or reminder, threads it started, or messages
	// queued for it. The request settles once the thread is at rest.
	WaitingOn string `json:"waiting_on,omitempty"`
	// RestUnreported marks a `finished` answer from a paired computer whose
	// version settles a spawn, and a send to a thread the caller spawned,
	// when its turn ends: it cannot report whether the thread came to rest,
	// so what that thread started may still be running.
	RestUnreported bool `json:"rest_unreported,omitempty"`
	// LateReplyExpiredAt is when a `thread_reply` reached a `finished`
	// request on a paired computer after its answer, in Unix milliseconds,
	// for a reply that computer dropped before this one collected it.
	// Answer is still the first answer.
	LateReplyExpiredAt int64 `json:"late_reply_expired_at,omitempty"`
}

// ThreadState is one watched thread's live state.
type ThreadState struct {
	ThreadID   string `json:"thread_id"`
	ComputerID string `json:"computer_id,omitempty"`
	Computer   string `json:"computer,omitempty"`
	Title      string `json:"title,omitempty"`
	State      string `json:"state"`
	// Resting is true when the thread is at rest: no turn, nothing queued,
	// not blocked on a person, and nothing it started still running.
	Resting bool `json:"resting"`
	// WaitingOn is what a thread whose turn ended still waits on: background
	// work, a loop, watch or reminder, threads it started, or messages
	// queued for it.
	WaitingOn string `json:"waiting_on,omitempty"`
	// Error and ErrorCode say why the row's thread could not be read: it
	// was deleted or moved away, its computer refused the read, or a
	// computer did not answer its lookup (FailedRow).
	Error     string `json:"error,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
}

// FailedRow is a thread_status row for a thread that could not be read,
// with the reason err gives. It reads StateUnavailable.
func FailedRow(threadID string, err error) ThreadState {
	code, message := publicMessage(err)
	return ThreadState{ThreadID: threadID, State: StateUnavailable, Error: message, ErrorCode: code}
}

// RequestListing is what thread_status returns without tokens or ids.
type RequestListing struct {
	Requests []RequestState `json:"requests"`
	More     bool           `json:"-"`
}

// CancelReport is what thread_cancel returns.
type CancelReport struct {
	Token      string `json:"token,omitempty"`
	ThreadID   string `json:"thread_id,omitempty"`
	ComputerID string `json:"computer_id,omitempty"`
	Computer   string `json:"computer,omitempty"`
	State      string `json:"state"`
	// Effect is one of the Effect constants above.
	Effect string `json:"effect"`
	// RemoteRequest marks the cancel of a request another computer holds.
	// That computer reports a turn it left running and a message it left
	// unread as nothing_to_stop, because the peer call carries no finer
	// word, so that effect is noted for all it may stand for.
	RemoteRequest bool `json:"-"`
}

// UpdateReport is one computer's per-id result for thread_update.
type UpdateReport struct {
	Results []ThreadUpdateResult `json:"results"`
}

// ThreadUpdateResult is one thread's outcome. A refusal names the thread
// and the reason and leaves that thread untouched. An error on an updated
// thread is an archive whose cleanup did not finish
// (CodeCleanupFailed): the patch applied.
type ThreadUpdateResult struct {
	ThreadID   string `json:"thread_id"`
	ComputerID string `json:"computer_id,omitempty"`
	Computer   string `json:"computer,omitempty"`
	Title      string `json:"title,omitempty"`
	Updated    bool   `json:"updated"`
	Error      string `json:"error,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
	// WorkersNotArchived names each worker an archive of this thread could
	// not archive, at any depth. It stays open; archiving it, or this
	// thread again, retries it.
	WorkersNotArchived []WorkerNotArchived `json:"workers_not_archived,omitempty"`
}

// WorkerNotArchived is one worker an archive could not archive, and why.
type WorkerNotArchived struct {
	ThreadID  string `json:"thread_id"`
	Error     string `json:"error"`
	ErrorCode string `json:"error_code,omitempty"`
	// Computer names the computer of a worker on another computer.
	Computer string `json:"computer,omitempty"`
	// Pending is a worker on another computer that has not taken the
	// archive yet; it is sent again until it does.
	Pending bool `json:"pending,omitempty"`
}

// GroupReport is what thread_group returns.
type GroupReport struct {
	GroupID    string `json:"group_id,omitempty"`
	Group      string `json:"group"`
	ProjectID  string `json:"project_id,omitempty"`
	ComputerID string `json:"computer_id,omitempty"`
	Computer   string `json:"computer,omitempty"`
	// Action is renamed or deleted.
	Action string `json:"action"`
	// Ungrouped counts the threads a delete took out of the group.
	Ungrouped int `json:"ungrouped,omitempty"`
}
