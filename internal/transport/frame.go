package transport

import (
	"agent-overflow/internal/computerroute"
	"agent-overflow/internal/dispatchrefusal"
	"encoding/json"
	"errors"
	"slices"
)

// FrameType discriminates the wire frames. Encoded as the "type" field
// in every frame so the decoder can route without sniffing other fields.
const (
	frameTypeRPC          = "rpc"
	frameTypeEvent        = "event"
	frameTypeReplay       = "replay"
	frameTypeSubscribe    = "subscribe"
	frameTypeWatch        = "watch"
	frameTypeLease        = "lease"
	frameTypePresence     = "presence"
	frameTypeBatch        = "batch"
	frameTypePing         = "ping"
	frameTypeHello        = "hello"
	frameTypeSessionEnded = "session-ended"
)

// ProtocolVersion is the wire dialect this build speaks, stated in the
// hello frame on every connection.
//
// It is a FACT, not a gate. Nothing on either side compares it to decide
// whether to proceed: features negotiate through capability flags, so a
// client asks "does this backend have X" and degrades on the answer
// instead of guessing from a number
// (docs/specs/remote-access.md §9, compatibility policy). The version is
// here for logs, bug reports, and the day a change is genuinely not
// expressible as a flag — at which point the decision to gate on it is
// made deliberately, with this comment as the record that no such
// decision has been made yet.
//
// Bump it only for a change that alters what an EXISTING frame or field
// means. Adding a frame type, a field, or a channel is additive and does
// not move it: additive-only is the discipline that makes the swap window
// (an old bundle live against a just-updated backend) safe.
const ProtocolVersion = 1

// serverCapabilities is the set every connection is told about.
//
// A capability says the backend HAS a behavior, never that the caller is
// allowed to use it: authorization is re-checked per RPC, and hello flags
// are compatibility hints only (spec §5, frontend capability model).
// Deliberately not per-connection for the same reason — anything that
// varies by who is asking is authorization, and belongs in the scope
// table rather than here.
//
// Rules for a name, which apply from the first entry:
//
//   - It is a stable string that never changes meaning once shipped. A
//     client on an older bundle may still be asking about it. Retiring
//     one means the backend stops advertising it, never that it starts
//     meaning something else.
//   - It names a BEHAVIOR a client can degrade around, not a version, a
//     build flag, or a deployment mode.
//   - Order is fixed so the frame bytes are stable across boots: a
//     diffable log line, and nothing downstream has to sort.
//
// A flag must ship in the SAME release as the behavior it names. Added
// later, it lies about every build in between: those advertise nothing
// while having the behavior, and a client asking the question gets the
// wrong answer forever. That is why the list is not deferred until
// something reads it — the reader can come later, the flag cannot.
// CapabilityDeviceName supports installation names and authenticated client self-name updates.
const CapabilityDeviceName = "device-name.v1"

// CapabilityComputerRoutes supports live invalidation and authenticated route snapshots.
const CapabilityComputerRoutes = "computer-routes.v1"

// CapabilityHeartbeat promises client-visible keepalives and replies to client pings.
const CapabilityHeartbeat = "transport.heartbeat.v1"

// CapabilityTimelineScopes supports selected transcript pages, members and sync.
const CapabilityTimelineScopes = "timeline.scopes.v1"

// CapabilityTimelineDigests supports execution-bounded inline agent pages.
const CapabilityTimelineDigests = "timeline.digests.v1"

// CapabilitySendsPending publishes provider:sends_pending, the sendsPending
// field of ListThreadLiveActivity and RegisterQueueItem's sendsPending
// answer. A client reading a backend without it keeps a thread running on
// its own send-queue mirror.
const CapabilitySendsPending = "sends-pending.v1"

// CapabilityFlushSettlement reports which queue_flushed frames an answer
// that nothing is pending covers: flushedThrough on provider:sends_pending
// and GetThreadLiveState, and ListUnsettledFlushes. A client reading a
// backend without it keeps a flushed message until it sees the row.
const CapabilityFlushSettlement = "flush-settlement.v1"

// CapabilityThreadFind names the find bar's search contract:
// SearchTimelineItems for an agent transcript, and SearchThreadItems
// answering only the main transcript's visible top-level rows, both
// answering the candidate rows the bar counts in and the incremental
// refresh (store.ThreadFindAnswer). A client offers no find for the
// threads of a backend without it.
const CapabilityThreadFind = "thread-find.v1"

// CapabilityPRReviewDrafts names SubmitPRReview's draft submit: a request
// naming stored drafts posts them from the store and marks the ones the
// forge received sent in the same call, one submit per PR at a time. A
// client reading a backend without it posts the comments itself and marks
// them sent with a second call.
const CapabilityPRReviewDrafts = "pr-review-drafts.v1"

// CapabilityPRCommentActions names the review pane's comment actions:
// PostPRLineComment, PostPRComment, EditPRComment and DeletePRComment,
// ReplyToPRThread answering PRActionResult, and drafts that carry a line
// range or are a held reply to a thread. A client reading a backend
// without it offers no comment now, hold, range, edit or delete.
const CapabilityPRCommentActions = "pr-comment-actions.v1"

