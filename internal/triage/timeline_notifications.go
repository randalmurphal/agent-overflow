package triage

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
)

type timelineNotificationMeta struct {
	Kind    string `json:"kind"`
	Title   string `json:"title"`
	Details string `json:"details"`
}

// handleTodoUpdate routes EventTodoUpdate (Claude TodoWrite reroute,
// Codex turn/plan/updated) to the frontend and to the thread's own
// `live_todo` column, without persisting a timeline notification row —
// a todo list is state about the conversation, not an entry in it. SQLite
// IS its source of truth (migration v65): the list outlives the provider
// session that reported it and the app process that received it, which is
// what a user working through an unfinished list expects. ThreadPane
// remains only the visible projection. See TodoUpdateEvent /
// ActivityRailTodosBody.svelte for the rendering side.
//
// Clearing is delegated to projectTodoSnapshot: an empty list clears the
// column AND emits an empty provider:todo_update when something was stored,
// so a live pane (which holds the last list in memory and only re-reads the
// backend copy on refresh) drops it too. See that function for the gating
// rationale.
func (r *Router) handleTodoUpdate(evt provider.ProviderEvent) error {
	steps := decodeTodoSteps(evt.Meta)
	return r.projectTodoSnapshot(evt.ThreadID, steps, eventTimestampMillis(evt))
}

// projectTodoSnapshot is the shared write-path for all producers of the
// activity-rail todo list (Codex update_plan, legacy Claude TodoWrite,
// new Claude Task* family). Empty steps clears the stored list AND emits an
// empty provider:todo_update so a live pane drops it — but only when
// something was actually stored. A pane holds the last non-empty list in
// process memory and only re-reads the backend copy on refresh, so
// "absence" alone leaves a cleared list frozen on screen until reload
// (the 2026-06-14 Task* delete-to-empty incident: deletes arrive one at a
// time and the final one empties the map). Gating the emit on a stored list
// keeps a malformed/empty wire payload from spawning a no-op clear when
// nothing was showing. Callers do NOT re-dispatch a synthetic
// EventTodoUpdate through Handle; that would re-fire the stopped-thread
// check, api-retry forward-progress check, and the test-only eventHook.
//
// The store write happens BEFORE the emit so a refresh racing the push can
// never read a list older than the frame it just saw — except when the write
// itself failed, in which case the pane briefly shows a list a refresh would
// roll back; the error is returned so the caller reports it. A failed SET
// still emits because the live pane is the thing the user is looking at, and
// stalling it on a persistence failure trades a visible feature for an
// invisible one. A failed CLEAR emits too: the gate's question is really "is
// a pane showing something", the store's "was anything stored" is only a
// proxy for it, and a call that failed answered nothing — dropping the
// pane's list is the recoverable guess (a refresh restores whatever the
// column really holds), while staying silent over a stored list would leave
// the pane showing it until a refresh. Store failures leave exactly one
// residue each way, both bounded by the next refresh or report: a failed SET
// can leave a pane showing a list over an empty column (and a later
// trivially-successful clear of that empty column stays silent — the
// refresh, not the gate, is what heals that pane), and a failed CLEAR
// leaves the column holding a list the provider deleted, which refreshes
// re-serve until the next report overwrites it. Neither residue is silent:
// the error reaches the caller both times.
func (r *Router) projectTodoSnapshot(threadID string, steps []TodoStep, updatedAt int64) error {
	if r == nil || threadID == "" {
		return nil
	}
	if r.store == nil {
		// Storeless routers exist only in tests (same guard as the other
		// store-touching triage paths). Nothing can persist and nothing can
		// answer "was anything stored", so a list still reaches live panes
		// and a clear stays silent.
		if len(steps) > 0 {
			r.emit(TodoUpdateChannel.With(TodoUpdateEvent{ThreadID: threadID, Steps: steps}))
		}
		return nil
	}
	if len(steps) == 0 {
		existed, err := r.store.ClearThreadLiveTodo(threadID)
		if existed || err != nil {
			// Explicit empty slice (not nil) so the wire carries [] and honors
			// the non-nullable TodoUpdateEvent.steps type the frontend declares.
			r.emit(TodoUpdateChannel.With(TodoUpdateEvent{ThreadID: threadID, Steps: []TodoStep{}}))
		}
		return err
	}
	storeErr := r.store.SetThreadLiveTodo(threadID, storeLiveTodo(steps, updatedAt))
	r.emit(TodoUpdateChannel.With(TodoUpdateEvent{
		ThreadID: threadID,
		Steps:    steps,
	}))
	return storeErr
}

