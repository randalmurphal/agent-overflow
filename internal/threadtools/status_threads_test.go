package threadtools

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const thirdThreadID = "33333333-3333-4333-8333-333333333333"

// idleLocal is a local thread that reads idle.
func idleLocal(p *pair) {
	p.local.addThread(Thread{ID: localThreadID, Title: "Local"})
	p.local.status = StatusReport{Threads: []ThreadState{{ThreadID: localThreadID, Title: "Local", State: StateIdle}}}
}

func object(t *testing.T, value any) map[string]any {
	t.Helper()
	row, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected an object, got %T (%v)", value, value)
	}
	return row
}

// statusFailingPeer is a computer that resolves its threads and then stops
// answering: the thread_status read forwarded to it fails, as one does
// when that computer goes to sleep after the ids resolved.
type statusFailingPeer struct {
	*serverPeer
	err error
}

func (p statusFailingPeer) Query(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	if name == "thread_status" {
		return nil, p.err
	}
	return p.serverPeer.Query(ctx, name, args)
}

// recordingPeer records every forwarded call's tool name and arguments.
type recordingPeer struct {
	*serverPeer
	mu    sync.Mutex
	calls []string
}

func (p *recordingPeer) Query(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	p.mu.Lock()
	p.calls = append(p.calls, "query "+name+" "+string(args))
	p.mu.Unlock()
	return p.serverPeer.Query(ctx, name, args)
}

func (p *recordingPeer) Invoke(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	p.mu.Lock()
	p.calls = append(p.calls, "invoke "+name+" "+string(args))
	p.mu.Unlock()
	return p.serverPeer.Invoke(ctx, name, args)
}

// TestStatusReadsAnotherComputersThreadsThroughOneQuery: the threads on a
// paired computer are read with one forwarded thread_status read query
// naming only their ids, and the rows come back in the order the call
// listed them, whatever order that computer answered in.
func TestStatusReadsAnotherComputersThreadsThroughOneQuery(t *testing.T) {
	p := newPair(t)
	idleLocal(p)
	p.remote.addThread(Thread{ID: remoteThreadID, Title: "Remote"})
	p.remote.addThread(Thread{ID: thirdThreadID, Title: "Third"})
	p.remote.status = StatusReport{Threads: []ThreadState{
		{ThreadID: thirdThreadID, Title: "Third", State: StateIdle},
		{ThreadID: remoteThreadID, Title: "Remote", State: StateRunning},
	}}
	recorder := &recordingPeer{serverPeer: p.peer}
	p.local.peers[p.peer.computer.ID] = recorder

	result := call(t, p.server, localCaller(), "thread_status",
		`{"thread_ids":["`+remoteThreadID+`","`+localThreadID+`","`+thirdThreadID+`"]}`)
	want := []string{`query thread_status {"thread_ids":["` + remoteThreadID + `","` + thirdThreadID + `"]}`}
	if !slices.Equal(recorder.calls, want) {
		t.Fatalf("forwarded calls = %q, want %q", recorder.calls, want)
	}
	if len(p.remote.states) != 1 || !slices.Equal(p.remote.states[0].ThreadIDs, []string{remoteThreadID, thirdThreadID}) {
		t.Fatalf("Studio's reads = %+v, want one read of both its threads", p.remote.states)
	}
	threads := rows(t, result["threads"])
	if len(threads) != 3 {
		t.Fatalf("threads = %v, want all three", threads)
	}
	for index, want := range []struct{ id, state, computer string }{
		{remoteThreadID, StateRunning, "studio"}, {localThreadID, StateIdle, "laptop"}, {thirdThreadID, StateIdle, "studio"},
	} {
		row := object(t, threads[index])
		if row["thread_id"] != want.id || row["state"] != want.state || row["computer_id"] != want.computer {
			t.Fatalf("row %d = %v, want %s %s on %s", index, row, want.id, want.state, want.computer)
		}
	}
	if result["errors"] != nil || result["woke_on"] != nil || result["timed_out"] != nil {
		t.Fatalf("result = %v, want a plain snapshot", result)
	}
}

