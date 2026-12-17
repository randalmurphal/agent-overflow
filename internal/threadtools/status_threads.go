package threadtools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"agent-overflow/internal/errorsx"
)

// statusThreads answers the thread_ids half of thread_status: a snapshot
// of each thread's live state. A thread is addressed by its id wherever it
// lives, so the ids are resolved first and then grouped by the computer
// that holds them: this computer's are read here, and each other computer's
// are forwarded to it as one thread_status read of its own. The references
// are resolved together under one ResolutionTimeout, so computers that do
// not answer cost the call one lookup deadline however many references they
// leave open, and rows come back in the order the call listed them.
//
// The call returns what it observed. A reference whose lookup a computer
// did not answer reads unresolved beside the threads that resolved, and on
// the computer a read was forwarded to, a thread that left it since the
// caller resolved it reads as gone (unresolvedRow). The call fails only
// when nothing answered.
func (c *session) statusThreads(ctx context.Context, args statusArgs) (any, error) {
	// rows holds each reference's row, in the order the call listed them,
	// whichever computer answered for it.
	rows := make([]ThreadState, len(args.ThreadIDs))
	targets := make([]Target, 0, len(args.ThreadIDs))
	slots := make([]int, 0, len(args.ThreadIDs))
	ids := make([]string, 0, len(args.ThreadIDs))
	var failures []errorRow
	var refusal error
	gone, unresolved := false, false
	type lookup struct {
		target Target
		err    error
	}
	lookups := concurrently(ctx, ResolutionTimeout, args.ThreadIDs, func(ctx context.Context, ref string) lookup {
		target, err := c.resolve(ctx, ref, "")
		return lookup{target: target, err: err}
	})
	for index, ref := range args.ThreadIDs {
		target, err := lookups[index].target, lookups[index].err
		if err == nil {
			if target.ThreadID == c.caller.ThreadID {
				return nil, publicf(CodeSelfSend, "A thread cannot read its own status here. Read the threads you started, or use thread_remind to wake yourself later.")
			}
			targets = append(targets, target)
			slots = append(slots, index)
			ids = append(ids, target.ThreadID)
			continue
		}
		row, silent, kept := c.unresolvedRow(ctx, ref, err)
		if !kept {
			return nil, err
		}
		rows[index] = row
		ids = append(ids, ref)
		if row.State == StateUnresolved {
			unresolved = true
			refusal = cmp.Or(refusal, err)
			for _, computer := range silent {
				failures = addFailure(failures, computer, err)
			}
		} else {
			gone = true
		}
	}
	if duplicate, found := dedupe(ids); found {
		return nil, invalidf("thread %s is listed twice. Each thread may appear once per call.", duplicate)
	}
	read := readThreads{}
	switch {
	case len(targets) > 0:
		var err error
		if read, err = c.readThreadGroups(ctx, targets, groupTargetsByComputer(targets)); err != nil {
			return nil, err
		}
	case !gone:
		return nil, refusal
	}
	byID := make(map[string]ThreadState, len(read.threads))
	for _, state := range read.threads {
		byID[state.ThreadID] = state
	}
	for position, index := range slots {
		if state, found := byID[targets[position].ThreadID]; found {
			rows[index] = state
		}
	}
	result := statusResult{Errors: failures}
	for _, failure := range read.failures {
		result.Errors = addFailureRow(result.Errors, failure)
	}
	for _, row := range rows {
		if row.ThreadID == "" {
			continue
		}
		// Resting is derived here from the state and what the thread still
		// waits on, so a row cannot report a restedness that disagrees with
		// them.
		row.Resting = Rests(row)
		result.Threads = append(result.Threads, row)
	}
	if len(read.failures) > 0 {
		result.Note = appendNote(result.Note, "A computer under errors did not answer, so its threads read unavailable; the other threads are as their computers reported them.")
	}
	if unresolved {
		result.Note = appendNote(result.Note, "A reference that reads unresolved matched nothing on the computers that answered, and a computer under errors did not answer its lookup, so the thread may be there.")
	}
	return result, nil
}

// unresolvedRow reads a reference whose lookup failed as a row of its own
// when the failure is something observed rather than a mistake in the
// call. A computer that did not answer the lookup (unansweredLookup) leaves
// the reference unresolved, under its owner only when a recorded move or
// the caller named one, and is returned for errors. On the computer a read
// was forwarded to, a thread that is no longer there (deleted, or moved
// away) is the reason on its row. Anything else is the call's refusal.
func (c *session) unresolvedRow(ctx context.Context, ref string, err error) (row ThreadState, silent []Computer, kept bool) {
	var lookup *unansweredLookup
	if errors.As(err, &lookup) {
		row = FailedRow(ref, err)
		row.State = StateUnresolved
		if lookup.owner != nil {
			row.ComputerID, row.Computer = c.stamp(*lookup.owner)
		}
		return row, lookup.computers, true
	}
	// The computer that asked resolved the thread here a moment ago.
	if code, _, _ := errorsx.PublicDetails(err); code == CodeNotFound && Forwarded(ctx) {
		return FailedRow(ref, err), nil, true
	}
	return ThreadState{}, nil, false
}