// CapabilityPRSuggestionsReactions names the review pane's suggested
// changes and reactions: ReviewComment's suggestions and reactions, the
// PR read's reactionsUnavailable, ApplyPRSuggestion, SetPRCommentReaction
// and ParseCommentSuggestions. A client reading a backend without it
// offers no Apply, no reaction controls and no Suggest change.
const CapabilityPRSuggestionsReactions = "pr-suggestions-reactions.v1"

// CapabilityGitTags names tag checkout: GitListTags, GitRefreshTags, a
// "refs/tags/<name>" ref wherever a branch name travels, the tag and
// headCommit of GitStatus, GitWorkspaceState's status and
// leftBehind, WorktreeStatus.orphanCommits and WorktreeListItem.tag. A
// client reading a backend without it offers no tags.
const CapabilityGitTags = "git-tags.v1"

// CapabilityRunMembersOnSight names agent messages and notifications as
// activity-run members on sight: a page, members or sync request whose
// shape sets membersOnSight groups them so, and one that does not groups
// them by the v0.0.19 absorbed rule. A client reading a backend without it
// groups both by the absorbed rule and does not set the field.
const CapabilityRunMembersOnSight = "activity-runs.members-on-sight.v1"

// CapabilityGapOmitsData guarantees that standalone gap markers omit the JSON
// `data` key entirely, so a `gap: true` frame carrying literal `data: null` on
// a nullable channel (Signal or pointer-typed payload) is unambiguously a real
// piggybacked emission rather than a legacy standalone marker.
const CapabilityGapOmitsData = "gap-omits-data.v1"

// CapabilityWorkflowRemote names remote workflow execution: a paired
// computer may send this backend one workflow element to run
// (WorkflowRemoteDispatch, WorkflowRemoteStatus, WorkflowRemoteStop,
// WorkflowRemoteCollect, WorkflowRemoteObjects, WorkflowRemoteDownload).
// A computer whose run places an element on a backend without it parks
// the run naming that computer and asking for it to be updated, and sends
// nothing.
const CapabilityWorkflowRemote = "workflow.remote.v1"

var serverCapabilities = []string{
	CapabilityRemoteNotifications,
	CapabilityPasskeys,
	CapabilityRemoteCommands,
	CapabilityPairingNetworks,
	CapabilityNearbyPairing,
	CapabilityOwnDevices,
	CapabilityDeviceName,
	CapabilityComputerRoutes,
	CapabilityHeartbeat,
	CapabilityThreadTools,
	CapabilityThreadToolsV2,
	CapabilityTimelineScopes,
	CapabilityTimelineDigests,
	CapabilitySendsPending,
	CapabilityFlushSettlement,
	CapabilityThreadFind,
	CapabilityPRReviewDrafts,
	CapabilityPRCommentActions,
	CapabilityPRSuggestionsReactions,
	CapabilityGitTags,
	CapabilityRunMembersOnSight,
	CapabilityGapOmitsData,
	CapabilityWorkflowRemote,
}

// serverCapabilitiesWithBrowser is that list plus the one flag whose
// answer is not the same on every deployment. Built once, at init, so an
// accept PICKS a slice instead of allocating one, and appended at the end
// so the frozen prefix's bytes are byte-identical either way.
var serverCapabilitiesWithBrowser = append(slices.Clone(serverCapabilities), CapabilityBrowser)

var serverCapabilitiesWithTransfers = append(slices.Clone(serverCapabilities), CapabilityConversationTransfer, CapabilityDraftProjectTransfer, CapabilityDraftProjectTransferV2)
var serverCapabilitiesWithBrowserAndTransfers = append(slices.Clone(serverCapabilitiesWithBrowser), CapabilityConversationTransfer, CapabilityDraftProjectTransfer, CapabilityDraftProjectTransferV2)

// CapabilityConversationTransfer names the complete v1 offer/upload/ownership
// wire contract. Only listeners with an app handoff adapter advertise it.
const CapabilityConversationTransfer = "conversation.transfer.v1"
const CapabilityDraftProjectTransfer = "draft.project-transfer.v1"

// CapabilityDraftProjectTransferV2 adds exact operation status and per-thread MCP choices.
const CapabilityDraftProjectTransferV2 = "draft.project-transfer.v2"

const CapabilityRemoteCommands = "commands.remote.v1"

// CapabilityThreadTools names the ao-thread-tools peer surface: thread
// resolution, the read tools, the write tools that mint a request, the
// request status poll and the export chunk reader. A destination without
// it answers thread_unsupported rather than method_not_found. The
// caller-bound thread wait (ThreadToolWatch) came later under the same
// capability; a v0.0.19 destination answers it method_not_found.
const CapabilityThreadTools = "thread-tools.v1"

// CapabilityThreadToolsV2 names the second generation of the thread peer
// protocol, advertised beside CapabilityThreadTools, and peer behavior
// newer than v1 is keyed on it. A destination that advertises it answers a
// ThreadToolCall whose token it already holds from that receipt, never
// settling it, so a source may send a request that may have arrived again
// with the same token, and its ThreadToolRequestStatus marks a token it
// holds no receipt for while a handler for it is still running, so an
// unmarked one was never started there.
const CapabilityThreadToolsV2 = "thread-tools.v2"

