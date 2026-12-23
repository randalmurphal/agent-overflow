package store

import (
	"fmt"
	"slices"
	"testing"
)

// agentStopTokens names the rows a Stop All acts on.
func agentStopTokens(rows []ThreadAgentStopRow) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Token)
	}
	return out
}

// seedRemoteAgentRequest is seedAgentRequest to a thread on computer.
func seedRemoteAgentRequest(t *testing.T, s *Store, token, caller, kind, computer, target string, notify bool, at int64) {
	t.Helper()
	seedAgentRequest(t, s, token, caller, kind, "", notify, at)
	mustExec(t, s.db, `UPDATE thread_requests SET target_computer_id = ?, target_thread_id = ? WHERE token = ?`, computer, target, token)
}

// openSendReads is what each read of root's Agents rows says: the listing,
// a read by name of every one of tokens, and the rows a Stop All acts on
// with the sends each stands for. The named read lists the rows the listing
// does and no other.
func openSendReads(t *testing.T, s *Store, root string, waiting, tokens []string) (rows []ThreadAgentRequest, stops map[string][]string) {
	t.Helper()
	read := agentTreeRead(root, 4)
	read.Waiting, read.Limit = waiting, 128
	rows, more, err := s.ListThreadAgentTree(read)
	if err != nil || more {
		t.Fatalf("list the agents of %s: more=%v, %v", root, more, err)
	}
	read.Tokens = tokens
	named, _, err := s.ListThreadAgentTree(read)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := agentTreeEntries(named), agentTreeEntries(rows); !slices.Equal(got, want) {
		t.Fatalf("read by name the rows of %s are %v; the listing has %v", root, got, want)
	}
	for i := range rows {
		if named[i].RunningSend != rows[i].RunningSend {
			t.Fatalf("read by name %s runs by %q; the listing says %q", rows[i].Token, named[i].RunningSend, rows[i].RunningSend)
		}
	}
	stops = map[string][]string{}
	for _, page := range []int{1, 128} {
		planned, err := s.ListThreadAgentStopRows(ThreadAgentStopRead{Root: root, Waiting: waiting, SettledSince: 10_000, Page: page})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for _, row := range planned {
			got[row.Token] = row.OpenSends
		}
		if page > 1 && fmt.Sprint(got) != fmt.Sprint(stops) {
			t.Fatalf("a page of %d plans %v; a page of 1 planned %v", page, got, stops)
		}
		stops = got
	}
	return rows, stops
}

// However many open sends a caller has to one thread it did not spawn, the
// thread is one row, the oldest one's by creation time then token, and takes
// one place in the listing's limit: 130 of them and one to another thread
// are two rows with nothing hidden. A read naming any of the others finds
// nothing, a Stop All acts on two rows that stand for all 131, and the
// reads agree with statistics and without.
func TestManyOpenSendsToOneThreadAreOneRow(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, id := range []string{"lead", "peer", "other"} {
		mustCreateThread(t, s, id)
	}
	const sends = 130
	var tokens []string
	for i := range sends {
		// Ten to a millisecond, so the token breaks the ties.
		token := fmt.Sprintf("send-%03d", i)
		tokens = append(tokens, token)
		seedAgentRequest(t, s, token, "lead", ThreadRequestSend, "peer", true, int64(100+i/10))
	}
	seedAgentRequest(t, s, "elsewhere", "lead", ThreadRequestSend, "other", true, 500)
	all := append(slices.Clone(tokens), "elsewhere")
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			mustExec(t, s.db, `ANALYZE`)
		}
		rows, stops := openSendReads(t, s, "lead", nil, all)
		if got, want := agentTreeEntries(rows), []string{"send-000@0", "elsewhere@0"}; !slices.Equal(got, want) {
			t.Fatalf("analyzed %v: rows %v; want %v", analyzed, got, want)
		}
		if rows[0].CreatedAt != 100 || rows[0].Node != "send-000" || rows[0].State != ThreadRequestRunning {
			t.Fatalf("analyzed %v: row %+v; want the oldest send as it reads, in its own place", analyzed, rows[0])
		}
		if !slices.Equal(stops["send-000"], tokens) || !slices.Equal(stops["elsewhere"], []string{"elsewhere"}) || len(stops) != 2 {
			t.Fatalf("analyzed %v: Stop All plans %v; want every send under its thread's row", analyzed, stops)
		}
	}
}

