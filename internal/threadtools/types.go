package threadtools

import (
	"encoding/json"
	"slices"
)

// Computer names one computer. Ids address, names are read by people, and
// every result row that names a thread carries both in the paired shape.
type Computer struct {
	ID   string `json:"computer_id"`
	Name string `json:"computer"`
}

// Shape is what the tool list and the instructions are computed from at
// each tools/list and initialize.
//
// Computers lists the PAIRED computers, never this one: an empty list is
// the single-computer shape, where computers and computer_id are absent
// from every schema, no result row carries a computer field and the "Other
// computers" paragraph is absent from the instructions.
//
// Defaults carries the calling thread's live provider, model, effort, mode
// and runtime mode. The thread_spawn descriptions state them so the common
// case needs no discovery call, which is why they are part of the shape
// rather than read at call time.
//
// Spawn is what the session may start, fixed when it registered.
type Shape struct {
	Computers []Computer
	Defaults  SpawnDefaults
	Spawn     SpawnShape
	// AssistantsOff is this computer's Assistants setting turned off: the
	// session has no tool, parameter or sentence of the guide that is about
	// assistants (docs/specs/standing-agents.md, "Turning assistants off").
	AssistantsOff bool
	// MaxWaitSeconds caps wait_seconds advertised in schemas and instructions
	// when the calling session's provider enforces a shorter MCP call timeout
	// than MaxWaitSeconds. Zero uses MaxWaitSeconds.
	MaxWaitSeconds int
	// Posts is a posts session: it has the posts tools (PostsToolNames).
	Posts bool
}

func (s Shape) maxWaitSeconds() int {
	if s.MaxWaitSeconds > 0 && s.MaxWaitSeconds < MaxWaitSeconds {
		return s.MaxWaitSeconds
	}
	return MaxWaitSeconds
}

// SpawnShape is what the guide and the tool list say about spawning in one
// session (docs/specs/agent-thread-tools.md, "Sub-thread depth" and "Agent
// profiles").
type SpawnShape struct {
	// Level is the session's thread's sub-thread level and Limit the most
	// levels of sub-threads this computer allows. A thread at the limit
	// has no thread_spawn. A zero Limit is no limit known, as in a shape
	// computed for no session.
	Level, Limit int
	// Providers are the providers this computer offers, and Profiles the
	// names of the agent profiles on them (GuideProfileNames).
	Providers []string
	Profiles  []string
}

// CanSpawn reports whether the session has thread_spawn.
func (s SpawnShape) CanSpawn() bool { return s.Limit == 0 || s.Level < s.Limit }

// spawnsAtLimit reports whether a thread this session spawns is at the
// limit, with no thread_spawn of its own.
func (s SpawnShape) spawnsAtLimit() bool { return s.Limit != 0 && s.Level+1 >= s.Limit }

// Paired reports whether this shape has other computers in it.
func (s Shape) Paired() bool { return len(s.Computers) > 0 }

// SpawnDefaults is what a spawn inherits when the agent overrides nothing.
type SpawnDefaults struct {
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	Effort      string `json:"effort"`
	Mode        string `json:"mode"`
	RuntimeMode string `json:"runtime_mode"`
}

// Caller identifies the thread a call came from, local or through a peer.
// Everything a result or a footer says about the sender comes from here.
type Caller struct {
	ThreadID     string
	ComputerID   string
	ComputerName string
	Title        string
	// Session is the token of the provider session on this computer the
	// call authenticated as, empty for a call no session here made. Work
	// the call starts is that session's alone: it is refused once the
	// session has ended. It never leaves this computer.
	Session string `json:"-"`
	// MaxWaitSeconds caps wait_seconds accepted from this caller when its
	// provider enforces a shorter MCP call timeout. Zero uses MaxWaitSeconds.
	MaxWaitSeconds int `json:"-"`
	// Posts is true when the call came from a posts session, which alone
	// has the posts tools (PostsToolNames).
	Posts bool `json:"-"`
	// Meta is the call's MCP params._meta, as the provider sent it: what
	// it says about who made the call.
	Meta json.RawMessage `json:"-"`
}

func (c Caller) maxWaitSeconds() int {
	if c.MaxWaitSeconds > 0 && c.MaxWaitSeconds < MaxWaitSeconds {
		return c.MaxWaitSeconds
	}
	return MaxWaitSeconds
}