// threadToolsGenerations are the thread peer protocol generations, oldest
// first.
var threadToolsGenerations = []string{CapabilityThreadTools, CapabilityThreadToolsV2}

// CapabilityPairingNetworks allows an invitation to name LAN or Tailscale
// explicitly, without changing the host's enabled network listeners.
const CapabilityPairingNetworks = "pairing.networks.v1"

// CapabilityFilePreview names confined HTML-directory previews through the
// preview ticket/grant boundary. Only execution hosts with Config.FilePreviews
// advertise it. Older clients continue using editor links.
const CapabilityFilePreview = "preview.files.v1"

// advertisedCapabilities answers the set one connection is told about.
//
// The list above is still the rule — a capability names a behavior every
// connection to THIS backend shares, never who is asking. CapabilityBrowser
// is the first entry whose answer is a property of the deployment rather
// than of the build (a serve host with no Chromium installed does not have
// the behavior at all), so it is resolved from the backend once per accept
// and never from the caller.
//
// A nil hook means the same thing false does: no browser tools here.
//
// threadToolsOlderThan and omitRunMembersOnSight are the two
// subtractions, and both are test isolation only: an isolated boot
// standing in for a build that predates a thread peer protocol generation
// drops it and every later one, and one standing in for a build before
// CapabilityRunMembersOnSight or CapabilityWorkflowRemote drops those named
// in omit, so a caller takes the path an older destination gives it.
// Config.ThreadToolsOlderThan, Config.OmitRunMembersOnSight and
// Config.OmitWorkflowRemote say when, and only a test or a harness boot sets
// them.
func advertisedCapabilities(browserAvailable func() bool, transfers, filePreviews bool, threadToolsOlderThan string, omit []string) []string {
	var capabilities []string
	if browserAvailable != nil && browserAvailable() {
		if transfers {
			capabilities = serverCapabilitiesWithBrowserAndTransfers
		} else {
			capabilities = serverCapabilitiesWithBrowser
		}
	} else if transfers {
		capabilities = serverCapabilitiesWithTransfers
	} else {
		capabilities = serverCapabilities
	}
	if filePreviews {
		capabilities = append(slices.Clone(capabilities), CapabilityFilePreview)
	}
	var omitted []string
	if first := slices.Index(threadToolsGenerations, threadToolsOlderThan); first >= 0 {
		omitted = threadToolsGenerations[first:]
	}
	if len(omit) > 0 {
		omitted = append(slices.Clone(omitted), omit...)
	}
	if len(omitted) == 0 {
		return capabilities
	}
	return slices.DeleteFunc(slices.Clone(capabilities), func(name string) bool {
		return slices.Contains(omitted, name)
	})
}

// CapabilityRemoteNotifications says this backend delivers the
// notification channels (`notification:send`, `notification:activated`)
// to non-loopback connections. Before it, both were loopback-only, so an
// attached remote client was told nothing when a turn finished and had no
// way to discover that other than never receiving a frame — indeterminate
// between "no notifications configured" and "backend too old".
//
// It says the frames ARRIVE. It does not say a client should raise
// anything, which is that client's own decision, and it is not
// authorization: emitting stays host-side only.
const CapabilityRemoteNotifications = "notifications.remote"

// CapabilityPasskeys says this backend speaks the passkey ceremonies:
// the sign-in routes on the credential surface, the registration and
// step-up methods on the wire, and ClientFrame.StepUpToken as a proof it
// will actually read. Without it a client cannot tell "this backend
// refuses my step-up" from "this backend is too old to have been asked",
// and the honest fallback — telling the person to go to the machine — is
// only correct in the second case.
//
// It says the ceremonies EXIST. Whether one can be run on the caller's
// host right now is a configuration-dependent question the bootstrap
// manifest and /healthz answer (Bootstrap.PasskeysAvailable), because a
// ceremony needs a live canonical domain or active Tailscale HTTPS host
// matching the request host.
const CapabilityPasskeys = "passkeys"

// CapabilityBrowser says this backend can drive a web browser for an
// agent: the browser MCP server is offered to threads, and the browser
// surfaces have something behind them.
//
// It is the one flag that is not settled by the build. A windowed boot
// has an engine because it has a window to host views in; a serve host
// has one only if a Chromium is installed on the machine, and nothing is
// ever downloaded to change that (docs/specs/remote-access.md §7). A
// `--connect` backend has none at all. Without the flag a client cannot
// tell "browser tools turned off in Settings" from "this machine has no
// browser", and only the second one is worth telling somebody how to fix.
//
// It says the tools CAN exist here. Whether they are switched on is the
// owner's setting, and whether a given thread may use one is
// authorization; neither is answered by a hello flag.
const CapabilityBrowser = "browser"