// What makes two open sends one row is their caller, computer and thread,
// and nothing else: a send there of another caller, a send to a thread with
// the same id on another computer and asks of the same thread are rows of
// their own, stopped alone.
func TestOpenSendsGroupByCallerComputerAndThread(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, id := range []string{"lead", "second", "peer"} {
		mustCreateThread(t, s, id)
	}
	seedAgentRequest(t, s, "ask-a", "lead", ThreadRequestAsk, "peer", true, 100)
	seedAgentRequest(t, s, "here-a", "lead", ThreadRequestSend, "peer", true, 101)
	seedRemoteAgentRequest(t, s, "desk-a", "lead", ThreadRequestSend, "desk", "peer", true, 102)
	seedRemoteAgentRequest(t, s, "laptop-a", "lead", ThreadRequestSend, "laptop", "peer", true, 103)
	seedAgentRequest(t, s, "second-a", "second", ThreadRequestSend, "peer", true, 104)
	seedAgentRequest(t, s, "here-b", "lead", ThreadRequestSend, "peer", true, 105)
	seedRemoteAgentRequest(t, s, "desk-b", "lead", ThreadRequestSend, "desk", "peer", true, 106)
	seedAgentRequest(t, s, "ask-b", "lead", ThreadRequestAsk, "peer", true, 107)
	// Two sends whose thread is not known yet name no thread to share.
	seedAgentRequest(t, s, "unnamed-a", "lead", ThreadRequestSend, "", true, 108)
	seedAgentRequest(t, s, "unnamed-b", "lead", ThreadRequestSend, "", true, 109)

	rows, stops := openSendReads(t, s, "lead", nil,
		[]string{"ask-a", "here-a", "desk-a", "laptop-a", "second-a", "here-b", "desk-b", "ask-b", "unnamed-a", "unnamed-b"})
	want := []string{"ask-a@0", "here-a@0", "desk-a@0", "laptop-a@0", "ask-b@0", "unnamed-a@0", "unnamed-b@0"}
	if got := agentTreeEntries(rows); !slices.Equal(got, want) {
		t.Fatalf("rows %v; want %v", got, want)
	}
	for token, sends := range map[string][]string{
		"ask-a": nil, "here-a": {"here-a", "here-b"}, "desk-a": {"desk-a", "desk-b"}, "laptop-a": {"laptop-a"}, "ask-b": nil,
		"unnamed-a": nil, "unnamed-b": nil,
	} {
		if !slices.Equal(stops[token], sends) {
			t.Fatalf("%s stands for %v; want %v", token, stops[token], sends)
		}
	}
	if rows, _ := openSendReads(t, s, "second", nil, []string{"second-a", "here-a"}); !slices.Equal(agentTreeEntries(rows), []string{"second-a@0"}) {
		t.Fatalf("the other caller's rows %v; want its own send", agentTreeEntries(rows))
	}
}

// Only a send the listing shows stands for the others: an older quiet one
// hides none, is the row itself while a call is parked on it, and quiet ones
// alone are no row. A Stop of the row stops the quiet one either way.
func TestAQuietOpenSendIsTheRowOnlyWhileACallIsParkedOnIt(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, id := range []string{"lead", "peer", "hushed"} {
		mustCreateThread(t, s, id)
	}
	seedAgentRequest(t, s, "quiet", "lead", ThreadRequestSend, "peer", false, 100)
	seedAgentRequest(t, s, "owed", "lead", ThreadRequestSend, "peer", true, 101)
	seedAgentRequest(t, s, "owed-again", "lead", ThreadRequestSend, "peer", true, 102)
	seedAgentRequest(t, s, "hushed-a", "lead", ThreadRequestSend, "hushed", false, 103)
	seedAgentRequest(t, s, "hushed-b", "lead", ThreadRequestSend, "hushed", false, 104)
	all := []string{"quiet", "owed", "owed-again", "hushed-a", "hushed-b"}
	group := []string{"quiet", "owed", "owed-again"}
	for _, c := range []struct {
		waiting []string
		row     string
	}{{nil, "owed"}, {[]string{"quiet"}, "quiet"}, {nil, "owed"}} {
		rows, stops := openSendReads(t, s, "lead", c.waiting, all)
		if got := agentTreeEntries(rows); !slices.Equal(got, []string{c.row + "@0"}) {
			t.Fatalf("parked on %v: rows %v; want %s", c.waiting, got, c.row)
		}
		if len(stops) != 1 || !slices.Equal(stops[c.row], group) {
			t.Fatalf("parked on %v: Stop All plans %v; want %v under %s", c.waiting, stops, group, c.row)
		}
	}
}

