package trackerapp

import (
	"context"
	"maps"
	"sync"

	"agent-overflow/internal/store"
)

// countingStore counts the mirror accessor calls a test makes through
// it. Each accessor is one store transaction (a write) or one read
// snapshot, so the counts are the transactions a unit costs.
type countingStore struct {
	*store.Store
	mu    sync.Mutex
	calls map[string]int
	// children is how many issues the change funnel asked the children's
	// boards of (ListMirrorIssueBoards' parents), since the last take.
	children int
}

func newCountingStore(st *store.Store) *countingStore {
	return &countingStore{Store: st, calls: map[string]int{}}
}

func (c *countingStore) count(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[name]++
}

// take returns the counts since the last take and starts again.
func (c *countingStore) take() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := maps.Clone(c.calls)
	clear(c.calls)
	c.children = 0
	return out
}

// takeChildren returns the issues whose children's boards were asked
// since the last take, and starts that count again.
func (c *countingStore) takeChildren() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.children
	c.children = 0
	return n
}

func (c *countingStore) GetOrCreateMirrorRoot(id string) (int64, bool, error) {
	c.count("GetOrCreateMirrorRoot")
	return c.Store.GetOrCreateMirrorRoot(id)
}

func (c *countingStore) GetMirrorRoot(id string) (int64, bool, error) {
	c.count("GetMirrorRoot")
	return c.Store.GetMirrorRoot(id)
}

func (c *countingStore) GetTrackerConnection(id string) (store.TrackerConnection, error) {
	c.count("GetTrackerConnection")
	return c.Store.GetTrackerConnection(id)
}

func (c *countingStore) ListTrackerConnections() ([]store.TrackerConnection, error) {
	c.count("ListTrackerConnections")
	return c.Store.ListTrackerConnections()
}

func (c *countingStore) DetachMirror(id string) (bool, error) {
	c.count("DetachMirror")
	return c.Store.DetachMirror(id)
}

func (c *countingStore) FinishMirrorCleanup(ctx context.Context, pause store.ChunkPause) error {
	c.count("FinishMirrorCleanup")
	return c.Store.FinishMirrorCleanup(ctx, pause)
}

func (c *countingStore) GetMirrorSync(root int64, board string, now int64) (store.MirrorSync, bool, error) {
	c.count("GetMirrorSync")
	return c.Store.GetMirrorSync(root, board, now)
}

func (c *countingStore) RecordMirrorSyncAttempt(root int64, board string, a store.MirrorSyncAttempt) (store.MirrorSyncOutcome, bool, error) {
	c.count("RecordMirrorSyncAttempt")
	return c.Store.RecordMirrorSyncAttempt(root, board, a)
}

func (c *countingStore) WriteMirrorRowPage(root int64, page store.MirrorRowPage, cursor []byte) (store.MirrorChanges, error) {
	c.count("WriteMirrorRowPage")
	return c.Store.WriteMirrorRowPage(root, page, cursor)
}

func (c *countingStore) WriteMirrorRows(root int64, page store.MirrorRowPage) (store.MirrorChanges, error) {
	c.count("WriteMirrorRows")
	return c.Store.WriteMirrorRows(root, page)
}

func (c *countingStore) UpsertMirrorCards(root, sweep int64, cards []store.MirrorCard, catalog store.MirrorCatalog, read store.MirrorRead) (store.MirrorChanges, error) {
	c.count("UpsertMirrorCards")
	return c.Store.UpsertMirrorCards(root, sweep, cards, catalog, read)
}

func (c *countingStore) ReconcileMirrorBoard(root int64, board string, lifetime int64, listed []string, complete bool, read store.MirrorRead) (store.MirrorReconcile, error) {
	c.count("ReconcileMirrorBoard")
	return c.Store.ReconcileMirrorBoard(root, board, lifetime, listed, complete, read)
}

func (c *countingStore) ReplaceMirrorStructure(root int64, st store.MirrorStructure) (store.MirrorStructureWrite, error) {
	c.count("ReplaceMirrorStructure")
	return c.Store.ReplaceMirrorStructure(root, st)
}

func (c *countingStore) ReplaceMirrorHistories(root, sweep int64, hs []store.MirrorHistory, catalog store.MirrorCatalog, read store.MirrorRead) ([]store.MirrorHistoryResult, store.MirrorCatalogWrite, error) {
	c.count("ReplaceMirrorHistories")
	return c.Store.ReplaceMirrorHistories(root, sweep, hs, catalog, read)
}