// Thread is the App's row for one thread, including the derived columns
// the state derivation reads. It is this package's own DTO, not a mirror
// of the store row: group and project carry names because a result the
// model reads needs them beside their ids.
type Thread struct {
	ID            string `json:"thread_id"`
	Title         string `json:"title"`
	ProjectID     string `json:"project_id,omitempty"`
	Project       string `json:"project,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	Mode          string `json:"mode,omitempty"`
	RuntimeMode   string `json:"runtime_mode,omitempty"`
	WorkspacePath string `json:"workspace_path,omitempty"`
	Branch        string `json:"branch,omitempty"`
	GroupID       string `json:"group_id,omitempty"`
	Group         string `json:"group,omitempty"`
	// Pin is PinFront, PinBack or empty.
	Pin      string `json:"pin,omitempty"`
	Archived bool   `json:"archived"`
	Unread   bool   `json:"unread"`
	// LastActivity is the newest completed turn in Unix milliseconds, or
	// the thread's update time when it has never completed a turn.
	LastActivity int64 `json:"last_activity,omitempty"`
	// Assistant is set on an assistant's current thread, and SpawnedBy
	// names the thread that spawned this one on its computer, so a reader
	// can tell a lead from its workers without another call.
	Assistant *Assistant `json:"assistant,omitempty"`
	SpawnedBy string     `json:"spawned_by,omitempty"`

	// The derived columns State reads. The last four are named as the
	// frontend's reference implementation names them; HasOpenTurn has no
	// frontend twin, which learns a running turn from its live events.
	HasOpenTurn               bool   `json:"-"`
	HasIncompleteTurn         bool   `json:"-"`
	HasFailedTurn             bool   `json:"-"`
	HasActionableProposedPlan bool   `json:"-"`
	WorktreeSetupState        string `json:"-"`
}

// Assistant names the assistant whose current thread a row is.
type Assistant struct {
	ID string `json:"id"`
	// Name is the thread's title. A search answer covering several
	// computers suffixes it `-<computer>` where two assistants share it;
	// the suffix is never written to the title.
	Name string `json:"name"`
	// Role is its role line (agenthome.BoundRole), its own text, or empty.
	Role string `json:"role,omitempty"`
}

// Pin tiers. The app's front and back burner are the two pin tiers; the
// sidebar carries no third.
const (
	PinFront = "front"
	PinBack  = "back"
	PinNone  = "none"
)

// Placements: whether a thread a local thread spawned has a sidebar row
// (docs/specs/standing-agents.md, "Owned workers"). Owned is its spawner's
// worker with no row; grouped and standalone give it one. They match the
// store's values.
const (
	PlacementOwned      = "owned"
	PlacementGrouped    = "grouped"
	PlacementStandalone = "standalone"
)

// checkPlacement refuses a placement outside the three and a placement that
// contradicts group: a group name implies grouped, and ungrouping (an empty
// name, set) cannot be grouped. Grouped with no group at all is left to the
// caller, because only the thread knows whether it is in a group already.
func checkPlacement(placement string, group *string) error {
	switch placement {
	case "", PlacementOwned, PlacementGrouped, PlacementStandalone:
	default:
		return invalidf("placement must be owned, grouped or standalone.")
	}
	switch {
	case group == nil:
	case *group != "" && (placement == PlacementOwned || placement == PlacementStandalone):
		return invalidf("group puts the thread in a group, so it cannot also be %s. Pass placement grouped with group, or drop group.", placement)
	case *group == "" && placement == PlacementGrouped:
		return invalidf("group null takes the thread out of its group, so placement cannot be grouped.")
	}
	return nil
}

// LiveState is the part of the app's live projection the state derivation
// needs. Everything here dies with the provider session; the durable
// fallbacks live on Thread.
type LiveState struct {
	// ActiveTurn is true while the provider's round runs, and while the
	// turn the round ends is settled, until provider:turn_completed.
	ActiveTurn bool
	// PendingSends is true while a queued or flushed message has not yet
	// produced its provider-visible echo. It keeps a thread reported as
	// running across the gap between send and turn start.
	PendingSends bool
	// PendingApprovals and PendingUserInputs count the interactive
	// requests the provider is blocked on. Either one means the target is
	// blocked on a person, which is what ends a wait early.
	PendingApprovals  int
	PendingUserInputs int
}

// Blocked reports whether the provider is waiting on a person.
func (l LiveState) Blocked() bool { return l.PendingApprovals > 0 || l.PendingUserInputs > 0 }

// Thread states, the UI's enum. setup-failed is not in the spec's listing
// of the thread_search state column but is what the reference derivation
// returns for a failed worktree setup, and dropping it would report such a
// thread as idle.
const (
	StateIdle            = "idle"
	StateRunning         = "running"
	StateAwaitingInput   = "awaiting-input"
	StatePendingApproval = "pending-approval"
	StatePlanReady       = "plan-ready"
	StateError           = "error"
	StateSetupFailed     = "setup-failed"
	StateInterrupted     = "interrupted"
)

// StateUnavailable is a thread_status row for a thread whose state could
// not be read: its computer did not answer, or the row's error says why.
// StateUnresolved is one for a reference no computer that answered
// matched while another did not answer its lookup. Neither is a thread
// state: nothing is known of the thread, so it never reads as resting and
// no filter accepts it.
const (
	StateUnavailable = "unavailable"
	StateUnresolved  = "unresolved"
)

// Resolution is one computer's answer to a thread reference.
type Resolution struct {
	// Matches are the threads on this computer whose id the reference
	// names. More than one means the prefix is ambiguous here.
	Matches []Candidate
	// MovedTo and MovedToName name the computer this one handed the
	// thread to, when the reference names a thread that moved away.
	MovedTo     string
	MovedToName string
}

// Candidate is one thread a reference could mean.
type Candidate struct {
	ThreadID string `json:"thread_id"`
	Title    string `json:"title,omitempty"`
	// Assistant is the name of the assistant whose current thread this is,
	// set when the reference matched that name. A computer that predates
	// assistants never sets it.
	Assistant  string `json:"assistant,omitempty"`
	ComputerID string `json:"computer_id,omitempty"`
	Computer   string `json:"computer,omitempty"`
}

// Target is a resolved thread and the computer that owns it.
type Target struct {
	ThreadID   string
	Title      string
	ComputerID string
	Computer   string
	// Local is true when the thread lives on the caller's own computer.
	Local bool
	// Partial names the computers that did not answer the fan-out. The
	// match stands; the note says the answer was not complete.
	Partial []Computer
}

// Destination is the computer a call against this target must run on:
// empty for a thread on the caller's own computer, whatever the resolved
// row stamps as its owner.
//
// ComputerID is a display field: in the paired shape every row carries the
// computer that owns it, this one included. Passing it to the App as a
// destination would ask the pairing set for a peer that is never in it,
// because a computer is not paired with itself.
func (t Target) Destination() string {
	if t.Local {
		return ""
	}
	return t.ComputerID
}

// Window kinds for thread_show.
const (
	WindowTail   = "tail"
	WindowHead   = "head"
	WindowSince  = "since"
	WindowAround = "around"
	WindowAll    = "all"
	// WindowLastAnswer is the thread's newest top-level assistant message,
	// the same row a request's `final` answer is taken from.
	WindowLastAnswer = "last_answer"
)

// WindowQuery asks the App to turn a requested window into positions.
type WindowQuery struct {
	ThreadID string
	Kind     string
	// Turns is the turn count for tail and head, and the turns of context
	// on each side for around.
	Turns int
	// ItemID anchors since and around.
	ItemID string
	// SinceUnixMs anchors since when ItemID is empty.
	SinceUnixMs int64
}

// WindowBounds is an absolute inclusive timeline position range. For a
// non-empty window all three positions are set: there is no open end and
// no zero that means "to the end", so a renderer reads the bounds as
// given.
type WindowBounds struct {
	From int64
	To   int64
	// HighWater is the greatest position that existed when the bounds
	// were read. A cursor pins it so streaming growth never shifts a page.
	HighWater int64
	// Empty is true when the thread has no items in this window. Only
	// then are From, To and HighWater meaningless.
	Empty bool
}

// TranscriptQuery asks for one page of items in timeline order.
type TranscriptQuery struct {
	ThreadID string
	// From and To bound the request by inclusive timeline position. Both
	// are absolute positions from WindowBounds; neither is optional and
	// zero is not a wildcard.
	From int64
	To   int64
	// Limit bounds the rows returned. The App must never exceed it.
	Limit int
	// Newest takes the Limit rows nearest To instead of nearest From. The
	// rows still come back in timeline order.
	Newest bool
	// Include names the optional content kinds whose body is wanted:
	// IncludeThinking, IncludeToolOutputs, IncludeDiffs, IncludeSubagents.
	// A kind left out still yields its row with a size and no body.
	Include []string
	// MaxItemBytes clips one item's body. Size still reports the whole
	// stored size so the renderer can point at thread_item.
	MaxItemBytes int
	// MaxProseBytes clips a user, assistant or error body instead of
	// MaxItemBytes, so what people said is clipped only when it alone
	// outgrows the page. Zero means MaxItemBytes.
	MaxProseBytes int
}

// Include kinds for thread_show.
const (
	IncludeThinking    = "thinking"
	IncludeToolOutputs = "tool_outputs"
	IncludeDiffs       = "diffs"
	IncludeSubagents   = "subagents"
	// IncludeActivity adds the text a posts turn's assistant wrote and did
	// not post (activity_text), which the person sees only folded.
	IncludeActivity = "activity"
	IncludeAll      = "all"
	// IncludeToolCalls lists each tool call on its own line, with its item
	// id, summary and size, without its output.
	IncludeToolCalls = "tool_calls"
)

// IncludesBody reports whether a transcript row of kind carries its body
// under the include list: prose always does, every other kind only when
// the list names it. The App reads a body only when this says so, and the
// renderer folds the rows it says no to.
func IncludesBody(include []string, kind string) bool {
	if IsProse(kind) {
		return true
	}
	if slices.Contains(include, IncludeAll) {
		return true
	}
	switch kind {
	case "thinking":
		return slices.Contains(include, IncludeThinking)
	case "tool_call", "tool_output":
		return slices.Contains(include, IncludeToolOutputs)
	case "diff":
		return slices.Contains(include, IncludeDiffs)
	case "subagent":
		return slices.Contains(include, IncludeSubagents)
	case "activity_text":
		return slices.Contains(include, IncludeActivity)
	}
	return false
}

// IsProse is the kinds a transcript always shows whole: what people said
// and the errors that ended what they asked for.
func IsProse(kind string) bool {
	switch kind {
	case "user_text", "assistant_text", "error":
		return true
	}
	return false
}

// TranscriptSlice is one page of items. The window's high water comes from
// ResolveWindow, which is what the cursor carries; a page reports only rows.
type TranscriptSlice struct {
	Items []Item
}

// Item is one timeline row.
type Item struct {
	ID       string `json:"item_id"`
	Position int64  `json:"position"`
	// Kind is the item kind: user_text, assistant_text, activity_text,
	// thinking, tool_call, tool_output, diff, subagent, error. In a posts
	// turn assistant_text is a post, what the person was shown, and
	// activity_text is the assistant's other text, which they see folded.
	Kind string `json:"kind"`
	// Role is what the transcript prefixes the row with: user, agent,
	// assistant, activity, tool or system. A user_text another agent, a wake or
	// another Claude session wrote is `agent`, never `user`.
	Role string `json:"role"`
	// From names the sender of an `agent` row: the sending thread's title
	// and id, a loop or watch, a worker, a script or a Claude session.
	From   string `json:"from,omitempty"`
	TurnID string `json:"turn_id,omitempty"`
	// Name is the tool name on a tool_call row.
	Name string `json:"name,omitempty"`
	// Label is a tool or diff row's own summary: the command, path or
	// target the call named. It is not the body, which is the output.
	Label string `json:"label,omitempty"`
	// Text is the body, clipped to TranscriptQuery.MaxItemBytes.
	Text string `json:"text,omitempty"`
	// Size is the whole stored size of the body in bytes.
	Size int64 `json:"size"`
	// Clipped is true when Text is shorter than Size.
	Clipped bool `json:"clipped,omitempty"`
}

// PayloadQuery reads a byte range of one item.
type PayloadQuery struct {
	ThreadID string
	ItemID   string
	// Offset is an absolute byte offset from the start of the payload and
	// is never negative here: this package resolves a negative offset
	// against Size before it asks.
	Offset int64
	// MaxBytes bounds the bytes returned. Zero is a metadata read: it
	// returns Kind and Size with no bytes, which is how a negative offset
	// and a line walk learn the payload's size before reading any of it.
	MaxBytes int64
}

// Payload is one range of an item's stored bytes.
type Payload struct {
	// Kind is the item kind, so a result can say what was read.
	Kind string
	// Size is the whole payload size in bytes.
	Size int64
	// Offset is the absolute offset Bytes starts at.
	Offset int64
	Bytes  []byte
}

// SearchQuery is one computer's half of thread_search.
type SearchQuery struct {
	// Query is an FTS5 match expression; the store quotes words FTS5
	// cannot parse bare. Empty means a listing by last activity.
	Query string
	// ThreadID restricts the search to one thread.
	ThreadID string
	// Kind is user, assistant, tool or title.
	Kind      string
	ProjectID string
	Provider  string
	// State filters on the derived thread state.
	State string
	// Archived is nil for the default: included with a query, excluded
	// without one.
	Archived *bool
	// SpawnedBy is the caller's thread id when spawned_by_me is set.
	SpawnedBy string
	// Group is a sidebar group's id or name. A name matches every group
	// of that name on the computer, case-insensitively.
	Group string
	// Agents restricts to assistants' current threads.
	Agents bool
	// SinceUnixMs bounds last activity.
	SinceUnixMs int64
	Limit       int
	// Offset continues a page. It comes from this package's cursor and is
	// never chosen by the model.
	Offset int
}

// SearchPage is one computer's rows.
type SearchPage struct {
	Rows []Hit
	// Indexing is true while this computer is still building its index.
	Indexing bool
	// More is true when rows past this page exist.
	More bool
}

// Hit is one row of a search or a listing.
type Hit struct {
	Thread Thread
	Live   LiveState
	// ItemID and Snippet are set for a query hit.
	ItemID  string
	Snippet string
	// LastMessage is the newest message of the thread's latest turn, nil
	// when that turn has none yet.
	LastMessage *LastMessage
}

// LastMessage says who spoke last in a thread and how it ended.
type LastMessage struct {
	// Role is user, agent (a message another agent or a wake wrote into
	// the thread) or assistant.
	Role string
	// At is when the message was last written, in Unix milliseconds.
	At int64
	// Tail is the end of its text, at most a few hundred characters, and
	// Clipped says the text was longer.
	Tail    string
	Clipped bool
}

// ExportQuery renders a whole window to a file.
type ExportQuery struct {
	ThreadID string
	Bounds   WindowBounds
	Include  []string
}

// ExportFile is a rendered file on the computer that holds the thread.
//
// Path is the only field the model reads, and it is always a path on the
// computer the model is running on. An export rendered for another
// computer carries ExportID instead, which that computer fetches the
// bytes by and then reports under a path of its own.
type ExportFile struct {
	Path     string `json:"path,omitempty"`
	ExportID string `json:"export_id,omitempty"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256,omitempty"`
}