// helloFrame is the first frame written on every upgraded connection.
//
// A separate envelope rather than fields on ServerFrame: ServerFrame is
// built per event and per RPC response, and four more fields would grow
// every one of them to carry something only the connection's first frame
// ever uses. Same reasoning as batchFrame.
//
// Forward tolerance is the contract on the other side: a client that
// does not know this frame type must ignore it, and a client that knows
// it must ignore fields it does not recognise. Both are exercised by the
// future-dialect fixture in the TS suite.
type helloFrame struct {
	// Routes is the current public route snapshot for the authenticated backend.
	Routes []computerroute.Route `json:"routes,omitempty"`
	Type   string                `json:"type"`
	// ReplayBaseline names every visible registered channel, including heads
	// at zero, at this connection's subscription boundary. Clients seed only
	// missing cursors: an existing cursor still names an outage to recover.
	ReplayBaseline map[string]uint64 `json:"replayBaseline,omitempty"`
	// ProtocolVersion states the dialect; see the constant.
	ProtocolVersion int `json:"protocolVersion"`
	// Capabilities is always present, never null: an empty JSON array
	// means "this backend advertises nothing", which a client can read
	// without a nil check. A missing field would be indistinguishable
	// from a backend too old to send the frame at all.
	Capabilities []string `json:"capabilities"`
	// BackendID identifies this backend across clients and reconnects.
	// Empty when the history store has not opened yet — the same rule as
	// the bootstrap manifest, and it means "unknown", never a wildcard.
	BackendID string `json:"backendId,omitempty"`
	// LaunchID scopes replay cursors to this process's sequence space. Unlike
	// bootstrap, hello is refreshed on every successful reconnect.
	LaunchID string `json:"launchId,omitempty"`
	// BackendName is the installation's editable display name, also used by
	// pairing and push. A client's optional nickname remains separate. Names
	// never authorize or key anything; BackendID remains the stable identity.
	BackendName string `json:"backendName,omitempty"`
	// ServerTimeMs is the backend's wall clock at the moment this
	// connection was accepted, in Unix milliseconds. Phones behind
	// captive portals drift, and a silent clock skew is the hardest class
	// of auth failure to debug once signed credentials arrive (spec §9),
	// so the honest measurement is published from the first frame.
	ServerTimeMs int64 `json:"serverTimeMs"`
	// BundleID, BundleVersion, MinShellBuild and ShellBuild describe the SPA bundle
	// this backend serves (internal/bundle, bundleroutes.go). They are
	// here rather than on a route because they are read on EVERY
	// connection by the one client that has to compare them against
	// something it already holds, and a shell that had to fetch a
	// document to learn "nothing changed" would pay a round trip per
	// connect forever.
	//
	// Additive, and every consumer but the phone shell ignores them. A
	// backend that cannot build its manifest omits all four, which reads
	// as "this backend does not supply bundles" — the same answer a
	// backend too old to send them gives, and the answer that leaves a
	// shell running what it has.
	//
	// BundleID identifies exact content. BundleVersion comes from the
	// bundle's hashed release metadata (link-time fallback for legacy
	// bundles); the shell only installs strictly newer releases.
	// MinShellBuild is the lowest Android versionCode this bundle's native
	// seams support, independently of release ordering. ShellBuild is the
	// versionCode of the APK published with this backend's release
	// (`mobile/shell-build.txt`); a phone below it offers that APK, read
	// from the release named by BundleVersion, and polls nothing itself.
	BundleID      string `json:"bundleId,omitempty"`
	BundleVersion string `json:"bundleVersion,omitempty"`
	MinShellBuild int    `json:"minShellBuild,omitempty"`
	ShellBuild    int    `json:"shellBuild,omitempty"`
	// BootFailures names each boot phase of this process that failed
	// without stopping the boot, in order. Absent when none failed. A
	// client shows them until it dismisses them or the backend restarts.
	BootFailures []BootFailure `json:"bootFailures,omitempty"`
}

// MaxReplayChannels caps the number of channels a single replay request
// can ask the server to scan. An oversized LastSeqByChannel map could
// otherwise force the dispatcher to allocate proportionally large
// response slices.
const MaxReplayChannels = 1024

// MaxSubscribeChannels bounds an opt-in connection event filter. Ordinary
// SPA clients omit subscribe and retain the all-channel behavior; narrow
// service clients use it to avoid receiving unrelated provider traffic.
const MaxSubscribeChannels = 1024

// MaxWatchThreads bounds a connection's watched-entity set. A screen shows
// a handful of panes; 256 is well past any real pane composition and is what
// keeps one frame from making the server build an unbounded map. Each id is
// separately bounded at MaxWatchThreadIDBytes.
const MaxWatchThreads = 256

// MaxWatchThreadIDBytes bounds one entity id in a watch frame. Thread ids
// are short opaque strings; the cap is the same 256 handleSubscribe applies
// to a channel name, for the same reason — the server stores what it is
// given, so the per-item bound is the one that matters. It also bounds both
// ids of a WatchScope.
const MaxWatchThreadIDBytes = 256

// MaxWatchScopes bounds the (thread, scope) pairs one watch frame names. A
// scope is one open agent surface (an agent pane, an expanded card or tray
// digest); the tray's rows name none. The bound matches MaxWatchThreads for
// the same reason: one frame must not make the server build an unbounded
// map. It never limits what a client can watch: a set with more pairs names
// the threads it views the most scopes of in ScopeThreads instead
// (ClientFrame.ScopeThreads).
const MaxWatchScopes = 256

