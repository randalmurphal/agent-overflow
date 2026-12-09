package threadtools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

// thread_update and thread_group: organizing through the same bindings the
// sidebar calls, so every change shows there live.
//
// The whole patch is validated before any thread is touched, and a
// refusal is per id: one thread that cannot take the patch does not stop
// the other forty-nine, and one unreachable computer fails only its own
// ids.

type updateArgs struct {
	ThreadIDs []string        `json:"thread_ids"`
	Title     *string         `json:"title"`
	Archived  *bool           `json:"archived"`
	Pin       *string         `json:"pin"`
	Group     json.RawMessage `json:"group"`
	Placement *string         `json:"placement"`
}

type updateResult struct {
	Results []ThreadUpdateResult `json:"results"`
	Note    string               `json:"note,omitempty"`
}

func (c *session) update(ctx context.Context, raw json.RawMessage) (any, error) {
	var args updateArgs
	if err := decode(raw, &args); err != nil {
		return nil, err
	}
	patch, err := updatePatch(args)
	if err != nil {
		return nil, err
	}
	if len(args.ThreadIDs) == 0 || len(args.ThreadIDs) > MaxUpdateThreads {
		return nil, invalidf("thread_ids must name 1 to %d threads.", MaxUpdateThreads)
	}

	results := make([]ThreadUpdateResult, len(args.ThreadIDs))
	// Only the ids that resolved and passed the per-thread rules are
	// patched. slots maps each of them back to its row in results.
	var targets []Target
	var slots []int
	for index, ref := range args.ThreadIDs {
		target, err := c.resolve(ctx, ref, "")
		if err != nil {
			code, message := publicMessage(err)
			results[index] = ThreadUpdateResult{ThreadID: trim(ref), Error: message, ErrorCode: code}
			continue
		}
		id, name := c.stamp(Computer{ID: target.ComputerID, Name: target.Computer})
		results[index] = ThreadUpdateResult{ThreadID: target.ThreadID, ComputerID: id, Computer: name, Title: target.Title}
		if target.ThreadID == c.caller.ThreadID && patch.Archived != nil && *patch.Archived {
			results[index].Error = "A thread cannot archive itself."
			results[index].ErrorCode = CodeIsCaller
			continue
		}
		targets = append(targets, target)
		slots = append(slots, index)
	}

	for _, group := range groupTargetsByComputer(targets) {
		call := patch
		call.ThreadIDs = threadIDs(targets, group)
		applied, err := c.applyUpdate(ctx, group, call)
		if err != nil {
			code, message := publicMessage(err)
			for _, index := range group.indexes {
				results[slots[index]].Error, results[slots[index]].ErrorCode = message, code
			}
			continue
		}
		byID := make(map[string]ThreadUpdateResult, len(applied))
		for _, row := range applied {
			byID[row.ThreadID] = row
		}
		for _, index := range group.indexes {
			slot := slots[index]
			row, ok := byID[results[slot].ThreadID]
			if !ok {
				results[slot].Error = "That computer did not report a result for this thread."
				results[slot].ErrorCode = CodeUnreachable
				continue
			}
			results[slot].Updated, results[slot].Error, results[slot].ErrorCode = row.Updated, row.Error, row.ErrorCode
			results[slot].WorkersNotArchived = row.WorkersNotArchived
			if row.Title != "" {
				results[slot].Title = row.Title
			}
		}
	}

	return updateResult{Results: results, Note: updateNote(results)}, nil
}

// updateNote explains the errors and workers in results. An error on a row
// that was not updated is a refusal; on an updated row it is an archive
// whose cleanup did not finish, which the user should hear about.
func updateNote(results []ThreadUpdateResult) string {
	var notes []string
	if slices.ContainsFunc(results, func(row ThreadUpdateResult) bool { return row.Error != "" && !row.Updated }) {
		notes = append(notes, "One or more threads were refused and left untouched; each says why. The others were updated.")
	}
	if slices.ContainsFunc(results, func(row ThreadUpdateResult) bool { return row.Error != "" && row.Updated }) {
		notes = append(notes, "An updated thread with an error was archived, but something it ran may still be running or open; tell the user what its error says.")
	}
	var open, pending bool
	for _, row := range results {
		for _, worker := range row.WorkersNotArchived {
			pending = pending || worker.Pending
			open = open || !worker.Pending
		}
	}
	if open {
		notes = append(notes, "Some archived threads have workers that could not be archived and are still open; workers_not_archived names them and why. Archive them again once the reason is gone.")
	}
	if pending {
		notes = append(notes, "Some workers on other computers, marked pending in workers_not_archived, have not taken the archive yet; it is sent again until they do.")
	}
	return strings.Join(notes, " ")
}

// updatePatch validates the whole patch once. group and pin may come
// together: the group move applies first, so the pin lands inside the new
// group.
func updatePatch(args updateArgs) (UpdateCall, error) {
	patch := UpdateCall{Archived: args.Archived}
	if args.Title != nil {
		title := trim(*args.Title)
		if title == "" {
			return UpdateCall{}, invalidf("title is trimmed, and an empty title is refused. Omit title to leave it alone.")
		}
		if utf8.RuneCountInString(title) > MaxTitleRunes {
			return UpdateCall{}, invalidf("title must be at most %d characters.", MaxTitleRunes)
		}
		patch.Title = &title
	}
	if args.Pin != nil {
		pin := trim(*args.Pin)
		if !slices.Contains([]string{PinFront, PinBack, PinNone}, pin) {
			return UpdateCall{}, invalidf("pin must be front, back or none.")
		}
		patch.Pin = &pin
	}
	if len(args.Group) > 0 {
		group, err := decodeNullableString(args.Group, "group")
		if err != nil {
			return UpdateCall{}, err
		}
		patch.Group = group
	}
	if args.Placement != nil {
		placement := trim(*args.Placement)
		if placement == "" {
			return UpdateCall{}, invalidf("placement must be owned, grouped or standalone.")
		}
		if err := checkPlacement(placement, patch.Group); err != nil {
			return UpdateCall{}, err
		}
		patch.Placement = &placement
	}
	if !patch.Patched() {
		return UpdateCall{}, invalidf("Set at least one of title, archived, pin, group or placement.")
	}
	return patch, nil
}