func (c *countingStore) ListMirrorHistoryDue(root int64, now int64, board string, first ...string) ([]store.MirrorHistoryDue, bool, error) {
	c.count("ListMirrorHistoryDue")
	return c.Store.ListMirrorHistoryDue(root, now, board, first...)
}

func (c *countingStore) StoreMirrorTickets(root, sweep int64, tickets []store.MirrorTicket, catalog store.MirrorCatalog, opened, read store.MirrorRead) (store.MirrorTicketsWrite, error) {
	c.count("StoreMirrorTickets")
	return c.Store.StoreMirrorTickets(root, sweep, tickets, catalog, opened, read)
}

func (c *countingStore) DropMirrorBodies(root int64, issues []string) ([]string, error) {
	c.count("DropMirrorBodies")
	return c.Store.DropMirrorBodies(root, issues)
}

func (c *countingStore) ListMirrorBodies(root int64, issues []string) ([]store.MirrorBody, error) {
	c.count("ListMirrorBodies")
	return c.Store.ListMirrorBodies(root, issues)
}

func (c *countingStore) GetMirrorBoard(root int64, board string) (store.MirrorStructure, bool, error) {
	c.count("GetMirrorBoard")
	return c.Store.GetMirrorBoard(root, board)
}

func (c *countingStore) GetMirrorCatalog(root int64, users, statuses []string) (store.MirrorCatalog, error) {
	c.count("GetMirrorCatalog")
	return c.Store.GetMirrorCatalog(root, users, statuses)
}

func (c *countingStore) ListMirrorCards(root int64, issues []string) ([]store.MirrorCard, error) {
	c.count("ListMirrorCards")
	return c.Store.ListMirrorCards(root, issues)
}

func (c *countingStore) ListMirrorParents(root int64, parents []string) ([]store.MirrorParent, error) {
	c.count("ListMirrorParents")
	return c.Store.ListMirrorParents(root, parents)
}

func (c *countingStore) ListMirrorTicketRows(root int64, issues []string) ([]store.MirrorTicketRow, error) {
	c.count("ListMirrorTicketRows")
	return c.Store.ListMirrorTicketRows(root, issues)
}

func (c *countingStore) ListMirrorSprintNames(root int64, boards, sprints []string) ([]store.MirrorSprintName, error) {
	c.count("ListMirrorSprintNames")
	return c.Store.ListMirrorSprintNames(root, boards, sprints)
}

func (c *countingStore) ListMirrorIssueRows(root int64, issue, afterBoard string) ([]store.MirrorIssueRow, bool, error) {
	c.count("ListMirrorIssueRows")
	return c.Store.ListMirrorIssueRows(root, issue, afterBoard)
}

func (c *countingStore) ListMirrorOffBoardLinkedIssues(root int64, after string, polled []string) ([]string, bool, error) {
	c.count("ListMirrorOffBoardLinkedIssues")
	return c.Store.ListMirrorOffBoardLinkedIssues(root, after, polled)
}

func (c *countingStore) ListMirrorSection(root int64, board string, regroup store.MirrorRegroup, section store.MirrorSection, after store.MirrorRowKey) (store.MirrorSectionPage, error) {
	c.count("ListMirrorSection")
	return c.Store.ListMirrorSection(root, board, regroup, section, after)
}

func (c *countingStore) ReadMirrorBoardView(root int64, board string, regroup store.MirrorRegroup, sections func(store.MirrorStructure) []store.MirrorSection) (store.MirrorBoardView, bool, error) {
	c.count("ReadMirrorBoardView")
	return c.Store.ReadMirrorBoardView(root, board, regroup, sections)
}

func (c *countingStore) ReadMirrorBoardPatch(root int64, board string, regroup store.MirrorRegroup, sections []store.MirrorSection, issues []string, held store.MirrorTotalsAt) (store.MirrorBoardPatch, bool, error) {
	c.count("ReadMirrorBoardPatch")
	return c.Store.ReadMirrorBoardPatch(root, board, regroup, sections, issues, held)
}

func (c *countingStore) ListMirrorIssueBoards(root int64, issues, parents []string) ([]store.MirrorIssueBoard, error) {
	c.count("ListMirrorIssueBoards")
	c.mu.Lock()
	c.children += len(parents)
	c.mu.Unlock()
	return c.Store.ListMirrorIssueBoards(root, issues, parents)
}

func (c *countingStore) ReadMirrorRefreshTargets(root int64, cards, details, boards []string) (store.MirrorRefreshTargets, error) {
	c.count("ReadMirrorRefreshTargets")
	return c.Store.ReadMirrorRefreshTargets(root, cards, details, boards)
}