// WatchScope names one transcript scope a connection is viewing: the rows
// of ThreadID whose `parentId` is ScopeRootID, which are one subagent's rows
// under its launch (event_entity.go). An object rather than a joined string
// or a two-element array, so each id is validated on its own against
// MaxWatchThreadIDBytes with no separator to escape, and a missing key
// decodes to the empty string, which the refusal already covers.
type WatchScope struct {
	ThreadID    string `json:"threadId"`
	ScopeRootID string `json:"scopeRootId"`
}

// MaxRPCParams caps the number of positional parameters a single RPC
// frame can carry. Protects against pathological inputs that would
// otherwise drive arbitrary reflect.New allocations during decode.
const MaxRPCParams = 64

// ClientFrame is the union of every frame the client may send. The
// receiver dispatches on Type:
//
//   - "ping": request an immediate client-visible heartbeat, without an RPC.
//   - "rpc": invoke a method. Either MethodID (preferred — matches Wails'
//     reflection hash so generated bindings keep working) or Method (by
//     name, used by the shim's Call.ByName fallback) MUST be set; Params
//     is the positional argument array.
//   - "replay": ask the server to replay any events the client missed
//     while disconnected. LastSeqByChannel maps channel name to the last
//     seq the client successfully applied. Channels absent from the map
//     get no replay.
//   - "subscribe": opt this connection into the live event channels named
//     by Channels. Omitted by ordinary SPA connections, which retain the
//     existing all-visible-channel behavior.
//   - "watch": name the entities (thread ids) this connection is looking
//     at, in Threads, and the subagent transcript scopes it is viewing, in
//     Scopes. Narrows the EntityFiltered channels only (event_entity.go);
//     every other channel is unaffected. Both sets are absolute and
//     idempotent and each frame replaces both, an empty array is legal and
//     means "watching nothing", and a connection that never sends one stays
//     wildcard.
//   - "lease": state this CLIENT's whole-app lifecycle in State, either
//     "active" (the default every connection starts in) or "background".
//     A backgrounded connection has its highlight seeds withheld and its
//     transcript deltas coalesced; everything else flows unchanged. Any
//     other spelling is a bad_params refusal that leaves the lease as it
//     was, and a connection that never sends one behaves exactly as it did
//     before the frame existed. Doctrine and mechanism: lease.go.
//   - "presence": state what this screen is ALREADY SHOWING — whether the
//     client's window has focus, in Focused, and which threads are on
//     screen, in Threads. Read by exactly one thing, the OS-notification
//     gate (internal/app notifyOS), to decide whether raising a toast is
//     worth it. It does not touch delivery, filtering, gap accounting or
//     the lease, and it must never be given a second reader: shedding
//     WORK for an unattended surface is a rejected design here
//     (lease.go, event_entity.go). Doctrine and mechanism: presence.go.
//
// Deliberately a SEPARATE frame type from "subscribe" rather than another
// field on it. The two answer different questions — subscribe narrows by
// CHANNEL and watch narrows by ENTITY — and they have different populations:
// the launcher and the harness subscribe to channels and never watch, the
// SPA watches entities and must never subscribe to channels (that is what
// keeps EventBus.ChannelSubscriberCount's "no connected launcher subscriber"
// diagnostic sound). Folding them together would make each one's absence
// ambiguous inside a frame that set the other.
//
// The server echoes ID back on rpc responses so the client can match
// requests to in-flight promises.
type ClientFrame struct {
	Type             string            `json:"type"`
	ID               string            `json:"id,omitempty"`
	Method           string            `json:"method,omitempty"`
	MethodID         uint32            `json:"methodId,omitempty"`
	Params           []json.RawMessage `json:"params,omitempty"`
	LastSeqByChannel map[string]uint64 `json:"lastSeqByChannel,omitempty"`
	Channels         []string          `json:"channels,omitempty"`
	// Threads carries a watch frame's absolute entity set, and a presence
	// frame's absolute on-screen set. `omitempty` is correct here and costs
	// nothing: the field is read only for a frame whose Type is already
	// "watch" or "presence", and on both of those an empty array and an
	// absent one mean the same thing — nothing watched, nothing on screen —
	// so no other frame type is affected by its absence.
	//
	// ONE field for two frames rather than two, because it carries the same
	// thing under the same bounds (MaxWatchThreads, MaxWatchThreadIDBytes):
	// a bounded set of thread ids this client named. The frames differ in
	// what the backend DOES with the set, which is the Type's job to say.
	Threads []string `json:"threads,omitempty"`
	// Scopes carries a watch frame's absolute scope set: the transcript
	// scopes whose rows this connection receives on a
	// TranscriptScopeFiltered channel (event_entity.go). Read only for a
	// "watch" frame. Unlike Threads, an absent field (or null) and an empty
	// array are different statements, kept apart by the decoder as a nil
	// versus an empty slice:
	//
	//   - absent: the client states no scopes, so a watched thread admits
	//     the rows of every scope. That is every client that does not
	//     narrow by scope.
	//   - `[]`: no scope is being viewed, so a watched thread admits only
	//     its root-scope rows.
	//
	// `omitempty` therefore matters only to a Go sender, which cannot spell
	// `[]` through this struct; no Go client sends a watch frame.
	Scopes []WatchScope `json:"scopes,omitempty"`
	// ScopeThreads completes a stated scope set: the threads whose every
	// scope this connection receives, as if each of their scopes were
	// named in Scopes. A client whose open scopes exceed MaxWatchScopes
	// names its heaviest threads here, so any set it views can be stated
	// within the bounds; the cost is those threads' other scopes. Bounded
	// by MaxWatchThreads, each id like a thread id. Read only for a
	// "watch" frame that states Scopes.
	ScopeThreads []string `json:"scopeThreads,omitempty"`
	// Focused carries a presence frame's window-focus bit. Read only for a
	// frame whose Type is already "presence", where an absent field reads
	// as false — "not attended", which is the resting state every
	// connection starts in and the one a client that never sends the frame
	// keeps forever. That is the OPPOSITE of the lease frame's State,
	// which refuses an absent value: `active` there is the permissive
	// reading and a serialization bug must not reach it by accident, while
	// `focused: false` here can only ever cause MORE notifications, never
	// fewer.
	Focused bool `json:"focused,omitempty"`
	// State carries a lease frame's whole-client lifecycle: "active" or
	// "background", and nothing else (lease.go). Read only for a frame
	// whose Type is already "lease", so `omitempty` costs nothing and no
	// other frame type is affected by its absence — but an ABSENT state on
	// a lease frame is a refusal, not a default, because "the client meant
	// active" and "the client serialized the field wrong" are the two
	// readings and only one of them is safe to act on.
	State string `json:"state,omitempty"`
	// StepUpToken carries a fresh step-up proof for THIS call and no
	// other: the single-use token a passkey assertion minted, bound to
	// the session this connection named (§4 "Step-up"). Empty on every
	// ordinary frame, and additive — a backend that does not read it
	// behaves exactly as before, which is what makes the swap window safe.
	//
	// On the frame rather than in Params, because it is not an argument:
	// no method's signature mentions it, the argument-dependent rechecks
	// inside a method need it just as much as the pre-call gate does, and
	// a parameter would have to be threaded through every generated
	// binding that could ever need one.
	//
	// Presenting it SPENDS it, whatever the call turns out to need. A
	// client attaches one to the call it is retrying and nowhere else.
	StepUpToken string `json:"stepUpToken,omitempty"`
}