// A row whose own send is queued or unconfirmed names the oldest of the
// sends it stands for that runs, a quiet one included, and none once those
// settled, while it runs itself, or for another caller's, computer's or
// thread's send, or an ask.
func TestAQueuedRowNamesTheRunningSendItStandsFor(t *testing.T) {
	t.Parallel()
	for _, queued := range []string{ThreadRequestAccepted, ThreadRequestUnconfirmed} {
		t.Run(queued, func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			for _, id := range []string{"lead", "second", "peer", "other"} {
				mustCreateThread(t, s, id)
			}
			setState := func(token, state string) {
				t.Helper()
				mustExec(t, s.db, `UPDATE thread_requests SET state = ? WHERE token = ?`, state, token)
			}
			seedAgentRequest(t, s, "row", "lead", ThreadRequestSend, "peer", true, 100)
			setState("row", queued)
			seedAgentRequest(t, s, "stranger", "second", ThreadRequestSend, "peer", true, 101)
			seedAgentRequest(t, s, "ask", "lead", ThreadRequestAsk, "peer", true, 102)
			seedAgentRequest(t, s, "elsewhere", "lead", ThreadRequestSend, "other", true, 103)
			seedRemoteAgentRequest(t, s, "desk", "lead", ThreadRequestSend, "desk", "peer", true, 104)
			runs := func(want string) {
				t.Helper()
				rows, _ := openSendReads(t, s, "lead", nil, []string{"row", "ask", "elsewhere", "desk", "quiet", "later"})
				for _, row := range rows {
					if row.Token == "row" {
						if row.State != queued || row.RunningSend != want {
							t.Fatalf("the row is %s and runs by %q; want %s and %q", row.State, row.RunningSend, queued, want)
						}
					} else if row.RunningSend != "" {
						t.Fatalf("%s runs by %q; want its own state alone", row.Token, row.RunningSend)
					}
				}
			}
			runs("")
			seedAgentRequest(t, s, "quiet", "lead", ThreadRequestSend, "peer", false, 105)
			seedAgentRequest(t, s, "later", "lead", ThreadRequestSend, "peer", true, 106)
			runs("quiet")
			settleAgentRequest(t, s, "quiet", 1)
			runs("later")
			settleAgentRequest(t, s, "later", 2)
			runs("")
			seedAgentRequest(t, s, "again", "lead", ThreadRequestSend, "peer", true, 107)
			queued = ThreadRequestRunning
			setState("row", queued)
			runs("")
		})
	}
}

// A thread another caller spawned is one row to a caller that only sends to
// it. A thread the caller spawned itself, here or on a paired computer, is
// one row in its spawn's place for the sends written before runs were kept,
// the oldest one's once the spawn settled.
func TestOpenSendsToASpawnedThreadKeepTheSpawnsPlace(t *testing.T) {
	t.Parallel()
	for _, computer := range []string{"", "desk"} {
		for _, own := range []bool{false, true} {
			t.Run(fmt.Sprintf("computer %q, own spawn %v", computer, own), func(t *testing.T) {
				t.Parallel()
				s := newTestStore(t)
				for _, id := range []string{"lead", "other", "worker"} {
					mustCreateThread(t, s, id)
				}
				spawner := "other"
				if own {
					spawner = "lead"
				}
				seed := func(token, caller, kind string, notify bool, at int64) {
					if computer == "" {
						seedAgentRequest(t, s, token, caller, kind, "worker", notify, at)
						return
					}
					seedRemoteAgentRequest(t, s, token, caller, kind, computer, "worker", notify, at)
				}
				seed("spawn", spawner, ThreadRequestSpawn, false, 100)
				untrackRequests(t, s, "spawn")
				settleAgentRequest(t, s, "spawn", 5_000)
				seed("send-a", "lead", ThreadRequestSend, true, 110)
				seed("send-b", "lead", ThreadRequestSend, true, 120)
				rows, stops := openSendReads(t, s, "lead", nil, []string{"send-a", "send-b"})
				if got := agentTreeEntries(rows); !slices.Equal(got, []string{"send-a@0"}) {
					t.Fatalf("rows %v; want the oldest send", got)
				}
				node := "send-a"
				if own {
					node = "spawn"
				}
				if rows[0].Node != node {
					t.Fatalf("the row is at node %s; want %s", rows[0].Node, node)
				}
				if len(stops) != 1 || !slices.Equal(stops["send-a"], []string{"send-a", "send-b"}) {
					t.Fatalf("Stop All plans %v; want both sends under send-a", stops)
				}
			})
		}
	}
}