// storeLiveTodo converts the wire step shape into the persisted one. The
// fields map 1:1 — the two types exist separately only because the wire shape
// is triage's and the column shape is the store's.
func storeLiveTodo(steps []TodoStep, updatedAt int64) store.ThreadLiveTodo {
	stored := store.ThreadLiveTodo{
		Steps:     make([]store.ThreadLiveTodoStep, 0, len(steps)),
		UpdatedAt: updatedAt,
	}
	for _, step := range steps {
		stored.Steps = append(stored.Steps, store.ThreadLiveTodoStep{
			Step:   step.Step,
			Status: step.Status,
			ID:     step.ID,
			Owner:  step.Owner,
		})
	}
	return stored
}

// decodeTodoSteps reads the wire-shaped {plan: [{step, status}]}
// payload off EventTodoUpdate.Meta. Empty steps and unmarshal failures
// produce nil so callers can `if len(...) == 0 { drop }` uniformly.
//
// Bounds the wire input on two axes so a misbehaving provider can't
// stuff the per-event WS payload (and the per-pane snapshot held in
// frontend memory): step count is capped at maxTodoSteps; per-step
// text is truncated via truncateRunes. Same shape as the
// addHookNotificationMeta path that bounds hook entries / runes.
func decodeTodoSteps(raw json.RawMessage) []TodoStep {
	if len(raw) == 0 {
		return nil
	}
	var decoded struct {
		Plan []struct {
			Step   string `json:"step"`
			Status string `json:"status"`
			ID     string `json:"id"`
			Owner  string `json:"owner"`
		} `json:"plan"`
	}
	if json.Unmarshal(raw, &decoded) != nil {
		return nil
	}
	steps := make([]TodoStep, 0, min(len(decoded.Plan), maxTodoSteps))
	for _, item := range decoded.Plan {
		if len(steps) >= maxTodoSteps {
			break
		}
		step := truncateRunes(strings.TrimSpace(item.Step), maxTodoStepRunes)
		if step == "" {
			continue
		}
		steps = append(steps, TodoStep{
			Step: step,
			// Status is an enum on every known wire (pending / inProgress /
			// completed), but it arrives provider-controlled like the other
			// fields and the cap is what makes that a fact about the blob
			// rather than about the provider's good behavior.
			Status: truncateRunes(strings.TrimSpace(item.Status), maxTodoStatusRunes),
			ID:     truncateRunes(strings.TrimSpace(item.ID), maxTodoIDRunes),
			Owner:  truncateRunes(strings.TrimSpace(item.Owner), maxTodoOwnerRunes),
		})
	}
	return steps
}

func (r *Router) handleTimelineNotification(evt provider.ProviderEvent) error {
	meta := decodeTimelineNotificationMeta(evt.Meta)
	summary := strings.TrimSpace(evt.Content)
	if summary == "" {
		summary = strings.TrimSpace(meta.Title)
	}
	// Claude's permission notices compose their sentence in the parser and
	// carry no `title`, so the generic "Provider notification" placeholder
	// would swallow the one thing the row exists to say.
	var notice permissionNoticeMeta
	isPermissionNotice := isPermissionNoticeKind(meta.Kind)
	if isPermissionNotice {
		if len(evt.Meta) > 0 {
			if err := json.Unmarshal(evt.Meta, &notice); err != nil {
				slog.Warn("internal/triage: decode timeline_notifications JSON", "error", err)
			}
		}
		if summary == "" {
			summary = permissionNoticeSummaryFallback(notice)
		}
	}
	if summary == "" {
		summary = "Provider notification"
	}
	isDenial := isPermissionNotice && meta.Kind == permissionDeniedNotificationKind
	var deniedTool store.Item
	deniedToolFound := false
	if isDenial {
		// A subagent's denial belongs to that subagent: the notice takes
		// the denied tool row's scope (deniedToolCallScope).
		deniedTool, deniedToolFound = r.lookupDeniedToolCall(evt.ThreadID, notice)
		evt.ParentToolUseID = deniedToolCallScope(evt, deniedTool, deniedToolFound)
	}
	if err := r.persistTimelineNotification(evt, meta.Kind, summary); err != nil {
		return err
	}
	// The notice row is the durable record; the tool_call annotation is
	// the cross-reference. Order matters: the row must exist before the
	// chip points at it.
	if isDenial {
		r.annotateDeniedToolCall(evt, notice, deniedTool, deniedToolFound)
	}
	return nil
}