// meetingPeer answers a thread_status read only once every computer's read
// has arrived, or refuses it after a minute.
type meetingPeer struct {
	*serverPeer
	meet *meeting
}

// meeting is a barrier the reads of several computers wait at.
type meeting struct {
	mu      sync.Mutex
	arrived int
	want    int
	all     chan struct{}
}

func (p meetingPeer) Query(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	if name == "thread_status" {
		p.meet.mu.Lock()
		p.meet.arrived++
		if p.meet.arrived == p.meet.want {
			close(p.meet.all)
		}
		p.meet.mu.Unlock()
		select {
		case <-p.meet.all:
		case <-time.After(time.Minute):
			return nil, publicf(CodeUnreachable, "%s was read alone.", p.computer.Name)
		}
	}
	return p.serverPeer.Query(ctx, name, args)
}

// TestStatusReadsEveryComputerAtOnce: the reads of two computers are in
// flight together, so one slow computer does not hold up the next.
func TestStatusReadsEveryComputerAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPair(t)
		p.remote.addThread(Thread{ID: remoteThreadID, Title: "Remote"})
		p.remote.status = StatusReport{Threads: []ThreadState{{ThreadID: remoteThreadID, Title: "Remote", State: StateRunning}}}
		desktopApp := newFakeApp("Desktop")
		desktopApp.addThread(Thread{ID: thirdThreadID, Title: "Third"})
		desktopApp.status = StatusReport{Threads: []ThreadState{{ThreadID: thirdThreadID, Title: "Third", State: StateIdle}}}
		desktop := Computer{ID: "desktop", Name: "Desktop"}
		p.local.computers = append(p.local.computers, desktop)
		meet := &meeting{want: 2, all: make(chan struct{})}
		p.local.peers[p.peer.computer.ID] = meetingPeer{serverPeer: p.peer, meet: meet}
		p.local.peers[desktop.ID] = meetingPeer{serverPeer: &serverPeer{computer: desktop, server: New(desktopApp), caller: localCaller()}, meet: meet}

		result := call(t, p.server, localCaller(), "thread_status", `{"thread_ids":["`+remoteThreadID+`","`+thirdThreadID+`"]}`)
		if result["errors"] != nil {
			t.Fatalf("errors = %v, want none: the computers were not read at once", result["errors"])
		}
		threads := rows(t, result["threads"])
		if len(threads) != 2 || field(t, threads[0], "computer_id") != "studio" || field(t, threads[1], "computer_id") != desktop.ID ||
			field(t, threads[0], "state") != StateRunning || field(t, threads[1], "state") != StateIdle {
			t.Fatalf("threads = %v, want Studio's and then Desktop's", threads)
		}
	})
}

// TestStatusReadKeepsWhatItObservedWhenAComputerStopsAnswering: a read of
// a local and a remote thread returns the local state, with the remote
// thread marked unavailable and the reason named, rather than one error
// that discards what the local half saw.
func TestStatusReadKeepsWhatItObservedWhenAComputerStopsAnswering(t *testing.T) {
	p := newPair(t)
	idleLocal(p)
	p.remote.addThread(Thread{ID: remoteThreadID, Title: "Remote"})
	p.local.peers["studio"] = statusFailingPeer{serverPeer: p.peer, err: publicf(CodeUnreachable, "Studio did not answer.")}

	result := call(t, p.server, localCaller(), "thread_status",
		`{"thread_ids":["`+localThreadID+`","`+remoteThreadID+`"]}`)
	threads := rows(t, result["threads"])
	if len(threads) != 2 {
		t.Fatalf("threads = %v, want both threads the call named", threads)
	}
	local, remote := object(t, threads[0]), object(t, threads[1])
	if local["thread_id"] != localThreadID || local["state"] != StateIdle || local["resting"] != true {
		t.Fatalf("the local row = %v, want the state the local read observed", local)
	}
	if remote["thread_id"] != remoteThreadID || remote["state"] != StateUnavailable || remote["resting"] != false || remote["computer_id"] != "studio" {
		t.Fatalf("the remote row = %v, want it unavailable on Studio", remote)
	}
	failures := rows(t, result["errors"])
	if len(failures) != 1 || field(t, failures[0], "computer_id") != "studio" || field(t, failures[0], "error") != "Studio did not answer." {
		t.Fatalf("errors = %v, want Studio's failure", failures)
	}
}