// decodeNullableString tells an explicit null apart from an absent field.
// For group they mean different things: null ungroups, absent leaves the
// group alone.
func decodeNullableString(raw json.RawMessage, field string) (*string, error) {
	text := strings.TrimSpace(string(raw))
	if text == "null" {
		empty := ""
		return &empty, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, invalidf("%s must be a string or null.", field)
	}
	value = trim(value)
	if value == "" {
		return nil, invalidf("%s cannot be blank. Pass null to ungroup.", field)
	}
	if utf8.RuneCountInString(value) > MaxTitleRunes {
		return nil, invalidf("%s must be at most %d characters.", field, MaxTitleRunes)
	}
	return &value, nil
}

func (c *session) applyUpdate(ctx context.Context, group targetGroup, call UpdateCall) ([]ThreadUpdateResult, error) {
	if group.local {
		report, err := c.app.UpdateThreads(ctx, c.caller, call)
		if err != nil {
			return nil, err
		}
		return report.Results, nil
	}
	peer, err := c.app.Peer(ctx, group.computer.ID)
	if err != nil {
		return nil, err
	}
	raw, err := marshalUpdate(call)
	if err != nil {
		return nil, err
	}
	answer, err := peer.Invoke(ctx, "thread_update", raw)
	if err != nil {
		return nil, err
	}
	var result updateResult
	if err := peerResult(answer, &result); err != nil {
		return nil, err
	}
	return result.Results, nil
}

func marshalUpdate(call UpdateCall) (json.RawMessage, error) {
	fields := map[string]any{"thread_ids": call.ThreadIDs}
	if call.Title != nil {
		fields["title"] = *call.Title
	}
	if call.Archived != nil {
		fields["archived"] = *call.Archived
	}
	if call.Pin != nil {
		fields["pin"] = *call.Pin
	}
	if call.Group != nil {
		if *call.Group == "" {
			fields["group"] = nil
		} else {
			fields["group"] = *call.Group
		}
	}
	if call.Placement != nil {
		fields["placement"] = *call.Placement
	}
	return json.Marshal(fields)
}

type groupArgs struct {
	Group      string `json:"group"`
	GroupID    string `json:"group_id"`
	ProjectID  string `json:"project_id"`
	ComputerID string `json:"computer_id"`
	Rename     string `json:"rename"`
	Delete     bool   `json:"delete"`
}

type groupResult struct {
	GroupReport
	Note string `json:"note,omitempty"`
}

func (c *session) group(ctx context.Context, raw json.RawMessage) (any, error) {
	var args groupArgs
	if err := decode(raw, &args); err != nil {
		return nil, err
	}
	if err := c.computerArg(&args.ComputerID); err != nil {
		return nil, err
	}
	call := GroupCall{
		Group:     trim(args.Group),
		GroupID:   trim(args.GroupID),
		ProjectID: trim(args.ProjectID),
		Rename:    trim(args.Rename),
		Delete:    args.Delete,
	}
	if count := countSet(call.Group != "", call.GroupID != ""); count != 1 {
		return nil, invalidf("Name the group with group plus project_id, or with group_id. This call passed %d of the two.", count)
	}
	if count := countSet(call.Rename != "", call.Delete); count != 1 {
		return nil, invalidf("Pass exactly one of rename or delete. This call passed %d.", count)
	}
	if call.Rename != "" && utf8.RuneCountInString(call.Rename) > MaxTitleRunes {
		return nil, invalidf("rename must be at most %d characters.", MaxTitleRunes)
	}

	computer, local, err := c.findComputer(args.ComputerID)
	if err != nil {
		return nil, err
	}
	project, err := c.projectArg(ctx, computer, local, call.ProjectID)
	if err != nil {
		return nil, err
	}
	call.ProjectID = project
	report, err := c.applyGroup(ctx, computer, local, call)
	if err != nil {
		return nil, err
	}
	report.ComputerID, report.Computer = c.stamp(computer)
	result := groupResult{GroupReport: report}
	if report.Action == "deleted" {
		result.Note = "Its threads were ungrouped, not deleted, exactly as the sidebar does it."
	}
	return result, nil
}

func (c *session) applyGroup(ctx context.Context, computer Computer, local bool, call GroupCall) (GroupReport, error) {
	if local {
		return c.app.UpdateGroup(ctx, c.caller, call)
	}
	peer, err := c.app.Peer(ctx, computer.ID)
	if err != nil {
		return GroupReport{}, err
	}
	raw, err := json.Marshal(call)
	if err != nil {
		return GroupReport{}, err
	}
	answer, err := peer.Invoke(ctx, "thread_group", raw)
	if err != nil {
		return GroupReport{}, err
	}
	var result groupResult
	if err := peerResult(answer, &result); err != nil {
		return GroupReport{}, err
	}
	return result.GroupReport, nil
}