// CatalogQuery narrows a large thread_options answer.
type CatalogQuery struct {
	Provider  string
	ProjectID string
	// What narrows the answer to one section: OptionsModels,
	// OptionsProjects or OptionsGroups. Empty answers all of them.
	What string
}

// thread_options sections.
const (
	OptionsModels   = "models"
	OptionsProjects = "projects"
	OptionsGroups   = "groups"
)

// Catalog is what a spawn can choose from on one computer, rendered from
// the catalogs the app already keeps and never from a hand-written list.
type Catalog struct {
	// Reachable is false when this computer answered but cannot run work.
	Reachable bool
	OS        string
	Providers []ProviderOption
	Projects  []ProjectOption
}

// ProviderOption is one registered provider and its models.
type ProviderOption struct {
	ID           string        `json:"provider"`
	Name         string        `json:"name,omitempty"`
	DefaultModel string        `json:"default_model,omitempty"`
	Models       []ModelOption `json:"models"`
	// Unlisted are the models the provider no longer offers a new thread
	// but still runs for one already on them, such as a spawner's own.
	// The computer that has them resolves with them; they are never
	// listed.
	Unlisted []ModelOption `json:"-"`
}

// ModelOption is one model of one provider.
type ModelOption struct {
	Slug          string   `json:"model"`
	Name          string   `json:"name,omitempty"`
	Efforts       []string `json:"efforts,omitempty"`
	DefaultEffort string   `json:"default_effort,omitempty"`
	ContextWindow int      `json:"context_window,omitempty"`
	// Source is the catalog provenance, so a model that came from a
	// provider probe is told apart from a built-in entry.
	Source string `json:"source,omitempty"`
}

// ProjectOption is one registered project as that computer sees it.
type ProjectOption struct {
	ID string `json:"project_id"`
	// Name and Path are that computer's own: a WSL path is not a caller
	// path, and the result says so by naming the computer it came from.
	Name string `json:"project"`
	// Slug is the project's unique short name there, which project_id
	// accepts in place of the id. A computer that predates it leaves it
	// out.
	Slug       string            `json:"slug,omitempty"`
	Path       string            `json:"path,omitempty"`
	Workspaces []WorkspaceOption `json:"workspaces,omitempty"`
	// WorktreesError says why the linked worktrees are missing when git
	// could not list them; Workspaces then holds only the root.
	WorktreesError string        `json:"worktrees_error,omitempty"`
	Groups         []GroupOption `json:"groups,omitempty"`
}

// WorkspaceOption is a project root or one of its linked worktrees.
type WorkspaceOption struct {
	Path     string `json:"workspace_path"`
	Branch   string `json:"branch,omitempty"`
	Worktree bool   `json:"worktree,omitempty"`
}

// GroupOption is one thread group of one project.
type GroupOption struct {
	ID   string `json:"group_id"`
	Name string `json:"group"`
}