func (c *countingStore) ReplaceMirrorWorklogs(root, sourceGen int64, author, from, to string, read store.MirrorRead, logs []store.MirrorWorklog) (store.MirrorWorklogChanges, error) {
	c.count("ReplaceMirrorWorklogs")
	return c.Store.ReplaceMirrorWorklogs(root, sourceGen, author, from, to, read, logs)
}

func (c *countingStore) ReadMirrorWorklogDays(connection, author, from, to string) (store.MirrorWorklogDays, error) {
	c.count("ReadMirrorWorklogDays")
	return c.Store.ReadMirrorWorklogDays(connection, author, from, to)
}

func (c *countingStore) KeepMirrorTicket(root int64, issue string, session, pump int64, opened store.MirrorRead) (store.MirrorBind, bool, error) {
	c.count("KeepMirrorTicket")
	return c.Store.KeepMirrorTicket(root, issue, session, pump, opened)
}

func (c *countingStore) DropMirrorTicket(session, pump int64) (bool, error) {
	c.count("DropMirrorTicket")
	return c.Store.DropMirrorTicket(session, pump)
}

func (c *countingStore) GetProject(id string) (store.Project, error) {
	c.count("GetProject")
	return c.Store.GetProject(id)
}

func (c *countingStore) ProjectTrackerBoardListed(projectID, connectionID, boardID string) (string, bool, error) {
	c.count("ProjectTrackerBoardListed")
	return c.Store.ProjectTrackerBoardListed(projectID, connectionID, boardID)
}

func (c *countingStore) ListProjectTrackerBoards(projectID string) ([]store.ProjectTrackerBoard, error) {
	c.count("ListProjectTrackerBoards")
	return c.Store.ListProjectTrackerBoards(projectID)
}

func (c *countingStore) ListMirrorActsDue(root int64, boards []store.MirrorActsBoard, from, now int64) ([]store.MirrorActsDue, bool, error) {
	c.count("ListMirrorActsDue")
	return c.Store.ListMirrorActsDue(root, boards, from, now)
}

func (c *countingStore) ReplaceMirrorActs(root, sourceGen int64, read store.MirrorRead, issues []store.MirrorIssueActs, tried []store.MirrorActsAttempt, catalog store.MirrorCatalog) (store.MirrorActsWrite, error) {
	c.count("ReplaceMirrorActs")
	return c.Store.ReplaceMirrorActs(root, sourceGen, read, issues, tried, catalog)
}

func (c *countingStore) ListTrackerBoardChoices(projectID string) ([]store.TrackerBoardChoice, error) {
	c.count("ListTrackerBoardChoices")
	return c.Store.ListTrackerBoardChoices(projectID)
}

func (c *countingStore) ListConnectionProjectBoards(connectionID string) ([]store.ConnectionProjectBoard, error) {
	c.count("ListConnectionProjectBoards")
	return c.Store.ListConnectionProjectBoards(connectionID)
}

func (c *countingStore) ListMirrorForgePeopleDue(root, now int64, viewer string) ([]store.MirrorForgePersonDue, bool, error) {
	c.count("ListMirrorForgePeopleDue")
	return c.Store.ListMirrorForgePeopleDue(root, now, viewer)
}

func (c *countingStore) SetMirrorForgePeople(root int64, read store.MirrorRead, matches []store.MirrorForgeMatch, catalog store.MirrorCatalog, checkedAt int64, boards []string) (bool, error) {
	c.count("SetMirrorForgePeople")
	return c.Store.SetMirrorForgePeople(root, read, matches, catalog, checkedAt, boards)
}

func (c *countingStore) SetTrackerForgePairing(p store.TrackerForgePairing, boards []string) (bool, error) {
	c.count("SetTrackerForgePairing")
	return c.Store.SetTrackerForgePairing(p, boards)
}

func (c *countingStore) DeleteTrackerForgePairing(connectionID, host, login string, boards []string) (bool, error) {
	c.count("DeleteTrackerForgePairing")
	return c.Store.DeleteTrackerForgePairing(connectionID, host, login, boards)
}

func (c *countingStore) AdvanceMirrorForgeCredit(root int64, boards []store.MirrorActsBoard, keys []string, all bool) ([]string, error) {
	c.count("AdvanceMirrorForgeCredit")
	return c.Store.AdvanceMirrorForgeCredit(root, boards, keys, all)
}