// ServerFrame is the union of every frame the server may send. The
// receiver dispatches on Type:
//
//   - "rpc": response to a prior client rpc. ID matches the client's
//     request. Exactly one of Result or Error is populated.
//   - "event": pushed event. Channel + Seq + Data carry the payload. Gap
//     is true when the client's replay request fell outside the in-memory
//     ring — the client should re-fetch via list endpoints rather than
//     rely on the (truncated) history. Watermark is true on a frame with
//     no Data that advances the client's cursor on Channel to Seq past
//     frames this connection elected not to receive (watermarkEvent).
//   - "batch": coalesced pushed events in the batchFrame envelope below.
//   - "replay": completion marker sent after a replay request. Replay and
//     live pushes can interleave, so strict-order consumers buffer until it.
//   - "session-ended": the connection's session no longer admits work.
//     Error carries the authentication reason; the socket closes next.
//   - "ping": server keepalive heartbeat (conn.go keepalive loop). Carries
//     no other fields. Clients treat its arrival as a liveness signal for
//     stale-connection detection and otherwise ignore it; consumers that
//     switch on known types skip it for free.
type ServerFrame struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *FrameError     `json:"error,omitempty"`
	Channel string          `json:"channel,omitempty"`
	Seq     uint64          `json:"seq,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Gap     bool            `json:"gap,omitempty"`
	// GapThreads rides a Gap frame only; see Event.GapThreads.
	GapThreads []string `json:"gapThreads,omitempty"`
	// Watermark marks a cursor-only event frame; see Event.Watermark.
	Watermark bool `json:"watermark,omitempty"`
}

// FrameError is the server's RPC or session-ended error envelope. Code is
// a stable machine-readable token; Message is human-readable. We keep
// both so the frontend can switch on Code without parsing prose.
type FrameError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Reason is set only alongside ErrCodeAuthFailed, and carries the
	// stable spelling of one member of internal/identity's closed refusal
	// set. It is a plain string here on purpose: transport does not import
	// identity (that direction would pull the store in behind it), so this
	// field is carriage, and identity owns the vocabulary.
	//
	// The frontend maps it to an actionable hint in
	// frontend/src/lib/transport/authReason.ts; a code that module does not
	// know degrades to the generic message rather than showing nothing.
	//
	// Omitted on every other error, so a client that reads it as
	// "was this an auth refusal, and why" gets an unambiguous answer.
	Reason string `json:"reason,omitempty"`
	// Scope is set only alongside ErrCodeScopeRequired, and names the
	// capability the caller's session was not granted — one member of
	// scopes.go's set, `host` included (which no session can hold, and
	// which the message says so about).
	//
	// A field rather than prose to parse, for the reason Code is one: it
	// is what a client branches on to explain a disabled surface rather
	// than showing a dead control (docs/specs/remote-access.md §5
	// "Frontend capability model").
	Scope string `json:"scope,omitempty"`
	// Transfer locates recoverable ownership state without parsing prose.
	// Present only for thread_moved / thread_transfer_pending.
	Transfer *TransferRef `json:"transfer,omitempty"`
	// BackgroundAgents is set only alongside ErrCodeBackgroundAgentsRunning
	// and lists the live background agents the refused call would have
	// killed, so the caller can name them when it asks for confirmation.
	// Transport only carries it: the element shape belongs to the method
	// that refused (app.BackgroundKillAgent), and a client validates it as
	// untrusted input.
	BackgroundAgents json.RawMessage `json:"backgroundAgents,omitempty"`
	// Reserve and ResumeAt are set only alongside ErrCodeForgeRateLimited:
	// whether the forge's quota is kept for the user's own actions (a
	// background call refused under the reserve) rather than spent, and
	// when the forge may be asked again (RFC 3339). Fields for the reason
	// Scope is one: the client words the refusal from them.
	Reserve  bool   `json:"reserve,omitempty"`
	ResumeAt string `json:"resumeAt,omitempty"`
	// Detail is the diagnostic record of a method failure: present on
	// method_error, temporarily_unavailable, internal and every reviewed
	// (errorsx.Public) failure, absent on refusals the caller decides on
	// (authorization, transfers, not_found, already_handled).
	Detail *ErrorDetail `json:"detail,omitempty"`
	// Dispatch is set only by the dispatcher, on a refusal it gave before
	// any method ran: a call this computer does not have, or one whose
	// arguments it cannot read (internal/dispatchrefusal). A failure a
	// method returned never carries it, whatever its code, so a reader
	// never infers who refused.
	Dispatch *dispatchrefusal.Refusal `json:"dispatch,omitempty"`
}

// ErrorDetail identifies one failure for the person who saw it. Ref
// matches the backend log line that holds the full error, `(id: <ref>)`.
// Chain is the error's wrap layers, outermost first (errorsx.Chain).
type ErrorDetail struct {
	Ref    string   `json:"ref"`
	Method string   `json:"method"`
	At     int64    `json:"at"`
	Chain  []string `json:"chain,omitempty"`
}

type TransferRef struct {
	OperationID string `json:"operationId"`
	BackendID   string `json:"backendId"`
}

// Error codes returned on rpc responses. Stable strings so the frontend
// can branch on them without string-matching prose.
//
//   - method_not_found: dispatcher saw no registered method for the id/name.
//   - bad_params:       JSON decode failed or arity/type was wrong on input.
//   - method_error:     the registered method returned a non-nil error.
//     Wire message contains a generic prose; the full
//     error is logged server-side under a correlation id.
//   - temporarily_unavailable: the method could not complete before its
//     bounded deadline. Retrying is safe and may succeed.
//   - already_handled: the thing this call would have decided was already
//     decided, by another client or by this one. Not a failure — the
//     caller's intent is satisfied, just not by this call. Retrying can
//     never succeed.
//   - internal:         dispatcher panicked or hit an internal failure.
//     Wire message is generic; full panic + stack is
//     logged server-side under a correlation id.
//   - shutting_down:    server is mid-shutdown; this RPC was dropped.
//   - auth_failed:      the caller's session credential did not admit this
//     call. The FrameError carries a Reason naming which
//     check refused it; see the field.
//   - background_agents_running: a stop was refused before it had any
//     effect because it would kill live background agents. The FrameError
//     carries BackgroundAgents; repeating the call with confirmation
//     proceeds.
//
// Two more live in authorize.go beside the gate that produces them:
// scope_required and step_up_required (docs/specs/remote-access.md §5).
const (
	ErrCodeMethodNotFound          = "method_not_found"
	ErrCodeNotFound                = "not_found" // The method exists; its requested row does not.
	ErrCodeBadParams               = "bad_params"
	ErrCodeMethodError             = "method_error"
	ErrCodeTemporarilyUnavailable  = "temporarily_unavailable"
	ErrCodeAlreadyHandled          = "already_handled"
	ErrCodeThreadMoved             = "thread_moved"
	ErrCodeThreadTransferPending   = "thread_transfer_pending"
	ErrCodeInternal                = "internal"
	ErrCodeShuttingDown            = "shutting_down"
	ErrCodeAuthFailed              = "auth_failed"
	ErrCodeBackgroundAgentsRunning = "background_agents_running"
	// ErrCodeAssistantNameTaken refuses a title another assistant on the
	// computer holds as its name (docs/specs/standing-agents.md, "Standing
	// agent"); the message names that assistant, and a client shows it
	// where the name was typed.
	ErrCodeAssistantNameTaken = "assistant_name_taken"
	// ErrCodeAssistantSessionGone refuses a send to an assistant's thread
	// whose provider session the provider cleaned up: the assistant moves to
	// a new thread and the message waits in that thread's composer, so a
	// client does not put it back in this one's.
	ErrCodeAssistantSessionGone = "assistant_session_gone"
	// ErrCodeAssistantHandOffRunning refuses New Thread, Same Assistant
	// while the assistant's previous handoff still runs: an assistant moves
	// to one new thread at a time.
	ErrCodeAssistantHandOffRunning = "assistant_handoff_running"
	// ErrCodeAssistantDraftMoved refuses a send from an assistant's past
	// thread that consumes a draft a handoff moved to the assistant's
	// current thread: the text waits in that thread's composer, so a client
	// does not put it back in this one's.
	ErrCodeAssistantDraftMoved = "assistant_draft_moved"
	// ErrCodeForgeRateLimited is a forge call refused for its rate limit
	// (git.ForgeActionError's code for kind rate_limited); the frame
	// carries Reserve and ResumeAt.
	ErrCodeForgeRateLimited = "forge_rate_limited"
	// ErrCodeClientOverloaded refuses an RPC this connection has no slot
	// for: it already holds Config.MaxConcurrentRPCs in flight. The call
	// was never started, so a client may reissue it once one of its own
	// outstanding calls settles. The spelling is the frontend's own
	// client-side cap code (wsClient.ts), so a caller branching on it
	// reads one answer whichever side ran out of slots first.
	ErrCodeClientOverloaded = "client_overloaded"
	// ErrCodeUnknownSetting refuses a settings patch that names a key this
	// backend does not define, for every caller (host-present and remote
	// alike), before tier authorization runs.
	ErrCodeUnknownSetting = "unknown_setting"
)

// AuthFailure builds the refusal envelope for a caller whose session
// credential did not admit a call.
//
// One constructor rather than a struct literal per site, because the two
// fields are only meaningful together: a Reason on any other code is
// unreadable by the client's hint module, and an auth_failed with no
// reason degrades every refusal to the same generic prose. Building them
// apart is exactly the mistake that would ship.
//
// The message stays generic. It is the code and the reason that carry
// meaning across the wire (§ Credentials and refusal shapes in AGENTS.md).
//
// A refusal the backend cannot attribute to a session at all is NOT this:
// that is answered before the request reaches a method, with the
// unfingerprintable 404 the credential channel has always used.
func AuthFailure(reasonCode string) *FrameError {
	return &FrameError{
		Code:    ErrCodeAuthFailed,
		Message: "not authorized",
		Reason:  reasonCode,
	}
}

// ErrTemporarilyUnavailable marks a method failure as transient at the RPC
// boundary. Methods wrap this sentinel together with their concrete cause;
// the dispatcher answers with the stable code clients need to offer a
// truthful retry beside the method's own message.
var ErrTemporarilyUnavailable = errors.New("temporarily unavailable")

// ErrAlreadyHandled marks a decision another caller already made. It exists
// because one backend now serves several screens, and two of them can hold
// the same open question — an approval prompt, a queued message — and answer
// it within the same second. The backend is the single writer and one answer
// wins; the loser's call did not fail, it arrived second.
//
// The distinction is worth a code because the two outcomes want opposite
// treatment. A method_error is a problem to report and possibly retry; an
// already_handled is the state the caller wanted, reached without them, and
// the honest UI response is to drop the prompt quietly rather than to raise
// an error about a question that is no longer open. Retrying can never
// succeed, so a client must not offer it.
var ErrAlreadyHandled = errors.New("already handled")

// batchEventEntry is one event inside a batch frame. It carries the
// subset of Event fields the client needs to dispatch: channel, seq,
// data, the gap flag with its thread attribution, and the watermark
// flag. Since batch frames are spliced from pre-encoded event envelopes
// (spliceBatchFrame), each entry on the wire additionally carries an inert
// `"type":"event"` field that every consumer ignores; this struct remains
// the consumer-side parse shape (tests and the wsllauncher notification
// client decode through it).
type batchEventEntry struct {
	Channel    string          `json:"channel"`
	Seq        uint64          `json:"seq"`
	Data       json.RawMessage `json:"data"`
	Gap        bool            `json:"gap,omitempty"`
	GapThreads []string        `json:"gapThreads,omitempty"`
	Watermark  bool            `json:"watermark,omitempty"`
}

// batchFrame is the server-side envelope for coalesced event delivery.
// Produced by the per-connection coalescing writer whenever a flush
// window holds more than one event; single-event windows ship as plain
// "event" frames. Wire shape: {"type":"batch","events":[...]},
// assembled by spliceBatchFrame from per-event WireBytes rather than
// marshalled through this struct.
type batchFrame struct {
	Type   string            `json:"type"`
	Events []batchEventEntry `json:"events"`
}

// batchFramePrefix is the fixed opening of a spliced batch frame; the
// splice appends comma-joined event envelopes and closes with "]}".
const batchFramePrefix = `{"type":"` + frameTypeBatch + `","events":[`

// CapabilityNearbyPairing supports discovering and pairing computers without transferring a link.
const CapabilityNearbyPairing = "pairing.nearby.v1"

// CapabilityOwnDevices supports explicit personal membership and independent introductions.
const CapabilityOwnDevices = "own-devices.v1"