// TestStatusReadFailsWhenNoComputerAnswered: with nothing observed there
// is nothing to report, so the call fails with the computer's own refusal.
func TestStatusReadFailsWhenNoComputerAnswered(t *testing.T) {
	p := newPair(t)
	p.remote.addThread(Thread{ID: remoteThreadID, Title: "Remote"})
	p.local.peers["studio"] = statusFailingPeer{serverPeer: p.peer, err: publicf(CodeUnreachable, "Studio did not answer.")}

	callErr(t, p.server, localCaller(), "thread_status", `{"thread_ids":["`+remoteThreadID+`"]}`, CodeUnreachable)
}

// TestStatusReadsWhatResolvedWhenAComputerMissesTheLookup: a reference no
// answering computer holds, while another computer did not answer its
// lookup, is reported unresolved under no computer, with the computer that
// failed under errors. The thread that resolved is still read.
func TestStatusReadsWhatResolvedWhenAComputerMissesTheLookup(t *testing.T) {
	p := newPair(t)
	idleLocal(p)
	studio := p.peer.computer
	p.local.peers[studio.ID] = brokenPeer{computer: studio, err: publicf(CodeUnreachable, "Studio did not answer.")}

	result := call(t, p.server, localCaller(), "thread_status",
		`{"thread_ids":["`+localThreadID+`","`+remoteThreadID+`"]}`)
	if len(p.local.states) != 1 || len(p.local.states[0].ThreadIDs) != 1 || p.local.states[0].ThreadIDs[0] != localThreadID {
		t.Fatalf("reads = %+v, want one of the thread that resolved", p.local.states)
	}
	threads := rows(t, result["threads"])
	if len(threads) != 2 || field(t, threads[0], "state") != StateIdle {
		t.Fatalf("threads = %v, want the local thread as read and the unresolved reference", threads)
	}
	unresolved := object(t, threads[1])
	if unresolved["thread_id"] != remoteThreadID || unresolved["state"] != StateUnresolved || unresolved["resting"] != false ||
		unresolved["error_code"] != CodeResolutionIncomplete {
		t.Fatalf("the unresolved row = %v, want the reference unresolved for an incomplete lookup", unresolved)
	}
	if _, claimed := unresolved["computer_id"]; claimed {
		t.Fatalf("the unresolved row = %v, claims a computer no answer named", unresolved)
	}
	failures := rows(t, result["errors"])
	if len(failures) != 1 || field(t, failures[0], "computer_id") != studio.ID {
		t.Fatalf("errors = %v, want Studio, which did not answer the lookup", failures)
	}
}

// silentLookupPeer is a computer that answers no lookup until the call gives
// up on it.
type silentLookupPeer struct {
	*serverPeer
}

func (p silentLookupPeer) Resolve(ctx context.Context, _ string) (Resolution, error) {
	<-ctx.Done()
	return Resolution{}, ctx.Err()
}