// addFailure names computer under errors once, with the first reason it
// failed.
func addFailure(failures []errorRow, computer Computer, err error) []errorRow {
	return addFailureRow(failures, newErrorRow(computer, err))
}

func addFailureRow(failures []errorRow, failure errorRow) []errorRow {
	if slices.ContainsFunc(failures, func(row errorRow) bool { return row.ComputerID == failure.ComputerID }) {
		return failures
	}
	return append(failures, failure)
}

// threadIDs reads one group's thread ids out of the targets it indexes.
func threadIDs(targets []Target, group targetGroup) []string {
	ids := make([]string, 0, len(group.indexes))
	for _, index := range group.indexes {
		ids = append(ids, targets[index].ThreadID)
	}
	return ids
}

// threadGroupRead is one group's half of the call.
type threadGroupRead struct {
	threads []ThreadState
	err     error
}

// readThreads is what a read over several computers observed: every
// thread that was read, and the computers that did not answer, whose
// threads read StateUnavailable.
type readThreads struct {
	threads  []ThreadState
	failures []errorRow
}

// readThreadGroups reads every group at once, each bounded by its own
// computer's call timeout, so one unreachable computer costs the call
// only its own threads. A group that fails costs the call only that group
// (assembleGroups). The call fails only when no group answered at all.
func (c *session) readThreadGroups(ctx context.Context, targets []Target, groups []targetGroup) (readThreads, error) {
	answers := make([]threadGroupRead, len(groups))
	var reads sync.WaitGroup
	for slot, group := range groups {
		reads.Go(func() {
			answers[slot] = c.readThreadGroup(ctx, targets, group)
		})
	}
	reads.Wait()
	return c.assembleGroups(targets, groups, answers)
}

// assembleGroups assembles the groups' answers. A group that answered gives
// its threads as they were read. One whose computer refused the read gives
// each of its threads that refusal, because that computer answered. One
// whose computer did not answer (the pairing, the connection, a timeout)
// has its threads read unavailable and the computer named under errors;
// only that is a failure of the call's, and only when every group failed.
func (c *session) assembleGroups(targets []Target, groups []targetGroup, answers []threadGroupRead) (readThreads, error) {
	var read readThreads
	var failure error
	answered := false
	for slot, group := range groups {
		answer := answers[slot]
		switch {
		case answer.err == nil:
			answered = true
			read.threads = append(read.threads, answer.threads...)
		case answeredRefusal(answer.err):
			answered = true
			for _, id := range threadIDs(targets, group) {
				read.threads = append(read.threads, c.stampThreads(group.computer, []ThreadState{FailedRow(id, answer.err)})...)
			}
		default:
			failure = cmp.Or(failure, answer.err)
			read.failures = append(read.failures, newErrorRow(group.computer, answer.err))
			for _, id := range threadIDs(targets, group) {
				read.threads = append(read.threads, c.stampThreads(group.computer,
					[]ThreadState{{ThreadID: id, State: StateUnavailable}})...)
			}
		}
	}
	if !answered {
		return readThreads{}, failure
	}
	return read, nil
}

// readThreadGroup answers one group: this computer's threads through the
// app, another computer's through one forwarded thread_status read.
func (c *session) readThreadGroup(ctx context.Context, targets []Target, group targetGroup) threadGroupRead {
	ids := threadIDs(targets, group)
	if group.local {
		report, err := c.app.RequestStates(ctx, c.caller, StatusCall{ThreadIDs: ids})
		if err != nil {
			return threadGroupRead{err: err}
		}
		return threadGroupRead{threads: c.stampThreads(group.computer, report.Threads)}
	}
	peer, err := c.app.Peer(ctx, group.computer.ID)
	if err != nil {
		return threadGroupRead{err: err}
	}
	result, err := forwardStatus(ctx, peer, ids)
	if err != nil {
		return threadGroupRead{err: err}
	}
	return threadGroupRead{threads: c.stampThreads(group.computer, result.Threads)}
}

// forwardStatus asks peer for one thread_status read of ids.
func forwardStatus(ctx context.Context, peer Peer, ids []string) (statusResult, error) {
	var result statusResult
	args, err := json.Marshal(map[string]any{"thread_ids": ids})
	if err != nil {
		return result, err
	}
	raw, err := peer.Query(ctx, "thread_status", args)
	if err != nil {
		return result, err
	}
	return result, peerResult(raw, &result)
}

// stampThreads writes this computer's view of the answering computer onto
// every row. The destination answers in its own shape and does not know
// what this computer calls it.
func (c *session) stampThreads(computer Computer, threads []ThreadState) []ThreadState {
	out := slices.Clone(threads)
	for index := range out {
		id, name := c.stamp(Computer{ID: computer.ID, Name: computer.Name})
		out[index].ComputerID, out[index].Computer = id, name
	}
	return out
}
