package trackerapp

import (
	"fmt"
	"slices"

	"agent-overflow/internal/tracker"
)

// lookupBatch is the most issues one read of their boards names (store
// ListMirrorIssueBoards).
const lookupBatch = 500

// boardChanges are what a run's reads through one board stored: the
// board's rows and removed rows, the cards those rows carried, and its
// structure.
type boardChanges struct {
	board tracker.BoardID
	ch    Changes
}

// ownOf is the changes of a tick of scope as its own board's: none for a
// scope with no board.
func ownOf(scope Scope, ch Changes) []boardChanges {
	if scope.Board == "" {
		return nil
	}
	return []boardChanges{{board: scope.Board, ch: ch}}
}

// publish is the change funnel: every write of a tick, a write's refresh
// and a read of open tickets passes through it as it returns (run.told),
// and it turns what each stored into what each
// subscription of the connection needs, under subMu:
//
//   - the board of the change's own scope gets its changed rows, cards and
//     removed rows: a board tick's cards are rows of its board;
//   - every subscribed board of the connection gets its rows of the
//     changed cards, histories (a history moves a card's status time) and
//     evidence (credit the totals count moved) and its rows whose parent's name changed (Changes.Parents: a row
//     shows its parent's key and title from the parent's name, whether or
//     not the mirror keeps the parent, so a parent kept or let go moves no
//     row; a changed order or estimate of a row the board held does not
//     either), from one indexed read of the issues' boards made only when
//     a board of the connection is subscribed;
//   - a change of the board's structure, or of the connection's users and
//     statuses (a name, a status's group, Changes.Catalog), moves rows no
//     ID names: the board is to be read again, as every board is when the
//     lookup failed;
//   - each open ticket whose view an input of moved is told so
//     (tellTicketLocked): its view is built again from the record.
//
// What changes the origin pump's own scope is left pending for that pump,
// which sends it with its failure in one event, after one sent as soon as
// a walk's front page is stored (tellOwn: the board's structure and the
// rows a person sees first, ahead of the walk); every other board's is
// sent as the tick ends (tickOrigin.others), or before a write would pass
// an event's bound (boardPending.overflows), so another board is sent no
// more rows than a patch per write reads; a write's refresh, which no
// tick runs, sends each board its event here. A read of tickets is told its own changes as any other,
// and builds their views as it settles them (settleTickets). root is the connection's mirror root the
// change was stored under, as the run that stored it held it, and gen its
// generation: only the pumps of that generation show that mirror, so only
// they are told (genLocked). A change stored under a mirror a turn off
// detached since reaches no subscription of the mirror made after it. ch
// is everything the run stored on connection conn, and own the changes of
// its reads through each board, whose rows, removed rows, cards and
// structure are that board's: a tick's own board, or every board a
// write's refresh read through.
func (s *Service) publish(root int64, gen uint64, conn string, ch Changes, own []boardChanges, origin *tickOrigin) {
	if ch.Empty() {
		return
	}
	cards := unite(unite(slices.Clone(ch.Cards), ch.History), ch.Evidence)
	parents := ch.Parents
	s.subMu.Lock()
	var boards []*boardPump
	var tickets []*ticketPump
	for sc, p := range s.subs.boards {
		if sc.Connection == conn && p.gen == gen {
			boards = append(boards, p)
		}
	}
	for k, tp := range s.subs.tickets {
		if k.connection == conn && tp.gen == gen {
			tickets = append(tickets, tp)
		}
	}
	s.subMu.Unlock()
	if len(boards)+len(tickets) == 0 {
		return
	}
	var rowsOf map[string][]tracker.IssueID
	lookupFailed := false
	if len(boards) > 0 && len(cards)+len(parents) > 0 {
		var err error
		if root == 0 {
			err = fmt.Errorf("no mirror root")
		} else {
			rowsOf, err = s.boardsOf(root, cards, parents)
		}
		if err != nil {
			s.logf("trackerapp: the boards of %d changed issues of %s: %v; their boards read again", len(parents), conn, err)
			lookupFailed = true
		}
	}
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for _, p := range boards {
		if p.over || p.core.DeadLocked() {
			continue
		}
		changed := rowsOf[string(p.scope.Board)]
		var removed []tracker.IssueID
		readAgain := ch.Catalog || lookupFailed
		if i := slices.IndexFunc(own, func(b boardChanges) bool { return b.board == p.scope.Board }); i >= 0 {
			o := own[i].ch
			changed = unite(unite(slices.Clone(o.Rows), o.Cards), changed)
			removed = o.Removed
			readAgain = readAgain || o.Structure
		}
		deferred := origin != nil && origin.board != p
		if deferred && p.pending.overflows(changed, removed) {
			s.flushBoardLocked(p)
		}
		p.pending.add(changed, removed, readAgain)
		switch {
		case origin == nil:
			s.flushBoardLocked(p)
		case deferred:
			if origin.others == nil {
				origin.others = map[*boardPump]struct{}{}
			}
			origin.others[p] = struct{}{}
		}
	}
	for _, tp := range tickets {
		s.tellTicketLocked(tp, ch)
	}
}

// boardsOf is, by board, the issues each board of root holds a row of
// among ids (sorted) and among the children of parents (sorted), read
// lookupBatch issues of each list a statement.
func (s *Service) boardsOf(root int64, ids, parents []tracker.IssueID) (map[string][]tracker.IssueID, error) {
	out := map[string][]tracker.IssueID{}
	for i := 0; i < max(len(ids), len(parents)); i += lookupBatch {
		rows, err := s.store.ListMirrorIssueBoards(root, idStrings(window(ids, i)), idStrings(window(parents, i)))
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[r.BoardID] = append(out[r.BoardID], tracker.IssueID(r.IssueID))
		}
	}
	return out, nil
}

// window is the lookupBatch issues of ids from i, none past its end.
func window(ids []tracker.IssueID, i int) []tracker.IssueID {
	return ids[min(i, len(ids)):min(i+lookupBatch, len(ids))]
}