func (r *Router) persistTimelineNotification(evt provider.ProviderEvent, notificationKind, summary string) error {
	turnIndex := r.timelineNotificationTurnIndex(evt)
	itemID := eventItemID(evt)
	if strings.TrimSpace(itemID) == "" {
		id, release, err := r.reserveItemID(evt.ThreadID, func() string {
			return NotificationItemID(turnIndex, r.nextNotificationSequence(evt.ThreadID, turnIndex))
		})
		defer release()
		itemID = id
		if err != nil {
			r.reportUnsavedRow(r.timelineNotificationItem(evt, itemID, notificationKind, summary), err)
			return err
		}
	}
	_, err := r.persistTimelineNotificationWithID(evt, itemID, notificationKind, summary)
	return err
}

// persistTimelineNotificationWithID is the explicit-id variant. Used
// by callers (handleSessionDied) that need a deterministic id rather
// than the per-thread counter fallback so that re-emitted events
// upsert in place instead of producing duplicate rows.
//
// firstReport is true unless a saved row with this id already existed, so
// callers fire their side effects once per event. It answers whether the
// event was reported before, not whether this write succeeded: a refused
// write still returns true with its error, and its row reaches the unsaved
// row observer, so a death the store cannot record is still announced. A
// failed lookup cannot tell, and reads as a first report.
func (r *Router) persistTimelineNotificationWithID(evt provider.ProviderEvent, itemID, notificationKind, summary string) (bool, error) {
	item := r.timelineNotificationItem(evt, itemID, notificationKind, summary)
	existing, found, err := r.store.GetThreadItem(evt.ThreadID, item.ID)
	if err != nil {
		err = fmt.Errorf("timeline notification existing lookup %s: %w", item.ID, err)
		r.reportUnsavedRow(item, err)
		return true, err
	}
	if found {
		item.CreatedAt = existing.CreatedAt
		item.ItemIndex = existing.ItemIndex
		item.PayloadID = existing.PayloadID
	}
	return !found, r.persistItem(item, nil)
}