// When one of two open sends to a thread settles, in either order, the
// other is the open row, the settled one keeps its own row for the window
// and its own answer in Past, and a Stop that names the settled one reaches
// nothing, whatever is open to the thread since.
func TestAnOpenSendTakesTheRowWhenTheOneBeforeItSettles(t *testing.T) {
	t.Parallel()
	for _, order := range [][2]string{{"send-a", "send-b"}, {"send-b", "send-a"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			mustCreateThread(t, s, "lead")
			mustCreateThread(t, s, "peer")
			seedAgentRequest(t, s, "send-a", "lead", ThreadRequestSend, "peer", true, 100)
			seedAgentRequest(t, s, "send-b", "lead", ThreadRequestSend, "peer", true, 101)
			both := []string{"send-a", "send-b"}
			settle := func(token string, at int64) {
				t.Helper()
				settled, err := s.SettleThreadRequest(token, ThreadRequestOpenStates(), ThreadRequestSettlement{
					State: ThreadRequestReplied, Answer: []byte("from " + token), AnswerKind: ThreadAnswerReply, SettledAt: at,
				})
				if err != nil || !settled {
					t.Fatalf("settle %s: %v, %v", token, settled, err)
				}
			}
			past := func() []string {
				t.Helper()
				page, err := s.ListThreadPastAgentRequests("lead", PastAgentRowsCursor{}, 8, 64, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				var out []string
				for _, row := range page.Requests {
					out = append(out, row.Token+": "+string(row.AnswerHead))
				}
				if page.Total != len(out) {
					t.Fatalf("Past counts %d of %v", page.Total, out)
				}
				return out
			}
			for _, token := range both {
				if got, err := s.OpenSendGroup(token); err != nil || !slices.Equal(got, both) {
					t.Fatalf("a Stop naming %s stops %v, %v; want %v", token, got, err, both)
				}
			}

			settle(order[0], 20_000)
			rows, stops := openSendReads(t, s, "lead", nil, both)
			if got := agentTreeEntries(rows); !slices.Equal(got, []string{"send-a@0", "send-b@0"}) {
				t.Fatalf("rows %v; want the settled send beside the open one", got)
			}
			if len(stops) != 1 || !slices.Equal(stops[order[1]], order[1:]) {
				t.Fatalf("Stop All plans %v; want %s alone", stops, order[1])
			}
			if got := past(); !slices.Equal(got, []string{order[0] + ": from " + order[0]}) {
				t.Fatalf("Past %v; want %s", got, order[0])
			}
			if got, err := s.OpenSendGroup(order[0]); err != nil || len(got) != 0 {
				t.Fatalf("a Stop naming the settled send stops %v, %v; want nothing", got, err)
			}

			settle(order[1], 20_001)
			if got, want := past(), []string{order[1] + ": from " + order[1], order[0] + ": from " + order[0]}; !slices.Equal(got, want) {
				t.Fatalf("Past %v; want %v", got, want)
			}
		})
	}
	s := newTestStore(t)
	if got, err := s.OpenSendGroup("missing"); err != nil || len(got) != 0 {
		t.Fatalf("a token the ledger does not hold stops %v, %v", got, err)
	}
}

// A change to a thread frames one of the open sends one caller has to it
// that the listing can show: the oldest with its wake armed, and an older
// quiet one a call may be parked on. The rest are no row, and naming one
// would have the pane read its list again at every change. A change to one
// of them is framed by its own token.
func TestThreadAgentRowFramesNameOneOfTheOpenSendsToAThread(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for _, id := range []string{"lead", "second", "peer"} {
		mustCreateThread(t, s, id)
	}
	for i, send := range []struct {
		token, caller string
		notify        bool
	}{{"quiet", "lead", false}, {"owed", "lead", true}, {"steer", "lead", true}, {"second", "second", true}} {
		seedAgentRequest(t, s, send.token, send.caller, ThreadRequestSend, "peer", send.notify, int64(100+i))
		if _, _, err := s.AcceptThreadRequestReceipt(ThreadRequestReceipt{
			Token: send.token, OwnerDeviceID: "local", SourceThreadID: send.caller, Kind: ThreadRequestSend, TargetThreadID: "peer",
		}); err != nil {
			t.Fatal(err)
		}
	}
	frames := func(tokens, targets []string) []string {
		t.Helper()
		got, _, err := s.ThreadAgentRowFrames(tokens, targets, nil, "local", 4)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, frame := range got {
			out = append(out, frame.Token+"@"+frame.ThreadID)
		}
		slices.Sort(out)
		return out
	}
	if got, want := frames(nil, []string{"peer"}), []string{"owed@lead", "quiet@lead", "second@second"}; !slices.Equal(got, want) {
		t.Fatalf("a change to the thread frames %v; want %v", got, want)
	}
	if got := frames([]string{"steer"}, nil); !slices.Equal(got, []string{"steer@lead"}) {
		t.Fatalf("a change to the hidden send frames %v; want it", got)
	}
	if _, err := s.SettleLocalThreadRequest("owed", ThreadReceiptOpenStates(), ThreadRequestSettlement{State: ThreadReceiptFinished, SettledAt: 200}, ThreadRequestFinished); err != nil {
		t.Fatal(err)
	}
	if got, want := frames(nil, []string{"peer"}), []string{"quiet@lead", "second@second", "steer@lead"}; !slices.Equal(got, want) {
		t.Fatalf("once the oldest settled a change to the thread frames %v; want %v", got, want)
	}
}