// TestUnansweredLookupsCostTheCallOneDeadline: two references a silent
// computer may hold, listed around a local thread: one this computer has
// never seen, and one it moved to that computer, whose lookup there runs
// after the fan-out. Their lookups run together under one deadline, so the
// read comes back within one ResolutionTimeout, not one per reference, and
// the rows keep the order the call listed them in.
func TestUnansweredLookupsCostTheCallOneDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPair(t)
		idleLocal(p)
		studio := p.peer.computer
		p.local.peers[studio.ID] = silentLookupPeer{serverPeer: p.peer}
		p.local.movedRefs = []string{thirdThreadID}
		p.local.movedTo, p.local.movedToName = studio.ID, studio.Name

		started := time.Now()
		result := call(t, p.server, localCaller(), "thread_status",
			`{"thread_ids":["`+remoteThreadID+`","`+localThreadID+`","`+thirdThreadID+`"]}`)
		if took := time.Since(started); took > ResolutionTimeout {
			t.Fatalf("the read came back after %v, want within one lookup deadline (%v)", took, ResolutionTimeout)
		}
		threads := rows(t, result["threads"])
		if len(threads) != 3 {
			t.Fatalf("threads = %v, want all three references", threads)
		}
		for index, want := range []struct{ id, state, computer string }{
			{remoteThreadID, StateUnresolved, ""}, {localThreadID, StateIdle, ""}, {thirdThreadID, StateUnresolved, studio.ID},
		} {
			row := object(t, threads[index])
			if computer, _ := row["computer_id"].(string); row["thread_id"] != want.id || row["state"] != want.state ||
				(want.computer != "" && computer != want.computer) {
				t.Fatalf("row %d = %v, want %s %s", index, row, want.id, want.state)
			}
		}
		if failures := rows(t, result["errors"]); len(failures) != 1 || field(t, failures[0], "computer_id") != studio.ID {
			t.Fatalf("errors = %v, want Studio once", failures)
		}
	})
}

// TestStatusNamesTheOwnerOfAMovedThreadThatDidNotAnswer: a thread this
// computer moved to Studio is Studio's, so when Studio does not answer its
// lookup the unresolved row names Studio.
func TestStatusNamesTheOwnerOfAMovedThreadThatDidNotAnswer(t *testing.T) {
	p := newPair(t)
	idleLocal(p)
	studio := p.peer.computer
	p.local.movedRefs = []string{remoteThreadID}
	p.local.movedTo, p.local.movedToName = studio.ID, studio.Name
	p.local.peers[studio.ID] = brokenPeer{computer: studio, err: publicf(CodeUnreachable, "Studio did not answer.")}

	result := call(t, p.server, localCaller(), "thread_status",
		`{"thread_ids":["`+localThreadID+`","`+remoteThreadID+`"]}`)
	moved := object(t, rows(t, result["threads"])[1])
	if moved["state"] != StateUnresolved || moved["computer_id"] != studio.ID {
		t.Fatalf("the moved thread's row = %v, want it unresolved on Studio", moved)
	}
	if failures := rows(t, result["errors"]); len(failures) != 1 || field(t, failures[0], "computer_id") != studio.ID {
		t.Fatalf("errors = %v, want Studio", failures)
	}
}

// TestStatusKeepsItsRefusals: an ambiguous reference and the caller's own
// thread are mistakes in the call, refused whatever else resolved.
func TestStatusKeepsItsRefusals(t *testing.T) {
	p := newPair(t)
	idleLocal(p)
	p.local.addThread(Thread{ID: "44444444-0000-4000-8000-000000000001", Title: "One"})
	p.local.addThread(Thread{ID: "44444444-0000-4000-8000-000000000002", Title: "Two"})
	callErr(t, p.server, localCaller(), "thread_status", `{"thread_ids":["`+localThreadID+`","44444444"]}`, CodeAmbiguous)
	p.local.addThread(Thread{ID: localCaller().ThreadID, Title: "Caller"})
	callErr(t, p.server, localCaller(), "thread_status", `{"thread_ids":["`+localThreadID+`","`+localCaller().ThreadID+`"]}`, CodeSelfSend)
	// A computer that answered the lookup of a thread moved to it with a
	// refusal answered it.
	studio := p.peer.computer
	p.local.movedRefs = []string{remoteThreadID}
	p.local.movedTo, p.local.movedToName = studio.ID, studio.Name
	p.local.peers[studio.ID] = brokenPeer{computer: studio, err: publicf(CodeUnsupported, "Assistants are turned off in Settings on Studio.")}
	callErr(t, p.server, localCaller(), "thread_status", `{"thread_ids":["`+localThreadID+`","`+remoteThreadID+`"]}`, CodeUnsupported)
}