// timelineNotificationTurnIndex is the turn a system-row (notification,
// command result, session death) belongs to: the thread's current turn,
// or the LAUNCH's turn for a row scoped to a subagent (invariant 10 —
// the two differ once a detached agent's transcript is replayed after
// the main turn moved on). 0 when no turn can be resolved, matching every
// other timeline-notification writer.
// timelineNotificationItem is the notification row of evt under itemID.
func (r *Router) timelineNotificationItem(evt provider.ProviderEvent, itemID, notificationKind, summary string) store.Item {
	notificationKind = strings.TrimSpace(notificationKind)
	if notificationKind == "" {
		notificationKind = "notification"
	}
	now := eventTimestampMillis(evt)
	return store.Item{
		ID:        itemID,
		ThreadID:  evt.ThreadID,
		TurnIndex: r.timelineNotificationTurnIndex(evt),
		Kind:      itemKindNotification,
		Role:      "system",
		Status:    statusCompleted,
		Summary:   strings.TrimSpace(summary),
		ParentID:  eventParentID(evt),
		ToolName:  notificationKind,
		Meta:      sanitizedTimelineNotificationMeta(notificationKind, summary, evt.Meta),
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func (r *Router) timelineNotificationTurnIndex(evt provider.ProviderEvent) int {
	turnIndex, err := r.turnIndexForEvent(evt)
	if err == nil {
		return turnIndex
	}
	return 0
}

func decodeTimelineNotificationMeta(raw json.RawMessage) timelineNotificationMeta {
	if len(raw) == 0 {
		return timelineNotificationMeta{}
	}
	var decoded timelineNotificationMeta
	if err := json.Unmarshal(raw, &decoded); err != nil {
		slog.Warn("internal/triage: decode timeline_notifications JSON", "error", err)
	}
	return decoded
}

func (r *Router) nextNotificationSequence(threadID string, turnIndex int) int {
	return r.nextScopeSequence(threadID, turnIndex, "notification")
}

// nextScopeSequence allocates the next id ordinal for one (thread, turn,
// label) namespace. Id-allocating counter: swept by CleanupThread, never at a
// turn boundary, so its ids are built through reserveItemID.
func (r *Router) nextScopeSequence(threadID string, turnIndex int, label string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := scopeCounterKey(turnIndex, label)
	st := r.state(threadID)
	if st.timelineSeqByScope == nil {
		st.timelineSeqByScope = make(map[string]int)
	}
	seq := st.timelineSeqByScope[key]
	st.timelineSeqByScope[key] = seq + 1
	return seq
}

// NotificationItemID is the id of a timeline `notification` row that
// carried no provider id of its own: the Nth notification of a turn.
func NotificationItemID(turnIndex, seq int) string {
	return fmt.Sprintf("notification:%d:%d", turnIndex, seq)
}

func sanitizedTimelineNotificationMeta(notificationKind, summary string, raw json.RawMessage) string {
	notificationKind = strings.TrimSpace(notificationKind)
	if notificationKind == "" {
		notificationKind = "notification"
	}
	meta := map[string]any{
		"kind":  notificationKind,
		"title": strings.TrimSpace(summary),
	}

	switch notificationKind {
	case "hook":
		addHookNotificationMeta(meta, raw)
	case sessionDiedNotificationKind:
		addSessionDiedNotificationMeta(meta, raw)
	case modelRefusalFallbackNotificationKind, modelAvailabilityFallbackKind, modelConsentFallbackKind:
		addModelFallbackNotificationMeta(meta, raw)
	case permissionDeniedNotificationKind, permissionRetryNotificationKind:
		addPermissionNoticeMeta(meta, raw)
	case backgroundWakeNotificationKind:
		addBackgroundWakeNotificationMeta(meta, raw)
	case abandonedBlocksNotificationKind:
		addAbandonedBlocksNotificationMeta(meta, raw)
	case trackerWriteNotificationKind:
		addTrackerWriteNotificationMeta(meta, raw)
	case timeDraftNotificationKind:
		addTimeDraftNotificationMeta(meta, raw)
	case timePostNotificationKind:
		addTimePostNotificationMeta(meta, raw)
	}

	encoded, err := json.Marshal(meta)
	if err != nil {
		return `{}`
	}
	return string(encoded)
}

// trackerWriteNotificationKind is the row of a tracker tools call that
// created or changed tickets, which the app writes once per call: each
// ticket by the connection and issue that open it, its key and title, and
// the steps applied.
const trackerWriteNotificationKind = "tracker_write"

// The bounds of a tracker write row, persisted from the app's input: a
// call changes at most 20 tickets, each with a few steps.
const (
	maxTrackerWriteTickets = 20
	maxTrackerWriteSteps   = 40
	maxTrackerWriteRunes   = 300
)

func addTrackerWriteNotificationMeta(meta map[string]any, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var row struct {
		Created bool `json:"created"`
		Tickets []struct {
			Connection string   `json:"connection"`
			Issue      string   `json:"issue"`
			Key        string   `json:"key"`
			Title      string   `json:"title"`
			Applied    []string `json:"applied"`
		} `json:"tickets"`
	}
	if json.Unmarshal(raw, &row) != nil {
		return
	}
	cut := func(s string) string { return truncateRunes(strings.TrimSpace(s), maxTrackerWriteRunes) }
	tickets := make([]map[string]any, 0, min(len(row.Tickets), maxTrackerWriteTickets))
	for _, t := range row.Tickets[:min(len(row.Tickets), maxTrackerWriteTickets)] {
		applied := make([]string, 0, min(len(t.Applied), maxTrackerWriteSteps))
		for _, step := range t.Applied[:min(len(t.Applied), maxTrackerWriteSteps)] {
			applied = append(applied, cut(step))
		}
		tickets = append(tickets, map[string]any{
			"connection": cut(t.Connection), "issue": cut(t.Issue), "key": cut(t.Key), "title": cut(t.Title), "applied": applied,
		})
	}
	meta["tickets"] = tickets
	if row.Created {
		meta["created"] = true
	}
}

// timeDraftNotificationKind is the row of a time_draft call that changed
// the user's time draft, which the app writes once per call: the call
// that names its entries, their connection and days. The entries are
// read live by the call (app ThreadTimeEntries); the row is never
// rewritten.
const timeDraftNotificationKind = "time_draft"

// maxTimeDraftDays bounds a time draft row's days, persisted from the
// app's input: a draft covers at most 31 days.
const maxTimeDraftDays = 31

func addTimeDraftNotificationMeta(meta map[string]any, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var row struct {
		Call       string   `json:"call"`
		Connection string   `json:"connection"`
		Days       []string `json:"days"`
	}
	if json.Unmarshal(raw, &row) != nil {
		return
	}
	cut := func(s string) string { return truncateRunes(strings.TrimSpace(s), maxTrackerWriteRunes) }
	days := make([]string, 0, min(len(row.Days), maxTimeDraftDays))
	for _, d := range row.Days[:min(len(row.Days), maxTimeDraftDays)] {
		days = append(days, cut(d))
	}
	meta["call"], meta["connection"], meta["days"] = cut(row.Call), cut(row.Connection), days
}

// timePostNotificationKind is the row of a time_draft post that ran,
// which the app writes once per call with the count it ended with: the
// call, the connections it posted on, its days, how many of the entries
// the approval offered were logged, and how many of those may have been.
// It is never rewritten.
const timePostNotificationKind = "time_post"

// maxTimePostConnections bounds a time post row's connections, persisted
// from the app's input: one per Jira connection on.
const maxTimePostConnections = 20

func addTimePostNotificationMeta(meta map[string]any, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var row struct {
		Call        string   `json:"call"`
		Connections []string `json:"connections"`
		Days        []string `json:"days"`
		Posted      int      `json:"posted"`
		Of          int      `json:"of"`
		Uncertain   int      `json:"uncertain"`
	}
	if json.Unmarshal(raw, &row) != nil {
		return
	}
	cut := func(s string) string { return truncateRunes(strings.TrimSpace(s), maxTrackerWriteRunes) }
	list := func(in []string, most int) []string {
		out := make([]string, 0, min(len(in), most))
		for _, v := range in[:min(len(in), most)] {
			out = append(out, cut(v))
		}
		return out
	}
	meta["call"], meta["connections"], meta["days"] = cut(row.Call), list(row.Connections, maxTimePostConnections), list(row.Days, maxTimeDraftDays)
	meta["posted"], meta["of"] = max(row.Posted, 0), max(row.Of, 0)
	if row.Uncertain > 0 {
		meta["uncertain"] = row.Uncertain
	}
}

// backgroundWakeNotificationKind is the row for a Monitor event that
// started a turn on an idle session (Claude, claude-wire.md §E7): the
// summary names the task, `detail` holds its event line.
const backgroundWakeNotificationKind = "background_wake"

// maxBackgroundWakeDetailRunes bounds `detail` here too: the provider
// truncates it, but the row is persisted from wire input.
const maxBackgroundWakeDetailRunes = 2000

func addBackgroundWakeNotificationMeta(meta map[string]any, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var wake struct {
		Detail string `json:"detail"`
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal(raw, &wake) != nil {
		return
	}
	if value := truncateRunes(strings.TrimSpace(wake.Detail), maxBackgroundWakeDetailRunes); value != "" {
		meta["detail"] = value
	}
	if value := strings.TrimSpace(wake.TaskID); value != "" {
		meta["taskId"] = value
	}
}

func addModelFallbackNotificationMeta(meta map[string]any, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var fallback modelFallbackMeta
	if json.Unmarshal(raw, &fallback) != nil {
		return
	}
	if value := strings.TrimSpace(fallback.OriginalModel); value != "" {
		meta["originalModel"] = value
	}
	if value := strings.TrimSpace(fallback.FallbackModel); value != "" {
		meta["fallbackModel"] = value
	}
	if value := strings.TrimSpace(fallback.Reason); value != "" {
		meta["reason"] = value
	}
	if value := strings.TrimSpace(fallback.Category); value != "" {
		meta["category"] = value
	}
	if value := strings.TrimSpace(fallback.Explanation); value != "" {
		meta["explanation"] = value
	}
	if value := strings.TrimSpace(fallback.Trigger); value != "" {
		meta["trigger"] = value
	}
	if value := strings.TrimSpace(fallback.RefusedUserMessageUUID); value != "" {
		meta["refusedUserMessageUuid"] = value
	}
	// model_consent_fallback's own pair. Without them the consent row cannot
	// say whether the switch was permanent, which is the whole difference
	// between "for this turn" and "this is your default now".
	if value := strings.TrimSpace(fallback.Choice); value != "" {
		meta["choice"] = value
	}
	if fallback.PersistedAsDefault {
		meta["persistedAsDefault"] = true
	}
}

// addSessionDiedNotificationMeta forwards the wire ProcessExitInfo
// (reason / exitCode / signal) onto the notification's meta so the
// frontend's SessionDiedNotification component can render the exit
// detail without a second decode hop. The wire shape comes from
// provider.MarshalProcessExitMeta — keep the JSON tags aligned.
func addSessionDiedNotificationMeta(meta map[string]any, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var info provider.ProcessExitInfo
	if json.Unmarshal(raw, &info) != nil {
		return
	}
	if reason := strings.TrimSpace(info.Reason); reason != "" {
		meta["reason"] = reason
	}
	if info.ExitCode != 0 {
		meta["exitCode"] = info.ExitCode
	}
	if signal := strings.TrimSpace(info.Signal); signal != "" {
		meta["signal"] = signal
	}
	if tail := strings.TrimSpace(info.StderrTail); tail != "" {
		meta["stderrTail"] = tail
	}
}

func addHookNotificationMeta(meta map[string]any, raw json.RawMessage) {
	var decoded struct {
		Run struct {
			EventName string `json:"eventName"`
			Status    string `json:"status"`
			Entries   []struct {
				Kind string `json:"kind"`
				Text string `json:"text"`
			} `json:"entries"`
		} `json:"run"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &decoded) != nil {
		return
	}
	run := map[string]any{}
	if eventName := strings.TrimSpace(decoded.Run.EventName); eventName != "" {
		run["eventName"] = eventName
	}
	if status := strings.TrimSpace(decoded.Run.Status); status != "" {
		run["status"] = status
	}
	entries := make([]map[string]string, 0, min(len(decoded.Run.Entries), maxTimelineHookEntries))
	for _, entry := range decoded.Run.Entries {
		if len(entries) >= maxTimelineHookEntries {
			break
		}
		text := truncateRunes(strings.TrimSpace(entry.Text), maxTimelineHookEntryRunes)
		if text == "" {
			continue
		}
		entries = append(entries, map[string]string{
			"kind": strings.TrimSpace(entry.Kind),
			"text": text,
		})
	}
	if len(entries) > 0 {
		run["entries"] = entries
	}
	if len(run) > 0 {
		meta["run"] = run
	}
}

const (
	maxTimelineHookEntries    = 8
	maxTimelineHookEntryRunes = 300
	// Bounds on EventTodoUpdate inputs. The panel itself truncates the
	// rendered list to 5 with a Show-more reveal; these caps are the
	// outer safety net so a provider that ships a multi-MB plan can't
	// blow up the WS payload or the pane snapshot.
	maxTodoSteps       = 256
	maxTodoStepRunes   = 300
	maxTodoOwnerRunes  = 64
	maxTodoIDRunes     = 64
	maxTodoStatusRunes = 32
)

func truncateRunes(value string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	// Fast path: byte length is an upper bound on rune count, so the
	// great majority of inputs return without allocating []rune.
	if len(value) <= maxRunes {
		return value
	}
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes]) + "..."
}