// TestStatusReadsAComputersRefusalAsItsThreads: a computer that answered
// the read with a refusal answered: its threads carry the refusal, and it
// is not reported as a computer that did not answer.
func TestStatusReadsAComputersRefusalAsItsThreads(t *testing.T) {
	p := newPair(t)
	idleLocal(p)
	p.remote.addThread(Thread{ID: remoteThreadID, Title: "Remote"})
	studio := p.peer.computer
	p.local.peers[studio.ID] = statusFailingPeer{serverPeer: p.peer, err: publicf(CodeUnsupported, "Assistants are turned off in Settings on Studio.")}

	result := call(t, p.server, localCaller(), "thread_status",
		`{"thread_ids":["`+localThreadID+`","`+remoteThreadID+`"]}`)
	if result["errors"] != nil {
		t.Fatalf("result = %v, want no computer under errors", result)
	}
	if local := object(t, rows(t, result["threads"])[0]); local["state"] != StateIdle {
		t.Fatalf("the local row = %v, want it idle", local)
	}
	remote := object(t, rows(t, result["threads"])[1])
	if remote["state"] != StateUnavailable || remote["error_code"] != CodeUnsupported || remote["computer_id"] != studio.ID {
		t.Fatalf("the remote row = %v, want Studio's refusal on its thread", remote)
	}
}

// forwardingPeer serves its thread_status read through the destination's
// forwarded entry point, as the real peer method does, after running
// before.
type forwardingPeer struct {
	*serverPeer
	before func()
}

func (p forwardingPeer) Query(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	if name == "thread_status" {
		p.before()
	}
	return p.serverPeer.Query(ctx, name, args)
}

// TestAThreadThatLeftItsComputerBeforeTheReadIsItsOwnRow: one of two
// threads on Studio is deleted between the call's resolution and Studio's
// read. Studio reports that thread as gone and its sibling as it stands;
// Studio is not reported as a computer that did not answer.
func TestAThreadThatLeftItsComputerBeforeTheReadIsItsOwnRow(t *testing.T) {
	p := newPair(t)
	p.remote.addThread(Thread{ID: remoteThreadID, Title: "Deleted"})
	p.remote.addThread(Thread{ID: thirdThreadID, Title: "Working"})
	p.remote.status = StatusReport{Threads: []ThreadState{{ThreadID: thirdThreadID, Title: "Working", State: StateRunning}}}
	studio := p.peer.computer
	p.local.peers[studio.ID] = forwardingPeer{serverPeer: p.peer, before: func() { delete(p.remote.threads, remoteThreadID) }}

	result := call(t, p.server, localCaller(), "thread_status",
		`{"thread_ids":["`+remoteThreadID+`","`+thirdThreadID+`"]}`)
	if result["errors"] != nil {
		t.Fatalf("result = %v, want no computer under errors", result)
	}
	threads := rows(t, result["threads"])
	gone, working := object(t, threads[0]), object(t, threads[1])
	if gone["state"] != StateUnavailable || gone["error_code"] != CodeNotFound || gone["computer_id"] != studio.ID {
		t.Fatalf("the deleted thread's row = %v, want it gone from Studio", gone)
	}
	if working["state"] != StateRunning || working["computer_id"] != studio.ID {
		t.Fatalf("the sibling's row = %v, want it as Studio reported it", working)
	}
	if len(p.remote.states) != 1 || !slices.Equal(p.remote.states[0].ThreadIDs, []string{thirdThreadID}) {
		t.Fatalf("Studio's reads = %+v, want one read of the sibling", p.remote.states)
	}
}
